package agent

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
	wire "github.com/devweekends/meshly-control-plane/pkg/tunnel"
	"github.com/devweekends/meshly-control-plane/pkg/vpsdisk"
)

// fakeVPSRuntime is a stand-in for podman: it records every call in calls, prints
// ps.json for `ps`, fails `create` with failCreate's text while that file holds
// a word found in the call, runs `exec`'s command on this machine, and answers
// `container inspect` with the file inspect (no such container without it), or
// with the file boot when asked for the boot label. `run` (installing systemd
// into a disk) makes the file named in prepTouch, when there is one. `ps`
// waits while the file psHang is there, as Podman did behind a container
// whose disk nobody served.
const fakeVPSRuntime = `#!/bin/bash
D=$(dirname "$0")
echo "$*" >> "$D/calls"
case "$1" in
  ps) while [ -f "$D/psHang" ]; do sleep 0.05; done; cat "$D/ps.json" 2>/dev/null || echo "[]" ;;
  container)
    if [ "$2" = inspect ]; then
      case "$*" in *fyp.vpsboot*) cat "$D/boot" 2>/dev/null || exit 125 ;; *) cat "$D/inspect" 2>/dev/null || exit 125 ;; esac
    fi ;;
  run)
    if [ -f "$D/prepTouch" ]; then f=$(cat "$D/prepTouch"); mkdir -p "$(dirname "$f")" && touch "$f"; fi ;;
  create)
    echo "$*" > "$D/lastCreate"
    if [ -f "$D/failCreate" ]; then
      w=$(head -1 "$D/failCreate"); msg=$(tail -1 "$D/failCreate")
      case "$*" in *"$w"*) echo "$msg"; exit 125 ;; esac
    fi ;;
  start)
    if [ -f "$D/failStartUserns" ] && grep -q -- --userns "$D/lastCreate" 2>/dev/null; then
      cat "$D/failStartUserns"; exit 125
    fi ;;
  exec)
    shift
    while [ $# -gt 0 ] && [ "$1" != "/bin/sh" ]; do
      case "$1" in -e) export "$2"; shift ;; --user) shift ;; esac
      shift
    done
    # As podman 5.7 does: once the program ends, wait for stdin to close too.
    if [ -f "$D/holdStdin" ]; then "$@"; c=$?; cat >/dev/null 2>&1; exit $c; fi
    exec "$@" ;;
  network) [ "$2" = inspect ] && exit 1 ;;
esac
exit 0
`

type fakeRT struct {
	t   *testing.T
	dir string
	bin string
}

func newFakeRT(t *testing.T) *fakeRT {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "podman")
	if err := os.WriteFile(bin, []byte(fakeVPSRuntime), 0o755); err != nil {
		t.Fatal(err)
	}
	return &fakeRT{t: t, dir: dir, bin: bin}
}

func (f *fakeRT) calls() string {
	b, _ := os.ReadFile(filepath.Join(f.dir, "calls"))
	return string(b)
}

func (f *fakeRT) clear() { os.Remove(filepath.Join(f.dir, "calls")) }

// has puts VPS containers in what `ps` lists: id -> state.
func (f *fakeRT) has(machine string, boxes map[string]string) {
	var out []map[string]any
	for id, state := range boxes {
		out = append(out, map[string]any{"Names": []string{vpsContainer(id)}, "State": state,
			"Labels": map[string]string{vpsLabel: id, vpsMachineLabel: machine, vpsGenLabel: "1"}})
	}
	b, _ := json.Marshal(out)
	os.WriteFile(filepath.Join(f.dir, "ps.json"), b, 0o644)
}

func (f *fakeRT) failCreate(word, msg string) {
	os.WriteFile(filepath.Join(f.dir, "failCreate"), []byte(word+"\n"+msg+"\n"), 0o644)
}

// failStartUserns fails `start` with msg while the last container made had a
// user namespace, as Podman does when it can't give the disk to one.
func (f *fakeRT) failStartUserns(msg string) {
	os.WriteFile(filepath.Join(f.dir, "failStartUserns"), []byte(msg+"\n"), 0o644)
}

// settle waits for the VPS manager's background steps to finish.
func settle(t *testing.T, m *vpsManager) {
	t.Helper()
	for i := 0; i < 500; i++ {
		m.mu.Lock()
		n := len(m.busy)
		m.mu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("VPS steps never finished")
}

func reportOf(rs []proto.VPSReport, id string) (proto.VPSReport, bool) {
	for _, r := range rs {
		if r.ID == id {
			return r, true
		}
	}
	return proto.VPSReport{}, false
}

// newTestVPSManager is a VPS manager on the stand-in runtime, with a store
// folder and mounts that only make the folder: the real disk code is tested
// in vpsdisk, and with copies in copies_test.go.
func newTestVPSManager(t *testing.T, f *fakeRT) *vpsManager {
	m := newVPSManager(f.bin, "m-1", t.TempDir(), 1, nil)
	m.store = &vpsdisk.Store{Dir: t.TempDir()}
	m.reserveMB = 0 // a test folder's disk may be small: set-aside disks stay until a test says
	// No systemd installs into test disks, and no steps inside the VPS: the
	// stand-in runtime runs exec's commands on this machine (vpsboot_test.go
	// tests both on their own).
	m.systemdHost, m.prepSystemd, m.bootSteps = true, false, false
	m.nft = "true"       // no guardrails written on this machine (vpsguard_test.go checks them)
	m.growDisks = false  // its disks are folders (vpsgrow_test.go grows real ones)
	m.checkDisks = false // nor are they filesystems to check (fscheck_test.go checks real ones)
	m.trim = func(string) error { return nil }
	m.mountDisk = func(img, mnt string) error { return os.MkdirAll(mnt, 0o700) }
	m.unmountDisk = func(string) error { return nil }
	return m
}

// readyDisk gives a VPS a made disk, as makeDisk leaves it.
func readyDisk(t *testing.T, m *vpsManager, id string) vpsDisk {
	t.Helper()
	d, _ := m.disk(id)
	os.MkdirAll(d.dir, 0o700)
	os.WriteFile(d.img, nil, 0o600)
	os.WriteFile(d.ready, []byte("test\n"), 0o600)
	return d
}

// The rules that keep a VPS's disk: made and started when listed, stopped (never
// removed) when no longer listed, removed only from vps_remove, and nothing at
// all from a desired state that is not fresh; paused while the control plane
// can't be reached.
func TestVPSManagerKeepsDisks(t *testing.T) {
	f := newFakeRT(t)
	m := newTestVPSManager(t, f)
	spec := proto.VPSSpec{ID: "v-1", Name: "box", Image: "docker.io/library/ubuntu:24.04", Tier: proto.VPSTierContainer,
		CPUMilli: 500, MemMB: 512, Power: proto.VPSOn, Generation: 1}
	d := readyDisk(t, m, "v-1")

	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	calls := f.calls()
	for _, want := range []string{"create --name fyp-vps-v-1 --hostname box", "--memory 512m --memory-swap 512m", "--cpus 0.500",
		"--label fyp.vpsmachine=m-1", "--network fyp-vpsnet-v-1", "--userns=auto:size=65536", "--init",
		"--rootfs " + d.mnt + ":idmap /bin/sh -c", "start fyp-vps-v-1"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("create: no %q in\n%s", want, calls)
		}
	}
	if strings.Contains(calls, "fyp.machine=") {
		t.Fatal("a VPS container carries the app label: the app reconciler would remove it")
	}
	if _, err := os.Stat(m.keyPath("v-1")); err != nil {
		t.Fatalf("no host key made: %v", err)
	}

	f.has("m-1", map[string]string{"v-1": "running"})
	f.clear()
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	if r, _ := reportOf(m.reports([]proto.VPSSpec{spec}, nil), "v-1"); r.State != proto.VPSRunning || !strings.HasPrefix(r.HostKey, "ssh-ed25519 ") {
		t.Fatalf("report: %+v", r)
	}
	// No word from the control plane: paused, then going on when it answers.
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, true)
	settle(t, m)
	f.has("m-1", map[string]string{"v-1": "paused"})
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	if c := f.calls(); !strings.Contains(c, "pause fyp-vps-v-1") || !strings.Contains(c, "unpause fyp-vps-v-1") || strings.Contains(c, "stop -t") {
		t.Fatalf("fenced:\n%s", c)
	}
	if r, _ := reportOf(m.reports([]proto.VPSSpec{spec}, nil), "v-1"); r.State != proto.VPSRunning {
		t.Fatalf("a paused VPS reported %+v", r)
	}
	f.has("m-1", map[string]string{"v-1": "running"})
	f.clear()
	// A desired state read back after a restart (not fresh) and empty: nothing happens.
	m.reconcile(nil, nil, false, false, false)
	settle(t, m)
	if c := f.calls(); strings.Contains(c, "stop -t") || strings.Contains(c, "rm -f") {
		t.Fatalf("a stale desired state touched the VPS:\n%s", c)
	}
	// Fresh, and no longer listed: stopped, never removed.
	m.reconcile(nil, nil, true, false, false)
	settle(t, m)
	if c := f.calls(); !strings.Contains(c, "stop -t 30 fyp-vps-v-1") || strings.Contains(c, "rm -f") || !exists(d.img) {
		t.Fatalf("an unlisted VPS:\n%s", c)
	}
	// A reboot asked: once.
	f.has("m-1", map[string]string{"v-1": "running"})
	f.clear()
	spec.Restart = 1
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	// A reboot is a stop and a start (a start puts in place what a boot needs).
	if c := f.calls(); strings.Count(c, "stop -t 30 fyp-vps-v-1") != 1 || strings.Count(c, "start fyp-vps-v-1") != 1 {
		t.Fatalf("reboot:\n%s", c)
	}
	// The owner paused sharing: stopped, kept.
	f.clear()
	m.reconcile([]proto.VPSSpec{spec}, nil, true, true, false)
	settle(t, m)
	if c := f.calls(); !strings.Contains(c, "stop -t 30 fyp-vps-v-1") || strings.Contains(c, "rm -f") {
		t.Fatalf("paused:\n%s", c)
	}
	// vps_remove: removed, disk, network and host key included; then reported removed.
	f.clear()
	m.reconcile(nil, []string{"v-1"}, true, false, false)
	settle(t, m)
	if c := f.calls(); !strings.Contains(c, "rm -f -v -t 5 fyp-vps-v-1") || !strings.Contains(c, "network rm fyp-vpsnet-v-1") {
		t.Fatalf("remove:\n%s", c)
	}
	if _, err := os.Stat(m.keyPath("v-1")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the host key outlived its VPS")
	}
	if exists(d.dir) {
		t.Fatal("the disk outlived its VPS")
	}
	f.has("m-1", nil)
	m.reconcile(nil, []string{"v-1"}, true, false, false)
	if r, ok := reportOf(m.reports(nil, []string{"v-1"}), "v-1"); !ok || r.State != proto.VPSRemoved {
		t.Fatalf("removed report: %+v %v", r, ok)
	}
}

// Hosts without user namespaces for containers, or without an init, still get
// VPSs: the option is dropped and remembered. Any other failure is reported,
// and tried again only after a while, or at once when its owner asks.
func TestVPSManagerCreateFallbacks(t *testing.T) {
	f := newFakeRT(t)
	m := newTestVPSManager(t, f)
	spec := proto.VPSSpec{ID: "v-2", Name: "box2", Image: "docker.io/library/debian:12", CPUMilli: 500, MemMB: 512,
		Power: proto.VPSOn, Generation: 1}
	readyDisk(t, m, "v-2")
	f.failCreate("--userns", "Error: cannot find mappings for user containers: no subuid ranges found for user \"containers\"")
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	// One refused try with a user namespace (and an idmapped root), then one without.
	if c := f.calls(); !m.noUserns || !strings.Contains(c, "start fyp-vps-v-2") || strings.Count(c, "--userns") != 1 || strings.Count(c, ":idmap") != 1 {
		t.Fatalf("userns fallback: %v\n%s", m.noUserns, c)
	}

	f.clear()
	f.failCreate("v-3", "Error: crun: something the runtime refused")
	bad := spec
	bad.ID, bad.Name = "v-3", "box3"
	readyDisk(t, m, "v-3")
	m.reconcile([]proto.VPSSpec{bad}, nil, true, false, false)
	settle(t, m)
	m.noteFailPower([]proto.VPSSpec{bad})
	if r, _ := reportOf(m.reports([]proto.VPSSpec{bad}, nil), "v-3"); r.State != proto.VPSFailed || !strings.Contains(r.Error, "runtime refused") {
		t.Fatalf("failed report: %+v", r)
	}
	f.clear()
	m.reconcile([]proto.VPSSpec{bad}, nil, true, false, false)
	settle(t, m)
	if strings.Contains(f.calls(), "create") {
		t.Fatal("tried again at once, without being asked")
	}
	bad.Restart = 1 // its owner pressed Start
	m.reconcile([]proto.VPSSpec{bad}, nil, true, false, false)
	settle(t, m)
	if !strings.Contains(f.calls(), "create") {
		t.Fatal("not tried again when its owner asked")
	}
}

// tcpPair is two ends of a loopback TCP connection.
func tcpPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, _ := ln.Accept()
		accepted <- c
	}()
	c2, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c1 := <-accepted
	t.Cleanup(func() { c1.Close(); c2.Close() })
	return c1, c2
}

func testAgent(t *testing.T, f *fakeRT, spec proto.VPSSpec) *Agent {
	a := New(Config{StateDir: t.TempDir(), RuntimeBin: f.bin})
	a.desired.VPS = []proto.VPSSpec{spec}
	a.vps = newTestVPSManager(t, f)
	return a
}

// The agent's SSH server lets in the owner's keys only, runs commands in the
// VPS with their exit status, and gives a shell a terminal.
func TestVPSSSHServer(t *testing.T) {
	f := newFakeRT(t)
	_, userKey, _ := ed25519.GenerateKey(rand.Reader)
	userSigner, _ := ssh.NewSignerFromKey(userKey)
	spec := proto.VPSSpec{ID: "v-1", Name: "box", Power: proto.VPSOn,
		Keys: []string{strings.TrimSpace(string(ssh.MarshalAuthorizedKey(userSigner.PublicKey())))}}
	a := testAgent(t, f, spec)
	host, err := a.vps.signer(spec)
	if err != nil {
		t.Fatal(err)
	}
	dial := func(signer ssh.Signer) (*ssh.Client, error) {
		c1, c2 := tcpPair(t) // not net.Pipe: both SSH ends write their version first, and a pipe has no buffer
		go a.serveSSH(c1, spec, host)
		conn, chans, reqs, err := ssh.NewClientConn(c2, "box.meshly", &ssh.ClientConfig{User: "root",
			Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyCallback: ssh.FixedHostKey(host.PublicKey()), Timeout: 5 * time.Second})
		if err != nil {
			return nil, err
		}
		return ssh.NewClient(conn, chans, reqs), nil
	}

	_, otherKey, _ := ed25519.GenerateKey(rand.Reader)
	other, _ := ssh.NewSignerFromKey(otherKey)
	if _, err := dial(other); err == nil || !strings.Contains(err.Error(), "unable to authenticate") {
		t.Fatalf("a key that isn't the owner's: %v", err)
	}

	cl, err := dial(userSigner)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	sess, _ := cl.NewSession()
	out, err := sess.CombinedOutput("echo hello from $MESHLY_SESSION_TEST${MESHLY_SESSION:+a session}")
	if err != nil || strings.TrimSpace(string(out)) != "hello from a session" {
		t.Fatalf("exec: %v %q", err, out)
	}
	sess, _ = cl.NewSession()
	var ee *ssh.ExitError
	if err := sess.Run("exit 3"); !errors.As(err, &ee) || ee.ExitStatus() != 3 {
		t.Fatalf("exit status: %v", err)
	}
	// A shell on a terminal.
	sess, _ = cl.NewSession()
	if err := sess.RequestPty("xterm", 24, 80, ssh.TerminalModes{}); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	sess.Stdout = &buf
	in, _ := sess.StdinPipe()
	if err := sess.Shell(); err != nil {
		t.Fatal(err)
	}
	in.Write([]byte("echo tty-$((40+2)) $(tty | cut -c1-8)\nexit\n"))
	done := make(chan error, 1)
	go func() { done <- sess.Wait() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the shell never ended")
	}
	if !strings.Contains(buf.String(), "tty-42 /dev/pts") {
		t.Fatalf("shell output: %q", buf.String())
	}
	// ssh -L reaches only the VPS's own loopback (vpsports.go): anywhere else
	// is refused outright; here the stand-in VPS doesn't run, so loopback fails too.
	if _, err := cl.Dial("tcp", "10.1.2.3:80"); err == nil || !strings.Contains(err.Error(), "only ports on the VPS's own loopback") {
		t.Fatalf("forwarding to another address: %v", err)
	}
	if _, err := cl.Dial("tcp", "127.0.0.1:22"); err == nil {
		t.Fatal("forwarded into a VPS that doesn't run")
	}
}

// podman exec returns only once its stdin closes, even after the program
// ended, and SSH clients and browsers keep stdin open: a session still ends
// when its program does (sessions.go, vpsWrapper).
func TestVPSSessionsEndWhileInputStaysOpen(t *testing.T) {
	f := newFakeRT(t)
	os.WriteFile(filepath.Join(f.dir, "holdStdin"), nil, 0o644)
	_, userKey, _ := ed25519.GenerateKey(rand.Reader)
	userSigner, _ := ssh.NewSignerFromKey(userKey)
	spec := proto.VPSSpec{ID: "v-1", Name: "box", Power: proto.VPSOn,
		Keys: []string{strings.TrimSpace(string(ssh.MarshalAuthorizedKey(userSigner.PublicKey())))}}
	a := testAgent(t, f, spec)
	host, _ := a.vps.signer(spec)
	c1, c2 := tcpPair(t)
	go a.serveSSH(c1, spec, host)
	conn, chans, reqs, err := ssh.NewClientConn(c2, "box.meshly", &ssh.ClientConfig{User: "root",
		Auth: []ssh.AuthMethod{ssh.PublicKeys(userSigner)}, HostKeyCallback: ssh.FixedHostKey(host.PublicKey())})
	if err != nil {
		t.Fatal(err)
	}
	cl := ssh.NewClient(conn, chans, reqs)
	defer cl.Close()

	within := func(what string, d time.Duration, f func() error) {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- f() }()
		select {
		case err := <-done:
			var ee *ssh.ExitError
			if err != nil && !(errors.As(err, &ee) && ee.ExitStatus() == 4) {
				t.Fatalf("%s: %v", what, err)
			}
		case <-time.After(d):
			t.Fatalf("%s: still going after %s, its input open", what, d)
		}
	}
	sess, _ := cl.NewSession()
	sess.StdinPipe() // held open, as by an ssh started from a terminal
	var out bytes.Buffer
	sess.Stdout = &out
	within("a command", 5*time.Second, func() error { return sess.Run("echo done; exit 4") })
	if strings.TrimSpace(out.String()) != "done" {
		t.Fatalf("output %q", out.String())
	}

	sess, _ = cl.NewSession()
	sess.RequestPty("xterm", 24, 80, ssh.TerminalModes{})
	in, _ := sess.StdinPipe()
	sess.Stdout = &out
	sess.Shell()
	in.Write([]byte("exit 4\n"))
	within("a shell on a terminal", 5*time.Second, sess.Wait)

	// The dashboard's terminal: its exit frame comes though the browser stays.
	p1, p2 := tcpPair(t)
	go a.servePTY(p1, spec, proto.TunnelOpen{Op: proto.TunnelPTY, VPS: "v-1"})
	wire.WriteFrame(p2, proto.TermData, []byte("exit 9\n"))
	p2.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		typ, p, err := wire.ReadFrame(p2)
		if err != nil {
			t.Fatalf("terminal: no exit frame: %v", err)
		}
		if typ == proto.TermExit {
			if !strings.Contains(string(p), `"code":9`) {
				t.Fatalf("exit frame %s", p)
			}
			break
		}
	}
}

// The dashboard's terminal: typing goes to a shell on a terminal, its output
// comes back as frames, and its end is reported with the exit code.
func TestVPSTerminal(t *testing.T) {
	f := newFakeRT(t)
	spec := proto.VPSSpec{ID: "v-1", Name: "box", Power: proto.VPSOn}
	a := testAgent(t, f, spec)
	c1, c2 := net.Pipe()
	go a.servePTY(c1, spec, proto.TunnelOpen{Op: proto.TunnelPTY, VPS: "v-1", Cols: 100, Rows: 30})
	frames := make(chan [2][]byte, 100)
	go func() {
		for {
			typ, p, err := wire.ReadFrame(c2)
			if err != nil {
				close(frames)
				return
			}
			frames <- [2][]byte{{typ}, p}
		}
	}()
	wire.WriteFrame(c2, proto.TermData, []byte("stty size; echo pty-$((2+3))\n"))
	var out strings.Builder
	deadline := time.After(10 * time.Second)
	for !strings.Contains(out.String(), "pty-5") {
		select {
		case fr := <-frames:
			out.Write(fr[1])
		case <-deadline:
			t.Fatalf("no output: %q", out.String())
		}
	}
	if !strings.Contains(out.String(), "30 100") {
		t.Fatalf("the terminal's size: %q", out.String())
	}
	wire.WriteFrame(c2, proto.TermResize, []byte(`{"cols":120,"rows":40}`))
	wire.WriteFrame(c2, proto.TermData, []byte("stty size; exit 7\n"))
	for {
		select {
		case fr, ok := <-frames:
			if !ok {
				t.Fatalf("closed without an exit frame: %q", out.String())
			}
			if fr[0][0] == proto.TermExit {
				var e struct{ Code int }
				json.Unmarshal(fr[1], &e)
				if e.Code != 7 || !strings.Contains(out.String(), "40 120") {
					t.Fatalf("exit %d, output %q", e.Code, out.String())
				}
				return
			}
			out.Write(fr[1])
		case <-deadline:
			t.Fatalf("no exit: %q", out.String())
		}
	}
}

// A VPS with copies has the same host key on every machine that keeps it, so
// ssh doesn't warn after it moves; one without copies gets a key of its own.
func TestVPSHostKeyFollowsCopies(t *testing.T) {
	key := make([]byte, 32)
	rand.Read(key)
	spec := proto.VPSSpec{ID: "v-1", CopyKey: base64.StdEncoding.EncodeToString(key)}
	pub := func(s proto.VPSSpec) string {
		sg, err := newVPSManager("podman", "m", t.TempDir(), 1, nil).signer(s)
		if err != nil {
			t.Fatal(err)
		}
		return string(ssh.MarshalAuthorizedKey(sg.PublicKey()))
	}
	if a, b := pub(spec), pub(spec); a != b {
		t.Fatalf("two machines made different host keys for one VPS: %s %s", a, b)
	}
	other := spec
	other.ID = "v-2"
	if pub(spec) == pub(other) {
		t.Fatal("two VPSs with the same copy key share a host key")
	}
	plain := proto.VPSSpec{ID: "v-1"}
	if pub(plain) == pub(plain) {
		t.Fatal("a VPS without copies got the same random key twice")
	}
}
