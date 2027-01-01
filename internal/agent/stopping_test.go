package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// withSystemd answers systemctl as systemd does.
func withSystemd(t *testing.T, state, job string) {
	t.Helper()
	was := systemctl
	systemctl = func(args ...string) string {
		if args[0] == "is-system-running" {
			return state
		}
		return job
	}
	t.Cleanup(func() { systemctl = was })
}

// Only a shutdown or a stopped service is a goodbye. The answers are
// systemd 257's own, in the middle of each.
func TestGoodbyeReason(t *testing.T) {
	const unit = "meshly-agent.service"
	for _, c := range []struct {
		name, unit, state, job string
		leaves                 bool
	}{
		{"systemctl restart", unit, "degraded", "147 meshly-agent.service restart running", false},
		{"systemctl stop", unit, "running", "202 meshly-agent.service stop running", true},
		{"poweroff", unit, "stopping", "346 meshly-agent.service stop running", true},
		{"a shutdown, started by the app's scripts", "", "stopping", "", true},
		{"the app's update", "", "running", "", false},
		{"killed", unit, "running", "", false},
		{"no systemd", "", "", "", false},
		{"another service's stop", unit, "running", "9 other.service stop running", false},
	} {
		withSystemd(t, c.state, c.job)
		if why := goodbyeReason(c.unit); (why != "") != c.leaves {
			t.Errorf("%s: %q", c.name, why)
		}
	}
	for cg, want := range map[string]string{
		"0::/system.slice/meshly-agent.service\n": unit, "0::/init.scope\n": "", "0::/user.slice/user-0.slice/session-3.scope\n": "", "": "",
	} {
		if got := serviceUnit(cg); got != want {
			t.Errorf("%q: %q, want %q", cg, got, want)
		}
	}
}

// Run through a whole agent: stopped for a restart it keeps its app's
// container and its state, and never says goodbye; stopped for good it says
// goodbye and removes the container.
func TestRestartKeepsApps(t *testing.T) {
	for _, c := range []struct {
		name, state string
		leaves      bool
	}{{"restart", "running", false}, {"shutdown", "stopping", true}} {
		t.Run(c.name, func(t *testing.T) {
			withSystemd(t, c.state, "")
			var mu sync.Mutex
			var syncs []proto.SyncRequest
			cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req proto.SyncRequest
				json.NewDecoder(r.Body).Decode(&req)
				mu.Lock()
				syncs = append(syncs, req)
				mu.Unlock()
				if req.HaveVersion == 7 && !req.Leaving { // nothing new: hold, as the control plane does
					select {
					case <-r.Context().Done():
					case <-time.After(10 * time.Second):
					}
				}
				json.NewEncoder(w).Encode(proto.SyncResponse{Version: 7, Instances: []proto.InstanceSpec{{ID: "i-1", Kind: proto.KindJob, Image: "img"}}})
			}))
			defer cp.Close()
			dir, bin := t.TempDir(), t.TempDir()
			os.WriteFile(filepath.Join(dir, "identity.json"), []byte(`{"machine_id": "m-1", "token": "t"}`), 0o600)
			calls := filepath.Join(bin, "calls")
			podman := filepath.Join(bin, "podman")
			os.WriteFile(podman, []byte(`#!/bin/sh
echo "$*" >> `+calls+`
case "$*" in "ps -a --filter label=fyp.machine"*) echo '[{"Names":["fyp-i-1"],"State":"running","Labels":{"fyp.instance":"i-1","fyp.kind":"job"}}]' ;; esac
exit 0
`), 0o755)
			a := New(Config{StateDir: dir, CP: cp.URL, RuntimeBin: podman, CPUMilli: 250, MemMB: 256})
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- a.Run(ctx) }()
			for end := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				mu.Lock()
				n := len(syncs)
				mu.Unlock()
				if n >= 2 { // the second is held: the first's answer is in place
					break
				}
				if time.Now().After(end) {
					t.Fatal("no syncs")
				}
			}
			cancel()
			at := time.Now()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if d := time.Since(at); d > 8*time.Second {
				t.Errorf("stopping took %s", d)
			}
			mu.Lock()
			defer mu.Unlock()
			last := syncs[len(syncs)-1]
			b, _ := os.ReadFile(calls)
			removed := strings.Contains(string(b), "rm -f -t 2 fyp-i-1")
			next := New(Config{StateDir: dir})
			next.loadState()
			if last.Leaving != c.leaves || removed != c.leaves || (len(next.desired.Instances) == 0) != c.leaves {
				t.Fatalf("leaving %v, container removed %v, next agent's apps %v; want leaving %v", last.Leaving, removed, next.desired.Instances, c.leaves)
			}
			if !c.leaves && last.HaveVersion != -1 {
				t.Errorf("the last report would be held: version %d", last.HaveVersion)
			}
		})
	}
}

// Lab sessions don't survive a restart: they are reported as ended, except
// paused sandboxes and those that start again by themselves.
func TestRestartEndsLabs(t *testing.T) {
	(*labManager)(nil).endForRestart() // a machine without labs
	m := &labManager{sessions: map[string]*labSession{}}
	add := func(id string, spec proto.LabSpec, state string) {
		spec.ID, spec.Generation = id, 3
		m.sessions[id] = &labSession{spec: spec, report: proto.LabReport{ID: id, Generation: 3, State: state}}
	}
	add("lab", proto.LabSpec{}, proto.LabReady)
	add("lab-off", proto.LabSpec{}, proto.LabStopped)
	add("box", proto.LabSpec{Sandbox: true}, proto.LabReady)
	add("box-paused", proto.LabSpec{Sandbox: true, Paused: true}, proto.LabStopped)
	add("box-restarts", proto.LabSpec{Sandbox: true, Restart: true}, proto.LabReady)
	m.endForRestart()
	for id, want := range map[string]string{"lab": proto.LabFailed, "lab-off": proto.LabFailed, "box": proto.LabFailed,
		"box-paused": proto.LabStopped, "box-restarts": proto.LabReady} {
		r := m.sessions[id].report
		if r.State != want || r.Generation != 3 || (want == proto.LabFailed) != (r.Error != "") {
			t.Errorf("%s: %+v, want %s", id, r, want)
		}
	}
}
