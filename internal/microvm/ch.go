package microvm

// Cloud Hypervisor: how lab machines run on servers whose /dev/kvm is PVM's,
// the software KVM of machines without hardware virtualization
// (internal/labsvm, meshly-control-plane docs/labs-pvm.md). Firecracker's snapshots leave out
// PVM's CPU registers; Cloud Hypervisor's keep every register the kernel
// lists. A Machine runs the same with either: Config.VMM chooses.
//
// The differences this file hides:
//
//   - Cloud Hypervisor's API is under /api/v1, and a machine is created
//     whole (vm.create) and then booted (vm.boot).
//   - Its snapshot is a folder: config.json, state.json and memory-ranges.
//     Labs keep two files per snapshot, as with Firecracker: the snapshot
//     (both JSON files in one, chSnapshot) and the memory (memory-ranges).
//     A restore unpacks them into a folder of the machine's own.
//   - Its devices are on PCI, and its console is virtio's (hvc0): the lab
//     kernels have both, and the kernel's console= is changed to it.
//   - Its paths are relative to its working directory, the machine's root,
//     as Firecracker's are: a snapshot restores in another folder.
//
// Jailed, it runs in a locked-down Podman container as the machine's own
// user (Jail.runArgsCH): Firecracker's jailer starts nothing but Firecracker.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// chDir is where a jailed Cloud Hypervisor finds its machine's root.
const chDir = "/vm"

// chRestoreDir is the folder in a machine's root a snapshot is unpacked
// into; chSnapshotDir is the one Cloud Hypervisor writes a snapshot to.
const (
	chRestoreDir  = "restore"
	chSnapshotDir = "snapshot"
)

// chConfig is Cloud Hypervisor's VmConfig for cfg, with kernel the path it
// opens the kernel at.
func chConfig(cfg Config, kernel string) map[string]any {
	c := map[string]any{
		"cpus":    map[string]any{"boot_vcpus": cfg.VCPUs, "max_vcpus": cfg.VCPUs},
		"memory":  map[string]any{"size": int64(cfg.MemMiB) << 20},
		"payload": map[string]any{"kernel": kernel, "cmdline": chBootArgs(cfg.BootArgs)},
		"disks":   []any{map[string]any{"path": DiskName, "id": "rootfs", "image_type": "Raw"}},
		"vsock":   map[string]any{"cid": cfg.GuestCID, "socket": VsockSocket, "id": "vsock"},
		"serial":  map[string]any{"mode": "Null"},
		// A file, not Tty: Cloud Hypervisor's Tty console stops taking the
		// guest's output once its input (none) ends, and the guest's kernel
		// then waits on its next message, so the machine stops booting.
		"console": map[string]any{"mode": "File", "file": GuestLog},
	}
	if cfg.TAP != "" {
		c["net"] = []any{map[string]any{"tap": cfg.TAP, "mac": cfg.MAC, "id": "eth0"}}
	}
	return c
}

// chBootArgs is the kernel's command line with its console on hvc0, and its
// root on the machine's disk: Firecracker adds root=/dev/vda rw for the
// disk it boots from, Cloud Hypervisor doesn't.
func chBootArgs(args string) string {
	f := strings.Fields(args)
	root := false
	for i, a := range f {
		switch {
		case strings.HasPrefix(a, "console="):
			f[i] = "console=hvc0"
		case strings.HasPrefix(a, "root="):
			root = true
		}
	}
	if !root {
		f = append(f, "root=/dev/vda", "rw")
	}
	return strings.Join(f, " ")
}

func bootCH(ctx context.Context, cfg Config) (*Machine, error) {
	m, err := spawn(ctx, cfg, cfg.MemMiB)
	if err != nil {
		return nil, err
	}
	kernel, err := m.inside(cfg.Kernel)
	if err == nil {
		err = m.api.put(ctx, "/vm.create", chConfig(cfg, kernel))
	}
	if err == nil {
		err = m.api.put(ctx, "/vm.boot", nil)
	}
	if err != nil {
		m.Stop()
		return nil, err
	}
	return m, nil
}

// restoreCH unpacks a snapshot into the machine's root and restores it,
// running. memory is linked, not copied: Cloud Hypervisor only reads it.
func restoreCH(ctx context.Context, cfg Config, snapshot, memory string) (*Machine, error) {
	mem := cfg.MemMiB
	if st, err := os.Stat(memory); mem <= 0 && err == nil {
		mem = int(st.Size() >> 20)
	}
	dir := filepath.Join(cfg.Root(), chRestoreDir)
	gid := -1
	if cfg.Jail != nil {
		gid = cfg.Jail.GID
	}
	if err := unpackCHSnapshot(snapshot, memory, dir, gid); err != nil {
		return nil, err
	}
	m, err := spawn(ctx, cfg, mem)
	if err != nil {
		return nil, err
	}
	from, err := m.inside(dir)
	if err == nil {
		// Copy, Cloud Hypervisor's default: the machine's memory is read in
		// whole. OnDemand starts sooner but fills the rest in the background,
		// so a copy ends with all of it all the same (tried 2026-12-31 under
		// PVM), and it needs userfaultfd in the jail.
		err = m.api.putMemory(ctx, m.memMiB, "/vm.restore", map[string]any{"source_url": "file://" + from})
	}
	if err == nil {
		err = m.api.put(ctx, "/vm.resume", nil)
	}
	if err != nil {
		m.Stop()
		return nil, err
	}
	return m, nil
}

// snapshotCH has Cloud Hypervisor write its snapshot folder in the machine's
// root, then makes the two files labs keep of it. Jailed, the folder is the
// machine's user's: what it holds is read without following links, and only
// files of the machine's own count.
func (m *Machine) snapshotCH(ctx context.Context, snapshot, memory string) error {
	dir := filepath.Join(m.Dir, chSnapshotDir)
	os.RemoveAll(dir)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if m.jail != nil {
		if err := os.Chown(dir, m.jail.UID, m.jail.GID); err != nil {
			return err
		}
	}
	to, err := m.inside(dir)
	if err != nil {
		return err
	}
	if err := m.api.putMemory(ctx, m.memMiB, "/vm.snapshot", map[string]any{"destination_url": "file://" + to}); err != nil {
		return err
	}
	return packCHSnapshot(dir, snapshot, memory)
}

// chSnapshot is a snapshot's state, as labs keep it: Cloud Hypervisor's
// config.json and state.json in one file.
type chSnapshot struct {
	Config json.RawMessage `json:"config"`
	State  json.RawMessage `json:"state"`
}

// The most a snapshot's JSON files may hold: Cloud Hypervisor writes some
// kilobytes of config and a few megabytes of device state.
const (
	chConfigMax = 1 << 20
	chStateMax  = 64 << 20
)

// packCHSnapshot makes snapshot and memory from Cloud Hypervisor's snapshot
// folder dir.
func packCHSnapshot(dir, snapshot, memory string) error {
	var s chSnapshot
	var err error
	if s.Config, err = readOwnFile(filepath.Join(dir, "config.json"), chConfigMax); err != nil {
		return err
	}
	if s.State, err = readOwnFile(filepath.Join(dir, "state.json"), chStateMax); err != nil {
		return err
	}
	if !json.Valid(s.Config) || !json.Valid(s.State) {
		return errors.New("microvm: cloud-hypervisor's snapshot is not JSON")
	}
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	ranges := filepath.Join(dir, "memory-ranges")
	if err := ownFileOnly(ranges); err != nil {
		return err
	}
	os.Remove(snapshot)
	if err := os.WriteFile(snapshot, b, 0o600); err != nil {
		return err
	}
	err = os.Rename(ranges, memory)
	if errors.Is(err, syscall.EXDEV) {
		// Another file system: the agent keeps machines and their
		// snapshots in one store, but a development run may not.
		if err = copyFile(ranges, memory, 0o600); err == nil {
			os.Remove(ranges)
		}
	}
	return err
}

// unpackCHSnapshot makes dir the folder Cloud Hypervisor restores from:
// config.json and state.json from snapshot, memory-ranges a link to memory.
// gid, when not -1, is the group that may read them (a jail's).
func unpackCHSnapshot(snapshot, memory, dir string, gid int) error {
	b, err := os.ReadFile(snapshot)
	if err != nil {
		return err
	}
	var s chSnapshot
	if err := json.Unmarshal(b, &s); err != nil || len(s.Config) == 0 || len(s.State) == 0 {
		return fmt.Errorf("microvm: %s is not a cloud-hypervisor snapshot", filepath.Base(snapshot))
	}
	os.RemoveAll(dir)
	if err := os.Mkdir(dir, 0o750); err != nil {
		return err
	}
	files := map[string][]byte{"config.json": s.Config, "state.json": s.State}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o640); err != nil {
			return err
		}
	}
	if err := os.Link(memory, filepath.Join(dir, "memory-ranges")); errors.Is(err, syscall.EXDEV) {
		if err := copyFile(memory, filepath.Join(dir, "memory-ranges"), 0o640); err != nil { // as above
			return err
		}
	} else if err != nil {
		return err
	}
	if gid >= 0 {
		for _, p := range []string{dir, filepath.Join(dir, "config.json"), filepath.Join(dir, "state.json")} {
			if err := os.Chown(p, 0, gid); err != nil {
				return err
			}
		}
	}
	return nil
}

// readOwnFile reads a file a machine made: a file, not a link to one, with
// no other name, and at most max bytes.
func readOwnFile(path string, max int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if err := ownStat(f, path); err != nil {
		return nil, err
	}
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err == nil && int64(len(b)) > max {
		err = fmt.Errorf("microvm: %s is larger than %d bytes", filepath.Base(path), max)
	}
	return b, err
}

// ownFileOnly checks that path is a file of the machine's own.
func ownFileOnly(path string) error {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return ownStat(f, path)
}

func ownStat(f *os.File, path string) error {
	st, err := f.Stat()
	if err != nil {
		return err
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !st.Mode().IsRegular() || !ok || sys.Nlink != 1 {
		return fmt.Errorf("microvm: %s is not a file of the machine's own", filepath.Base(path))
	}
	return nil
}
