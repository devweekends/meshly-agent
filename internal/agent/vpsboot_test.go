package agent

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// systemdDisk makes a ready disk for VPS id whose files include systemd, as
// a disk made with it (or turned on) has.
func systemdDisk(t *testing.T, m *vpsManager, id string) vpsDisk {
	t.Helper()
	d := readyDisk(t, m, id)
	p := filepath.Join(d.mnt, "usr/lib/systemd/systemd")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("systemd"), 0o755); err != nil {
		t.Fatal(err)
	}
	return d
}

// hasBoot lists one VPS container in `ps`, made for placement 1, booting boot.
func (f *fakeRT) hasBoot(machine, id, state, boot string) {
	b, _ := json.Marshal([]map[string]any{{"Names": []string{vpsContainer(id)}, "State": state,
		"Labels": map[string]string{vpsLabel: id, vpsMachineLabel: machine, vpsGenLabel: "1", vpsBootLabel: boot}}})
	os.WriteFile(filepath.Join(f.dir, "ps.json"), b, 0o644)
	os.WriteFile(filepath.Join(f.dir, "boot"), []byte(boot+"\n"), 0o644)
}

// A disk with systemd on a machine that can: systemd is the container's
// first program, with a sized /tmp, the journal on the disk and a boot id of
// its own; no catatonit and no "no new privileges".
func TestVPSBootsWithSystemd(t *testing.T) {
	f := newFakeRT(t)
	m := newTestVPSManager(t, f)
	spec := proto.VPSSpec{ID: "v-1", Name: "box", Image: "docker.io/library/ubuntu:24.04", CPUMilli: 500, MemMB: 512,
		Power: proto.VPSOn, Generation: 1}
	d := systemdDisk(t, m, "v-1")
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	calls := f.calls()
	for _, want := range []string{"--label fyp.vpsboot=systemd", "--systemd=always", "-e container=podman",
		"--tmpfs /tmp:rw,nosuid,nodev,mode=1777,size=128m",
		"-v " + m.bootIDPath("v-1") + ":/proc/sys/kernel/random/boot_id:ro",
		"-v " + filepath.Join(d.mnt, "var/log/journal") + ":/var/log/journal",
		"--rootfs " + d.mnt + ":idmap /usr/lib/systemd/systemd", "start fyp-vps-v-1"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("no %q in\n%s", want, calls)
		}
	}
	for _, not := range []string{"--init", "no-new-privileges", "/bin/sh -c"} {
		if strings.Contains(calls, not) {
			t.Fatalf("%q in a systemd VPS's create:\n%s", not, calls)
		}
	}
	if b, err := os.ReadFile(m.bootIDPath("v-1")); err != nil || len(strings.TrimSpace(string(b))) != 36 {
		t.Fatalf("boot id: %q %v", b, err)
	}
	f.hasBoot("m-1", "v-1", "running", proto.BootSystemd)
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	if r, _ := reportOf(m.reports([]proto.VPSSpec{spec}, nil), "v-1"); r.Boot != proto.BootSystemd || r.Note != "" {
		t.Fatalf("report: %+v", r)
	}
}

// Without systemd in its disk, or on a machine that can't start one with it,
// a VPS boots basic: Meshly's own init under catatonit, and its report says
// why when its disk has systemd.
func TestVPSBootsBasic(t *testing.T) {
	f := newFakeRT(t)
	m := newTestVPSManager(t, f)
	spec := proto.VPSSpec{ID: "v-1", Name: "box", Image: "docker.io/library/ubuntu:24.04", CPUMilli: 500, MemMB: 512,
		Power: proto.VPSOn, Generation: 1}
	readyDisk(t, m, "v-1")
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	calls := f.calls()
	for _, want := range []string{"--label fyp.vpsboot=basic", "--init", "/bin/sh -c log=/var/log/meshly-boot.log", "/etc/meshly/run-startup"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("no %q in\n%s", want, calls)
		}
	}
	if strings.Contains(calls, "--systemd") || strings.Contains(calls, "no-new-privileges") {
		t.Fatalf("a basic VPS's create:\n%s", calls)
	}
	if r, _ := reportOf(m.reports([]proto.VPSSpec{spec}, nil), "v-1"); r.Note != "" {
		t.Fatalf("a note without a reason: %q", r.Note)
	}

	// Its disk has systemd, but this machine can't start one with it.
	f2 := newFakeRT(t)
	m2 := newTestVPSManager(t, f2)
	m2.systemdHost = false
	systemdDisk(t, m2, "v-1")
	m2.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m2)
	if c := f2.calls(); strings.Contains(c, "--systemd") || !strings.Contains(c, "--label fyp.vpsboot=basic") {
		t.Fatalf("a machine without systemd support:\n%s", c)
	}
	if r, _ := reportOf(m2.reports([]proto.VPSSpec{spec}, nil), "v-1"); !strings.Contains(r.Note, "can't start a VPS with it") {
		t.Fatalf("no note on why it boots basic: %+v", r)
	}
}

// systemd goes into a disk in a one-off container on the VPS's own network,
// with its user namespace; an install that leaves no systemd is a failure.
func TestVPSInstallSystemd(t *testing.T) {
	f := newFakeRT(t)
	m := newTestVPSManager(t, f)
	spec := proto.VPSSpec{ID: "v-1", Name: "box", Power: proto.VPSOn, Generation: 1}
	d := readyDisk(t, m, "v-1")
	if err := m.installSystemdInto(spec, d); err == nil || !strings.Contains(err.Error(), "isn't where it should be") {
		t.Fatalf("an install that left no systemd: %v", err)
	}
	os.WriteFile(filepath.Join(f.dir, "prepTouch"), []byte(filepath.Join(d.mnt, "usr/lib/systemd/systemd")), 0o644)
	f.clear()
	if err := m.installSystemdInto(spec, d); err != nil {
		t.Fatal(err)
	}
	calls := f.calls()
	for _, want := range []string{"rm -f fyp-vpsprep-v-1", "run --rm --name fyp-vpsprep-v-1", "--network fyp-vpsnet-v-1",
		"--userns=auto:size=65536 --rootfs " + d.mnt + ":idmap /bin/sh -c",
		"apt-get install -y -qq --no-install-recommends systemd systemd-sysv dbus libpam-systemd cron"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("no %q in\n%s", want, calls)
		}
	}
	if diskSystemd(d.mnt) == "" {
		t.Fatal("the stand-in install didn't leave systemd in the disk")
	}
}

// Its owner turns systemd on: it stops, systemd is installed into its disk,
// its container is made again with systemd first, and it starts. Once per
// request; one asked before the agent started isn't repeated.
func TestVPSTurnOnSystemd(t *testing.T) {
	f := newFakeRT(t)
	m := newTestVPSManager(t, f)
	spec := proto.VPSSpec{ID: "v-1", Name: "box", Image: "docker.io/library/ubuntu:24.04", CPUMilli: 500, MemMB: 512,
		Power: proto.VPSOn, Generation: 1, Systemd: 3}
	d := readyDisk(t, m, "v-1")
	f.hasBoot("m-1", "v-1", "running", proto.BootBasic)
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	if strings.Contains(f.calls(), "fyp-vpsprep") {
		t.Fatal("a request from before the agent started was carried out")
	}

	f.clear()
	os.WriteFile(filepath.Join(f.dir, "prepTouch"), []byte(filepath.Join(d.mnt, "usr/lib/systemd/systemd")), 0o644)
	spec.Systemd = 4
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	calls := f.calls()
	order := []string{"stop -t 30 fyp-vps-v-1", "run --rm --name fyp-vpsprep-v-1", "rm -f -i -t 5 fyp-vps-v-1",
		"--label fyp.vpsboot=systemd", "start fyp-vps-v-1"}
	at := 0
	for _, want := range order {
		i := strings.Index(calls[at:], want)
		if i < 0 {
			t.Fatalf("no %q (in this order) in\n%s", want, calls)
		}
		at += i + len(want)
	}
	f.clear()
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	if strings.Contains(f.calls(), "fyp-vpsprep") {
		t.Fatal("turned on twice for one request")
	}

	// It can't be installed: it runs as before, and its report says why.
	f2 := newFakeRT(t)
	m2 := newTestVPSManager(t, f2)
	readyDisk(t, m2, "v-1")
	f2.hasBoot("m-1", "v-1", "running", proto.BootBasic)
	spec.Systemd = 0
	m2.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m2)
	f2.clear()
	spec.Systemd = 1
	m2.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m2)
	if c := f2.calls(); strings.Contains(c, "create --name fyp-vps-v-1") || !strings.Contains(c, "start fyp-vps-v-1") {
		t.Fatalf("not back as it was:\n%s", c)
	}
	if r, _ := reportOf(m2.reports([]proto.VPSSpec{spec}, nil), "v-1"); !strings.Contains(r.Note, "systemd couldn't be installed") || r.State == proto.VPSFailed {
		t.Fatalf("report: %+v", r)
	}
}

// recordingRT is a stand-in runtime that records calls and runs nothing: exec
// prints the lines in the file execOut. For the steps inside a VPS, which the
// usual stand-in would run on this machine.
const recordingRT = `#!/bin/bash
D=$(dirname "$0")
printf '%s\n' "$*" >> "$D/calls"
case "$1" in
  ps) cat "$D/ps.json" 2>/dev/null || echo "[]" ;;
  exec) cat "$D/execOut" 2>/dev/null ;;
  container) exit 125 ;;
esac
exit 0
`

// After a start, and whenever its startup command changes while it runs, the
// command goes into the VPS (encoded, with the unit and the helper), the mode
// with it; systemd's failed services are read from the answer.
func TestVPSStartupCommand(t *testing.T) {
	f := newFakeRT(t)
	os.WriteFile(f.bin, []byte(recordingRT), 0o755)
	m := newTestVPSManager(t, f)
	m.bootSteps = true
	spec := proto.VPSSpec{ID: "v-1", Name: "box", Power: proto.VPSOn, Generation: 1, Startup: "cd /root/app && npm start"}
	os.WriteFile(filepath.Join(f.dir, "execOut"), []byte("failed-unit nginx.service\nfailed-unit foo.service\n"), 0o644)
	if err := m.configureVPS(spec, proto.BootSystemd); err != nil {
		t.Fatal(err)
	}
	calls := f.calls()
	// The mode, then the setup script's file (none: an empty argument), unit and helper.
	if !strings.Contains(calls, "exec fyp-vps-v-1 /bin/sh -c") || !strings.Contains(calls, " systemd  "+b64(setupUnit)+" "+b64(runSetup)) {
		t.Fatalf("exec:\n%s", calls)
	}
	file := base64.StdEncoding.EncodeToString([]byte(startupFile(spec.Startup)))
	if !strings.Contains(calls, " "+file+" ") || !strings.Contains(startupFile(spec.Startup), "\ncd /root/app && npm start\n") {
		t.Fatalf("the command isn't sent as its file:\n%s", calls)
	}
	if got := m.failedUnits["v-1"]; strings.Join(got, ",") != "nginx.service,foo.service" {
		t.Fatalf("failed units: %v", got)
	}

	// Running, and its command unchanged since it was put in place: nothing.
	// Changed: put in place again (basic here, from its label).
	f.hasBoot("m-1", "v-1", "running", proto.BootBasic)
	f.clear()
	os.Remove(filepath.Join(f.dir, "execOut"))
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	if strings.Contains(f.calls(), "exec") {
		t.Fatalf("put in place again although unchanged:\n%s", f.calls())
	}
	spec.Startup = ""
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	calls = f.calls()
	if !strings.Contains(calls, "exec fyp-vps-v-1 /bin/sh -c") || !strings.Contains(calls, " basic  "+b64(setupUnit)) {
		t.Fatalf("a changed command wasn't put in place:\n%s", calls)
	}
	if len(m.failedUnits["v-1"]) != 0 {
		t.Fatalf("failed units outlived a check that found none: %v", m.failedUnits["v-1"])
	}
	if startupFile("  ") != "" {
		t.Fatal("a blank command makes a file")
	}
}

func TestTmpSize(t *testing.T) {
	for mem, want := range map[int]int{128: 64, 512: 128, 2048: 512, 8192: 1024} {
		if got := tmpSize(mem); got != want {
			t.Errorf("tmpSize(%d) = %d, want %d", mem, got, want)
		}
	}
}

// What the runtime says when it can't give a VPS user ids of its own (incident
// 2026-12-11), and what it says about everything else.
func TestUsernsRefused(t *testing.T) {
	root := "/var/lib/meshly-server/vps-root/v-1"
	for out, want := range map[string]bool{
		`Error: cannot find mappings for user containers: no subuid ranges found for user "containers"`:                    true,
		`Error: unable to start container "7c97": creating /etc/mtab symlink: value too large for defined data type`:       true,
		"Error: unable to start container \"39886c\": crun: open `" + root + "`: Permission denied: OCI permission denied": true,
		"Error: crun: open `/some/other/path`: Permission denied: OCI permission denied":                                   false,
		"Error: crun: something the runtime refused":                                                                       false,
	} {
		if got := usernsRefused(out, root); got != want {
			t.Errorf("usernsRefused(%q) = %v, want %v", out, got, want)
		}
	}
}

// passable lets others pass through folders (0711 at least), keeping what
// else they allowed, and makes missing ones.
func TestPassable(t *testing.T) {
	dir := t.TempDir()
	priv, open, missing := filepath.Join(dir, "priv"), filepath.Join(dir, "open"), filepath.Join(dir, "new")
	os.Mkdir(priv, 0o700)
	os.Mkdir(open, 0o755)
	os.Chmod(open, 0o755)
	if err := passable(priv, open, missing); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]os.FileMode{priv: 0o711, open: 0o755, missing: 0o711} {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if got := st.Mode().Perm(); got != want && runtime.GOOS != "windows" {
			t.Errorf("%s: %o, want %o", filepath.Base(p), got, want)
		}
	}
}

// A runtime that takes a VPS's user namespace at create but refuses it at
// start, as Podman did on 2026-12-11 (its disk lacked /etc/mtab, or its
// mount point was out of reach): the VPS is made again without one, and
// runs. Its disk was readied for one first: /etc/mtab, passable folders.
func TestVPSUsernsRefusedAtStart(t *testing.T) {
	for _, msg := range []string{
		`Error: unable to start container "7c97": creating /etc/mtab symlink: value too large for defined data type`,
		"Error: unable to start container \"39886c\": crun: open `MNT`: Permission denied: OCI permission denied",
	} {
		f := newFakeRT(t)
		m := newTestVPSManager(t, f)
		os.Chmod(m.stateDir, 0o700) // as the agent makes it
		spec := proto.VPSSpec{ID: "v-1", Name: "box", Image: "docker.io/library/ubuntu:24.04", CPUMilli: 500, MemMB: 512,
			Power: proto.VPSOn, Generation: 1}
		d := readyDisk(t, m, "v-1")
		os.MkdirAll(filepath.Join(d.mnt, "etc"), 0o755)
		f.failStartUserns(strings.ReplaceAll(msg, "MNT", d.mnt))
		m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
		settle(t, m)
		calls := f.calls()
		if e := m.errs["v-1"]; e != "" || !m.noUserns {
			t.Fatalf("%s\nerror %q, without user namespaces %v\n%s", msg, e, m.noUserns, calls)
		}
		if strings.Count(calls, "create --name fyp-vps-v-1") != 2 || strings.Count(calls, "--userns") != 1 ||
			strings.Count(calls, "start fyp-vps-v-1") != 2 || !strings.Contains(calls, "rm -f fyp-vps-v-1") {
			t.Fatalf("%s\nnot made again without a user namespace:\n%s", msg, calls)
		}
		if runtime.GOOS == "linux" {
			if l, err := os.Readlink(filepath.Join(d.mnt, "etc/mtab")); err != nil || l != "../proc/self/mounts" {
				t.Fatalf("/etc/mtab: %q %v", l, err)
			}
			for _, p := range []string{m.stateDir, filepath.Dir(d.mnt)} {
				if st, _ := os.Stat(p); st == nil || st.Mode().Perm()&0o011 != 0o011 {
					t.Fatalf("%s can't be passed through", p)
				}
			}
			if st, _ := os.Stat(m.dir); st == nil || st.Mode().Perm() != 0o700 {
				t.Fatalf("the VPSs' folder isn't private: %v", st)
			}
		}
	}
}

// A stopped container an older agent made with a user namespace, which the
// runtime refuses at start, is made again without one: its VPS doesn't stay
// Failed (incident 2026-12-11).
func TestVPSUsernsRefusedMadeEarlier(t *testing.T) {
	f := newFakeRT(t)
	m := newTestVPSManager(t, f)
	spec := proto.VPSSpec{ID: "v-1", Name: "box", Image: "docker.io/library/ubuntu:24.04", CPUMilli: 500, MemMB: 512,
		Power: proto.VPSOn, Generation: 1}
	readyDisk(t, m, "v-1")
	f.has("m-1", map[string]string{"v-1": "exited"})
	os.WriteFile(filepath.Join(f.dir, "lastCreate"), []byte("create --name fyp-vps-v-1 --userns=auto:size=65536\n"), 0o644)
	f.failStartUserns(`Error: unable to start container "7c97": creating /etc/mtab symlink: value too large for defined data type`)
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	calls := f.calls()
	if e := m.errs["v-1"]; e != "" || !m.noUserns {
		t.Fatalf("error %q, without user namespaces %v\n%s", e, m.noUserns, calls)
	}
	if strings.Count(calls, "start fyp-vps-v-1") != 2 || !strings.Contains(calls, "rm -f fyp-vps-v-1") ||
		strings.Count(calls, "create --name fyp-vps-v-1") != 1 || strings.Contains(calls, "--userns") {
		t.Fatalf("not made again without a user namespace:\n%s", calls)
	}
}
