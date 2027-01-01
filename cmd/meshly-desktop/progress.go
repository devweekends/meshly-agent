package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Setting up and starting sharing show their steps as they go (decision 0059):
// a checklist with an overall bar, not a spinner. The steps of a run are a
// plan. Its progress lives in the setup log as marker lines, written by the app
// (setup_windows.go, setup_darwin.go) and by install-agent.sh, which the person
// doesn't see in the log:
//
//	::plan install-windows 1767000000000
//	::step podman start 1767000001000
//	::step podman done 1767000090000
//
// The last two steps are checked here, not run: the agent synced with
// Meshly's server (connect), and the server counts this laptop as usable
// (ready). They are written to the log once they pass, or fail.

type stepDef struct {
	ID, Label string
	Hint      string // under the step while it runs: how long it usually takes
	Weight    int    // seconds it usually takes, for the overall bar
}

var (
	stepConnect = stepDef{"connect", "Connect to Meshly", "", 10}
	stepReady   = stepDef{"ready", "Ready for apps", "Meshly's server checks this laptop and lists it", 15}
	stepStart   = stepDef{"start", "Start the agent", "", 5}
	stepPodman  = stepDef{"podman", "Install Podman, the container runtime", "Usually 1 to 3 minutes the first time", 90}
	stepAgent   = stepDef{"agent", "Install the Meshly agent", "", 10}
	stepKey     = stepDef{"key", "Link this laptop to your account", "", 2}
	// stepUpdate brings the installed agent up to the one this Meshly carries
	// (refresh-agent.sh): skipped when they're the same.
	stepUpdate = stepDef{"update", "Update the agent", "Only when this Meshly brings a newer one", 5}
)

var plans = map[string][]stepDef{
	"install-windows": {{"ubuntu", "Check Ubuntu (WSL)", "", 3}, stepKey, stepPodman, stepAgent, stepStart, stepConnect, stepReady},
	"install-mac": {stepKey, {"lima", "Get Lima and Meshly's Linux VM", "About 1 GB the first time, a few minutes", 240},
		{"vm", "Start Meshly's Linux VM", "", 30}, {"download", "Download the agent", "", 15}, stepPodman, stepAgent, stepStart, stepConnect, stepReady},
	"start-windows": {{"ubuntu", "Start Ubuntu (WSL)", "", 5}, stepUpdate, stepStart, stepConnect, stepReady},
	"start-mac":     {{"vm", "Start Meshly's Linux VM", "Up to a minute", 30}, stepUpdate, stepStart, stepConnect, stepReady},
}

// How long the checked steps may take before they count as failed.
const (
	connectTimeout = 2 * time.Minute
	readyTimeout   = 3 * time.Minute
)

type stepView struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Hint   string `json:"hint,omitempty"`
	State  string `json:"state"`           // waiting, active, done, skipped or failed
	Since  int64  `json:"since,omitempty"` // started, unix ms
	TookMS int64  `json:"took_ms,omitempty"`
}

type progressView struct {
	Plan     string     `json:"plan"`
	Started  int64      `json:"started"`
	Steps    []stepView `json:"steps"`
	Percent  int        `json:"percent"`
	Done     bool       `json:"done"`
	Failed   bool       `json:"failed"`
	Error    string     `json:"error,omitempty"` // what went wrong, in the log's words
	Finished int64      `json:"finished,omitempty"`
}

func nowMS() int64 { return time.Now().UnixMilli() }

// logMarker appends a marker line to the setup log.
//
// state may carry a reason after its first word ("fail Ubuntu did not
// start"): the time goes between them, where parseProgress reads it, as the
// install script's own markers have it ("::step podman fail 1700000000000").
func logMarker(kind, id, state string) {
	line := "::" + kind + " " + id
	word, why, _ := strings.Cut(state, " ")
	if word != "" {
		line += " " + word
	}
	line += " " + strconv.FormatInt(nowMS(), 10)
	if why != "" {
		line += " " + why
	}
	appendLog(line + "\n")
}

func appendLog(s string) {
	f, err := os.OpenFile(setupLogPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	f.WriteString(s)
	f.Close()
}

// beginPlan starts a run's log: a new plan writes over the last run's.
func beginPlan(plan, first string) {
	os.WriteFile(setupLogPath(), []byte(first), 0o644)
	logMarker("plan", plan, "")
}

// withoutMarkers is the log as the person reads it.
func withoutMarkers(log string) string {
	var b strings.Builder
	for _, l := range strings.SplitAfter(log, "\n") {
		if !strings.HasPrefix(l, "::") {
			b.WriteString(l)
		}
	}
	return b.String()
}

// parseProgress reads the last plan in the log, as of now.
func parseProgress(log string, now int64) *progressView {
	lines := strings.Split(log, "\n")
	start := -1
	for i, l := range lines {
		if strings.HasPrefix(l, "::plan ") {
			start = i
		}
	}
	if start < 0 {
		return nil
	}
	f := strings.Fields(lines[start])
	if len(f) < 3 || plans[f[1]] == nil {
		return nil
	}
	p := &progressView{Plan: f[1]}
	p.Started, _ = strconv.ParseInt(f[2], 10, 64)
	defs := plans[p.Plan]
	byID := map[string]*stepView{}
	for _, d := range defs {
		p.Steps = append(p.Steps, stepView{ID: d.ID, Label: d.Label, Hint: d.Hint, State: "waiting"})
	}
	for i := range p.Steps {
		byID[p.Steps[i].ID] = &p.Steps[i]
	}
	var lastHuman string
	for _, l := range lines[start+1:] {
		if !strings.HasPrefix(l, "::step ") {
			if t := strings.TrimSpace(l); t != "" {
				lastHuman = t
			}
			continue
		}
		f := strings.Fields(l)
		if len(f) < 4 {
			continue
		}
		s := byID[f[1]]
		if s == nil {
			continue
		}
		at, _ := strconv.ParseInt(f[3], 10, 64)
		switch f[2] {
		case "start":
			s.State, s.Since = "active", at
		case "done", "skip", "fail":
			if s.Since == 0 {
				s.Since = at
			}
			s.TookMS = max(0, at-s.Since)
			s.State = map[string]string{"done": "done", "skip": "skipped", "fail": "failed"}[f[2]]
			if f[2] == "fail" {
				p.Failed = true
				p.Error = strings.TrimSpace(strings.Join(f[4:], " "))
				if p.Error == "" {
					p.Error = lastHuman
				}
			}
		}
	}
	// The bar: done steps count whole, a running one as far as it usually
	// gets in the time it has had (never all of it), waiting ones not at all.
	total, got := 0, 0.0
	p.Done = true
	for i, d := range defs {
		s := p.Steps[i]
		total += d.Weight
		switch s.State {
		case "done", "skipped":
			got += float64(d.Weight)
			p.Finished = max(p.Finished, s.Since+s.TookMS)
		case "active":
			got += min(float64(now-s.Since)/1000, 0.9*float64(d.Weight))
			p.Done = false
		default:
			p.Done = false
		}
	}
	if p.Failed {
		p.Done = false
	}
	if !p.Done {
		p.Finished = 0
	}
	if total > 0 {
		p.Percent = int(100 * got / float64(total))
	}
	if p.Done {
		p.Percent = 100
	}
	return p
}

func stepState(p *progressView, id string) *stepView {
	for i := range p.Steps {
		if p.Steps[i].ID == id {
			return &p.Steps[i]
		}
	}
	return nil
}

// checkLive moves the checked steps on, once the agent has started: connect
// when the agent synced with Meshly's server after the run began, ready when
// the server counts this machine as usable. Each pass or failure is written to
// the log, so it holds. An agent its owner paused starts paused and doesn't
// sync: neither step applies then. Called by the status route while a run is
// open.
func checkLive(p *progressView) {
	if p == nil || p.Failed || p.Done {
		return
	}
	start, conn, ready := stepState(p, "start"), stepState(p, "connect"), stepState(p, "ready")
	if start == nil || start.State != "done" || conn == nil || ready == nil {
		return
	}
	startedAt := start.Since + start.TookMS
	var st struct {
		MachineID  string `json:"machine_id"`
		LastSyncOK int64  `json:"last_sync_ok"`
		LastError  string `json:"last_error"`
		Paused     bool   `json:"paused"`
	}
	agentOK := localGet("/local/status", &st) == nil
	if agentOK && st.Paused {
		for _, s := range []*stepView{conn, ready} {
			if s.State != "done" {
				logMarker("step", s.ID, "skip")
			}
		}
		return
	}
	if conn.State != "done" {
		if conn.State == "waiting" {
			logMarker("step", "connect", "start")
		}
		switch {
		case agentOK && st.LastSyncOK >= p.Started:
			logMarker("step", "connect", "done")
		case time.Since(time.UnixMilli(startedAt)) > connectTimeout:
			why := "the agent has not reached Meshly's server"
			if st.LastError != "" {
				why += ": " + st.LastError
			} else if !agentOK {
				why = "the agent stopped; see the details below"
			}
			logMarker("step", "connect", "fail "+why)
		}
		return
	}
	if ready.State == "waiting" {
		logMarker("step", "ready", "start")
	}
	var ms []struct {
		MachineID string `json:"machine_id"`
		Status    string `json:"status"`
		Detail    string `json:"detail"`
	}
	detail := ""
	if c := currentConfig(); c.Session != "" && st.MachineID != "" {
		if code, err := cpCall("GET", "/api/v1/capacity?mine=1", c.Session, nil, &ms); err == nil && code == 200 {
			for _, m := range ms {
				if m.MachineID != st.MachineID {
					continue
				}
				if m.Status == "usable" || m.Status == "used" {
					logMarker("step", "ready", "done")
					return
				}
				detail = m.Status
				if m.Detail != "" {
					detail += ": " + m.Detail
				}
			}
		}
	}
	if conn.Since+conn.TookMS > 0 && time.Since(time.UnixMilli(conn.Since+conn.TookMS)) > readyTimeout {
		why := "Meshly's server doesn't list this laptop as usable yet"
		if detail != "" {
			why += " (" + detail + ")"
		}
		logMarker("step", "ready", "fail "+why)
	}
}

// localGet reads the agent's local API.
func localGet(path string, out any) error {
	c := http.Client{Timeout: 1500 * time.Millisecond}
	resp, err := c.Get(currentConfig().AgentAPI + path)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("the agent answered %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// setLimits gives the agent the owner's choice, as the window's What you share
// does: the agent keeps it (owner.json) and caps it at what the machine has.
func setLimits(cpuMilli, memMB int) error {
	if cpuMilli <= 0 || memMB <= 0 {
		return nil
	}
	body := strings.NewReader(fmt.Sprintf(`{"cpu_milli":%d,"mem_mb":%d}`, cpuMilli, memMB))
	c := http.Client{Timeout: 5 * time.Second}
	resp, err := c.Post(currentConfig().AgentAPI+"/local/limits", "application/json", body)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("the agent answered %d", resp.StatusCode)
	}
	return nil
}

// shareChoice is what the person chose to share before setup (POST
// /api/setup/install): nothing chosen keeps the agent's own default.
type shareChoice struct {
	CPUMilli int `json:"cpu_milli"`
	MemMB    int `json:"mem_mb"`
}

func readChoice(w http.ResponseWriter, r *http.Request) shareChoice {
	var c shareChoice
	json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&c)
	if c.CPUMilli < 0 || c.MemMB < 0 {
		return shareChoice{}
	}
	return c
}

// machineView is what the agent's machine has, for the choice before setup:
// all of it, and the most the agent would offer (hostreport.go: 90% of the
// cores, the memory less what is always kept free for the owner).
type machineView struct {
	CPUMilli    int `json:"cpu_milli"`
	MemMB       int `json:"mem_mb"`
	MaxCPUMilli int `json:"max_cpu_milli"`
	MaxMemMB    int `json:"max_mem_mb"`
	ReserveMB   int `json:"reserve_mb"`
}

func newMachineView(cpuMilli, memMB int) *machineView {
	if cpuMilli <= 0 || memMB <= 0 {
		return nil
	}
	reserve := max(512, memMB/10)
	return &machineView{CPUMilli: cpuMilli, MemMB: memMB, MaxCPUMilli: cpuMilli - cpuMilli/10, MaxMemMB: max(0, memMB-reserve), ReserveMB: reserve}
}

// parseMachine reads `nproc` and /proc/meminfo's MemTotal line, as run in the
// agent's Linux.
func parseMachine(out string) *machineView {
	var cores, memKB int
	for _, l := range strings.Split(out, "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "MemTotal:") {
			if f := strings.Fields(l); len(f) >= 2 {
				memKB, _ = strconv.Atoi(f[1])
			}
		} else if n, err := strconv.Atoi(l); err == nil && cores == 0 {
			cores = n
		}
	}
	return newMachineView(cores*1000, memKB/1024)
}

// tailString is the last n bytes of s.
func tailString(s string, n int) string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

func setupLogPath() string { return filepath.Join(filepath.Dir(userConfigPath()), "setup.log") }
