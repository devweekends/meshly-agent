package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The setup log's marker lines become the window's checklist (decision 0059).
func TestSetupProgressFromTheLog(t *testing.T) {
	log := strings.Join([]string{
		"Setting up this laptop in WSL (Ubuntu)…",
		"::plan install-windows 1000",
		"::step ubuntu start 1000",
		"::step ubuntu done 1000",
		"::step key start 1000",
		"::step key done 2000",
		"::step podman start 2000",
		"[1/4] Installing Podman, the container runtime (first time only, takes a minute)...",
		"",
	}, "\n")
	p := parseProgress(log, 32000)
	if p == nil || p.Plan != "install-windows" || p.Started != 1000 {
		t.Fatalf("plan: %+v", p)
	}
	want := map[string]string{"ubuntu": "done", "key": "done", "podman": "active", "agent": "waiting", "start": "waiting", "connect": "waiting", "ready": "waiting"}
	for _, s := range p.Steps {
		if want[s.ID] != s.State {
			t.Errorf("step %s is %s, want %s", s.ID, s.State, want[s.ID])
		}
	}
	if s := stepState(p, "key"); s.TookMS != 1000 {
		t.Errorf("key took %d ms, want 1000", s.TookMS)
	}
	if s := stepState(p, "podman"); s.Since != 2000 || s.Hint == "" {
		t.Errorf("podman: %+v", s)
	}
	// Ubuntu 3 + key 2 + 30 s of Podman's 90, of 3+2+90+10+5+10+15 = 135.
	if p.Percent != 25 || p.Done || p.Failed {
		t.Errorf("percent %d done %v failed %v, want 25 false false", p.Percent, p.Done, p.Failed)
	}
	// A running step never fills its whole share of the bar.
	if p := parseProgress(log, 10_000_000); p.Percent >= 100*(3+2+90)/135 {
		t.Errorf("a step that runs long filled the bar: %d%%", p.Percent)
	}

	// The installer's trap marks the step it failed in; the error is the
	// last thing the log said, when the marker gives none.
	failed := log + "E: Unable to locate package podman\n::step podman fail 9000\n\nSetup failed: exit status 100\n"
	p = parseProgress(failed, 9500)
	if !p.Failed || p.Done || stepState(p, "podman").State != "failed" || p.Error != "E: Unable to locate package podman" {
		t.Errorf("failed run: %+v", p)
	}
	p = parseProgress(log+"::step podman fail 9000 the disk is full\n", 9500)
	if p.Error != "the disk is full" {
		t.Errorf("error %q, want the marker's", p.Error)
	}
	// logMarker writes a reason the same way: the time first.
	dir := t.TempDir()
	t.Setenv("LOCALAPPDATA", dir)
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	os.MkdirAll(filepath.Dir(setupLogPath()), 0o755)
	beginPlan("start-windows", "")
	logMarker("step", "ubuntu", "start")
	logMarker("step", "ubuntu", "fail Ubuntu (WSL) did not start")
	b, _ := os.ReadFile(setupLogPath())
	p = parseProgress(string(b), nowMS())
	if s := stepState(p, "ubuntu"); s.State != "failed" || p.Error != "Ubuntu (WSL) did not start" || s.TookMS < 0 || s.TookMS > 60_000 {
		t.Errorf("logMarker's failure: %+v %q\n%s", s, p.Error, b)
	}

	// Every step done or skipped: finished at the last one, at 100%.
	var sb strings.Builder
	sb.WriteString("::plan start-windows 1000\n")
	for i, id := range []string{"ubuntu", "update", "start", "connect", "ready"} {
		end := " done "
		if id == "update" {
			end = " skip " // this Meshly's agent was the one installed
		}
		sb.WriteString("::step " + id + " start 1000\n::step " + id + end + []string{"2000", "2500", "3000", "4000", "9000"}[i] + "\n")
	}
	p = parseProgress(sb.String(), 20000)
	if !p.Done || p.Percent != 100 || p.Finished != 9000 {
		t.Errorf("done run: %+v", p)
	}

	// Only the last plan counts; an unknown plan or none is no progress.
	if p := parseProgress(log+"::plan start-windows 50000\n", 50000); p.Plan != "start-windows" || stepState(p, "ubuntu").State != "waiting" {
		t.Errorf("last plan: %+v", p)
	}
	if parseProgress("::plan nonsense 1\n", 2) != nil || parseProgress("Setting up…\n", 2) != nil {
		t.Error("progress from a log without a known plan")
	}
}

func TestTheLogShownHasNoMarkers(t *testing.T) {
	got := withoutMarkers("Setting up…\n::plan install-windows 1\n::step key start 1\n[1/4] Installing Podman...\n")
	if got != "Setting up…\n[1/4] Installing Podman...\n" {
		t.Errorf("got %q", got)
	}
}

// What the agent's Linux has, as nproc and /proc/meminfo say, and the most
// the agent would offer of it (internal/agent/hostreport.go MaxOffer).
func TestMachineForTheChoice(t *testing.T) {
	m := parseMachine("8\nMemTotal:       16303580 kB\n")
	if m == nil || m.CPUMilli != 8000 || m.MemMB != 15921 {
		t.Fatalf("machine: %+v", m)
	}
	if m.MaxCPUMilli != 7200 || m.ReserveMB != 1592 || m.MaxMemMB != 15921-1592 {
		t.Errorf("offer: %+v", m)
	}
	// A small machine keeps at least 512 MB for its owner.
	if m := newMachineView(2000, 4000); m.ReserveMB != 512 || m.MaxMemMB != 3488 {
		t.Errorf("small machine: %+v", m)
	}
	if parseMachine("") != nil || parseMachine("garbage") != nil {
		t.Error("a machine from nothing")
	}
}

// A laptop whose owner paused sharing starts paused and doesn't sync: its
// start ends there, rather than failing to reach Meshly's server.
func TestStartingPausedIsNotAFailure(t *testing.T) {
	status := `{"machine_id": "m-1", "paused": true}`
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(status)) }))
	defer agent.Close()
	t.Setenv("MESHLY_DATA", t.TempDir())
	cfgMu.Lock()
	was := cfg
	cfg.AgentAPI = agent.URL
	cfgMu.Unlock()
	defer func() { cfgMu.Lock(); cfg = was; cfgMu.Unlock() }()
	long := time.Now().Add(-2 * connectTimeout).UnixMilli()
	beginPlan("start-windows", "Starting sharing…\n")
	for _, s := range []string{"ubuntu", "update", "start"} {
		appendLog(fmt.Sprintf("::step %s start %d\n::step %s done %d\n", s, long, s, long))
	}
	read := func() *progressView {
		b, _ := os.ReadFile(setupLogPath())
		return parseProgress(string(b), nowMS())
	}
	checkLive(read())
	if p := read(); !p.Done || p.Failed || stepState(p, "connect").State != "skipped" || stepState(p, "ready").State != "skipped" {
		t.Fatalf("started paused: %+v", p)
	}
	// Not paused, the same start did fail.
	status = `{"machine_id": "m-1"}`
	beginPlan("start-windows", "Starting sharing…\n")
	for _, s := range []string{"ubuntu", "update", "start"} {
		appendLog(fmt.Sprintf("::step %s start %d\n::step %s done %d\n", s, long, s, long))
	}
	checkLive(read())
	if p := read(); !p.Failed {
		t.Fatalf("an agent that never synced: %+v", p)
	}
}
