// Package microvm runs Firecracker microVMs: start one from a kernel and a
// disk, talk to its guest over vsock, pause it, snapshot it, and restore
// copies of it.
//
// Each machine lives in its own folder (Config.Dir) and Firecracker runs with
// that folder as its working directory. The machine's disk and its vsock
// socket are given as relative paths ("disk.ext4", "v.sock"), so a snapshot
// records them that way and a copy restored in another folder finds its own
// disk and makes its own socket there. That is what lets many copies come
// from one snapshot without the jailer. In production the jailer (chroot, own
// user, cgroups) does the same and more.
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
	"strings"
	"syscall"
	"time"
)

// Names inside a machine's folder.
const (
	APISocket   = "fc.sock"
	VsockSocket = "v.sock"
	DiskName    = "disk.ext4"
	ConsoleLog  = "console.log"
)

// Config is one microVM to boot.
type Config struct {
	Firecracker string // the firecracker binary
	Dir         string // the machine's folder; DiskName must be in it (a file or a link)
	Kernel      string // an uncompressed guest kernel
	BootArgs    string
	VCPUs       int
	MemMiB      int
	GuestCID    uint32 // the guest's vsock address, 3 or more
	// TAP, when set, gives the guest one network card (eth0) on that host
	// TAP device, with MAC as its address.
	TAP string
	MAC string
}

// Machine is one running Firecracker process.
type Machine struct {
	Dir  string
	cmd  *exec.Cmd
	api  *api
	done chan struct{}
	err  error
}

// Boot starts Firecracker in cfg.Dir, configures the machine and starts it.
// It returns once the guest kernel is starting; use Ready for the guest.
func Boot(ctx context.Context, cfg Config) (*Machine, error) {
	if cfg.GuestCID < 3 {
		return nil, errors.New("microvm: the guest's vsock CID must be 3 or more")
	}
	m, err := spawn(ctx, cfg.Firecracker, cfg.Dir)
	if err != nil {
		return nil, err
	}
	steps := []struct {
		path string
		body any
	}{
		{"/machine-config", map[string]any{"vcpu_count": cfg.VCPUs, "mem_size_mib": cfg.MemMiB}},
		{"/boot-source", map[string]any{"kernel_image_path": cfg.Kernel, "boot_args": cfg.BootArgs}},
		{"/drives/rootfs", map[string]any{"drive_id": "rootfs", "path_on_host": DiskName, "is_root_device": true, "is_read_only": false}},
		{"/vsock", map[string]any{"guest_cid": cfg.GuestCID, "uds_path": VsockSocket}},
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

// Restore starts Firecracker in dir and loads a snapshot into it, running.
// dir must hold its own DiskName: a copy of the disk as it was when the
// snapshot was taken.
func Restore(ctx context.Context, firecracker, dir, snapshot, memory string) (*Machine, error) {
	m, err := spawn(ctx, firecracker, dir)
	if err != nil {
		return nil, err
	}
	err = m.api.put(ctx, "/snapshot/load", map[string]any{
		"snapshot_path": snapshot,
		"mem_backend":   map[string]any{"backend_type": "File", "backend_path": memory},
		"resume_vm":     true,
	})
	if err != nil {
		m.Stop()
		return nil, err
	}
	return m, nil
}

func spawn(ctx context.Context, firecracker, dir string) (*Machine, error) {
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
	cmd := exec.Command(firecracker, "--api-sock", APISocket)
	if nice, err := exec.LookPath("nice"); err == nil {
		cmd = exec.Command(nice, "-n", "19", firecracker, "--api-sock", APISocket)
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
	m := &Machine{Dir: dir, cmd: cmd, api: newAPI(filepath.Join(dir, APISocket)), done: make(chan struct{})}
	go func() {
		m.err = cmd.Wait()
		close(m.done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		probe, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		err := m.api.ready(probe)
		cancel()
		if err == nil {
			return m, nil
		}
		select {
		case <-m.done:
			return nil, fmt.Errorf("microvm: firecracker exited at start: %v; %s", m.err, tailOf(filepath.Join(dir, ConsoleLog)))
		case <-ctx.Done():
			m.Stop()
			return nil, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			m.Stop()
			return nil, fmt.Errorf("microvm: the API did not answer: %v", err)
		}
	}
}

// PID is the Firecracker process's id.
func (m *Machine) PID() int { return m.cmd.Process.Pid }

// Done is closed when the Firecracker process has exited.
func (m *Machine) Done() <-chan struct{} { return m.done }

// Pause stops the guest's vCPUs; Resume starts them again.
func (m *Machine) Pause(ctx context.Context) error {
	return m.api.patch(ctx, "/vm", map[string]any{"state": "Paused"})
}

func (m *Machine) Resume(ctx context.Context) error {
	return m.api.patch(ctx, "/vm", map[string]any{"state": "Resumed"})
}

// Snapshot writes a full snapshot of the paused machine: its state and its
// memory. The disk is not part of it: keep the disk as it is now.
func (m *Machine) Snapshot(ctx context.Context, snapshot, memory string) error {
	return m.api.put(ctx, "/snapshot/create", map[string]any{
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

// Stop kills the Firecracker process and waits for it.
func (m *Machine) Stop() error {
	select {
	case <-m.done:
		return nil
	default:
	}
	syscall.Kill(-m.cmd.Process.Pid, syscall.SIGKILL)
	select {
	case <-m.done:
	case <-time.After(5 * time.Second):
		return errors.New("microvm: firecracker did not exit")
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

func tailOf(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	var lines []string
	s := bufio.NewScanner(f)
	for s.Scan() {
		lines = append(lines, s.Text())
		if len(lines) > 5 {
			lines = lines[1:]
		}
	}
	return strings.Join(lines, " | ")
}
