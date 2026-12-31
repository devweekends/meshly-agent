package microvm

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
)

// Jail runs a machine the way Firecracker's production setup does, inside a
// locked-down Podman container.
//
// Firecracker's jailer starts it: a chroot that holds only the machine's own
// files, a mount namespace of its own, device nodes for KVM and TAP alone,
// and a user of its own (UID), so a Firecracker that a guest broke out into
// can't read or signal any other machine's. Firecracker's own seccomp filters
// stay on.
//
// The container adds: a read-only root holding nothing but the jailer and
// Firecracker (MakeVMMRoot), no network (or the lab's own namespace, NetNS),
// Podman's seccomp filter, no capabilities but the jailer's (gone once it
// becomes UID), no new privileges, and limits on memory, processes and CPU
// weight. Its mandatory access control is off (apparmor=unconfined,
// label=disable): the jailer's mounts need it so.
type Jail struct {
	Podman  string   // the podman command
	VMMRoot string   // the container's root (MakeVMMRoot)
	UID     int      // the user Firecracker runs as: one per machine
	GID     int      // its group: it reads files given to the group (the kernel, a snapshot)
	NetNS   string   // a network namespace to join (a path, /run/netns/NAME), or "": none
	Labels  []string // key=value labels on the container, to find it again
	// Snapshots: the machine saves a snapshot of its memory, as a lab's
	// template does once it's made, so its container gets room for that file
	// in the page cache too (SnapshotMemoryLimitMiB).
	Snapshots bool
}

// A jailed machine's folder (Config.Dir) is named by its jail's id, which also
// names its container. In it: root, the jail's chroot, which holds the
// machine's files (Config.Root) and its sockets; the console log; conmon's
// process id.
const (
	JailRootName = "root"
	conmonPID    = "conmon.pid"
)

var jailID = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

// ValidJailID says whether id may name a jail: the jailer takes letters,
// digits and dashes, at most 64.
func ValidJailID(id string) bool { return jailID.MatchString(id) }

// Root is where a machine's own files go: its folder, or a jailed machine's
// chroot in it.
func (c Config) Root() string {
	if c.Jail != nil {
		return filepath.Join(c.Dir, JailRootName)
	}
	return c.Dir
}

// MemoryLimitMiB is a jailed machine's container's memory limit for a guest
// of memMiB: the guest's memory, as much again for the page cache its disk
// and snapshot files go through (charged to the container too), and room for
// Firecracker. With the guest's size plus 256 MiB, a 512 MiB guest took 280 s
// to boot instead of 12 s: its own page cache was evicted over and over.
func MemoryLimitMiB(memMiB int) int { return 2*memMiB + 256 }

// SnapshotMemoryLimitMiB is the limit for a machine that saves a snapshot:
// writing its memory file puts as much again in the page cache, dirty until
// it reaches the disk, on top of the guest's own memory. With
// MemoryLimitMiB, a 1536 MiB template was killed for its container's
// memory on 2026-12-28 while it saved its snapshot (limit 3328 MiB), on a
// laptop with 25 GB free. Only templates save snapshots, one at a time per
// lab, and their containers end once it's saved.
func SnapshotMemoryLimitMiB(memMiB int) int { return 3*memMiB + 512 }

// runArgs is podman's command line for a jailed machine: dir is its folder,
// named by its jail's id. tap gives it /dev/net/tun.
func (j *Jail) runArgs(dir string, memMiB int, tap bool) ([]string, error) {
	limit := MemoryLimitMiB(memMiB)
	if j.Snapshots {
		limit = SnapshotMemoryLimitMiB(memMiB)
	}
	id := filepath.Base(dir)
	switch {
	case !ValidJailID(id):
		return nil, fmt.Errorf("microvm: %q can't name a jail: letters, digits and dashes, at most 64", id)
	case !filepath.IsAbs(dir) || strings.ContainsAny(dir, ":,") || !filepath.IsAbs(j.VMMRoot):
		return nil, fmt.Errorf("microvm: a jail's folders must be absolute paths without : or , (%s, %s)", dir, j.VMMRoot)
	case j.UID <= 0 || j.GID <= 0:
		return nil, errors.New("microvm: a jailed machine runs as a user and group of its own, not root")
	case memMiB <= 0:
		return nil, errors.New("microvm: a jailed machine needs its memory size")
	}
	network := "none"
	if j.NetNS != "" {
		network = "ns:" + j.NetNS
	}
	args := []string{"run", "-d", "--replace", "--name", id,
		"--rootfs", "--read-only", "--network", network, "--device", "/dev/kvm",
		"--cap-drop", "all", "--cap-add", "SYS_ADMIN,MKNOD,SYS_CHROOT,SETUID,SETGID,CHOWN,DAC_OVERRIDE,FOWNER",
		"--security-opt", "no-new-privileges", "--security-opt", "apparmor=unconfined", "--security-opt", "label=disable",
		"--pids-limit", "64", "--memory", strconv.Itoa(limit) + "m", "--cpu-shares", "2",
		"--oom-score-adj", "1000", "--stop-signal", "KILL",
		"--log-driver", "k8s-file", "--log-opt", "path=" + filepath.Join(dir, ConsoleLog), "--log-opt", "max-size=1mb",
		"--conmon-pidfile", filepath.Join(dir, conmonPID),
		// The jail's folder goes in a tmpfs of the container's own: Podman
		// makes a mount point for it, which would otherwise stay in the
		// shared root, one empty folder per jail.
		"--tmpfs", "/srv/jailer:size=64k,mode=0755",
		"-v", dir + ":/srv/jailer/firecracker/" + id,
	}
	if tap {
		args = append(args, "--device", "/dev/net/tun")
	}
	for _, l := range j.Labels {
		args = append(args, "--label", l)
	}
	// --rootfs takes the container's root as its first argument, after the options.
	return append(args, j.VMMRoot, "/jailer", "--id", id, "--exec-file", "/firecracker",
		"--uid", strconv.Itoa(j.UID), "--gid", strconv.Itoa(j.GID), "--chroot-base-dir", "/srv/jailer",
		"--", "--api-sock", "/"+APISocket), nil
}

// MakeVMMRoot makes dir the root of the containers jailed machines run in: the
// jailer and Firecracker, and what Podman mounts on, made beforehand so that
// containers starting together don't make them at once. Remake it only while
// no jailed machine runs.
func MakeVMMRoot(dir, jailer, firecracker string) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	for _, d := range []string{"dev", "proc", "sys", "run", "tmp", "etc", "var/tmp", "srv/jailer"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			return err
		}
	}
	for _, f := range []string{"etc/hosts", "etc/hostname", "etc/resolv.conf"} {
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0o644); err != nil {
			return err
		}
	}
	if err := os.Symlink("/proc/mounts", filepath.Join(dir, "etc/mtab")); err != nil {
		return err
	}
	for name, from := range map[string]string{"jailer": jailer, "firecracker": firecracker} {
		if err := copyFile(from, filepath.Join(dir, name), 0o755); err != nil {
			return err
		}
	}
	return os.Chmod(dir, 0o755)
}

func copyFile(from, to string, mode os.FileMode) error {
	src, err := os.Open(from)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		dst.Close()
		return err
	}
	return dst.Close()
}

// inside is a path in a jailed machine's chroot as Firecracker sees it there;
// outside a jail, the path itself.
func (m *Machine) inside(path string) (string, error) {
	if m.jail == nil {
		return path, nil
	}
	rel, err := filepath.Rel(m.Dir, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") || filepath.IsAbs(rel) {
		return "", fmt.Errorf("microvm: %s is not in the machine's jail", path)
	}
	if m.vmm == CloudHypervisor {
		return chDir + "/" + rel, nil // the root is mounted there (runArgsCH)
	}
	return "/" + rel, nil
}

// runArgsCH is podman's command line for a jailed machine that Cloud
// Hypervisor runs: the same container as runArgs', without the jailer, which
// starts nothing but Firecracker. Podman does its part: Cloud Hypervisor
// runs as the machine's own user (UID), with its supplementary groups
// cleared but /dev/kvm's, in a container whose root holds nothing but
// Cloud Hypervisor (MakeCHRoot), the machine's root mounted at /vm, no
// capabilities (with a TAP, NET_ADMIN alone: Cloud Hypervisor brings its TAP
// up itself, in the lab's own network namespace), and Cloud Hypervisor's own
// seccomp filters on.
func (j *Jail) runArgsCH(dir string, memMiB int, tap bool) ([]string, error) {
	args, err := j.runArgs(dir, memMiB, tap) // its checks, and the options both share
	if err != nil {
		return nil, err
	}
	var kept []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--cap-add", "--tmpfs", "-v":
			i++ // the jailer's
			continue
		case "--rootfs":
			kept = append(kept, args[i])
			continue
		}
		if args[i] == j.VMMRoot { // the end of the options
			break
		}
		kept = append(kept, args[i])
	}
	kvm := "kvm"
	if st, err := os.Stat("/dev/kvm"); err == nil {
		if sys, ok := st.Sys().(*syscall.Stat_t); ok {
			kvm = strconv.Itoa(int(sys.Gid))
		}
	}
	kept = append(kept, "--user", strconv.Itoa(j.UID)+":"+strconv.Itoa(j.GID), "--group-add", kvm,
		"-v", filepath.Join(dir, JailRootName)+":"+chDir, "--workdir", chDir)
	if tap {
		kept = append(kept, "--cap-add", "NET_ADMIN")
	}
	return append(kept, j.VMMRoot, "/cloud-hypervisor", "--api-socket", "path="+chDir+"/"+APISocket), nil
}

// MakeCHRoot makes dir the root of the containers jailed machines run in
// when Cloud Hypervisor runs them (runArgsCH): Cloud Hypervisor, and what
// Podman mounts on.
func MakeCHRoot(dir, ch string) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	for _, d := range []string{"dev", "proc", "sys", "run", "tmp", "etc", "var/tmp", strings.TrimPrefix(chDir, "/")} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			return err
		}
	}
	for _, f := range []string{"etc/hosts", "etc/hostname", "etc/resolv.conf", "etc/passwd", "etc/group"} {
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0o644); err != nil {
			return err
		}
	}
	if err := os.Symlink("/proc/mounts", filepath.Join(dir, "etc/mtab")); err != nil {
		return err
	}
	if err := copyFile(ch, filepath.Join(dir, "cloud-hypervisor"), 0o755); err != nil {
		return err
	}
	return os.Chmod(dir, 0o755)
}
