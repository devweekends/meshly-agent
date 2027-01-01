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
	"sync/atomic"
	"testing"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// localPost calls a local API route and returns its status and error.
func localPost(t *testing.T, h http.Handler, path string) (int, string) {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", path, nil))
	var e struct{ Error string }
	json.Unmarshal(w.Body.Bytes(), &e)
	return w.Code, e.Error
}

// pausable is an agent on dir that can pause and resume: its goodbyes go to cp.
func pausable(dir, cp string) *Agent {
	a := New(Config{StateDir: dir, CP: cp})
	a.rt = &fakePauseRuntime{}
	a.id = identity{MachineID: "m-1", Token: "t"}
	return a
}

type fakePauseRuntime struct{ Driver }

func (*fakePauseRuntime) List() ([]Container, error) { return nil, nil }

// A pause outlives the agent, whatever ends it, until the owner resumes; the
// owner's other choices stay as they were.
func TestPauseKept(t *testing.T) {
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{}`)) }))
	defer cp.Close()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "owner.json"), []byte(`{"labs_share": false, "cpu_milli": 500, "mem_mb": 512, "labs_disk_gb": 7}`), 0o600)
	next := func() *Agent {
		a := pausable(dir, cp.URL)
		a.loadOwner()
		return a
	}
	a := next()
	if a.paused.Load() {
		t.Fatal("paused with no pause in owner.json, as agents before this one leave it")
	}
	if c, msg := localPost(t, a.localMux(), "/local/pause"); c != http.StatusOK {
		t.Fatalf("pause: %d %q", c, msg)
	}
	for i := range 2 { // twice: starting paused must not use the pause up
		a = next()
		a.desired = proto.SyncResponse{Version: 4, Instances: []proto.InstanceSpec{{ID: "i-1"}}, VPS: []proto.VPSSpec{{ID: "v-1"}}}
		a.startPaused(false)
		if !a.paused.Load() || len(a.desired.Instances)+len(a.desired.VPS) != 0 || a.desired.Version != 4 {
			t.Fatalf("restart %d: paused %v, still to run: %+v", i+1, a.paused.Load(), a.desired)
		}
	}
	if a.cfg.CPUMilli != 500 || a.cfg.MemMB != 512 || a.labsDiskGB != 7 {
		t.Fatalf("the pause changed the owner's other choices: %d mCPU, %d MB, %d GB", a.cfg.CPUMilli, a.cfg.MemMB, a.labsDiskGB)
	}
	if c, msg := localPost(t, a.localMux(), "/local/resume"); c != http.StatusOK {
		t.Fatalf("resume: %d %q", c, msg)
	}
	if a = next(); a.paused.Load() {
		t.Fatal("paused again after a resume and a restart")
	}
}

// A machine that has just joined shares, though its owner.json has a pause
// (the app's setup keeps the file when it joins a laptop again).
func TestPauseEndsWithAJoin(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "owner.json"), []byte(`{"labs_share": false, "paused": true}`), 0o600)
	a := New(Config{StateDir: dir})
	a.loadOwner()
	a.startPaused(true)
	again := New(Config{StateDir: dir})
	again.loadOwner()
	if a.paused.Load() || again.paused.Load() {
		t.Fatalf("paused after joining: %v, and after a restart: %v", a.paused.Load(), again.paused.Load())
	}
}

// A pause that can't be saved still stops sharing, and says what it lacks.
func TestPauseNotSaved(t *testing.T) {
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{}`)) }))
	defer cp.Close()
	dir := t.TempDir()
	a := pausable(dir, cp.URL)
	os.Mkdir(filepath.Join(dir, "owner.json.tmp"), 0o700) // the file can't be written
	c, msg := localPost(t, a.localMux(), "/local/pause")
	if c != http.StatusInternalServerError || !strings.Contains(msg, "sharing is paused, but") || !a.paused.Load() {
		t.Fatalf("pause: %d %q, paused %v", c, msg, a.paused.Load())
	}
}

// Pauses and resumes close together leave in the file what the agent does.
func TestPauseFileMatchesTheAgent(t *testing.T) {
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{}`)) }))
	defer cp.Close()
	dir := t.TempDir()
	a := pausable(dir, cp.URL)
	h := a.localMux()
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			localPost(t, h, []string{"/local/pause", "/local/resume"}[i%2])
		}()
	}
	wg.Wait()
	again := New(Config{StateDir: dir})
	again.loadOwner()
	if again.paused.Load() != a.paused.Load() {
		t.Fatalf("the agent is paused: %v, but after a restart: %v", a.paused.Load(), again.paused.Load())
	}
}

// Started paused, the whole agent asks the control plane for nothing until the
// owner resumes it, and then it does.
func TestRunStartsPaused(t *testing.T) {
	var syncs atomic.Int32
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		syncs.Add(1)
		w.Write([]byte(`{}`))
	}))
	defer cp.Close()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "owner.json"), []byte(`{"labs_share": false, "paused": true}`), 0o600)
	os.WriteFile(filepath.Join(dir, "identity.json"), []byte(`{"machine_id": "m-1", "token": "t"}`), 0o600)
	podman := filepath.Join(t.TempDir(), "podman")
	os.WriteFile(podman, []byte("#!/bin/sh\nexit 0\n"), 0o755)
	a := New(Config{StateDir: dir, CP: cp.URL, RuntimeBin: podman, CPUMilli: 250, MemMB: 256})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	defer func() { cancel(); <-done }()
	time.Sleep(4 * time.Second) // past the start and a round of every loop
	if n := syncs.Load(); n != 0 {
		t.Fatalf("a paused agent called the control plane %d times", n)
	}
	if c, msg := localPost(t, a.localMux(), "/local/resume"); c != http.StatusOK {
		t.Fatalf("resume: %d %q", c, msg)
	}
	for end := time.Now().Add(5 * time.Second); syncs.Load() == 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("resumed, but never synced")
		}
	}
}
