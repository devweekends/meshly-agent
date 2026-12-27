package agent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
	"github.com/devweekends/meshly-control-plane/pkg/vpsdisk"
)

// Planned moves that copy first (decision 0054). A planned move stopped the
// VPS, sent its last copy, and only then did its new machine download the
// whole of it: on a 20 Mbps line about 7 minutes of downtime for every GB it
// held (O-9 in the VPS move test of 2026-12-25). Now the control plane lists
// the move to its new machine first (SyncResponse.VPSPrefetch), while the VPS
// runs on where it is. This machine restores its newest copy into a folder
// of its own beside the disks (<id>.pre), packs only, and says which copy it
// holds in full (VPSPrefetchReport); copies the VPS sends meanwhile are
// caught up with, only what they changed. Once it holds the newest, the old
// machine stops the VPS and sends its last copy; when the VPS is placed
// here, makeDisk moves the folder into place and its restore fetches only
// what that last copy changed (restore.go).

// preMark ends the name of the folder a VPS is restored into ahead of its
// move here: <id>.pre, beside its disk's folder.
const preMark = ".pre"

// prefetchRun is the restore ahead of one VPS's move here.
type prefetchRun struct {
	cancel  context.CancelFunc
	done    chan struct{} // closed when its try ends
	running bool
	gen     int64     // the placement it reads the copies at
	seq     int64     // the newest copy its folder holds in full
	doing   string    // how far it is with the next
	err     string    // why its last try stopped
	at      time.Time // when its last try ended
}

// prefetchWait is how soon a restore ahead of a move tries again, to catch
// up with a newer copy or after a try that failed; prefetchMax how many run
// at once.
const (
	prefetchWait = 30 * time.Second
	prefetchMax  = 2
)

// preDir is where VPS id is restored ahead of its move here ("" with no store).
func (m *vpsManager) preDir(id string) string {
	m.mu.Lock()
	st := m.store
	m.mu.Unlock()
	if st == nil {
		return ""
	}
	return filepath.Join(st.Dir, id+preMark)
}

// prefetches keeps the restores ahead of moves here in step with the
// control plane's list: starts them, and stops those no longer listed (the
// move is off, or done). Their folders go in the sweep (sweepPre).
func (m *vpsManager) prefetches(list []proto.VPSPrefetch) {
	if m.hub == nil {
		return
	}
	listed := map[string]proto.VPSPrefetch{}
	for _, p := range list {
		if p.ID == "" || strings.ContainsAny(p.ID, `/\.`) || p.CopyKey == "" || p.CopySeq <= 0 {
			continue
		}
		listed[p.ID] = p
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.store == nil {
		return
	}
	m.prefetchListed = listed
	running := 0
	for id, r := range m.prefetch {
		p, ok := listed[id]
		switch {
		case r.running && (!ok || p.Generation != r.gen):
			r.cancel() // the move is off or done: what it fetched stays until the sweep
		case !r.running && (!ok || p.Generation != r.gen):
			delete(m.prefetch, id)
		}
		if r.running {
			running++
		}
	}
	for id, p := range listed {
		r := m.prefetch[id]
		switch {
		case m.live[id] || m.busy[id] != "":
			continue // placed here already: makeDisk takes the folder
		case r != nil && (r.running || r.seq >= p.CopySeq || time.Since(r.at) < prefetchWait):
			continue
		case running >= prefetchMax:
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		run := &prefetchRun{cancel: cancel, done: make(chan struct{}), running: true, gen: p.Generation}
		if r != nil && r.gen == p.Generation {
			run.seq = r.seq
		}
		m.prefetch[id] = run
		running++
		go m.prefetchOne(ctx, p, run)
	}
}

// prefetchOne is one try at holding a VPS's newest copy ahead of its move.
func (m *vpsManager) prefetchOne(ctx context.Context, p proto.VPSPrefetch, r *prefetchRun) {
	defer close(r.done)
	seq, fetched, took, err := m.prefetchTry(ctx, p, r)
	m.mu.Lock()
	r.running, r.at, r.doing = false, time.Now(), ""
	r.err = ""
	switch {
	case err == nil:
		r.seq = seq
	case ctx.Err() != nil:
		// stopped: the move is off, or this machine takes it now
	default:
		r.err = err.Error()
	}
	m.mu.Unlock()
	switch {
	case err == nil && fetched > 0:
		log.Printf("vps %s: copy %d is here ahead of its move (%d packs fetched, in %s)", p.Name, seq, fetched, took.Round(time.Second))
	case err != nil && ctx.Err() == nil:
		log.Printf("vps %s: fetching it ahead of its move: %v (it tries again in %s)", p.Name, err, prefetchWait)
	}
	if m.notify != nil {
		m.notify() // say so at once
	}
}

func (m *vpsManager) prefetchTry(ctx context.Context, p proto.VPSPrefetch, r *prefetchRun) (seq int64, fetched int, took time.Duration, err error) {
	dir := m.preDir(p.ID)
	if dir == "" {
		return 0, 0, 0, errors.New("this machine has no VPS store")
	}
	key, err := copyKey(proto.VPSSpec{CopyKey: p.CopyKey})
	if err != nil {
		return 0, 0, 0, err
	}
	mp, err := m.copyMapOf(ctx, p.ID, p.Generation)
	if err != nil {
		return 0, 0, 0, err
	}
	// Room for the rest of it, as when it is placed here (the control plane
	// counted it against this machine's room already).
	m.mu.Lock()
	st := m.store
	m.mu.Unlock()
	if st == nil {
		return 0, 0, 0, errors.New("this machine has no VPS store")
	}
	if need := mp.DiskMB - vpsdisk.UsedMB(filepath.Join(dir, "disk.img")); st.FreeMB() < need {
		return 0, 0, 0, fmt.Errorf("the store has %d MB free, and its disk may need %d MB more", st.FreeMB(), need)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return 0, 0, 0, err
	}
	start := time.Now()
	rs, err := m.restoreInto(ctx, proto.VPSSpec{ID: p.ID, Name: p.Name}, p.Generation, key, dir, mp, func(s string, _ int64) {
		m.mu.Lock()
		r.doing = s
		m.mu.Unlock()
	})
	if err != nil {
		return 0, 0, 0, err
	}
	return mp.Seq, len(rs.Todo), time.Since(start), nil
}

// stopPrefetch stops the restore ahead of VPS id's move here, if one runs,
// and says where its folder is if there is one: makeDisk goes on from it.
func (m *vpsManager) stopPrefetch(id string) string {
	m.mu.Lock()
	r := m.prefetch[id]
	delete(m.prefetch, id)
	m.mu.Unlock()
	if r != nil && r.running {
		r.cancel()
		<-r.done
	}
	if dir := m.preDir(id); dir != "" && exists(dir) {
		return dir
	}
	return ""
}

// prefetchReports says how far each listed restore ahead of a move is.
func (m *vpsManager) prefetchReports() []proto.VPSPrefetchReport {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []proto.VPSPrefetchReport
	for id, p := range m.prefetchListed {
		rep := proto.VPSPrefetchReport{ID: id, Generation: p.Generation}
		if r := m.prefetch[id]; r != nil && r.gen == p.Generation {
			rep.Seq, rep.Doing, rep.Error = r.seq, r.doing, r.err
		}
		out = append(out, rep)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// preRoomMB is what the folders of listed restores ahead of moves hold: room
// that is the VPS's own once it is placed here (hostInfo gives it back, as
// the control plane counts the whole disk against this machine meanwhile).
func (m *vpsManager) preRoomMB(storeDir string) int {
	m.mu.Lock()
	ids := make([]string, 0, len(m.prefetchListed))
	for id := range m.prefetchListed {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	mb := 0
	for _, id := range ids {
		mb += vpsdisk.UsedMB(filepath.Join(storeDir, id+preMark, "disk.img"))
	}
	return mb
}

// sweepPre deletes the folders of restores ahead of moves that are off: not
// listed, none running, and not of a VPS being made here.
func (m *vpsManager) sweepPre() {
	m.mu.Lock()
	st, known := m.store, m.liveKnown
	m.mu.Unlock()
	if st == nil || !known {
		return
	}
	dirs, _ := filepath.Glob(filepath.Join(st.Dir, "*"+preMark))
	for _, dir := range dirs {
		id := strings.TrimSuffix(filepath.Base(dir), preMark)
		m.mu.Lock()
		_, listed := m.prefetchListed[id]
		r := m.prefetch[id]
		keep := listed || (r != nil && r.running) || m.busy[id] != "" ||
			(m.live[id] && !exists(filepath.Join(st.Dir, id, "ready"))) // about to be made from it
		m.mu.Unlock()
		if keep {
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			log.Printf("vps: deleting %s, fetched ahead of a move that is off: %v", filepath.Base(dir), err)
			continue
		}
		m.noteDeleted()
		log.Printf("vps: %s, fetched ahead of a move that is off, is deleted", filepath.Base(dir))
	}
}
