package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/devweekends/meshly-agent/internal/nbd"
	"github.com/devweekends/meshly-agent/internal/wlog"
	"github.com/devweekends/meshly-control-plane/pkg/proto"
	"github.com/devweekends/meshly-control-plane/pkg/vpsdisk"
)

// Copies of VPS disks (decision 0021). Every CopyEvery seconds, for each VPS
// that has copies, the agent:
//
//  1. photographs its disk (vpsdisk.Photo: freeze, clone, thaw) into next.img;
//  2. finds the blocks that changed since base.img, the photo the newest copy
//     was made from (none: the whole disk, a "full" copy);
//  3. packs them, sealed with the VPS's key, and uploads each pack;
//  4. records the copy, built on the copy base.img is (base): the control
//     plane takes it only from the machine that keeps the VPS now, and only
//     on the newest copy;
//  5. keeps next.img as the new base.img.
//
// If anything fails, next.img is dropped and the next round sends everything
// that changed since base.img, so no change is ever skipped. A machine that
// gets a VPS which has copies, and no disk for it, restores the newest copy
// (restore) and keeps it as base.img.

// hubClient is the agent's side of the control plane's copy endpoints.
type hubClient struct {
	base, token string
	http        *http.Client
}

var errBase = errors.New("the copy it would build on isn't the newest")

func (h *hubClient) do(ctx context.Context, method, path string, body io.Reader, ctype string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, h.base+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+h.token)
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	return h.http.Do(req)
}

// answer reads an answer: fenced and base (409) come back as errFenced and
// errBase, with the control plane's newest copy.
func answer(resp *http.Response) (proto.VPSCopyAnswer, error) {
	defer resp.Body.Close()
	var a proto.VPSCopyAnswer
	json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&a)
	switch {
	case resp.StatusCode == 200:
		return a, nil
	case resp.StatusCode == 409 && a.Error == "fenced":
		return a, errFenced
	case resp.StatusCode == 409 && a.Error == "base":
		return a, errBase
	}
	return a, fmt.Errorf("the control plane said %s: %s", resp.Status, a.Error)
}

// copyPaths are the copy endpoints for id: a VPS's, or a sandbox volume's
// (decision 0067), which work alike.
func copyPaths(id string) (pack, copies, copy string) {
	if strings.HasPrefix(id, proto.VolumeIDPrefix) {
		return proto.VolumePackPath, proto.VolumeCopiesPath, proto.VolumeCopyPath
	}
	return proto.VPSPackPath, proto.VPSCopiesPath, proto.VPSCopyPath
}

func (h *hubClient) putPack(ctx context.Context, id string, gen int64, name string, sealed []byte) (int64, error) {
	packPath, _, _ := copyPaths(id)
	resp, err := h.do(ctx, http.MethodPut, fmt.Sprintf(packPath, id, name)+"?generation="+strconv.FormatInt(gen, 10),
		bytes.NewReader(sealed), "application/octet-stream")
	if err != nil {
		return 0, err
	}
	a, err := answer(resp)
	return a.PackID, err
}

func (h *hubClient) commit(ctx context.Context, id string, c proto.VPSCopy) (proto.VPSCopyAnswer, error) {
	b, _ := json.Marshal(c)
	_, copiesPath, _ := copyPaths(id)
	resp, err := h.do(ctx, http.MethodPost, fmt.Sprintf(copiesPath, id), bytes.NewReader(b), "application/json")
	if err != nil {
		return proto.VPSCopyAnswer{}, err
	}
	return answer(resp)
}

func (h *hubClient) copyMap(ctx context.Context, id string, gen int64) (proto.VPSCopyMap, error) {
	var mp proto.VPSCopyMap
	_, _, copyPath := copyPaths(id)
	resp, err := h.do(ctx, http.MethodGet, fmt.Sprintf(copyPath, id)+"?generation="+strconv.FormatInt(gen, 10), nil, "")
	if err != nil {
		return mp, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		_, err := answer(resp)
		return mp, err
	}
	return mp, json.NewDecoder(resp.Body).Decode(&mp)
}

func (h *hubClient) getPack(ctx context.Context, id string, gen, pack int64) ([]byte, error) {
	packPath, _, _ := copyPaths(id)
	resp, err := h.do(ctx, http.MethodGet, fmt.Sprintf(packPath, id, strconv.FormatInt(pack, 10))+"?generation="+strconv.FormatInt(gen, 10), nil, "")
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		return nil, errPackGone // a newer copy's map has what it held
	}
	if resp.StatusCode != 200 {
		_, err := answer(resp)
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(io.LimitReader(resp.Body, 64<<20))
}

// packAAD binds a pack to its VPS, or its sandbox volume: it doesn't open
// as another's.
func packAAD(id string) string {
	if strings.HasPrefix(id, proto.VolumeIDPrefix) {
		return "meshly-volume:" + id
	}
	return "meshly-vps:" + id
}

func copyKey(s proto.VPSSpec) ([]byte, error) { return decodeCopyKey(s.CopyKey) }

func decodeCopyKey(b64 string) ([]byte, error) {
	k, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(k) != 32 {
		return nil, errors.New("its copy key isn't 32 bytes of base64")
	}
	return k, nil
}

// copyState is which copy base.img is (copy.json).
type copyState struct {
	Generation int64 `json:"generation"`
	Seq        int64 `json:"seq"`
}

func loadCopyState(path string) (copyState, bool) {
	var st copyState
	b, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(b, &st) != nil {
		return st, false
	}
	return st, true
}

// saveCopyState writes copy.json so that a power cut leaves the old or the
// new one, whole.
func saveCopyState(path string, st copyState) error {
	b, _ := json.Marshal(st)
	return writeDurably(path, b)
}

// resetBase forgets base.img: the next copy is a full one, built on seq.
func resetBase(d vpsDisk, gen, seq int64) {
	os.Remove(d.base)
	saveCopyState(d.state, copyState{Generation: gen, Seq: seq})
}

// errNotOwnDisk: the disk here belongs to an older placement of the VPS: no
// copy is sent from it (decision 0023).
var errNotOwnDisk = errors.New("its disk here belongs to an older placement: no copy is sent from it")

// takeCopy sends one copy of a VPS's disk.
func (m *vpsManager) takeCopy(ctx context.Context, s proto.VPSSpec, d vpsDisk) error {
	if !diskFor(s, d) {
		return errNotOwnDisk
	}
	key, err := copyKey(s)
	if err != nil {
		return err
	}
	started := time.Now()
	base := s.CopySeq
	var prev []vpsdisk.Extent
	if st, ok := loadCopyState(d.state); ok && st.Generation == s.Generation {
		base = st.Seq // the spec's CopySeq may lag behind the copies this machine sent
		if exists(d.base) {
			if prev, err = vpsdisk.Extents(d.base); err != nil {
				prev = nil
			}
		}
	}
	full := prev == nil
	os.Remove(d.next)
	// With a disk server (decision 0022) the photo is taken between two of
	// its writes, and holds every log record up to logSeq; logReset says the
	// log starts over after it. Without one, the filesystem is frozen for
	// it, and the photo holds everything: the hub need keep no batch.
	srv := m.server(s.ID)
	var logSeq uint64
	logReset := s.LogSeq > 0
	if srv != nil {
		if logSeq, logReset, err = srv.photo(d.next); err != nil {
			return err
		}
	} else if err := vpsdisk.Photo(d.img, d.mnt, d.next); err != nil {
		return err
	}
	defer os.Remove(d.next) // unless it became base.img
	next, err := vpsdisk.Extents(d.next)
	if err != nil {
		return err
	}
	fi, err := os.Stat(d.next)
	if err != nil {
		return err
	}
	blocks := vpsdisk.Changed(prev, next, fi.Size())
	if !full && len(blocks) > 0 {
		// A block can move on disk and keep its bytes (rewritten with the same
		// data): only what really differs from base.img is sent.
		if blocks, err = reallyChanged(d.base, d.next, blocks); err != nil {
			return err
		}
	}
	// Nothing changed: the copy still matches. Not after a log reset, which
	// the hub must hear of (it is sent as an empty copy instead); and the
	// log's records aren't marked as held: the hub's batches since the copy
	// may need them (a block written and written back).
	if !full && len(blocks) == 0 && !logReset {
		a, err := m.hub.commit(ctx, s.ID, proto.VPSCopy{Generation: s.Generation, Seq: base, Base: base, Unchanged: true, Now: s.CopyNow})
		if errors.Is(err, errBase) {
			resetBase(d, s.Generation, a.CopySeq)
		}
		if err == nil && s.Drain {
			log.Printf("vps %s: last copy before its move: nothing changed since copy %d", s.Name, base)
		}
		return err
	}
	seq := base + 1
	packs, zeros, sent, err := sendBlocks(ctx, m.hub, s.ID, s.Generation, seq, key, d.next, blocks)
	if err != nil {
		return err
	}
	// The photo's extents must be on disk before the hub builds on it: after
	// a power cut, base.img and copy.json may then be one step apart (a
	// newer base.img than copy.json says), which the hub refuses ("base")
	// and the next copy heals as a full one; never an older base.img than
	// copy.json says, which would hide a block written and written back.
	if pf, err := os.Open(d.next); err == nil {
		pf.Sync()
		pf.Close()
	}
	// Now: the photo was taken after the copy-now request in the spec (a
	// snapshot waits for it, decision 0039).
	a, err := m.hub.commit(ctx, s.ID, proto.VPSCopy{Generation: s.Generation, Seq: seq, Base: base, Full: full, Packs: packs, Zeros: zeros,
		LogSeq: int64(logSeq), LogReset: logReset, Now: s.CopyNow})
	if errors.Is(err, errBase) {
		resetBase(d, s.Generation, a.CopySeq)
	}
	if err != nil {
		return err
	}
	if err := os.Rename(d.next, d.base); err != nil {
		resetBase(d, s.Generation, seq)
		return err
	}
	syncDir(d.dir)
	if err := saveCopyState(d.state, copyState{Generation: s.Generation, Seq: seq}); err != nil {
		return err
	}
	if srv != nil {
		srv.copied(logSeq)
	}
	if full || sent > 8<<20 || s.Drain {
		kind := "copy"
		if full {
			kind = "full copy"
		}
		if s.Drain {
			kind = "last " + kind + " before its move" // the drain's (vpsdrain.go): the move waits for it
		}
		log.Printf("vps %s: %s %d sent: %d blocks, %d KB sealed, in %s", s.Name, kind, seq, len(blocks), sent>>10,
			time.Since(started).Round(100*time.Millisecond))
	}
	return nil
}

// sendBlocks uploads the blocks of the photo at path for copy seq of id
// (a VPS or a sandbox volume) at generation gen: in packs of up to
// vpsdisk.PackBlocks, each sealed with key; blocks of zeros are only named.
// It returns the packs, the zero blocks and the bytes sent.
func sendBlocks(ctx context.Context, hub *hubClient, id string, gen, seq int64, key []byte, path string, blocks []int64) ([]proto.VPSPackRef, []int64, int, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, 0, err
	}
	defer f.Close()
	var packs []proto.VPSPackRef
	var zeros []int64
	var group []int64
	var data [][]byte
	sent := 0
	flush := func() error {
		if len(group) == 0 {
			return nil
		}
		sealed, err := vpsdisk.SealPack(key, packAAD(id), data)
		if err != nil {
			return err
		}
		pid, err := hub.putPack(ctx, id, gen, fmt.Sprintf("%d-%d", seq, len(packs)), sealed)
		if err != nil {
			return err
		}
		sent += len(sealed)
		packs = append(packs, proto.VPSPackRef{Pack: pid, Blocks: group})
		group, data = nil, nil
		return nil
	}
	for _, b := range blocks {
		buf := make([]byte, vpsdisk.BlockSize)
		if _, err := f.ReadAt(buf, b*vpsdisk.BlockSize); err != nil && !errors.Is(err, io.EOF) {
			return nil, nil, 0, err
		}
		if vpsdisk.IsZero(buf) {
			zeros = append(zeros, b)
			continue
		}
		group, data = append(group, b), append(data, buf)
		if len(group) == vpsdisk.PackBlocks {
			if err := flush(); err != nil {
				return nil, nil, 0, err
			}
		}
	}
	if err := flush(); err != nil {
		return nil, nil, 0, err
	}
	return packs, zeros, sent, nil
}

// reallyChanged keeps the blocks whose bytes differ between two photos.
func reallyChanged(basePath, nextPath string, blocks []int64) ([]int64, error) {
	a, err := os.Open(basePath)
	if err != nil {
		return nil, err
	}
	defer a.Close()
	b, err := os.Open(nextPath)
	if err != nil {
		return nil, err
	}
	defer b.Close()
	x, y := make([]byte, vpsdisk.BlockSize), make([]byte, vpsdisk.BlockSize)
	var out []int64
	for _, blk := range blocks {
		clear(x)
		clear(y)
		if _, err := a.ReadAt(x, blk*vpsdisk.BlockSize); err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		if _, err := b.ReadAt(y, blk*vpsdisk.BlockSize); err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		if !bytes.Equal(x, y) {
			out = append(out, blk)
		}
	}
	return out, nil
}

// restore makes a VPS's disk from its newest copy (restoreInto, which goes
// on from what an earlier try, or a planned move's fetch ahead, left), keeps
// that as the base the next copies build on, then applies the write log's
// batches after it. It returns the copy it restored. No limit on how long:
// each request has one, and a try that stops loses nothing it wrote.
func (m *vpsManager) restore(s proto.VPSSpec, d vpsDisk) (int64, error) {
	key, err := copyKey(s)
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mp, err := m.copyMapOf(ctx, s.ID, s.Generation)
	if err != nil {
		return 0, err
	}
	if old, _ := loadRestore(d.dir); old.Log && !exists(d.base) {
		dropRestore(d.dir) // its log began on an image with no base kept: from the start
	}
	defer m.setDoing(s.ID, "")
	start := time.Now()
	st, err := m.restoreInto(ctx, s, s.Generation, key, d.dir, mp, func(p string, written int64) {
		m.setDoing(s.ID, proto.DoingRestore+": "+p)
		if written > 0 {
			m.gained(s.ID) // not stuck: its failing (O-5) starts again from its next failure
		}
	})
	if err != nil {
		return 0, err
	}
	if !st.Log {
		// base.img is the copy itself, before the log batches: the next
		// copies are what changed since it, as the hub's chain of copies has
		// it. From here the image holds more than the map, until its end.
		if err := vpsdisk.Clone(d.img, d.base); err != nil {
			return 0, err
		}
		st.Log = true
	}
	if err := saveCopyState(d.state, copyState{Generation: s.Generation, Seq: mp.Seq}); err != nil {
		return 0, err
	}
	st.LogIDs = logIDs(mp)
	if err := saveRestoreState(d.dir, st); err != nil {
		return 0, err
	}
	f, err := os.OpenFile(d.img, os.O_RDWR, 0)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	// Then the write log's batches after the copy (decision 0022).
	logSeq := uint64(max(mp.LogSeq, 0))
	if len(mp.Log) > 0 {
		m.setDoing(s.ID, fmt.Sprintf("%s: applying %d batches of its write log", proto.DoingRestore, len(mp.Log)))
		if logSeq, err = m.replayLog(ctx, s, f, key, mp); err != nil {
			return 0, err
		}
		if err := f.Sync(); err != nil {
			return 0, err
		}
	}
	f.Close()
	// Its log, served through NBD here, goes on after what was restored; on a
	// loop device, the next copy tells the hub it has no log any more.
	mode := "loop"
	if m.nbdOn() {
		mode = "nbd"
	}
	if err := saveDiskState(d, diskState{Mode: mode, Clean: true, LogAfter: logSeq}); err != nil {
		return 0, err
	}
	log.Printf("vps %s: copy %d restored: %d packs (%d fetched by this try), then %d log batches to record %d, in %s", s.Name, mp.Seq,
		len(mp.Packs), len(st.Todo), len(mp.Log), logSeq, time.Since(start).Round(time.Second))
	return mp.Seq, nil
}

// replayLog applies the hub's log batches after a restored copy, in order
// (fetched a few at a time), and returns the newest record they reach.
func (m *vpsManager) replayLog(ctx context.Context, s proto.VPSSpec, f *os.File, key []byte, mp proto.VPSCopyMap) (uint64, error) {
	size := int64(mp.DiskMB) << 20
	type fetched struct {
		b   []byte
		err error
	}
	results := make([]chan fetched, len(mp.Log))
	for i := range results {
		results[i] = make(chan fetched, 1)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sem := make(chan struct{}, 4)
	go func() {
		for i, ref := range mp.Log {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			go func(i int, ref proto.VPSLogRef) {
				b, err := m.hub.getLogBatch(ctx, s.ID, s.Generation, ref.ID)
				results[i] <- fetched{b, err}
			}(i, ref)
		}
	}()
	file := nbd.NewFile(f)
	disk := zeroer{f, file}
	upTo := uint64(max(mp.LogSeq, 0))
	for i, ref := range mp.Log {
		var r fetched
		select {
		case r = <-results[i]:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
		<-sem
		if r.err != nil {
			return 0, fmt.Errorf("log batch %d-%d: %w", ref.From, ref.To, r.err)
		}
		if ref.From < 1 || uint64(ref.From) > upTo+1 || ref.To < ref.From {
			return 0, fmt.Errorf("the hub's log batches don't follow on at %d-%d (after %d)", ref.From, ref.To, upTo)
		}
		plain, err := wlog.OpenBatch(key, wlog.AAD(s.ID, uint64(ref.From), uint64(ref.To)), r.b, 2*bundleMax)
		if err != nil {
			return 0, fmt.Errorf("log batch %d-%d: %w", ref.From, ref.To, err)
		}
		b, err := wlog.DecodeBatch(plain, size)
		if err != nil || b.From != uint64(ref.From) || b.To != uint64(ref.To) {
			return 0, fmt.Errorf("log batch %d-%d doesn't check out: %v", ref.From, ref.To, err)
		}
		if err := b.Apply(disk); err != nil {
			return 0, err
		}
		upTo = max(upTo, b.To)
	}
	return upTo, nil
}

// zeroer is a disk image a log batch is applied to.
type zeroer struct {
	*os.File
	file *nbd.File
}

func (z zeroer) Zero(off, n int64) error { return z.file.WriteZeroes(off, n) }

// copyIfDue sends a copy of a VPS when its time has come.
func (m *vpsManager) copyIfDue(ctx context.Context, s proto.VPSSpec) {
	if s.CopyEvery <= 0 || s.CopyKey == "" || m.hub == nil || s.Drain {
		return // moving away: its last copy is the drain's (vpsdrain.go)
	}
	d, ok := m.disk(s.ID)
	if !ok || !exists(d.ready) || !diskFor(s, d) {
		return // none yet, or an older placement's (create sets it aside or adopts it first)
	}
	// With its log carrying every write (decision 0022), photos go to the
	// hub only now and then, to keep restores short; at once when the log
	// can't go on, before its first copy, or after much went in batches.
	every := time.Duration(s.CopyEvery) * time.Second
	m.mu.Lock()
	// A snapshot waits for a copy (decision 0039): one goes at once.
	now := s.CopyNow > 0 && s.CopyNow > m.copyNowDone[s.ID]
	since := time.Since(m.copied[s.ID])
	m.mu.Unlock()
	if srv := m.server(s.ID); srv != nil {
		srv.mu.Lock()
		must := srv.needCopy || !srv.hasCopy
		many := srv.sinceCopy >= copyAfterBytes
		srv.mu.Unlock()
		every = copyEveryLog
		switch {
		case must || now:
			every = 0
		case srv.behind() && since < copyEveryLog+copyDeferMax:
			// The hub is behind its log: a copy that is merely due would take
			// the link from it, and the lag would grow past its budget while
			// the copy goes (F-2 in the VPS move test of 2026-12-25). It waits,
			// but no more than copyDeferMax.
			return
		case many:
			every = 0
		}
	}
	m.mu.Lock()
	due := (now || time.Since(m.copied[s.ID]) >= every) && m.busy[s.ID] == ""
	if due {
		m.copied[s.ID] = time.Now()
	}
	m.mu.Unlock()
	if !due {
		return
	}
	err := m.takeCopy(ctx, s, d)
	if err == nil && now {
		m.mu.Lock()
		m.copyNowDone[s.ID] = s.CopyNow
		m.mu.Unlock()
	}
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	m.mu.Lock()
	changed := m.copyErr[s.ID] != msg
	m.copyErr[s.ID] = msg
	m.mu.Unlock()
	switch {
	case errors.Is(err, errFenced):
		// Another machine keeps it now: this one stops it, and keeps its disk
		// until the control plane says to remove it.
		log.Printf("vps %s: another machine keeps it now: stopping it here", s.Name)
		m.stop(s.ID)
	case err != nil && changed:
		log.Printf("vps %s: copy failed (tried again in %ds): %v", s.Name, s.CopyEvery, err)
	case err == nil && changed:
		log.Printf("vps %s: copies work again", s.Name)
	}
}

// copyLoop sends VPSs' copies, one VPS at a time, while the control plane
// can be reached and the owner shares.
func (a *Agent) copyLoop(ctx context.Context) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if a.paused.Load() || a.vpsFenced() {
			continue
		}
		a.mu.Lock()
		specs := append([]proto.VPSSpec(nil), a.desired.VPS...)
		fresh := a.vpsFresh
		a.mu.Unlock()
		if !fresh {
			continue
		}
		for _, s := range specs {
			if ctx.Err() != nil {
				return
			}
			a.vps.copyIfDue(ctx, s)
		}
	}
}
