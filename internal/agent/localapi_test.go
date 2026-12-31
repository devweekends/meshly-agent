package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/devweekends/meshly-agent/internal/labsvm"
	"github.com/devweekends/meshly-agent/internal/microvm"
	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// The owner's choice to share the machine with labs: refused without the lab
// tools, kept in owner.json, and winning over -labs-share after a restart.
func TestLocalLabsChoice(t *testing.T) {
	dir := t.TempDir()
	a := New(Config{StateDir: dir, LabsShare: true})
	a.loadOwner()
	if !a.labsShare.Load() {
		t.Fatal("-labs-share should share from the first start")
	}
	srv := httptest.NewServer(a.localMux())
	defer srv.Close()
	post := func(body string) (int, proto.LocalStatus, string) {
		t.Helper()
		res, err := http.Post(srv.URL+"/local/labs", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var raw json.RawMessage
		json.NewDecoder(res.Body).Decode(&raw)
		var st proto.LocalStatus
		var e struct{ Error string }
		json.Unmarshal(raw, &st)
		json.Unmarshal(raw, &e)
		return res.StatusCode, st, e.Error
	}
	if c, _, msg := post(`{"share": true}`); c != http.StatusConflict || !strings.Contains(msg, "lab tools") && !strings.Contains(msg, "/dev/kvm") {
		t.Fatalf("sharing without the lab tools: %d %q", c, msg)
	}
	if c, _, _ := post(`{}`); c != http.StatusBadRequest {
		t.Fatalf("no choice: %d", c)
	}
	c, st, _ := post(`{"share": false}`)
	if c != http.StatusOK || st.Labs.Share || st.Labs.Possible || st.Labs.Problem == "" {
		t.Fatalf("stop sharing: %d %+v", c, st.Labs)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "owner.json")); err != nil || !strings.Contains(string(b), `"labs_share": false`) {
		t.Fatalf("owner.json: %s %v", b, err)
	}
	again := New(Config{StateDir: dir, LabsShare: true})
	again.loadOwner()
	if again.labsShare.Load() {
		t.Fatal("after a restart, -labs-share won over the owner's choice")
	}

	// While shared, the status lists the sessions kept here by size, and
	// none while paused.
	a.labsShare.Store(true)
	a.desired.Labs = []proto.LabSpec{{ID: "lab_1", Generation: 1, Power: proto.VPSOn, Machines: []proto.LabMachineSpec{
		{Name: "main", MemMB: 512, CPUs: 1}, {Name: "web", MemMB: 256, CPUs: 4}}}}
	ls := a.localStatus()
	if len(ls.Instances) != 1 || ls.Instances[0].Kind != "lab" || ls.Instances[0].MemMB != 768 || ls.Instances[0].CPUMilli != 3000 ||
		ls.Labs.Running != 1 || ls.Labs.MemMB != 768 {
		t.Fatalf("status of a shared machine: %+v %+v", ls.Instances, ls.Labs)
	}
	a.paused.Store(true)
	if ls := a.localStatus(); len(ls.Instances) != 0 || ls.Labs.Running != 0 {
		t.Fatalf("status while paused: %+v %+v", ls.Instances, ls.Labs)
	}
}

// Why a machine can't run labs tells its owner what to do: on a Mac, in the
// Meshly app's Edorax labs card; elsewhere, set the machine up again.
func TestLocalLabsWhyOnAMac(t *testing.T) {
	t.Setenv("MESHLY_HOST_OS", "mac")
	a := &Agent{} // no lab tools
	if ok, why := a.labsPossible(); ok || !strings.HasPrefix(why, "the lab tools") || !strings.Contains(why, "in Meshly's VM: update the Meshly app and press Set up this Mac again") {
		t.Fatalf("a Mac without the lab tools: %v %q", ok, why)
	}
	if why := labsvm.Assess(labsvm.Facts{Mac: true}).Problem; !strings.HasPrefix(why, "/dev/kvm doesn't open here (on a Mac") || !strings.Contains(why, "Lima 1.0 or later") || !strings.Contains(why, "Set up this Mac again") {
		t.Fatalf("a Mac without /dev/kvm: %q", why)
	}
	if runtime.GOOS == "darwin" {
		return // the agent on a Mac itself always says mac
	}
	t.Setenv("MESHLY_HOST_OS", "")
	if _, why := a.labsPossible(); !strings.HasSuffix(why, "aren't installed: the newest Meshly app installs them the next time it starts sharing (on a server, meshly join)") && why != labsVM().Problem {
		t.Fatalf("another machine without the lab tools: %q", why)
	}
}

// The owner guard stops a ready lab session, never one being started, and the
// session stays failed while it is still listed: it is not started again.
func TestLabEvict(t *testing.T) {
	m := &labManager{sessions: map[string]*labSession{}}
	spec := proto.LabSpec{ID: "lab_a", Generation: 2, Power: proto.VPSOn}
	ready := &labSession{spec: spec, vms: map[string]*microvm.Machine{}, report: proto.LabReport{ID: "lab_a", Generation: 2, State: proto.LabReady}}
	busy := &labSession{spec: proto.LabSpec{ID: "lab_b", Generation: 1, Power: proto.VPSOn}, vms: map[string]*microvm.Machine{}, busy: true,
		report: proto.LabReport{ID: "lab_b", Generation: 1, State: proto.LabPreparing}}
	m.sessions["lab_a"], m.sessions["lab_b"] = ready, busy
	if m.evict("lab_b", "x") {
		t.Fatal("a session being started was stopped")
	}
	if !m.evict("lab_a", "its machine's owner needed the memory") {
		t.Fatal("the ready session was not stopped")
	}
	if r := ready.report; r.State != proto.LabFailed || r.Generation != 2 || r.Error != "its machine's owner needed the memory" {
		t.Fatalf("report: %+v", r)
	}
	if m.evict("lab_a", "x") {
		t.Fatal("stopped twice")
	}
	m.reconcile(context.Background(), []proto.LabSpec{spec}, true)
	if ready.report.State != proto.LabFailed || m.sessions["lab_a"] != ready {
		t.Fatalf("a stopped session started again: %+v", ready.report)
	}
	var none *labManager
	if none.evict("lab_a", "x") {
		t.Fatal("no lab manager, nothing to stop")
	}
}

// The installers' lab tools count only when all three are in the state
// folder, and a lab manager sets no disk store up until the owner shares.
func TestInstalledLabTools(t *testing.T) {
	dir := t.TempDir()
	tools := filepath.Join(dir, LabToolsDir)
	os.MkdirAll(tools, 0o755)
	for _, n := range []string{"firecracker", "vmlinux"} {
		os.WriteFile(filepath.Join(tools, n), []byte("x"), 0o755)
	}
	if fc, _, _ := installedLabTools(dir, microvm.Firecracker); fc != "" {
		t.Fatal("found without the guest agent")
	}
	os.WriteFile(filepath.Join(tools, "labguest"), []byte("x"), 0o755)
	fc, kernel, guest := installedLabTools(dir, microvm.Firecracker)
	if fc != filepath.Join(tools, "firecracker") || kernel != filepath.Join(tools, "vmlinux") || guest != filepath.Join(tools, "labguest") {
		t.Fatalf("tools: %q %q %q", fc, kernel, guest)
	}
	m := newLabManager(labTools{Bin: fc, Kernel: kernel, Guest: guest, Jail: true, Jailer: filepath.Join(tools, "jailer")}, "podman", "", LabsVM{}, dir, func() {})
	if m == nil {
		t.Fatal("no lab manager with the tools there")
	}
	if _, err := os.Stat(filepath.Join(dir, "labs")); err == nil {
		t.Fatal("the lab store was set up before anyone shared the machine")
	}
	ok, why, _ := m.hostInfo()
	if ok == (why != "") || (!kvmWorks() && !strings.Contains(why, "/dev/kvm")) {
		t.Fatalf("hostInfo: %v %q", ok, why)
	}
	// Machines run jailed: without the jailer, this machine can't run labs.
	if kvmWorks() && !strings.Contains(why, "jailer") {
		t.Fatalf("no jailer, and the machine runs labs: %v %q", ok, why)
	}
}

// The owner's offer (POST /local/limits) is kept in owner.json and wins over
// the -cpu and -mem flags after a restart; without one, the flags say.
func TestLocalLimitsKept(t *testing.T) {
	dir := t.TempDir()
	a := New(Config{StateDir: dir, CPUMilli: 2000, MemMB: 2048})
	a.loadOwner()
	srv := httptest.NewServer(a.localMux())
	defer srv.Close()
	maxCPU, maxMem := a.host.MaxOffer()
	cpu, mem := min(3000, maxCPU), min(3072, maxMem)
	res, err := http.Post(srv.URL+"/local/limits", "application/json", strings.NewReader(fmt.Sprintf(`{"cpu_milli":%d,"mem_mb":%d}`, cpu, mem)))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK || a.cfg.CPUMilli != cpu || a.cfg.MemMB != mem {
		t.Fatalf("set the offer: %d, now %d mCPU %d MB", res.StatusCode, a.cfg.CPUMilli, a.cfg.MemMB)
	}
	again := New(Config{StateDir: dir, CPUMilli: 2000, MemMB: 2048})
	again.loadOwner()
	if again.cfg.CPUMilli != cpu || again.cfg.MemMB != mem {
		t.Fatalf("after a restart the offer is %d mCPU %d MB, not the owner's %d and %d", again.cfg.CPUMilli, again.cfg.MemMB, cpu, mem)
	}
	fresh := New(Config{StateDir: t.TempDir(), CPUMilli: 2000, MemMB: 2048})
	fresh.loadOwner()
	if fresh.cfg.CPUMilli != 2000 || fresh.cfg.MemMB != 2048 {
		t.Fatalf("with no owner.json the flags should say: %d mCPU %d MB", fresh.cfg.CPUMilli, fresh.cfg.MemMB)
	}
}
