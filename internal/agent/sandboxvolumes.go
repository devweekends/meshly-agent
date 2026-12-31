package agent

// Sandbox volumes (decision 0066): disks a person keeps, that outlive their
// sandboxes. Each is a file on the machine that first ran a sandbox with it,
// store/volumes/<id>.img: an ext4 disk this agent makes, sparse, so it takes
// only what is written to it. The agent never mounts or checks one itself:
// what is on it is the sandbox's, and only a guest kernel reads it.
//
// A sandbox's machine can't be given a new disk once it runs (Firecracker
// has no hotplug), and a sandbox starts from its template's snapshot. So a
// sandbox's template has spare disks from its first boot on
// (LabMachineSpec.VolumeSlots): small empty files, the guest's vdb and vdc.
// A sandbox that has a volume gets the volume's file in its spare disk's
// place in its machine's folder (jailed, a hard link its machine's user
// owns), is restored, has Firecracker open the file again (so the guest sees
// the volume's size), and its guest agent mounts it (labguest's mount op).
// One without volumes gets empty spare disks of its own, never a shared one.
//
// One session at a time has a volume here (volBusy): a sandbox that starts
// while another session still lets the same volume go waits for it. Before
// a sandbox with volumes stops, its guest agent writes them out and
// unmounts them (letGoVolumes): what was written last is on the volume, not
// only in the sandbox's memory. A paused sandbox (decision 0061) keeps its
// volumes mounted in its saved memory, and gets the same files back when it
// resumes; one booted from its disk mounts them again.
//
// A volume's file goes only when the control plane lists it as deleted, or
// as moved to another machine (proto.DesiredState.VolumesGone), and no
// session here has it. Its copies off this machine, and a volume made here
// from its copies, are sandboxvolumecopies.go's (decision 0067).

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"github.com/devweekends/meshly-agent/internal/microvm"
	"github.com/devweekends/meshly-control-plane/pkg/labguest"
	"github.com/devweekends/meshly-control-plane/pkg/proto"
	"github.com/devweekends/meshly-control-plane/pkg/vpsdisk"
)

const (
	// volumeSpareMB is a spare disk's size: an empty sparse file.
	volumeSpareMB = 1
	// volumeFreeWait is how long a start waits for another session here to
	// let its volume go.
	volumeFreeWait = time.Minute
	// volumeLetGo is how long a sandbox's guest agent has to write its
	// volumes out before its machine stops (when its owner needs the memory,
	// or the agent stops: a little; otherwise, labguest.Unmount's limit).
	volumeLetGo = 5 * time.Second
)

// volumeIDRe is a volume's id as the control plane makes them: it names a file.
var volumeIDRe = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)

// slotDrive is a spare disk's drive id: vol1, vol2.
func slotDrive(slot int) string { return fmt.Sprintf("vol%d", slot) }

// slotDrives are the drive ids of a machine's spare disks.
func slotDrives(slots int) []string {
	var out []string
	for i := 1; i <= slots; i++ {
		out = append(out, slotDrive(i))
	}
	return out
}

// canSandboxVolumes reports whether this machine can give sandboxes volumes:
// its guest agent answers the mount op, and Firecracker runs its machines.
// Under Cloud Hypervisor (PVM) a machine has only its own disk: the spare
// disks (Config.Drives) and their swap at restore (UpdateDrive) are
// Firecracker's, so a PVM machine doesn't offer volumes, or their copies.
func (m *labManager) canSandboxVolumes() bool {
	return m.canSandbox() && m.sandboxVolOK && m.vmm != microvm.CloudHypervisor
}

func (m *labManager) volumesDir() string { return filepath.Join(m.store.Dir, "volumes") }

func (m *labManager) volumeFile(id string) string {
	return filepath.Join(m.volumesDir(), filepath.Base(id)+".img")
}

// volumesUsedMB is what the volumes kept here take on the store's disk.
func (m *labManager) volumesUsedMB() int {
	used := 0
	entries, _ := os.ReadDir(m.volumesDir())
	for _, e := range entries {
		if e.Type().IsRegular() {
			used += vpsdisk.UsedMB(filepath.Join(m.volumesDir(), e.Name()))
		}
	}
	return used
}

// sessionVolumes readies a starting sandbox's volumes: checked against its
// machine's spare disks, taken from any other session here (volBusy), and
// each one's file on this machine, a new one made. A sandbox without
// volumes has none (nil).
func (m *labManager) sessionVolumes(ctx context.Context, s *labSession, machine proto.LabMachineSpec) ([]proto.LabVolume, error) {
	m.mu.Lock()
	vols := slices.Clone(s.spec.Volumes)
	m.mu.Unlock()
	if len(vols) == 0 {
		return nil, nil
	}
	if machine.VolumeSlots == 0 {
		return nil, fmt.Errorf("this machine can't give sandboxes volumes: its lab tools need an update")
	}
	slots := map[int]bool{}
	for _, v := range vols {
		if !volumeIDRe.MatchString(v.ID) || v.Slot < 1 || v.Slot > machine.VolumeSlots || slots[v.Slot] || v.SizeMB <= 0 {
			return nil, fmt.Errorf("its volumes are not as this machine takes them (%s in slot %d)", v.ID, v.Slot)
		}
		slots[v.Slot] = true
	}
	if err := m.takeVolumes(ctx, s.spec.ID, vols); err != nil {
		return nil, err
	}
	for _, v := range vols {
		if err := m.readyVolume(ctx, s, v); err != nil {
			return nil, err
		}
	}
	return vols, nil
}

// takeVolumes gives session id its volumes here, once no other session has
// one of them (it waits a while for one that is letting them go).
func (m *labManager) takeVolumes(ctx context.Context, id string, vols []proto.LabVolume) error {
	deadline := time.Now().Add(volumeFreeWait)
	for {
		m.mu.Lock()
		if m.volBusy == nil {
			m.volBusy = map[string]string{}
		}
		busy := ""
		for _, v := range vols {
			if other := m.volBusy[v.ID]; other != "" && other != id {
				busy = v.ID
			}
		}
		if busy == "" {
			for _, v := range vols {
				m.volBusy[v.ID] = id
			}
			m.mu.Unlock()
			return nil
		}
		m.mu.Unlock()
		if time.Now().After(deadline) {
			return fmt.Errorf("its volume %s is still in use by another sandbox on this machine", busy)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// releaseVolumes gives back a session's volumes once its machines have
// stopped (m.mu held): each file is root's alone again.
func (m *labManager) releaseVolumes(s *labSession) {
	for id, owner := range m.volBusy {
		if owner == s.spec.ID {
			delete(m.volBusy, id)
			if m.jailer != "" {
				ownFile(m.volumeFile(id), 0, 0, 0o600)
			}
		}
	}
	if len(s.spec.Volumes) > 0 {
		signal(m.copyKick) // what it wrote last goes in a copy now (decision 0067)
	}
	s.mounted = nil
}

// readyVolume makes sure a volume's file is here: a new volume is made (an
// empty ext4 disk of its size, in place of what a start that failed before
// the sandbox was ready left: nothing was written to it); one that moved
// here is made from its newest copy (decision 0067); any other must be.
func (m *labManager) readyVolume(ctx context.Context, s *labSession, v proto.LabVolume) error {
	file := m.volumeFile(v.ID)
	if v.Restore && !v.New {
		return m.restoreVolume(ctx, v, func(p string) {
			m.progress(s, "boot", 90, "making its volume from its newest copy: "+p)
		})
	}
	if !v.New {
		if st, err := os.Lstat(file); err != nil || !st.Mode().IsRegular() {
			return fmt.Errorf("its volume's files are gone from this machine (%s)", v.ID)
		}
		return nil
	}
	if err := os.MkdirAll(m.volumesDir(), 0o700); err != nil {
		return err
	}
	os.Remove(file)
	m.makeRoom()
	if free := m.store.FreeMB(); free < v.SizeMB+labStoreReserveMB {
		return fmt.Errorf("this machine's lab store has %.1f GB free, too little for a volume of %.0f GB", float64(free)/1024, float64(v.SizeMB)/1024)
	}
	if err := vpsdisk.CreateImage(file, v.SizeMB); err != nil {
		return fmt.Errorf("making its volume: %w", err)
	}
	if err := syncPath(file); err != nil {
		return fmt.Errorf("making its volume: %w", err)
	}
	log.Printf("labs: made the volume %s (%d MB)", v.ID, v.SizeMB)
	return nil
}

// slotFiles puts a sandbox's spare disks in its machine's folder (after
// machineConfig): in each slot, its volume's file or, without one, an empty
// file of its own. Jailed, a volume is hard-linked, its machine's user's to
// open; not jailed, linked to.
func (m *labManager) slotFiles(s *labSession, cfg microvm.Config, uid, slots int, vols []proto.LabVolume) error {
	in := map[int]proto.LabVolume{}
	for _, v := range vols {
		in[v.Slot] = v
	}
	root := cfg.Root()
	for slot := 1; slot <= slots; slot++ {
		dst := filepath.Join(root, microvm.DriveFile(slotDrive(slot)))
		os.Remove(dst)
		v, ok := in[slot]
		switch {
		case !ok:
			if err := spareDisk(dst, uid, cfg.Jail != nil); err != nil {
				return fmt.Errorf("its spare disk: %w", err)
			}
		case cfg.Jail == nil:
			if err := os.Symlink(m.volumeFile(v.ID), dst); err != nil {
				return fmt.Errorf("its volume: %w", err)
			}
		default:
			if err := ownFile(m.volumeFile(v.ID), uid, labJailGID, 0o600); err != nil {
				return fmt.Errorf("its volume: %w", err)
			}
			if err := os.Link(m.volumeFile(v.ID), dst); err != nil {
				return fmt.Errorf("its volume: %w", err)
			}
		}
	}
	m.mu.Lock()
	s.slots = slots
	m.mu.Unlock()
	return nil
}

// spareDisk makes an empty spare disk at path: a sparse file of its own,
// jailed its machine's user's.
func spareDisk(path string, uid int, jailed bool) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	err = f.Truncate(volumeSpareMB << 20)
	if err == nil && jailed {
		err = f.Chown(uid, labJailGID)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// mountVolumes has a started sandbox's guest agent mount its volumes. swapped:
// the machine was restored from a snapshot whose spare disks were others
// (its template's), so Firecracker opens each volume's file again first,
// and the guest sees its size.
func (m *labManager) mountVolumes(ctx context.Context, s *labSession, vm *microvm.Machine, vols []proto.LabVolume, swapped bool) error {
	if len(vols) == 0 {
		return nil
	}
	mounts := volumeMounts(vols)
	if swapped {
		for _, v := range vols {
			if err := vm.UpdateDrive(ctx, slotDrive(v.Slot)); err != nil {
				return fmt.Errorf("giving the sandbox its volume: %w", err)
			}
		}
	}
	dial, cancel := context.WithTimeout(ctx, 5*time.Second)
	conn, err := vm.DialVsock(dial, labguest.Port)
	cancel()
	if err != nil {
		return fmt.Errorf("the sandbox's guest agent: %w", err)
	}
	defer conn.Close()
	if err := labguest.Mount(conn, mounts); err != nil {
		return fmt.Errorf("mounting its volumes: %w", err)
	}
	m.mu.Lock()
	s.mounted = vols
	m.mu.Unlock()
	return nil
}

func volumeMounts(vols []proto.LabVolume) []labguest.VolumeMount {
	out := make([]labguest.VolumeMount, 0, len(vols))
	for _, v := range vols {
		out = append(out, labguest.VolumeMount{Slot: v.Slot, Path: v.Path, SizeBytes: int64(v.SizeMB) << 20})
	}
	return out
}

// volumeMachine is a session's running machine and the volumes mounted in
// it (m.mu held); nil when it has none.
func volumeMachine(s *labSession) (*microvm.Machine, []proto.LabVolume) {
	if len(s.mounted) == 0 || len(s.spec.Machines) != 1 {
		return nil, nil
	}
	vm := s.vms[s.spec.Machines[0].Name]
	if vm == nil {
		return nil, nil
	}
	return vm, s.mounted
}

// letGoVolumes has a sandbox's guest agent write its volumes out and unmount
// them before its machine stops; it waits at most limit (0: as long as the
// guest agent takes, labguest.Unmount's limit).
func letGoVolumes(vm *microvm.Machine, vols []proto.LabVolume, limit time.Duration) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		dial, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		conn, err := vm.DialVsock(dial, labguest.Port)
		cancel()
		if err != nil {
			log.Printf("labs: writing out a sandbox's volumes: %v", err)
			return
		}
		defer conn.Close()
		if err := labguest.Unmount(conn, volumeMounts(vols)); err != nil {
			log.Printf("labs: writing out a sandbox's volumes: %v", err)
		}
	}()
	if limit <= 0 {
		<-done
		return
	}
	select {
	case <-done:
	case <-time.After(limit):
		log.Printf("labs: a sandbox's guest agent took more than %s to write its volumes out", limit)
	}
}

// dropVolumes removes the files of volumes the control plane deleted
// (removeVolumes), once the disk store is open.
func (m *labManager) dropVolumes(ids []string) {
	if m == nil || len(ids) == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.opened {
		m.removeVolumes(ids)
	}
}

// removeVolumes removes the files of volumes the control plane deleted,
// unless a session here has one (m.mu held).
func (m *labManager) removeVolumes(ids []string) {
	if m.store == nil || len(ids) == 0 {
		return
	}
	for _, id := range ids {
		if !volumeIDRe.MatchString(id) || m.volBusy[id] != "" {
			continue
		}
		inUse := false
		for _, s := range m.sessions {
			for _, v := range s.spec.Volumes {
				inUse = inUse || v.ID == id
			}
		}
		if inUse {
			continue
		}
		// What it kept for the volume's copies (decision 0067) goes too.
		if dir := m.volumeCopyDir(id); exists(dir) {
			if err := os.RemoveAll(dir); err != nil {
				log.Printf("labs: removing the copies' folder of the volume %s: %v", id, err)
			}
		}
		file := m.volumeFile(id)
		if _, err := os.Lstat(file); err != nil {
			continue
		}
		if err := os.Remove(file); err != nil {
			log.Printf("labs: removing the volume %s: %v", id, err)
			continue
		}
		log.Printf("labs: removed the volume %s (deleted, or kept on another machine now)", id)
	}
}
