package agent

import (
	"context"
	"log"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// Stopping. An agent told to stop is usually only restarting: an update (the
// desktop app's scripts, meshly update) or an owner's systemctl restart. Then
// its apps run on, and the next agent finds their containers and opens their
// tunnels again. It says goodbye, so that its apps move at once, only when it
// won't be back soon: the machine is shutting down, or its service was
// stopped. (An owner's pause, and meshly leave, which pauses first, say
// goodbye themselves: localapi.go.) Until 2026 every stop said goodbye, and
// each update cost each app a failover.
//
// An agent that doesn't come back after all is one the control plane stops
// hearing from: its apps move then, as after a crash.

// systemctl asks systemd something. Replaced in tests.
var systemctl = func(args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, _ := exec.CommandContext(ctx, "systemctl", args...).Output() // it also exits non-zero while it answers "stopping"
	return strings.TrimSpace(string(out))
}

// goodbyeReason says why this stop is a departure, or "" when it is a restart.
func goodbyeReason(unit string) string {
	if systemctl("is-system-running") == "stopping" {
		return "the machine is shutting down"
	}
	if unit == "" {
		return "" // not a service: the desktop app's scripts, which start it again
	}
	// What systemd is doing with the service: "147 meshly-agent.service restart running".
	for _, l := range strings.Split(systemctl("list-jobs", "--no-legend", "--plain", unit), "\n") {
		if f := strings.Fields(l); len(f) >= 3 && f[1] == unit && f[2] == "stop" {
			return "its service was stopped"
		}
	}
	return ""
}

// serviceUnit is the systemd service this process runs as, from
// /proc/self/cgroup (0::/system.slice/meshly-agent.service), or "".
func serviceUnit(cgroup string) string {
	for _, l := range strings.Split(cgroup, "\n") {
		if u := l[strings.LastIndex(l, "/")+1:]; strings.HasSuffix(u, ".service") {
			return u
		}
	}
	return ""
}

// stopping is the end of Run.
func (a *Agent) stopping() {
	if a.paused.Load() {
		return // it said goodbye when it paused
	}
	cg, _ := os.ReadFile("/proc/self/cgroup")
	if why := goodbyeReason(serviceUnit(string(cg))); why != "" {
		a.leave("agent stopped: " + why)
		return
	}
	log.Printf("stopping for a restart: apps here run on, and the next agent takes them over")
	a.labs.endForRestart()
	// A last word: it gives the next agent the control plane's whole patience
	// (an idle sync may be seconds old already), and ends the lab sessions.
	a.mu.Lock()
	a.lastSyncOK = 0 // ask for an answer at once, rather than one held until something changes
	a.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, _, err := a.syncOnce(ctx, false); err != nil {
		log.Printf("the last report didn't get through: %v", err)
	}
	a.tun.StopAll()
}

// endForRestart reports the sessions that an agent's restart ends, so learners
// start them again rather than find a fresh machine in place of theirs: their
// machines stop with the agent (stopAll). Paused sandboxes stay, saved on the
// disk (decision 0061), and so do those that start again by themselves
// (decision 0067).
func (m *labManager) endForRestart() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.sessions {
		if s.spec.Restart || (s.spec.Sandbox && s.report.State == proto.LabStopped) {
			continue
		}
		s.report = proto.LabReport{ID: s.spec.ID, Generation: s.spec.Generation, State: proto.LabFailed,
			Error: "its lab machine's agent restarted"}
	}
}
