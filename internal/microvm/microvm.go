// Package microvm runs microVMs: start one from a kernel and a disk, talk to
// its guest over vsock, pause it, snapshot it, and restore copies of it.
// Firecracker runs them, or Cloud Hypervisor where /dev/kvm is PVM's (ch.go,
// Config.VMM).
//
// Each machine lives in its own folder (Config.Dir) and Firecracker runs with
// that folder as its working directory. The machine's disk and its vsock
// socket are given as relative paths ("disk.ext4", "v.sock"), so a snapshot
// records them that way and a copy restored in another folder finds its own
// disk and makes its own socket there. That is what lets many copies come
// from one snapshot.
//
// A jailed machine (Config.Jail, jail.go) runs the same way inside a Podman
// container, started by Firecracker's jailer: its working directory is its
// chroot, so the same relative paths, and the same snapshots, work there.
package microvm

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Names inside a machine's folder.
const (
	APISocket   = "fc.sock"
	VsockSocket = "v.sock"
	DiskName    = "disk.ext4"
	ConsoleLog  = "console.log"
	GuestLog    = "guest.log" // the guest's console under Cloud Hypervisor (ch.go); console.log then holds its own output
)

// VMM is the program that runs a machine.
type VMM string

const (
	Firecracker     VMM = ""                 // the default
	CloudHypervisor VMM = "cloud-hypervisor" // where /dev/kvm is PVM's (ch.go)
)

// Config is one microVM to boot or restore.
type Config struct {
	VMM VMM
	// Firecracker is the VMM's binary: firecracker, or cloud-hypervisor with
	// VMM CloudHypervisor (jailed: the one in Jail.VMMRoot runs).
	Firecracker string
	// Dir is the machine's folder; DiskName must be in its Root (a file or a
	// link; jailed, a file: a hard link to the disk).
	Dir      string
	Kernel   string // an uncompressed guest kernel (jailed: a file in Root)
	BootArgs string
	VCPUs    int
	MemMiB   int    // the guest's memory (restoring, the snapshot's; jailed, it sets the container's limit)
	GuestCID uint32 // the guest's vsock address, 3 or more
	// TAP, when set, gives the guest one network card (eth0) on that host
	// TAP device, with MAC as its address. Jailed, the device must be in
	// Jail.NetNS and belong to Jail.UID.
	TAP string
	MAC string
	// Drives are the machine's disks besides its own, by id: each is the
	// file DriveFile(id) in its Root (a file or a link; jailed, a hard
	// link), and the guest's vdb, vdc and so on, in this order. A snapshot
	// keeps them: a machine restored from one needs the same files.
	Drives []string
	// Jail, when set, runs the machine jailed (jail.go): Dir is then named
	// by the jail's id, and the machine's files go in its Root.
	Jail *Jail
}

// Machine is one running Firecracker (or Cloud Hypervisor) process.
type Machine struct {
	Dir     string // the machine's files and sockets: its Root
	Console string // the guest's serial console and Firecracker's log
	out     string // the VMM's own output, for why it didn't start: Console, or Cloud Hypervisor's console.log
	vmm     VMM
	cmd     *exec.Cmd
	jail    *Jail  // jailed: how
	name    string // jailed: its container
	removed sync.Once
	api     *api
	memMiB  int // the guest's memory, for how long a snapshot may take (memoryWait)
	done    chan struct{}
	err     error
}

// Boot starts Firecracker in cfg.Dir, configures the machine and starts it.
// It returns once the guest kernel is starting; use Ready for the guest.
func Boot(ctx context.Context, cfg Config) (*Machine, error) {
	if cfg.GuestCID < 3 {
		return nil, errors.New("microvm: the guest's vsock CID must be 3 or more")
	}
	if cfg.VMM == CloudHypervisor {
		return bootCH(ctx, cfg)
	}
	m, err := spawn(ctx, cfg, cfg.MemMiB)
	if err != nil {
		return nil, err
	}
	kernel, err := m.inside(cfg.Kernel)
	if err != nil {
		m.Stop()
		return nil, err
	}
	steps := []struct {
		path string
		body any
	}{
		{"/machine-config", map[string]any{"vcpu_count": cfg.VCPUs, "mem_size_mib": cfg.MemMiB}},
		{"/boot-source", map[string]any{"kernel_image_path": kernel, "boot_args": cfg.BootArgs}},
		{"/drives/rootfs", map[string]any{"drive_id": "rootfs", "path_on_host": DiskName, "is_root_device": true, "is_read_only": false}},
		{"/vsock", map[string]any{"guest_cid": cfg.GuestCID, "uds_path": VsockSocket}},
	}
	for _, id := range cfg.Drives {
		steps = append(steps, struct {
			path string
			body any
		}{"/drives/" + id, map[string]any{"drive_id": id, "path_on_host": DriveFile(id), "is_root_device": false, "is_read_only": false}})
	}
	if cfg.TAP != "" {
		steps = append(steps, struct {
			path string
			body any
		}{"/network-interfaces/eth0", map[string]any{"iface_id": "eth0", "host_dev_name": cfg.TAP, "guest_mac": cfg.MAC}})
	}
	steps = append(steps, struct {
		path string
		body any
	}{"/actions", map[string]any{"action_type": "InstanceStart"}})
	for _, s := range steps {
		if err := m.api.put(ctx, s.path, s.body); err != nil {
			m.Stop()
			return nil, err
		}
	}
	return m, nil
}

// DriveFile is the file in a machine's Root that its drive id is (Config.Drives).
func DriveFile(id string) string { return id + ".img" }

// UpdateDrive has a running machine open its drive id's file again: after
// another file took its place in the machine's Root (a restored snapshot's
// spare disk, given a volume), the guest sees the new file and its size.
func (m *Machine) UpdateDrive(ctx context.Context, id string) error {
	return m.api.patch(ctx, "/drives/"+id, map[string]any{"drive_id": id, "path_on_host": DriveFile(id)})
}

// Restore starts Firecracker for cfg (its Firecracker, Dir and Jail) and
// loads a snapshot into it, running. cfg's Root must hold its own DiskName: a
// copy of the disk as it was when the snapshot was taken; jailed, the
// snapshot and memory files must be in it too.
func Restore(ctx context.Context, cfg Config, snapshot, memory string) (*Machine, error) {
	if cfg.VMM == CloudHypervisor {
		return restoreCH(ctx, cfg, snapshot, memory)
	}
	mem := cfg.MemMiB
	if st, err := os.Stat(memory); mem <= 0 && err == nil {
		mem = int(st.Size() >> 20)
	}
	m, err := spawn(ctx, cfg, mem)
	if err != nil {
		return nil, err
	}
	snapshot, err = m.inside(snapshot)
	if err == nil {
		memory, err = m.inside(memory)
	}
	if err == nil {
		err = m.api.putMemory(ctx, m.memMiB, "/snapshot/load", map[string]any{
			"snapshot_path": snapshot,
			"mem_backend":   map[string]any{"backend_type": "File", "backend_path": memory},
			"resume_vm":     true,
		})
	}
	if err != nil {
		m.Stop()
		return nil, err
	}
	return m, nil
}

// spawn starts Firecracker for cfg, jailed or not, and waits for its API.
func spawn(ctx context.Context, cfg Config, memMiB int) (*Machine, error) {
	if cfg.Jail != nil {
		return spawnJailed(ctx, cfg, memMiB)
	}
	firecracker, dir := cfg.Firecracker, cfg.Dir
	for _, name := range []string{APISocket, VsockSocket} {
		os.Remove(filepath.Join(dir, name))
	}
	console, err := os.Create(filepath.Join(dir, ConsoleLog))
	if err != nil {
		return nil, err
	}
	defer console.Close()
	// Lab machines run at the lowest CPU priority, so the owner's programs come
	// first, as app containers do with --cpu-shares 2 (agent/ownerguard.go).
	// nice execs Firecracker in its place: the process id stays the same.
	args := []string{firecracker, "--api-sock", APISocket}
	if cfg.VMM == CloudHypervisor {
		args = []string{firecracker, "--api-socket", "path=" + APISocket}
	}
	cmd := exec.Command(args[0], args[1:]...)
	if nice, err := exec.LookPath("nice"); err == nil {
		cmd = exec.Command(nice, append([]string{"-n", "19"}, args...)...)
	}
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = console, console
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	// If memory runs out, the kernel kills a lab machine before the owner's
	// programs, as --oom-score-adj 1000 makes it do with app containers.
	os.WriteFile(fmt.Sprintf("/proc/%d/oom_score_adj", cmd.Process.Pid), []byte("1000"), 0)
	m := &Machine{Dir: dir, Console: filepath.Join(dir, ConsoleLog), out: filepath.Join(dir, ConsoleLog), vmm: cfg.VMM, cmd: cmd, api: newAPIFor(filepath.Join(dir, APISocket), cfg.VMM), memMiB: memMiB, done: make(chan struct{})}
	if cfg.VMM == CloudHypervisor {
		os.Remove(filepath.Join(dir, GuestLog))
		m.Console = filepath.Join(dir, GuestLog)
	}
	go func() {
		m.err = cmd.Wait()
		close(m.done)
	}()
	return m, m.waitAPI(ctx)
}

// spawnJailed starts a jailed machine's container (jail.go). Its conmon,
// which lasts as long as Firecracker does, says when it has ended.
func spawnJailed(ctx context.Context, cfg Config, memMiB int) (*Machine, error) {
	j := cfg.Jail
	runArgs := j.runArgs
	if cfg.VMM == CloudHypervisor {
		runArgs = j.runArgsCH
	}
	args, err := runArgs(cfg.Dir, memMiB, cfg.TAP != "")
	if err != nil {
		return nil, err
	}
	root := cfg.Root()
	for _, name := range []string{APISocket, VsockSocket, conmonPID, ConsoleLog} {
		os.Remove(filepath.Join(root, name))
		os.Remove(filepath.Join(cfg.Dir, name))
	}
	m := &Machine{Dir: root, Console: filepath.Join(cfg.Dir, ConsoleLog), out: filepath.Join(cfg.Dir, ConsoleLog), vmm: cfg.VMM, jail: j, name: filepath.Base(cfg.Dir),
		api: newAPIFor(filepath.Join(root, APISocket), cfg.VMM), memMiB: memMiB, done: make(chan struct{})}
	if cfg.VMM == CloudHypervisor {
		// Firecracker's jailer gives the machine's user its chroot; here
		// Podman mounts the root, so it is given here: Cloud Hypervisor makes
		// its sockets, its console log and its snapshot in it.
		os.Remove(filepath.Join(root, GuestLog))
		if err := os.Chown(root, j.UID, j.GID); err != nil {
			return nil, err
		}
		m.Console = filepath.Join(root, GuestLog)
	}
	if out, err := exec.CommandContext(ctx, j.Podman, args...).CombinedOutput(); err != nil {
		exec.Command(j.Podman, "rm", "-f", m.name).Run() // a container made that didn't start
		return nil, fmt.Errorf("microvm: starting the jail: %v: %s", err, lastLine(string(out)))
	}
	b, _ := os.ReadFile(filepath.Join(cfg.Dir, conmonPID))
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	go func() {
		if pid > 1 {
			waitExit(pid)
		}
		m.err = errors.New("its container stopped")
		close(m.done)
	}()
	return m, m.waitAPI(ctx)
}

// waitAPI waits for Firecracker's API to answer; it stops the machine if
// it doesn't.
func (m *Machine) waitAPI(ctx context.Context) error {
	deadline := time.Now().Add(5 * time.Second)
	for {
		probe, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		err := m.api.ready(probe)
		cancel()
		if err == nil {
			return nil
		}
		select {
		case <-m.done:
			m.Stop()
			return fmt.Errorf("microvm: %s exited at start: %v; %s", m.vmm.name(), m.err, tailOf(m.out))
		case <-ctx.Done():
			m.Stop()
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			m.Stop()
			return fmt.Errorf("microvm: the API did not answer: %v; %s", err, tailOf(m.out))
		}
	}
}

// PID is the Firecracker process's id; 0 for a jailed machine, whose
// container is found by its name or labels instead.
func (m *Machine) PID() int {
	if m.cmd == nil {
		return 0
	}
	return m.cmd.Process.Pid
}

// Jailed says whether the machine runs jailed.
func (m *Machine) Jailed() bool { return m.jail != nil }

// Done is closed when the Firecracker process has exited.
func (m *Machine) Done() <-chan struct{} { return m.done }

// Pause stops the guest's vCPUs; Resume starts them again.
func (m *Machine) Pause(ctx context.Context) error {
	if m.vmm == CloudHypervisor {
		return m.api.put(ctx, "/vm.pause", nil)
	}
	return m.api.patch(ctx, "/vm", map[string]any{"state": "Paused"})
}

func (m *Machine) Resume(ctx context.Context) error {
	if m.vmm == CloudHypervisor {
		return m.api.put(ctx, "/vm.resume", nil)
	}
	return m.api.patch(ctx, "/vm", map[string]any{"state": "Resumed"})
}

// Snapshot writes a full snapshot of the paused machine: its state and its
// memory. The disk is not part of it: keep the disk as it is now. A jailed
// machine writes them in its chroot, as its own user's files.
func (m *Machine) Snapshot(ctx context.Context, snapshot, memory string) error {
	if m.vmm == CloudHypervisor {
		return m.snapshotCH(ctx, snapshot, memory)
	}
	snapshot, err := m.inside(snapshot)
	if err == nil {
		memory, err = m.inside(memory)
	}
	if err != nil {
		return err
	}
	return m.api.putMemory(ctx, m.memMiB, "/snapshot/create", map[string]any{
		"snapshot_type": "Full",
		"snapshot_path": snapshot,
		"mem_file_path": memory,
	})
}

// DialVsock opens a connection to a port in the guest, through Firecracker's
// vsock socket: "CONNECT port", answered "OK hostport".
func (m *Machine) DialVsock(ctx context.Context, port uint32) (net.Conn, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", filepath.Join(m.Dir, VsockSocket))
	if err != nil {
		return nil, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		conn.SetDeadline(deadline)
	}
	if _, err := fmt.Fprintf(conn, "CONNECT %d\n", port); err != nil {
		conn.Close()
		return nil, err
	}
	line, err := readLine(conn)
	if err != nil || !strings.HasPrefix(line, "OK ") {
		conn.Close()
		if err == nil {
			err = fmt.Errorf("answered %q", line)
		}
		return nil, fmt.Errorf("microvm: vsock port %d: %w", port, err)
	}
	conn.SetDeadline(time.Time{})
	return conn, nil
}

// Stop kills the Firecracker process and waits for it. A jailed machine's
// container goes too, even when Firecracker had ended already.
func (m *Machine) Stop() error {
	if m.jail != nil {
		m.removed.Do(func() {
			exec.Command(m.jail.Podman, "rm", "-f", m.name).Run() // its stop signal is KILL
		})
	} else {
		select {
		case <-m.done:
			return nil
		default:
		}
		syscall.Kill(-m.cmd.Process.Pid, syscall.SIGKILL)
	}
	select {
	case <-m.done:
	case <-time.After(10 * time.Second):
		return fmt.Errorf("microvm: %s did not exit", m.vmm.name())
	}
	return nil
}

// readLine reads one line a byte at a time, so nothing after it is lost.
func readLine(conn net.Conn) (string, error) {
	var b strings.Builder
	one := make([]byte, 1)
	for b.Len() < 256 {
		if _, err := conn.Read(one); err != nil {
			return "", err
		}
		if one[0] == '\n' {
			return b.String(), nil
		}
		b.WriteByte(one[0])
	}
	return "", errors.New("line too long")
}

// tailOf is the last lines of a console log. A jailed machine's is Podman's
// k8s-file log: "TIME stdout F text", of which only the text is kept.
func tailOf(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	var lines []string
	add := func(line string) {
		line = strings.TrimRight(line, " \r\n") // a serial console ends its lines with \r\n
		if i := strings.LastIndexByte(line, '\r'); i >= 0 {
			line = line[i+1:] // a line redrawn in place (systemd's status): its last state
		}
		line = strings.TrimSpace(consoleEscape.ReplaceAllString(line, ""))
		if line == "" {
			return
		}
		if len(line) > 300 {
			line = line[len(line)-300:]
		}
		lines = append(lines, line)
		if len(lines) > 5 {
			lines = lines[1:]
		}
	}
	// A jailed machine's console is Podman's log (k8s-file): each entry is
	// "TIME STREAM F|P TEXT", where P marks a piece of a line the next entries
	// continue. Firecracker writes the console a byte at a time, so a line
	// comes as one P entry per character, ended by an F entry.
	// Lines end at \n alone: a \r before it is the console's (bufio.Scanner
	// would drop it, and with it where a redrawn line starts again).
	var partial strings.Builder
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadString('\n')
		line = strings.TrimSuffix(line, "\n")
		if f := strings.SplitN(line, " ", 4); len(f) >= 3 && (f[1] == "stdout" || f[1] == "stderr") && (f[2] == "F" || f[2] == "P") {
			if len(f) == 4 && partial.Len() < 4096 {
				partial.WriteString(f[3])
			}
			if f[2] == "F" {
				add(partial.String())
				partial.Reset()
			}
		} else {
			add(line)
		}
		if err != nil {
			break
		}
	}
	add(partial.String())
	return strings.Join(lines, " | ")
}

// consoleEscape matches a terminal's control sequences (colours, cursor moves),
// which systemd writes to the console.
var consoleEscape = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return lines[len(lines)-1]
}

// name is the VMM's program, for messages.
func (v VMM) name() string {
	if v == CloudHypervisor {
		return "cloud-hypervisor"
	}
	return "firecracker"
}
