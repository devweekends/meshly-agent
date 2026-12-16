package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// Rescue mode (decision 0037): nothing of its own starts, even with systemd
// in its disk; its machine puts nothing inside it after the start; and its
// container is made again, as usual, when rescue mode ends.
func TestVPSRescueMode(t *testing.T) {
	f := newFakeRT(t)
	m := newTestVPSManager(t, f)
	spec := proto.VPSSpec{ID: "v-1", Name: "box", Image: "docker.io/library/ubuntu:24.04", CPUMilli: 500, MemMB: 512,
		Power: proto.VPSOn, Generation: 1, Rescue: true, Startup: "npm start"}
	d := systemdDisk(t, m, "v-1")
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	calls := f.calls()
	for _, want := range []string{"--label fyp.vpsboot=rescue", "--init", `/bin/sh -c echo "rescue boot`, "start fyp-vps-v-1",
		"-v " + m.metaDir("v-1") + ":/run/meshly:ro"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("no %q in\n%s", want, calls)
		}
	}
	for _, not := range []string{"--systemd", "/etc/rc.local", "/etc/meshly/run-startup"} {
		if strings.Contains(calls, not) {
			t.Fatalf("%q in a rescue VPS's create:\n%s", not, calls)
		}
	}
	f.hasBoot("m-1", "v-1", "running", proto.BootRescue)
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	if r, _ := reportOf(m.reports([]proto.VPSSpec{spec}, nil), "v-1"); r.Boot != proto.BootRescue {
		t.Fatalf("report: %+v", r)
	}

	// Rescue mode ends: stopped, its container made again (with systemd: its
	// disk has it), started.
	f.clear()
	spec.Rescue = false
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	calls = f.calls()
	at := 0
	for _, want := range []string{"stop -t 30 fyp-vps-v-1", "rm -f -i -t 5 fyp-vps-v-1", "--label fyp.vpsboot=systemd",
		"--rootfs " + d.mnt + ":idmap /usr/lib/systemd/systemd", "start fyp-vps-v-1"} {
		i := strings.Index(calls[at:], want)
		if i < 0 {
			t.Fatalf("no %q (in this order) in\n%s", want, calls)
		}
		at += i
	}

	// In rescue mode nothing goes inside it after a start.
	r := newFakeRT(t)
	os.WriteFile(r.bin, []byte(recordingRT), 0o755)
	m2 := newTestVPSManager(t, r)
	m2.bootSteps = true
	m2.afterStart(spec, proto.BootRescue)
	if strings.Contains(r.calls(), "exec") {
		t.Fatalf("something went inside a rescue VPS:\n%s", r.calls())
	}
}

// A paused machine makes a container again without starting it.
func TestVPSRemakePaused(t *testing.T) {
	f := newFakeRT(t)
	m := newTestVPSManager(t, f)
	spec := proto.VPSSpec{ID: "v-1", Name: "box", Image: "docker.io/library/ubuntu:24.04", CPUMilli: 500, MemMB: 512,
		Power: proto.VPSOn, Generation: 1, Rescue: true}
	readyDisk(t, m, "v-1")
	f.hasBoot("m-1", "v-1", "running", proto.BootBasic)
	m.reconcile([]proto.VPSSpec{spec}, nil, true, true, false)
	settle(t, m)
	calls := f.calls()
	if !strings.Contains(calls, "rm -f -i -t 5 fyp-vps-v-1") || strings.Contains(calls, "create --name") {
		t.Fatalf("remade while paused:\n%s", calls)
	}
}

// The metadata file: what the control plane sends, written when it changes,
// in a folder the container mounts read-only.
func TestVPSMetadataFile(t *testing.T) {
	f := newFakeRT(t)
	m := newTestVPSManager(t, f)
	spec := proto.VPSSpec{ID: "v-1", Name: "box", Power: proto.VPSOff, Generation: 1,
		Metadata: []byte(`{"id":"v-1","name":"box","links":[]}`)}
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	p := filepath.Join(m.metaDir("v-1"), "metadata.json")
	b, err := os.ReadFile(p)
	if err != nil || string(b) != `{"id":"v-1","name":"box","links":[]}`+"\n" {
		t.Fatalf("metadata file: %q %v", b, err)
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o644 {
		t.Fatalf("its mode: %v", st.Mode())
	}
	// Unchanged: left alone (a mode changed by hand stays).
	os.Chmod(p, 0o600)
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o600 {
		t.Fatal("rewritten although unchanged")
	}
	spec.Metadata = []byte(`{"id":"v-1","name":"box","links":[{"port":80,"url":"https://80-box.example/"}]}`)
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	if b, _ := os.ReadFile(p); !strings.Contains(string(b), `"port":80`) {
		t.Fatalf("not rewritten: %s", b)
	}
	if _, err := os.Stat(p + ".new"); err == nil {
		t.Fatal("a half-written file was left behind")
	}
}

// The setup script goes in with the startup command; its state is read from
// what the VPS answers, reported, and asked again while it waits or runs.
func TestVPSSetupScript(t *testing.T) {
	f := newFakeRT(t)
	os.WriteFile(f.bin, []byte(recordingRT), 0o755)
	m := newTestVPSManager(t, f)
	m.bootSteps = true
	spec := proto.VPSSpec{ID: "v-1", Name: "box", Power: proto.VPSOn, Generation: 1, Setup: "apt-get install -y nginx\r\n"}
	os.WriteFile(filepath.Join(f.dir, "execOut"), []byte("setup-state running\n"), 0o644)
	if err := m.configureVPS(spec, proto.BootSystemd); err != nil {
		t.Fatal(err)
	}
	if c := f.calls(); !strings.Contains(c, " systemd "+b64("apt-get install -y nginx\n")+" "+b64(setupUnit)+" "+b64(runSetup)) {
		t.Fatalf("the setup script isn't sent as its file:\n%s", c)
	}
	if si := m.setup["v-1"]; si.state != proto.SetupRunning {
		t.Fatalf("setup state: %+v", si)
	}

	// While it runs, it is asked again (not sooner than setupRecheck).
	f.hasBoot("m-1", "v-1", "running", proto.BootSystemd)
	f.clear()
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	if strings.Contains(f.calls(), "exec") {
		t.Fatalf("asked again at once:\n%s", f.calls())
	}
	m.mu.Lock()
	si := m.setup["v-1"]
	si.checkedAt = si.checkedAt.Add(-setupRecheck)
	m.setup["v-1"] = si
	m.mu.Unlock()
	os.WriteFile(filepath.Join(f.dir, "execOut"), []byte("setup-state done 3\n"), 0o644)
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	if c := f.calls(); !strings.Contains(c, "exec fyp-vps-v-1 /bin/sh -c setup()") {
		t.Fatalf("not asked again:\n%s", c)
	}
	if r, _ := reportOf(m.reports([]proto.VPSSpec{spec}, nil), "v-1"); r.Setup != proto.SetupFailed || r.SetupExit != 3 {
		t.Fatalf("report after it failed: %+v", r)
	}

	// A new script is put in place while it runs.
	f.clear()
	spec.Setup = "echo again"
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	if c := f.calls(); !strings.Contains(c, b64("echo again\n")) {
		t.Fatalf("a changed script wasn't put in place:\n%s", c)
	}
}

// A new size (decision 0038) goes to its container in place, once; after an
// agent restart the size is applied once more; a runtime that can't change it
// in place makes the container again.
func TestVPSResize(t *testing.T) {
	f := newFakeRT(t)
	m := newTestVPSManager(t, f)
	spec := proto.VPSSpec{ID: "v-1", Name: "box", Image: "docker.io/library/ubuntu:24.04", CPUMilli: 500, MemMB: 512,
		Power: proto.VPSOn, Generation: 1}
	readyDisk(t, m, "v-1")
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	f.hasBoot("m-1", "v-1", "running", proto.BootBasic)
	f.clear()
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	if strings.Contains(f.calls(), "update") {
		t.Fatalf("resized although made with its size:\n%s", f.calls())
	}
	spec.CPUMilli, spec.MemMB = 1500, 2048
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	if c := f.calls(); !strings.Contains(c, "update --no-healthcheck --cpus 1.500 --memory 2048m --memory-swap 2048m fyp-vps-v-1") || strings.Contains(c, "stop") {
		t.Fatalf("resize:\n%s", c)
	}
	f.clear()
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	if strings.Contains(f.calls(), "update") {
		t.Fatalf("resized twice:\n%s", f.calls())
	}
	// A new agent applies it once more.
	m2 := newTestVPSManager(t, f)
	m2.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m2)
	if !strings.Contains(f.calls(), "update --no-healthcheck --cpus 1.500") {
		t.Fatalf("not applied after a restart:\n%s", f.calls())
	}
	// A runtime that doesn't know --no-healthcheck takes the update without it.
	o := newFakeRT(t)
	os.WriteFile(o.bin, []byte(strings.Replace(recordingRT, "  container) exit 125 ;;",
		"  container) exit 125 ;;\n  update) case \"$2\" in --no-healthcheck) echo 'Error: unknown flag: --no-healthcheck'; exit 125 ;; esac ;;", 1)), 0o755)
	m4 := newTestVPSManager(t, o)
	if err := m4.resize(spec, true); err != nil {
		t.Fatal(err)
	}
	if c := o.calls(); !strings.Contains(c, "update --cpus 1.500 --memory 2048m") || strings.Contains(c, "stop") {
		t.Fatalf("an older runtime:\n%s", c)
	}

	// A runtime without update: the container is made again with the size.
	r := newFakeRT(t)
	os.WriteFile(r.bin, []byte(strings.Replace(recordingRT, "  container) exit 125 ;;", "  container) exit 125 ;;\n  update) exit 125 ;;", 1)), 0o755)
	m3 := newTestVPSManager(t, r)
	readyDisk(t, m3, "v-1")
	r.hasBoot("m-1", "v-1", "running", proto.BootBasic)
	if err := m3.resize(spec, true); err != nil {
		t.Fatal(err)
	}
	if c := r.calls(); !strings.Contains(c, "stop -t 30 fyp-vps-v-1") || !strings.Contains(c, "--cpus 1.500 --memory 2048m") {
		t.Fatalf("remade with its size:\n%s", c)
	}
}

func TestParseSetup(t *testing.T) {
	for out, want := range map[string]setupInfo{
		"failed-unit x\nsetup-state done 0\n": {state: proto.SetupDone},
		"setup-state done 127":                {state: proto.SetupFailed, exit: 127},
		"setup-state waiting":                 {state: proto.SetupWaiting},
		"setup-state running":                 {state: proto.SetupRunning},
		"setup-state none":                    {},
	} {
		got, ok := parseSetup(out)
		if !ok || got.state != want.state || got.exit != want.exit {
			t.Errorf("parseSetup(%q) = %+v %v, want %+v", out, got, ok, want)
		}
	}
	if _, ok := parseSetup("something else"); ok {
		t.Error("read a state from nothing")
	}
	if setupFile("  \r\n ") != "" || setupFile("#!/usr/bin/env python3\r\nprint(1)") != "#!/usr/bin/env python3\nprint(1)\n" {
		t.Error("setupFile")
	}
}
