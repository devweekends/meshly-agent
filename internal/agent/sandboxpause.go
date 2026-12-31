package agent

// Pausing a sandbox (decision 0061): the control plane switches a sandbox
// off (power off) to pause it, and on again to resume it.
//
// Pausing, the agent saves the sandbox in a folder of its own,
// store/paused/<id>: its disk, and a full snapshot of the machine (its state
// and its memory), taken after the guest wrote what it had to its disk. The
// folder survives the agent's restarts (open removes the sessions' folders,
// not this one): the control plane keeps paused sandboxes when the agent
// leaves, and lists them again when it is back.
//
// Resuming, it restores the machine from that snapshot, with its disk, in a
// fresh jail and network namespace: the sandbox carries on where it was.
// Its guest agent then gets the host's clock and fresh random bytes (an init
// with wake: it keeps its name and machine id), and a sandbox with the
// internet gets its filter again. When the snapshot can't be used (none was
// saved, other lab tools saved it, or it fails to load), the sandbox boots
// from its disk instead, and gets a full init: its files are there, the
// programs it ran are not.
//
// A snapshot is used once: as soon as the machine runs from it, it leaves
// the folder (the running machine keeps it through its jail's link), so a
// later failure can never restore old memory over a disk that changed since.
// Each pause writes its snapshot under a new name, so it never meets the
// files of the snapshot the machine itself runs from.

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/devweekends/meshly-agent/internal/microvm"
	"github.com/devweekends/meshly-control-plane/pkg/labguest"
	"github.com/devweekends/meshly-control-plane/pkg/proto"
	"github.com/devweekends/meshly-control-plane/pkg/vpsdisk"
)

const (
	// sandboxPauseWait: a pause's sync and save take at most this.
	sandboxPauseWait = 2 * time.Minute
	// sandboxPausedDirKeep: a paused folder goes after this, whatever claims
	// it (the control plane ends a paused sandbox after 7 days).
	sandboxPausedDirKeep = 8 * 24 * time.Hour
	pausedMetaName       = "paused.json"
)

// pausedMeta is what a paused folder holds besides its disk.
type pausedMeta struct {
	// Key is the lab tools' key (Firecracker, the kernel, the guest agent)
	// when it was saved: a snapshot only loads with the same.
	Key string `json:"key"`
	// Snap and Mem are its saved state and memory, in its folder; "": only
	// its disk (the memory couldn't be saved, or it was used).
	Snap string `json:"snap,omitempty"`
	Mem  string `json:"mem,omitempty"`
	At   int64  `json:"at"`
	// Slots: the spare disks its machine had (decision 0066), which its
	// snapshot opens by name: a restore needs as many.
	Slots int `json:"slots,omitempty"`
}

func (m *labManager) pausedRoot() string { return filepath.Join(m.store.Dir, "paused") }

func (m *labManager) pausedDir(id string) string {
	return filepath.Join(m.pausedRoot(), filepath.Base(id))
}

func readPausedMeta(dir string) (pausedMeta, bool) {
	var meta pausedMeta
	b, err := os.ReadFile(filepath.Join(dir, pausedMetaName))
	if err != nil || json.Unmarshal(b, &meta) != nil {
		return pausedMeta{}, false
	}
	// Names in the folder, or none (filepath.Base of "" is "."), in pairs.
	for _, n := range []string{meta.Snap, meta.Mem} {
		if n != "" && (n != filepath.Base(n) || n == "." || n == "..") {
			return pausedMeta{}, false
		}
	}
	if (meta.Snap == "") != (meta.Mem == "") {
		return pausedMeta{}, false
	}
	return meta, true
}

// writePausedMeta replaces a paused folder's meta whole: written aside,
// flushed, renamed over the old one, and the folder flushed.
func writePausedMeta(dir string, meta pausedMeta) error {
	b, _ := json.Marshal(meta)
	tmp := filepath.Join(dir, pausedMetaName+".new")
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
	if err := os.Rename(tmp, filepath.Join(dir, pausedMetaName)); err != nil {
		return err
	}
	return syncPath(dir)
}

// pausedMB is what a paused folder's saved memory takes on the disk, in MB.
func pausedMB(dir string, meta pausedMeta) int {
	if meta.Snap == "" {
		return 0
	}
	return vpsdisk.UsedMB(filepath.Join(dir, meta.Snap)) + vpsdisk.UsedMB(filepath.Join(dir, meta.Mem))
}

// tidyPaused removes what a save that didn't finish left in a paused folder.
func tidyPaused(dir string, meta pausedMeta) {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		switch name := e.Name(); {
		case name == microvm.DiskName, name == pausedMetaName, meta.Snap != "" && (name == meta.Snap || name == meta.Mem):
		default:
			os.RemoveAll(filepath.Join(dir, name))
		}
	}
}

// removeOldPaused removes paused folders older than sandboxPausedDirKeep, as
// the agent opens its store: the control plane ended them long ago.
func (m *labManager) removeOldPaused() {
	entries, _ := os.ReadDir(m.pausedRoot())
	for _, e := range entries {
		dir := filepath.Join(m.pausedRoot(), e.Name())
		fi, err := os.Stat(filepath.Join(dir, pausedMetaName))
		if err != nil {
			fi, err = os.Stat(dir)
		}
		if err == nil && time.Since(fi.ModTime()) > sandboxPausedDirKeep {
			os.RemoveAll(dir)
			log.Printf("labs: removed the paused sandbox %s, saved %s", e.Name(), fi.ModTime().Format(time.RFC3339))
		}
	}
}

// sweepPaused removes the paused folders no session claims (m.mu held): the
// control plane ended those sandboxes. Only while the owner shares the
// machine and the control plane's list is fresh (reconcile).
func (m *labManager) sweepPaused() {
	if m.store == nil {
		return
	}
	entries, _ := os.ReadDir(m.pausedRoot())
	for _, e := range entries {
		if m.sessions[e.Name()] != nil {
			continue
		}
		os.RemoveAll(filepath.Join(m.pausedRoot(), e.Name()))
		log.Printf("labs: removed the paused sandbox %s: it ended", e.Name())
	}
}

// findPaused gives a new session its paused folder, if this machine keeps
// one for it (m.mu held): its disk, and what its saved memory takes.
func (m *labManager) findPaused(s *labSession) {
	if m.store == nil || len(s.spec.Machines) != 1 {
		return
	}
	dir := m.pausedDir(s.spec.ID)
	disk := filepath.Join(dir, microvm.DiskName)
	if st, err := os.Lstat(disk); err != nil || !st.Mode().IsRegular() {
		return
	}
	meta, _ := readPausedMeta(dir)
	tidyPaused(dir, meta)
	s.paused = dir
	s.disks[s.spec.Machines[0].Name] = disk
	s.report.PausedMB = pausedMB(dir, meta)
}

// pauseLocked pauses a running sandbox (m.mu held): saved, then switched off.
// If its memory can't be saved, its disk still is, and it resumes from that.
func (m *labManager) pauseLocked(s *labSession) {
	s.busy = true
	machine := s.spec.Machines[0]
	vm, disk := s.vms[machine.Name], s.disks[machine.Name]
	go func() {
		mb, err := m.pauseOne(s, machine, vm, disk)
		m.mu.Lock()
		m.stopMachines(s)
		s.busy = false
		switch {
		case s.gone:
			m.cleanup(s)
		case err != nil:
			log.Printf("labs: sandbox %s: pausing: %v", s.spec.ID, err)
			s.report = proto.LabReport{ID: s.spec.ID, Generation: s.spec.Generation, State: proto.LabFailed, Error: "pausing the sandbox: " + err.Error()}
		default:
			s.report = proto.LabReport{ID: s.spec.ID, Generation: s.spec.Generation, State: proto.LabStopped, PausedMB: mb}
		}
		m.mu.Unlock()
		m.notify()
	}()
}

// pauseOne saves a running sandbox in its paused folder and stops its
// machine; it reports what the saved memory takes, in MB.
func (m *labManager) pauseOne(s *labSession, machine proto.LabMachineSpec, vm *microvm.Machine, disk string) (int, error) {
	if vm == nil || disk == "" {
		return 0, errors.New("it has no running machine")
	}
	ctx, cancel := context.WithTimeout(context.Background(), sandboxPauseWait)
	defer cancel()
	dir := m.pausedDir(s.spec.ID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return 0, err
	}
	old, _ := readPausedMeta(dir)
	// What it wrote last may still be only in its memory: to its disk
	// first (and its volumes'), so that a resume that can't use the memory
	// finds its files.
	execGuest(ctx, vm, labguest.Request{Script: "sync", Timeout: 30})
	m.mu.Lock()
	slots := s.slots
	m.mu.Unlock()
	meta := pausedMeta{Key: m.key, At: time.Now().Unix(), Slots: slots}
	if err := m.saveMemory(ctx, vm, dir, machine.MemMB, &meta); err != nil {
		log.Printf("labs: sandbox %s: its memory was not saved (%v): it resumes from its disk", s.spec.ID, err)
	}
	vm.Stop()
	// Its disk goes in the folder too: sessions/ doesn't survive a restart.
	pdisk := filepath.Join(dir, microvm.DiskName)
	if disk != pdisk {
		if err := os.Rename(disk, pdisk); err != nil {
			return 0, fmt.Errorf("keeping its disk: %w", err)
		}
	}
	m.mu.Lock()
	s.disks[machine.Name], s.paused = pdisk, dir
	m.mu.Unlock()
	if m.jailer != "" {
		ownFile(pdisk, 0, 0, 0o600) // root's alone while no machine runs it
	}
	if err := syncPath(pdisk); err != nil {
		return 0, fmt.Errorf("keeping its disk: %w", err)
	}
	if err := writePausedMeta(dir, meta); err != nil {
		return 0, fmt.Errorf("keeping it: %w", err)
	}
	if old.Snap != "" && old.Snap != meta.Snap {
		os.Remove(filepath.Join(dir, old.Snap))
		os.Remove(filepath.Join(dir, old.Mem))
	}
	tidyPaused(dir, meta)
	return pausedMB(dir, meta), nil
}

// saveMemory pauses a sandbox's machine and saves a full snapshot of it in
// its paused folder, under a new name; meta then names it.
func (m *labManager) saveMemory(ctx context.Context, vm *microvm.Machine, dir string, memMB int, meta *pausedMeta) error {
	if free := m.store.FreeMB(); free > 0 && free < memMB+labStoreReserveMB {
		return fmt.Errorf("the lab store has %d MB free, too little to save %d MB of memory", free, memMB)
	}
	if err := vm.Pause(ctx); err != nil {
		return err
	}
	// The snapshot is made in the machine's folder (jailed, all it can
	// write), and moved into the paused folder once the machine has stopped.
	n := time.Now().UnixNano()
	snapName, memName := fmt.Sprintf("p%d.snap", n), fmt.Sprintf("p%d.mem", n)
	snap, mem := filepath.Join(vm.Dir, snapName), filepath.Join(vm.Dir, memName)
	if err := vm.Snapshot(ctx, snap, mem); err != nil {
		return err
	}
	vm.Stop()
	for _, f := range []string{snap, mem} {
		to := filepath.Join(dir, filepath.Base(f))
		if err := m.adopt(f, to); err != nil {
			return err
		}
		if err := syncPath(to); err != nil {
			return err
		}
	}
	meta.Snap, meta.Mem = snapName, memName
	return nil
}

// forgetMemory takes a paused folder's snapshot away once it was used (or
// can't be): the meta first, then its files. A machine running from them
// keeps them through its jail's links.
func forgetMemory(dir string, meta pausedMeta) {
	if meta.Snap == "" {
		return
	}
	if err := writePausedMeta(dir, pausedMeta{Key: meta.Key, At: meta.At}); err != nil {
		log.Printf("labs: %s: %v", dir, err)
	}
	os.Remove(filepath.Join(dir, meta.Snap))
	os.Remove(filepath.Join(dir, meta.Mem))
}

// resumeOne brings a paused sandbox up again (startOne): from its saved
// memory when it can, else booted from its disk.
func (m *labManager) resumeOne(ctx context.Context, s *labSession, machine proto.LabMachineSpec, dir string, uid int) error {
	m.mu.Lock()
	pdir, disk := s.paused, s.disks[machine.Name]
	m.mu.Unlock()
	if pdir == "" || disk == "" {
		return errors.New("its saved memory and disk are gone from this machine")
	}
	meta, ok := readPausedMeta(pdir)
	if ok && meta.Snap != "" && meta.Key == m.key {
		m.progress(s, "resume", 40, "waking the sandbox from its saved memory")
		err := m.restorePaused(ctx, s, machine, dir, uid, disk, pdir, meta)
		forgetMemory(pdir, meta)
		if err == nil {
			m.mu.Lock()
			s.woke = "memory"
			m.mu.Unlock()
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		log.Printf("labs: sandbox %s: its saved memory: %v: booting it from its disk", s.spec.ID, err)
		m.mu.Lock()
		m.stopMachines(s)
		m.mu.Unlock()
		dir, uid = m.claim(s, 0, machine.Name)
	} else if ok && meta.Snap != "" {
		log.Printf("labs: sandbox %s: its memory was saved by other lab tools: booting it from its disk", s.spec.ID)
	}
	forgetMemory(pdir, meta) // never restored over a disk that changed after it
	m.progress(s, "resume", 60, "starting the sandbox from its disk")
	vols, err := m.sessionVolumes(ctx, s, machine)
	if err != nil {
		return err
	}
	cfg, err := m.machineConfig(dir, uid, disk)
	if err != nil {
		return err
	}
	labelJail(&cfg, s, machine.Name)
	cfg.BootArgs, cfg.VCPUs, cfg.MemMiB, cfg.GuestCID = bootArgs(machine, ""), vcpus(machine.CPUs), machine.MemMB, 3
	cfg.Drives = slotDrives(machine.VolumeSlots) // booted, its spare disks are new: any number
	if err := m.slotFiles(s, cfg, uid, machine.VolumeSlots, vols); err != nil {
		return err
	}
	if err := m.sandboxNIC(s, machine, &cfg, uid); err != nil {
		return err
	}
	vm, err := microvm.Boot(ctx, cfg)
	if err != nil {
		return err
	}
	m.track(s, machine.Name, vm)
	if err := waitGuest(ctx, vm, labGuestWait); err != nil {
		return err
	}
	if err := m.sandboxStart(ctx, s, machine, vm); err != nil {
		return err
	}
	if err := m.mountVolumes(ctx, s, vm, vols, false); err != nil {
		return err
	}
	m.mu.Lock()
	s.woke = "disk"
	m.mu.Unlock()
	return nil
}

// restorePaused restores a paused sandbox's machine from its saved memory,
// and wakes its guest agent.
func (m *labManager) restorePaused(ctx context.Context, s *labSession, machine proto.LabMachineSpec, dir string, uid int, disk, pdir string, meta pausedMeta) error {
	snap, mem := filepath.Join(pdir, meta.Snap), filepath.Join(pdir, meta.Mem)
	vols, err := m.sessionVolumes(ctx, s, machine)
	if err != nil {
		return err
	}
	cfg, err := m.machineConfig(dir, uid, disk, snap, mem)
	if err != nil {
		return err
	}
	labelJail(&cfg, s, machine.Name)
	cfg.MemMiB = machine.MemMB
	// Its snapshot opens the spare disks it had: its volumes, mounted in its
	// saved memory, get the same files back (sandboxvolumes.go).
	if err := m.slotFiles(s, cfg, uid, meta.Slots, vols); err != nil {
		return err
	}
	if err := m.sandboxNIC(s, machine, &cfg, uid); err != nil {
		return err
	}
	vm, err := microvm.Restore(ctx, cfg, inRoot(cfg, snap), inRoot(cfg, mem))
	if err != nil {
		return err
	}
	m.track(s, machine.Name, vm)
	if err := waitGuest(ctx, vm, labRestoreWait); err != nil {
		return err
	}
	if err := m.sandboxWake(ctx, s, vm); err != nil {
		return err
	}
	return m.mountVolumes(ctx, s, vm, vols, false) // mounted still: it checks
}

// sandboxNIC gives a sandbox's machine its network card, when it has one: its
// TAP in a namespace of its own, with nothing else (sandboxnet.go). A
// restored machine opens the TAP by name, as its snapshot says.
func (m *labManager) sandboxNIC(s *labSession, machine proto.LabMachineSpec, cfg *microvm.Config, uid int) error {
	if !machine.NIC || cfg.Jail == nil {
		return nil
	}
	ns := labNetNS(s.spec.ID)
	m.mu.Lock()
	s.netns = ns
	m.mu.Unlock()
	if err := makeSandboxNetNS(ns, uid); err != nil {
		return err
	}
	cfg.TAP, cfg.MAC, cfg.Jail.NetNS = sandboxTAP, sandboxMAC, "/run/netns/"+ns
	return nil
}

// sandboxWake readies a sandbox just restored from its saved memory: with the
// internet, its filter first, then its guest agent's init with wake (the
// clock and fresh random bytes; its name, /tmp and machine id stay).
func (m *labManager) sandboxWake(ctx context.Context, s *labSession, vm *microvm.Machine) error {
	netCfg, err := m.sandboxFilter(s)
	if err != nil {
		return err
	}
	env, ca := m.sandboxKeys(s)
	return guestInit(ctx, vm, labguest.Request{Wake: true, Net: netCfg, Env: env, CA: ca})
}

// guestInit sends a sandbox's guest agent an init with the host's clock and
// fresh random bytes added to req.
func guestInit(ctx context.Context, vm *microvm.Machine, req labguest.Request) error {
	seed := make([]byte, 64)
	if _, err := rand.Read(seed); err != nil {
		return err
	}
	dial, cancel := context.WithTimeout(ctx, 5*time.Second)
	conn, err := vm.DialVsock(dial, labguest.Port)
	cancel()
	if err != nil {
		return fmt.Errorf("the sandbox's guest agent: %w", err)
	}
	defer conn.Close()
	req.UnixMS, req.Seed = time.Now().UnixMilli(), seed
	if err := labguest.Init(conn, req); err != nil {
		return fmt.Errorf("readying the sandbox: %w", err)
	}
	return nil
}
