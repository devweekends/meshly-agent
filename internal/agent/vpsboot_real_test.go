//go:build linux

package agent

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"fyp/internal/proto"
	"fyp/internal/vpsdisk"
)

// TestVPSGuardReal runs a real VPS behind the guardrails (vpsguard.go): from
// inside, DNS and the internet answer; this machine, cloud metadata and mail
// on port 25 never do (dropped: the attempt times out). Needs what
// TestVPSBootReal needs, and nftables.
func TestVPSGuardReal(t *testing.T) {
	if os.Getenv("MESHLY_VPS_REAL") == "" || os.Geteuid() != 0 {
		t.Skip("set MESHLY_VPS_REAL=1, as root with Podman and nftables")
	}
	if _, err := exec.LookPath("nft"); err != nil {
		t.Skip("no nft")
	}
	b := make([]byte, 4)
	rand.Read(b)
	tag := hex.EncodeToString(b)
	m := newVPSManager("podman", "m-guardtest-"+tag, t.TempDir(), 1, nil)
	m.store = &vpsdisk.Store{Dir: t.TempDir()}
	m.reserveMB = 0
	m.mountDisk = func(img, mnt string) error { return os.MkdirAll(mnt, 0o700) }
	m.unmountDisk = func(string) error { return nil }
	m.prepSystemd, m.bootSteps = false, false
	spec := proto.VPSSpec{ID: "v-gt" + tag, Name: "guardtest", Image: "docker.io/library/ubuntu:24.04", CPUMilli: 500, MemMB: 512,
		Power: proto.VPSOn, Generation: 1}
	d, _ := m.disk(spec.ID)
	os.MkdirAll(d.dir, 0o700)
	os.WriteFile(d.img, nil, 0o600)
	os.MkdirAll(d.mnt, 0o755)
	t.Cleanup(func() {
		for i := 0; i < 600; i++ {
			m.mu.Lock()
			n := len(m.busy)
			m.mu.Unlock()
			if n == 0 {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		exec.Command("podman", "rm", "-f", "-t", "0", vpsContainer(spec.ID)).Run()
		exec.Command("podman", "network", "rm", vpsNetwork(spec.ID)).Run()
		exec.Command("nft", "delete", "table", "inet", guardTable(m.machine)).Run()
		os.RemoveAll(d.mnt)
	})
	if err := m.seed(spec, d); err != nil {
		t.Fatalf("seed: %v", err)
	}
	os.WriteFile(d.ready, []byte("test\n"), 0o600)
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	for i := 0; i < 1200; i++ {
		m.mu.Lock()
		n := len(m.busy)
		m.mu.Unlock()
		if n == 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if e := m.errs[spec.ID]; e != "" || m.guardErr != "" {
		t.Fatalf("create: %q, guardrails: %q", e, m.guardErr)
	}
	if out, err := exec.Command("nft", "list", "table", "inet", guardTable(m.machine)).CombinedOutput(); err != nil ||
		!strings.Contains(string(out), m.bridges[spec.ID]) {
		t.Fatalf("its bridge %q isn't in the table: %v\n%s", m.bridges[spec.ID], err, out)
	}
	// try runs bash's /dev/tcp from inside the VPS: 0 connected, 124 timed out (dropped).
	try := func(host, port string, secs int) string {
		out, _ := exec.Command("podman", "exec", vpsContainer(spec.ID), "bash", "-c",
			fmt.Sprintf("timeout %d bash -c 'exec 3<>/dev/tcp/%s/%s' 2>/dev/null; echo $?", secs, host, port)).CombinedOutput()
		return strings.TrimSpace(string(out))
	}
	if out, err := exec.Command("podman", "exec", vpsContainer(spec.ID), "getent", "hosts", "example.com").CombinedOutput(); err != nil {
		t.Fatalf("DNS from inside: %v %s", err, out)
	}
	if got := try("1.1.1.1", "443", 10); got != "0" {
		t.Fatalf("the internet from inside: %s", got)
	}
	hostIP, _ := exec.Command("sh", "-c", `ip -4 route get 1.1.1.1 | sed -n 's/.* src \([0-9.]*\).*/\1/p'`).Output()
	if ip := strings.TrimSpace(string(hostIP)); ip != "" {
		if got := try(ip, "22", 4); got != "124" {
			t.Fatalf("this machine (%s) from inside: %s, want dropped (124)", ip, got)
		}
	}
	if got := try("169.254.169.254", "80", 4); got != "124" {
		t.Fatalf("cloud metadata from inside: %s, want dropped (124)", got)
	}
	if got := try("smtp.gmail.com", "25", 6); got != "124" {
		t.Fatalf("mail on port 25 from inside: %s, want dropped (124)", got)
	}
}

// TestVPSPortsReal reaches a port inside a real VPS (decision 0036): a
// program there that listens on localhost only answers through the VPS's own
// namespace, its report lists the port, and a port that only the machine
// listens on is never reached.
func TestVPSPortsReal(t *testing.T) {
	if os.Getenv("MESHLY_VPS_REAL") == "" || os.Geteuid() != 0 {
		t.Skip("set MESHLY_VPS_REAL=1, as root with Podman")
	}
	b := make([]byte, 4)
	rand.Read(b)
	tag := hex.EncodeToString(b)
	m := newVPSManager("podman", "m-porttest-"+tag, t.TempDir(), 1, nil)
	m.store = &vpsdisk.Store{Dir: t.TempDir()}
	m.reserveMB = 0
	m.mountDisk = func(img, mnt string) error { return os.MkdirAll(mnt, 0o700) }
	m.unmountDisk = func(string) error { return nil }
	m.prepSystemd, m.bootSteps = false, false
	m.nft = "true"
	spec := proto.VPSSpec{ID: "v-pt" + tag, Name: "porttest", Image: "docker.io/library/ubuntu:24.04", CPUMilli: 500, MemMB: 512,
		Power: proto.VPSOn, Generation: 1}
	d, _ := m.disk(spec.ID)
	os.MkdirAll(d.dir, 0o700)
	os.WriteFile(d.img, nil, 0o600)
	os.MkdirAll(d.mnt, 0o755)
	t.Cleanup(func() {
		for i := 0; i < 600; i++ {
			m.mu.Lock()
			n := len(m.busy)
			m.mu.Unlock()
			if n == 0 {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		exec.Command("podman", "rm", "-f", "-t", "0", vpsContainer(spec.ID)).Run()
		exec.Command("podman", "network", "rm", vpsNetwork(spec.ID)).Run()
		os.RemoveAll(d.mnt)
	})
	if err := m.seed(spec, d); err != nil {
		t.Fatalf("seed: %v", err)
	}
	os.WriteFile(d.ready, []byte("test\n"), 0o600)
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	for i := 0; i < 1200; i++ {
		m.mu.Lock()
		n := len(m.busy)
		m.mu.Unlock()
		if n == 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if e := m.errs[spec.ID]; e != "" {
		t.Fatalf("create: %s", e)
	}
	// A web server inside, on localhost only (perl is in every Ubuntu).
	serve := `perl -MIO::Socket::INET -e '$s=IO::Socket::INET->new(LocalAddr=>"127.0.0.1",LocalPort=>8000,Listen=>5,ReuseAddr=>1) or die $!;` +
		`while($c=$s->accept){$c->print("HTTP/1.1 200 OK\r\nContent-Length: 5\r\nConnection: close\r\n\r\nhello");close $c}'`
	if out, err := exec.Command("podman", "exec", "-d", vpsContainer(spec.ID), "sh", "-c", serve).CombinedOutput(); err != nil {
		t.Fatalf("server inside: %v %s", err, out)
	}
	ns, err := m.netns(spec.ID)
	if err != nil {
		t.Fatal(err)
	}
	var c net.Conn
	for i := 0; i < 50; i++ {
		if c, err = dialPort(ns, 8000); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("port 8000 inside: %v", err)
	}
	c.Write([]byte("GET / HTTP/1.0\r\n\r\n"))
	body, _ := io.ReadAll(c)
	c.Close()
	if !strings.HasSuffix(string(body), "hello") {
		t.Fatalf("answer: %q", body)
	}
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false) // lists it running, as the agent does every 3 s
	if ps := m.listenings([]proto.VPSSpec{spec})[spec.ID]; len(ps) != 1 || ps[0].Port != 8000 || !ps[0].Loopback {
		m.mu.Lock()
		box, pid := m.have[spec.ID], m.pids[spec.ID]
		m.mu.Unlock()
		lp, lerr := listening(pid.pid)
		t.Logf("box %+v, pid %+v, listening(%d) = %v %v", box, pid, pid.pid, lp, lerr)
		t.Fatalf("listening: %+v", ps)
	}
	// A port only the machine listens on is not inside the VPS.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if c, err := dialPort(ns, ln.Addr().(*net.TCPAddr).Port); err == nil {
		c.Close()
		t.Fatal("a port of the machine's own was reached through the VPS")
	}
}

// TestVPSBootReal boots real VPSs with Podman (decision 0035): one whose disk
// gets systemd from Ubuntu's own mirror, one without. Each disk is a folder
// here, not an image: what is tested is how it boots. It needs root, Podman,
// the ubuntu:24.04 image's mirror and MESHLY_VPS_REAL=1; it takes minutes.
func TestVPSBootReal(t *testing.T) {
	if os.Getenv("MESHLY_VPS_REAL") == "" || os.Geteuid() != 0 {
		t.Skip("set MESHLY_VPS_REAL=1, as root with Podman, to boot real VPSs")
	}
	if _, err := exec.LookPath("podman"); err != nil {
		t.Skip("no podman")
	}
	b := make([]byte, 4)
	rand.Read(b)
	tag := hex.EncodeToString(b)
	m := newVPSManager("podman", "m-boottest-"+tag, t.TempDir(), 1, nil)
	m.store = &vpsdisk.Store{Dir: t.TempDir()}
	m.reserveMB = 0
	m.mountDisk = func(img, mnt string) error { return os.MkdirAll(mnt, 0o700) }
	m.unmountDisk = func(string) error { return nil }
	m.prepSystemd = false // done by hand below, to time it
	if !m.systemdHost {
		t.Skip("this machine can't start a VPS with systemd (cgroup v1?)")
	}
	exe := func(id string, args ...string) string {
		out, _ := exec.Command("podman", append([]string{"exec", vpsContainer(id)}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(out))
	}
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for i := 0; i < 120; i++ {
			if ok() {
				return
			}
			time.Sleep(time.Second)
		}
		t.Fatalf("waited 2 minutes for %s", what)
	}
	// settleReal waits for the manager's steps, as settle does, long enough for real Podman.
	settleReal := func() {
		t.Helper()
		for i := 0; i < 1200; i++ {
			m.mu.Lock()
			n := len(m.busy)
			m.mu.Unlock()
			if n == 0 {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatal("VPS steps didn't finish in 2 minutes")
	}
	newDisk := func(spec proto.VPSSpec, systemd bool) vpsDisk {
		t.Helper()
		d, _ := m.disk(spec.ID)
		os.MkdirAll(d.dir, 0o700)
		os.WriteFile(d.img, nil, 0o600)
		os.MkdirAll(d.mnt, 0o755)
		t.Cleanup(func() {
			for i := 0; i < 600; i++ { // a step still running would make the container after this
				m.mu.Lock()
				n := len(m.busy)
				m.mu.Unlock()
				if n == 0 {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			exec.Command("podman", "rm", "-f", "-t", "0", vpsContainer(spec.ID)).Run()
			exec.Command("podman", "rm", "-f", "fyp-vpsprep-"+spec.ID).Run()
			exec.Command("podman", "network", "rm", vpsNetwork(spec.ID)).Run()
			os.RemoveAll(d.mnt)
		})
		if err := m.seed(spec, d); err != nil {
			t.Fatalf("seed: %v", err)
		}
		if systemd {
			start := time.Now()
			if err := m.installSystemdInto(spec, d); err != nil {
				t.Fatalf("installing systemd: %v", err)
			}
			t.Logf("systemd installed in %s", time.Since(start).Round(time.Second))
		}
		os.WriteFile(d.ready, []byte("test\n"), 0o600)
		return d
	}

	// With systemd: it is the first program, and the startup command runs as a service.
	sd := proto.VPSSpec{ID: "v-bt" + tag, Name: "boottest", Image: "docker.io/library/ubuntu:24.04", CPUMilli: 1000, MemMB: 512,
		Power: proto.VPSOn, Generation: 1, Startup: "exec sleep 100001"}
	newDisk(sd, true)
	m.reconcile([]proto.VPSSpec{sd}, nil, true, false, false)
	settleReal()
	if e := m.errs[sd.ID]; e != "" {
		t.Fatalf("create: %s", e)
	}
	if got := exe(sd.ID, "cat", "/proc/1/comm"); got != "systemd" {
		t.Fatalf("first program: %q", got)
	}
	waitFor("the startup service", func() bool { return exe(sd.ID, "systemctl", "is-active", "meshly-startup") == "active" })
	if pid := exe(sd.ID, "systemctl", "show", "-p", "MainPID", "--value", "meshly-startup"); !strings.Contains(exe(sd.ID, "cat", "/proc/"+pid+"/cmdline"), "100001") {
		t.Fatal("the startup service doesn't run the startup command")
	}
	hostBoot, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if got := exe(sd.ID, "cat", "/proc/sys/kernel/random/boot_id"); got == strings.TrimSpace(string(hostBoot)) || len(got) != 36 {
		t.Fatalf("boot id %q is the machine's", got)
	}
	t.Logf("is-system-running: %s; failed: %v", exe(sd.ID, "systemctl", "is-system-running"), m.failedUnits[sd.ID])
	if got := exe(sd.ID, "sh", "-c", "su -s /bin/sh nobody -c 'id -u'"); got != "65534" {
		t.Logf("su as another user: %q", got)
	}

	// A reboot: it comes back by itself, as a new boot of its journal.
	sd.Restart = 1
	m.reconcile([]proto.VPSSpec{sd}, nil, true, false, false)
	settleReal()
	waitFor("the startup service after a reboot", func() bool { return exe(sd.ID, "systemctl", "is-active", "meshly-startup") == "active" })
	waitFor("the last boot in its journal", func() bool {
		return exe(sd.ID, "sh", "-c", "journalctl -b -1 -n 1 -q --no-pager >/dev/null 2>&1 && echo yes") == "yes"
	})

	// The command changes while it runs: the new one runs instead.
	sd.Startup = "exec sleep 100002"
	m.reconcile([]proto.VPSSpec{sd}, nil, true, false, false)
	settleReal()
	waitFor("the new startup command", func() bool {
		pid := exe(sd.ID, "systemctl", "show", "-p", "MainPID", "--value", "meshly-startup")
		return strings.Contains(exe(sd.ID, "cat", "/proc/"+pid+"/cmdline"), "100002")
	})

	// Without systemd: Meshly's own init keeps the command running.
	basic := proto.VPSSpec{ID: "v-bb" + tag, Name: "boottest-basic", Image: "docker.io/library/ubuntu:24.04", CPUMilli: 500, MemMB: 512,
		Power: proto.VPSOn, Generation: 1, Startup: "exec sleep 100003"}
	newDisk(basic, false)
	m.reconcile([]proto.VPSSpec{sd, basic}, nil, true, false, false)
	settleReal()
	if e := m.errs[basic.ID]; e != "" {
		t.Fatalf("create basic: %s", e)
	}
	waitFor("the basic VPS's startup loop", func() bool {
		return strings.Contains(exe(basic.ID, "sh", "-c", `for p in /proc/[0-9]*; do tr '\0' ' ' < $p/cmdline 2>/dev/null; echo; done`), "sleep 100003")
	})
	// A reboot brings it back through Meshly's init.
	basic.Restart = 1
	m.reconcile([]proto.VPSSpec{sd, basic}, nil, true, false, false)
	settleReal()
	waitFor("the basic VPS's command after a reboot", func() bool {
		return strings.Contains(exe(basic.ID, "sh", "-c", `for p in /proc/[0-9]*; do tr '\0' ' ' < $p/cmdline 2>/dev/null; echo; done`), "sleep 100003")
	})
	if got := exe(basic.ID, "cat", "/var/log/meshly-boot.log"); strings.Count(got, "boot ") < 2 {
		t.Fatalf("Meshly's init didn't log two boots: %q", got)
	}
}
