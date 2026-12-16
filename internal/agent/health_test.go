package agent

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// The rules, step by step: failures in the grace period don't count; a pass
// makes the copy healthy; Failures in a row make it unhealthy and ask for a
// restart; after HealthMaxRestarts restarts the next round gives up; a long
// healthy run forgets the restarts.
func TestHealthRules(t *testing.T) {
	hc := proto.HealthCheck{Type: proto.CheckHTTP, Path: "/", IntervalS: 10, TimeoutS: 2, Failures: 3, GraceS: 30}
	t0 := time.Unix(1_000_000, 0)
	h := &healthState{since: t0, status: proto.HealthStarting}
	bad := errString("GET /: 500")

	for i := range 5 { // still loading: nothing counts
		if act := h.record(hc, bad, t0.Add(time.Duration(i)*time.Second)); act != healthNone || h.fails != 0 {
			t.Fatalf("a failure in the grace period counted: act %v, fails %d", act, h.fails)
		}
	}
	if act := h.record(hc, nil, t0.Add(10*time.Second)); act != healthChanged || h.status != proto.HealthHealthy {
		t.Fatalf("a pass did not make it healthy: %v %s", act, h.status)
	}
	if h.lastErr != "GET /: 500" {
		t.Fatalf("a pass forgot the last failure (%q): the owner would never see why", h.lastErr)
	}
	// After the first pass, failures count even inside the grace period.
	now := t0.Add(12 * time.Second)
	for i := 1; i < hc.Failures; i++ {
		if act := h.record(hc, bad, now); act != healthNone || h.status != proto.HealthHealthy {
			t.Fatalf("failure %d of %d already acted: %v %s", i, hc.Failures, act, h.status)
		}
	}
	if act := h.record(hc, bad, now); act != healthRestart || h.status != proto.HealthUnhealthy {
		t.Fatalf("%d failures in a row: want restart, got %v %s", hc.Failures, act, h.status)
	}
	// Each restart starts over (with its own grace period); after the last one, give up.
	for r := 1; r <= proto.HealthMaxRestarts; r++ {
		now = now.Add(time.Minute)
		h.restarted(now)
		if h.restarts != r || h.status != proto.HealthStarting || h.fails != 0 {
			t.Fatalf("restart %d: restarts %d, status %s, fails %d", r, h.restarts, h.status, h.fails)
		}
		late := now.Add(time.Duration(hc.GraceS+1) * time.Second) // the grace period is over: failures count
		var act healthAction
		for range hc.Failures {
			act = h.record(hc, bad, late)
		}
		want := healthRestart
		if r == proto.HealthMaxRestarts {
			want = healthGiveUp
		}
		if act != want {
			t.Fatalf("after restart %d: want %v, got %v", r, want, act)
		}
	}

	// A copy that recovered and stays healthy long enough has its restarts
	// and its last failure forgotten.
	h = &healthState{since: t0, status: proto.HealthStarting, restarts: 2, lastErr: "GET /: 500"}
	h.record(hc, nil, t0)
	h.record(hc, nil, t0.Add(healthStableFor-time.Second))
	if h.restarts != 2 || h.lastErr == "" {
		t.Fatal("restarts or the last failure forgotten too early")
	}
	h.record(hc, nil, t0.Add(healthStableFor))
	if h.restarts != 0 || h.lastErr != "" {
		t.Fatalf("still %d restarts, last failure %q after %s healthy", h.restarts, h.lastErr, healthStableFor)
	}
}

type errString string

func (e errString) Error() string { return string(e) }

func TestProbeHTTP(t *testing.T) {
	var code atomic.Int32
	code.Store(200)
	hang := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hang":
			<-hang
		case "/moved":
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		default:
			w.WriteHeader(int(code.Load()))
		}
	}))
	defer srv.Close()
	defer close(hang)
	port, _ := strconv.Atoi(portOf(srv.Listener.Addr().String()))
	hc := fillHealth(proto.HealthCheck{Type: proto.CheckHTTP, Path: "/healthz", TimeoutS: 1})
	ctx := context.Background()

	if err := probe(ctx, hc, port, 0); err != nil {
		t.Fatalf("200: %v", err)
	}
	code.Store(500)
	if err := probe(ctx, hc, port, 0); err == nil || err.Error() != "GET /healthz: 500" {
		t.Fatalf("500: want \"GET /healthz: 500\", got %v", err)
	}
	hc.Path = "/moved"
	if err := probe(ctx, hc, port, 0); err != nil {
		t.Fatalf("a redirect is an answer: %v", err)
	}
	hc.Path = "/hang"
	start := time.Now()
	if err := probe(ctx, hc, port, 0); err == nil || !strings.Contains(err.Error(), "no answer in time") {
		t.Fatalf("a hung app: want a timeout, got %v", err)
	}
	if d := time.Since(start); d > 1500*time.Millisecond {
		t.Fatalf("a hung app held the check %s, past its 1 s timeout", d)
	}
}

// A TCP check must not pass an app that crashed behind Docker's port proxy,
// which accepts every connection and closes it at once.
func TestProbeTCP(t *testing.T) {
	hc := fillHealth(proto.HealthCheck{Type: proto.CheckTCP, TimeoutS: 1})
	ctx := context.Background()

	// An app that listens: it holds the connection, waiting for a request.
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
		}
	}()
	defer ln.Close()
	if err := probe(ctx, hc, ln.Addr().(*net.TCPAddr).Port, 0); err != nil {
		t.Fatalf("a listening app failed: %v", err)
	}

	// A proxy with nothing behind it: accept, close.
	px, _ := net.Listen("tcp", "127.0.0.1:0")
	go func() {
		for {
			c, err := px.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	defer px.Close()
	if err := probe(ctx, hc, px.Addr().(*net.TCPAddr).Port, 0); err == nil || !strings.Contains(err.Error(), "closes connections at once") {
		t.Fatalf("accept-then-close passed: %v", err)
	}

	// Nothing at all.
	gone, _ := net.Listen("tcp", "127.0.0.1:0")
	port := gone.Addr().(*net.TCPAddr).Port
	gone.Close()
	if err := probe(ctx, hc, port, 0); err == nil || !strings.Contains(err.Error(), "refuses") {
		t.Fatalf("a closed port passed: %v", err)
	}
	// A failure names the app's own port, not the host port its owner never set.
	if err := probe(ctx, hc, port, 80); err == nil || err.Error() != "port 80 refuses connections: nothing in the container listens on it" {
		t.Fatalf("the message should name port 80: %v", err)
	}
}

func portOf(addr string) string {
	_, p, _ := net.SplitHostPort(addr)
	return p
}

// The whole loop on one agent: a copy gets no tunnel until it passes; when it
// starts answering 500 it is restarted, and after HealthMaxRestarts restarts
// it is reported failed (the control plane then moves it). A warm standby is
// checked the same way.
func TestUnhealthyCopyIsRestartedThenReportedFailed(t *testing.T) {
	var code atomic.Int32
	code.Store(503) // loading
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(int(code.Load())) }))
	defer srv.Close()
	port, _ := strconv.Atoi(portOf(srv.Listener.Addr().String()))

	for _, role := range []string{proto.RolePrimary, proto.RoleStandby} {
		t.Run(role, func(t *testing.T) {
			code.Store(503)
			rt := &fakeRuntime{}
			a := New(Config{StateDir: t.TempDir()})
			a.rt = rt
			hc := proto.HealthCheck{Type: proto.CheckHTTP, Path: "/health", IntervalS: 1, TimeoutS: 1, Failures: 2, GraceS: 0}
			spec := proto.InstanceSpec{ID: "i-1", Kind: proto.KindService, Port: 8080, Role: role, Endpoint: "app", Health: &hc}
			a.desired = proto.SyncResponse{Instances: []proto.InstanceSpec{spec}}
			rt.cs = []Container{{Name: ContainerName("i-1"), Instance: "i-1", Kind: proto.KindService, State: "running", HostPort: port}}
			target := healthTarget{id: "i-1", container: ContainerName("i-1"), port: port, check: fillHealth(hc)}
			a.observeHealth(map[string]healthTarget{"i-1": target}, map[string]bool{"i-1": true}, time.Now().Add(-time.Hour))
			check := func() { a.checkOnce(context.Background(), target) }

			if a.healthy("i-1") {
				t.Fatal("healthy before any check")
			}
			if rep := a.report(); rep[0].Health != proto.HealthStarting {
				t.Fatalf("report: want starting, got %+v", rep[0])
			}
			code.Store(200)
			check()
			if !a.healthy("i-1") {
				t.Fatal("a passing check did not make it healthy")
			}

			code.Store(500) // the app breaks but keeps running
			for r := 1; r <= proto.HealthMaxRestarts; r++ {
				check()
				check() // Failures = 2
				if len(rt.restarted) != r {
					t.Fatalf("after failing again: %d restart(s), want %d", len(rt.restarted), r)
				}
				if a.healthy("i-1") {
					t.Fatal("still healthy while answering 500: it would keep its tunnel")
				}
			}
			check()
			check()
			if len(rt.restarted) != proto.HealthMaxRestarts {
				t.Fatalf("restarted %d times, want at most %d", len(rt.restarted), proto.HealthMaxRestarts)
			}
			rep := a.report()
			if len(rep) != 1 || rep[0].State != proto.StateFailed || !strings.Contains(rep[0].Error, "GET /health: 500") {
				t.Fatalf("want the copy reported failed with the reason, got %+v", rep)
			}
		})
	}
}

// A copy's checks survive the moment its container is not running during a
// restart (the reconciler may see that moment late); they go only when the
// copy is no longer wanted. Losing them reset the restarts, so an app that
// stays broken restarted forever instead of moving.
func TestHealthStateSurvivesARestart(t *testing.T) {
	a := New(Config{StateDir: t.TempDir()})
	target := healthTarget{id: "i-1", container: ContainerName("i-1"), port: 4000, check: fillHealth(proto.HealthCheck{})}
	now := time.Now()
	a.observeHealth(map[string]healthTarget{"i-1": target}, map[string]bool{"i-1": true}, now)
	a.health["i-1"].restarts, a.health["i-1"].lastErr = 2, "GET /: 500"

	// Seen while restarting: not running, still wanted.
	a.observeHealth(map[string]healthTarget{}, map[string]bool{"i-1": true}, now)
	a.observeHealth(map[string]healthTarget{"i-1": target}, map[string]bool{"i-1": true}, now)
	if h := a.health["i-1"]; h == nil || h.restarts != 2 || h.lastErr == "" {
		t.Fatalf("a restart made the copy's checks start from nothing: %+v", h)
	}
	// On another port it is a new container: start over.
	moved := target
	moved.port = 4001
	a.observeHealth(map[string]healthTarget{"i-1": moved}, map[string]bool{"i-1": true}, now)
	if h := a.health["i-1"]; h.restarts != 0 || h.port != 4001 {
		t.Fatalf("a new port kept the old checks: %+v", h)
	}
	// No longer wanted: forgotten.
	a.observeHealth(map[string]healthTarget{}, map[string]bool{}, now)
	if _, ok := a.health["i-1"]; ok {
		t.Fatal("a copy no longer wanted kept its checks")
	}
}
