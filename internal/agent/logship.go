package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/devweekends/meshly-agent/internal/nbd"
	"github.com/devweekends/meshly-agent/internal/wlog"
	"github.com/devweekends/meshly-control-plane/pkg/proto"
	"github.com/devweekends/meshly-control-plane/pkg/vpsdisk"
)

// The write log's life on this machine (decision 0022): a VPS's disk server
// is attached when its disk is opened, taken over again after an agent
// restart (the kernel holds the VPS's I/O meanwhile), watched, and detached
// cleanly when the VPS stops. The shipper sends what each log holds to the
// hub every couple of seconds.

// nbdDeadConn is how long the kernel holds a VPS's I/O for a new agent
// after this one stops; nbdTimeout how long it waits for an answer.
const (
	nbdDeadConn = 10 * time.Minute
	nbdTimeout  = 90 * time.Second
)

// nbdOptions are a VPS disk's device's, named ident (nbdIdentifier).
func nbdOptions(ident string) nbd.Options {
	return nbd.Options{Identifier: ident, DeadConnTimeout: nbdDeadConn, Timeout: nbdTimeout}
}

func (d vpsDisk) logDir() string    { return filepath.Join(d.dir, "log") }
func (d vpsDisk) diskState() string { return filepath.Join(d.dir, "disk.json") }

func loadDiskState(d vpsDisk) diskState {
	var st diskState
	if b, err := os.ReadFile(d.diskState()); err == nil {
		json.Unmarshal(b, &st)
	}
	return st
}

// saveDiskState writes disk.json so that it survives a power cut.
func saveDiskState(d vpsDisk, st diskState) error {
	b, _ := json.Marshal(st)
	return writeDurably(d.diskState(), b)
}

// writeDurably replaces path with b: written, synced, renamed, and the
// folder synced, so a power cut leaves the old or the new file, whole.
func writeDurably(path string, b []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	f.Close()
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// nbdOn says whether this machine serves VPS disks through NBD.
func (m *vpsManager) nbdOn() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.useNBD
}

// server is a VPS's disk server, if it has one.
func (m *vpsManager) server(id string) *diskServer {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.servers[id]
}

// openDisk mounts a VPS's disk at its mount point: through its disk server
// when this machine serves disks through NBD, on a loop device otherwise.
// A disk still mounted from a loop device (made before NBD, or on a machine
// that had none) stays so until the VPS stops.
func (m *vpsManager) openDisk(s proto.VPSSpec, d vpsDisk) error {
	// Its filesystem is checked first, when that is due (fscheck.go).
	if err := m.checkFS(s.ID, d); err != nil {
		return err
	}
	if !m.nbdOn() || (vpsdisk.Mounted(d.mnt) && m.server(s.ID) == nil && loadDiskState(d).Mode != "nbd") {
		return m.mountDisk(d.img, d.mnt)
	}
	srv, err := m.attach(s, d)
	if err != nil {
		return err
	}
	return vpsdisk.MountDevice(srv.dev.Path, d.mnt)
}

// closeDisk unmounts a stopped VPS's disk and lets its server go cleanly:
// the log is synced, so it can be trusted after the computer restarts.
func (m *vpsManager) closeDisk(id string, d vpsDisk) error {
	srv := m.server(id)
	if srv == nil && loadDiskState(d).Mode != "nbd" {
		return nil // a loop device: it stays mounted, as before
	}
	if err := m.unmountDisk(d.mnt); err != nil {
		return err
	}
	if srv == nil {
		return nil
	}
	return m.detach(id, d, true)
}

// attach serves a VPS's disk: takes over its device if it has one (an agent
// restart: the kernel held its I/O), makes one otherwise.
func (m *vpsManager) attach(s proto.VPSSpec, d vpsDisk) (*diskServer, error) {
	if srv := m.server(s.ID); srv != nil {
		return srv, nil
	}
	st := loadDiskState(d)
	boot := bootID()
	img, err := os.OpenFile(d.img, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	fi, err := img.Stat()
	if err != nil {
		img.Close()
		return nil, err
	}
	after := max(st.LogAfter, uint64(max(s.LogSeq, 0)))
	needCopy, why := false, ""
	lg, err := wlog.Open(d.logDir(), after)
	if errors.Is(err, wlog.ErrCorrupt) {
		log.Printf("vps %s: %v: starting a new one", s.ID, err)
		os.RemoveAll(d.logDir())
		lg, err = wlog.Open(d.logDir(), after)
		needCopy, why = true, "its write log was damaged"
	}
	if err != nil {
		img.Close()
		return nil, err
	}
	switch {
	case st.Mode != "nbd":
		// New, restored without a state, or from a loop device: the hub's
		// copy may lack writes no log has.
		needCopy, why = true, "its disk starts on NBD"
	case !st.Clean && st.BootID != boot:
		// The computer restarted without stopping the VPS: the log wasn't
		// synced, and the image may hold writes it lacks. The disk wins.
		needCopy, why = true, "the computer restarted without a clean stop"
	case st.Mended:
		needCopy, why = true, "its filesystem was mended outside its write log"
	}
	if needCopy {
		lg.Reset(lg.Next() - 1)
	}
	// Whether the hub has a copy to build batches on: the spec says so late
	// (a copy doesn't change the desired state's version), copy.json at once.
	cs, _ := loadCopyState(d.state)
	hasCopy := s.CopySeq > 0 || (cs.Generation == s.Generation && cs.Seq > 0)
	srv := &diskServer{id: s.ID, imgPath: d.img, img: img, file: nbd.NewFile(img), size: fi.Size(), log: lg,
		hubSeq: uint64(max(s.LogSeq, 0)), hasCopy: hasCopy, needCopy: needCopy, budget: time.Duration(s.LagBudget) * time.Second,
		ceiling: m.logCeiling()}
	if lg.State().Acked > srv.hubSeq {
		srv.hubSeq = lg.State().Acked
	}
	// Its device is named after its folder (nbdIdentifier); one an older
	// agent made has the older name, and is found by it.
	idx, ident := findDiskDevice(s.ID, d.dir)
	fail := func(err error) (*diskServer, error) {
		lg.Close()
		img.Close()
		return nil, err
	}
	// Only a disk this agent served and never stopped cleanly (it restarted
	// while the VPS ran) has a device to take over. A device found for any
	// other disk is an older disk's: one set aside, or the one a restore
	// replaced. Taking it over fails, again and again (seen on 2026-11-30).
	if idx >= 0 && (st.Mode != "nbd" || st.Clean) {
		log.Printf("vps %s: nbd%d is an older disk's, not this one's: letting it go", s.ID, idx)
		if !releaseDevice(s.ID, idx, ident) {
			return fail(fmt.Errorf("nbd%d, the device of an older disk of it, is still held (restarting the machine frees it)", idx))
		}
		idx = -1
	}
	fresh := nbdOptions(nbdIdentifier(s.ID, d.dir))
	var dev *nbd.Device
	if idx >= 0 {
		srv.ident = ident
		if dev, err = nbd.Reattach(idx, srv, srv.size, nbdOptions(ident)); err != nil {
			// The kernel won't hand it back (it may have given up on it): let
			// it go, and serve the disk on a new device. What it held in
			// flight is lost, so the log can't be trusted: a photo goes first.
			log.Printf("vps %s: taking nbd%d over failed (%v): a new device instead", s.ID, idx, err)
			letGoDeadMount(s.ID, idx, d.mnt)
			if !releaseDevice(s.ID, idx, ident) {
				return fail(fmt.Errorf("nbd%d can't be taken over (%v), and is still held (restarting the machine frees it)", idx, err))
			}
			idx = -1
			if !needCopy {
				needCopy, why = true, "its device couldn't be taken over"
				lg.Reset(lg.Next() - 1)
			}
			srv.needCopy, srv.ident = true, fresh.Identifier
			dev, err = nbd.Attach(srv, srv.size, fresh)
		}
	} else {
		srv.ident = fresh.Identifier
		dev, err = nbd.Attach(srv, srv.size, fresh)
	}
	if err != nil {
		return fail(err)
	}
	srv.dev = dev
	limitDirty(dev.Index)
	if err := saveDiskState(d, diskState{Mode: "nbd", BootID: boot, LogAfter: lg.Next() - 1}); err != nil {
		log.Printf("vps %s: saving its disk state: %v", s.ID, err)
	}
	m.mu.Lock()
	m.servers[s.ID] = srv
	m.mu.Unlock()
	how := "attached"
	if idx >= 0 {
		how = "taken over"
	}
	if needCopy {
		log.Printf("vps %s: disk %s on %s; %s: a photo goes first", s.ID, how, dev.Path, why)
	} else {
		log.Printf("vps %s: disk %s on %s, its write log going on from %d", s.ID, how, dev.Path, lg.Next())
	}
	go m.supervise(s.ID, srv)
	return srv, nil
}

// releaseDevice lets go of nbd idx, a device of VPS id that no server here
// serves (an older disk's, or one the kernel won't hand back). The kernel is
// told to disconnect it, and a copy of its mount that another program's own
// mount namespace kept is unmounted there: a service sandboxed by systemd
// that started while the disk was mounted (polkitd, on 2026-11-30) keeps the
// device set up for as long as it runs, and this VPS could never get a
// device again. ident is the device's name, as it was found. It says
// whether the device is gone.
func releaseDevice(id string, idx int, ident string) bool {
	nbd.Release(idx)
	for i := 0; i < 40; i++ { // 10 s
		if nbd.BackendID(idx) != ident {
			return true
		}
		if i == 4 {
			mounts, _ := nbd.MountedElsewhere(idx)
			for _, mt := range mounts {
				out, err := exec.Command("nsenter", "-t", strconv.Itoa(mt.PID), "-m", "umount", "-l", mt.Target).CombinedOutput()
				if err != nil {
					log.Printf("vps: %s: nbd%d is still mounted at %s by %s (process %d), and unmounting it there failed: %v %s",
						id, idx, mt.Target, mt.Command, mt.PID, err, strings.TrimSpace(string(out)))
					continue
				}
				log.Printf("vps: %s: nbd%d was still mounted at %s by %s (process %d), which kept the device: unmounted there",
					id, idx, mt.Target, mt.Command, mt.PID)
			}
			nbd.Release(idx)
		}
		time.Sleep(250 * time.Millisecond)
	}
	return nbd.BackendID(idx) != ident
}

// letGoDeadMount takes this agent's own mounts of nbd<idx>, a device it
// can't serve again, off a VPS's folder, lazily: nothing can be written
// through it any more. releaseDevice unmounts only the copies other mount
// namespaces keep, and this one held the device all the same, until the
// machine restarted (O-16 in the VPS move test of 2026-12-28: the runtime's
// container had died stuck on the device, and left its mount there).
func letGoDeadMount(id string, idx int, mnt string) {
	if src, err := vpsdisk.MountSource(mnt); err != nil || src != fmt.Sprintf("/dev/nbd%d", idx) {
		return
	}
	if err := vpsdisk.LazyUnmount(mnt); err != nil {
		log.Printf("vps: %s: nbd%d is still mounted at %s, and unmounting it failed: %v", id, idx, mnt, err)
		return
	}
	log.Printf("vps: %s: nbd%d, which can't be served again, was still mounted at %s: unmounted", id, idx, mnt)
}

// limitDirty keeps the kernel from holding much unwritten data for a device
// this agent serves (the less it holds, the less it needs the agent's memory
// to free memory). Best effort: older kernels lack the knobs.
func limitDirty(index int) {
	bdi := fmt.Sprintf("/sys/block/nbd%d/bdi/", index)
	os.WriteFile(bdi+"strict_limit", []byte("1"), 0)
	os.WriteFile(bdi+"max_bytes", []byte(strconv.Itoa(256<<20)), 0)
}

// supervise watches a disk server: one that stops on its own (a lost
// connection, a request the kernel gave up on) takes its device over again;
// if that keeps failing, the VPS is stopped rather than left on a disk
// nobody serves.
func (m *vpsManager) supervise(id string, srv *diskServer) {
	for {
		dev := srv.dev
		<-dev.Done()
		if m.server(id) != srv || dev.Err() == nil || m.stopping.Load() {
			return // detached, disconnected, or the agent is stopping
		}
		log.Printf("vps %s: its disk server stopped (%v): taking the device over again", id, dev.Err())
		var err error
		for try := 1; try <= 3; try++ {
			var nd *nbd.Device
			// dev.Size: what it served, which a grow (vpsgrow.go) may have changed.
			if nd, err = nbd.Reattach(dev.Index, srv, dev.Size(), nbdOptions(srv.ident)); err == nil {
				srv.dev = nd
				break
			}
			time.Sleep(time.Duration(try) * time.Second)
		}
		if err != nil {
			log.Printf("vps %s: its disk can't be served (%v): stopping it", id, err)
			m.run("kill", vpsContainer(id))
			m.mu.Lock()
			m.errs[id], m.failedAt[id] = "its disk server failed: "+err.Error(), time.Now()
			m.mu.Unlock()
			return
		}
	}
}

// detach lets a disk server go. clean: the VPS stopped and its disk is
// unmounted: the device is disconnected and the log synced, so it can be
// trusted after a restart. Otherwise (the agent stopping) the device stays,
// and the kernel holds the VPS's I/O for the next agent.
func (m *vpsManager) detach(id string, d vpsDisk, clean bool) error {
	m.mu.Lock()
	srv := m.servers[id]
	delete(m.servers, id)
	m.mu.Unlock()
	if srv == nil {
		return nil
	}
	var err error
	if clean {
		idx := srv.dev.Index
		// Its filesystem may still be going after the unmount, in a mount
		// namespace that kept a copy of the mount: it is served until the
		// kernel lets the device go, so its last writes land (O-7 in the VPS
		// move test of 2026-12-25). After releaseWait it goes all the same.
		dev := fmt.Sprintf("nbd%d", idx)
		if werr := waitReleased(id, dev, func() bool { return !devHeld(dev) }, releaseWait); werr != nil {
			log.Printf("vps: %s: %v: disconnecting it all the same", id, werr)
		}
		err = srv.dev.Disconnect()
		if err != nil && nbd.BackendID(idx) == srv.ident && releaseDevice(id, idx, srv.ident) {
			err = nil // another program's copy of its mount kept it: unmounted there, it is gone
		}
		if serr := srv.log.Sync(); err == nil {
			err = serr
		}
		if err == nil {
			srv.img.Sync()
			err = saveDiskState(d, diskState{Mode: "nbd", BootID: bootID(), Clean: true, LogAfter: srv.log.Next() - 1})
		}
	} else {
		srv.dev.Stop()
	}
	srv.log.Close()
	srv.img.Close()
	return err
}

// stopServers stops every disk server without letting the devices go: the
// agent is stopping, and the next one takes them over.
func (m *vpsManager) stopServers() {
	m.stopping.Store(true)
	m.mu.Lock()
	var ids []string
	for id := range m.servers {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	for _, id := range ids {
		if d, ok := m.disk(id); ok {
			m.detach(id, d, false)
		}
	}
}

// logCeiling is the most a write log may hold: 8 GiB or a tenth of the
// store's free room, whichever is less (at least 256 MiB).
func (m *vpsManager) logCeiling() int64 {
	m.mu.Lock()
	st := m.store
	m.mu.Unlock()
	c := int64(logCeilingHi)
	if st != nil {
		c = min(c, int64(st.FreeMB())<<20/10)
	}
	return max(c, 256<<20)
}

// --- the shipper

var errGap = errors.New("the hub's log doesn't follow on")

func (h *hubClient) sendLog(ctx context.Context, id string, gen int64, from, to uint64, sealed []byte) (proto.VPSLogAnswer, error) {
	path := fmt.Sprintf(proto.VPSLogPath, id) + fmt.Sprintf("?generation=%d&from=%d&to=%d", gen, from, to)
	resp, err := h.do(ctx, "POST", path, bytes.NewReader(sealed), "application/octet-stream")
	if err != nil {
		return proto.VPSLogAnswer{}, err
	}
	defer resp.Body.Close()
	var a proto.VPSLogAnswer
	json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&a)
	switch {
	case resp.StatusCode == 200:
		return a, nil
	case resp.StatusCode == 409 && a.Error == "fenced":
		return a, errFenced
	case resp.StatusCode == 409 && a.Error == "base":
		return a, errBase
	case resp.StatusCode == 409 && a.Error == "gap":
		return a, errGap
	}
	return a, fmt.Errorf("the control plane said %s: %s", resp.Status, a.Error)
}

func (h *hubClient) getLogBatch(ctx context.Context, id string, gen, batch int64) ([]byte, error) {
	resp, err := h.do(ctx, "GET", fmt.Sprintf(proto.VPSLogBatchPath, id, batch)+"?generation="+strconv.FormatInt(gen, 10), nil, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("the control plane said %s", resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, logBatchLimit))
}

// logBatchLimit is the most a sealed batch may weigh (the control plane's).
const logBatchLimit = 48 << 20

// shipIfDue sends a VPS's next batch when one is due: what its log holds
// that a flush covered and the hub doesn't have, merged, sealed.
func (m *vpsManager) shipIfDue(ctx context.Context, s proto.VPSSpec, srv *diskServer) error {
	// Only this placement's own disk sends batches: an older placement's log
	// would undo what a newer one saved (decision 0023).
	if d, ok := m.disk(s.ID); !ok || !diskFor(s, d) {
		return nil
	}
	srv.hubHas(uint64(max(s.LogSeq, 0)), nil)
	srv.mu.Lock()
	srv.budget = time.Duration(s.LagBudget) * time.Second
	needCopy, hasCopy, hub, last := srv.needCopy, srv.hasCopy, srv.hubSeq, srv.lastBundle
	srv.mu.Unlock()
	st := srv.log.State()
	lag, _ := srv.lag()
	if !needCopy && (st.Bytes > srv.ceiling || lag > logMaxAge) {
		srv.fallback(fmt.Sprintf("its write log passed its ceiling (%d MB, %s behind)", st.Bytes>>20, lag.Round(time.Second)))
		return nil
	}
	if needCopy || !hasCopy || m.hub == nil || s.CopyKey == "" {
		return nil // a photo goes first
	}
	from := max(hub, st.Acked) + 1
	if st.Flushed < from {
		return nil
	}
	_, backlog := srv.lag()
	if time.Since(last) < bundleEvery && backlog < bundleSoon {
		return nil
	}
	recs, err := srv.log.Read(from, srv.batchMax())
	if err != nil {
		srv.fallback(fmt.Sprintf("reading its write log: %v", err))
		return nil
	}
	if len(recs) == 0 {
		return nil
	}
	b, err := wlog.Coalesce(recs)
	if err != nil {
		srv.fallback(err.Error())
		return nil
	}
	key, err := copyKey(s)
	if err != nil {
		return err
	}
	sealed, err := wlog.SealBatch(key, wlog.AAD(s.ID, b.From, b.To), b.Encode())
	if err != nil {
		return err
	}
	start := time.Now()
	ans, err := m.hub.sendLog(ctx, s.ID, s.Generation, b.From, b.To, sealed)
	srv.mu.Lock()
	srv.lastBundle = time.Now()
	srv.mu.Unlock()
	switch {
	case err == nil || (errors.Is(err, errGap) && uint64(ans.LogSeq) >= b.To):
		upto := min(uint64(ans.LogSeq), b.To)
		srv.log.Ack(upto)
		// A big batch went because much waited: the link set its pace.
		srv.hubHas(upto, &upload{start: start, end: time.Now(), big: backlog >= bundleSoon})
		srv.mu.Lock()
		srv.sinceCopy += int64(len(sealed))
		srv.mu.Unlock()
		return nil
	case errors.Is(err, errGap):
		// The hub is behind what this log says it has (it lost a batch, or
		// a photo started its log over): the disk goes as a photo.
		srv.fallback(fmt.Sprintf("the hub's log stops at %d, before %d", ans.LogSeq, b.From))
		return nil
	case errors.Is(err, errBase):
		srv.mu.Lock()
		srv.needCopy = true
		srv.mu.Unlock()
		return nil
	}
	return err
}

// logLoop ships the VPSs' logs, one VPS at a time, while the control plane
// can be reached and the owner shares.
func (a *Agent) logLoop(ctx context.Context) {
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	failed := map[string]string{}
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
			srv := a.vps.server(s.ID)
			if srv == nil {
				continue
			}
			err := a.vps.shipIfDue(ctx, s, srv)
			msg := ""
			if err != nil {
				msg = err.Error()
			}
			if errors.Is(err, errFenced) {
				log.Printf("vps %s: another machine keeps it now: stopping it here", s.Name)
				a.vps.stop(s.ID)
			} else if msg != failed[s.ID] {
				if msg != "" {
					log.Printf("vps %s: sending its write log: %v (trying again)", s.Name, err)
				} else {
					log.Printf("vps %s: its write log goes out again", s.Name)
				}
			}
			failed[s.ID] = msg
		}
	}
}
