package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// Health checks: a copy that runs is not always a copy that works. An app can
// hang, or answer every request with a 500, while its container runs on, and
// the machine it is on looks fine. The agent checks each service copy (warm
// standbys too) the way its owner asked (proto.HealthCheck):
//
//	starting  --check passes-->  healthy  --Failures in a row-->  unhealthy
//	    ^                                                            |
//	    +------------- restart (at most HealthMaxRestarts) ----------+
//	                                                                 |
//	                     still failing after the last restart --> reported failed
//
// Only a healthy primary has a tunnel, so visitors never reach a copy that is
// starting or failing. A copy reported failed is moved by the control plane
// like any copy that failed (another machine; a standby is promoted first).

// healthStableFor: a copy healthy this long has its restarts forgotten, so a
// hiccup a week makes no long-lived app "fail" in the end.
const healthStableFor = 10 * time.Minute

// healthState is what the agent knows about one copy's checks.
type healthState struct {
	port         int       // host port the checks go to
	since        time.Time // started or restarted: the grace period counts from here
	status       string    // proto.HealthStarting, Healthy or Unhealthy
	fails        int       // failed checks in a row that counted
	lastErr      string    // the last failed check: kept after it recovers, so its owner sees what happened
	restarts     int       // restarts for failing checks
	healthySince time.Time
	next         time.Time // when to check next
	probing      bool      // a check is under way
}

// healthAction is what a check's result asks of the agent.
type healthAction int

const (
	healthNone    healthAction = iota
	healthChanged              // status changed: open or close the tunnel, report it
	healthRestart              // unhealthy: restart the container
	healthGiveUp               // unhealthy after the last restart: report the copy failed
)

// record applies one check's result. It is pure (no clock, no I/O) so the rules
// above can be tested exactly.
func (h *healthState) record(hc proto.HealthCheck, err error, now time.Time) healthAction {
	h.next = now.Add(time.Duration(hc.IntervalS) * time.Second)
	if err == nil {
		// lastErr stays: a restart takes seconds, so the failing moment is easy
		// to miss on the dashboard, and the owner should still see why it restarted.
		h.fails = 0
		if h.status != proto.HealthHealthy {
			h.status, h.healthySince = proto.HealthHealthy, now
			return healthChanged
		}
		if now.Sub(h.healthySince) >= healthStableFor {
			h.restarts, h.lastErr = 0, "" // long healthy: the past is forgotten
		}
		return healthNone
	}
	h.lastErr = err.Error()
	// While starting, within its grace period, a failure says nothing yet: the
	// app may still be loading. After its first pass, every failure counts.
	if h.status == proto.HealthStarting && now.Sub(h.since) < time.Duration(hc.GraceS)*time.Second {
		h.next = now.Add(time.Second) // look again soon, so the tunnel opens without waiting a whole interval
		return healthNone
	}
	h.fails++
	if h.fails < hc.Failures {
		return healthNone
	}
	h.status = proto.HealthUnhealthy
	if h.restarts >= proto.HealthMaxRestarts {
		return healthGiveUp
	}
	return healthRestart
}

// restarted starts the copy's checks over after a restart.
func (h *healthState) restarted(now time.Time) {
	h.restarts++
	h.status, h.fails, h.since = proto.HealthStarting, 0, now
	h.next = now.Add(time.Second)
}

// fillHealth gives a check its defaults (the control plane sends complete
// checks; this guards against a hand-made one).
func fillHealth(hc proto.HealthCheck) proto.HealthCheck {
	if hc.Type != proto.CheckHTTP {
		hc.Type = proto.CheckTCP
	}
	if hc.IntervalS <= 0 {
		hc.IntervalS = proto.HealthIntervalS
	}
	if hc.TimeoutS <= 0 {
		hc.TimeoutS = proto.HealthTimeoutS
	}
	if hc.Failures <= 0 {
		hc.Failures = proto.HealthFailures
	}
	if hc.GraceS < 0 {
		hc.GraceS = 0
	}
	if hc.Path == "" {
		hc.Path = "/"
	}
	return hc
}

// healthTarget is a copy the reconciler saw running, to be checked: on port,
// the host port its container publishes, for appPort, the port the app was
// set to listen on inside it (what a failure names).
type healthTarget struct {
	id, container string
	port, appPort int
	check         proto.HealthCheck
}

// observeHealth is called by the reconciler with the service copies that run
// and have a check (targets), and every copy this machine should run (wanted).
// Copies that are new, or on another port, start their checks over. A copy is
// forgotten only once it is no longer wanted: while a restart is under way its
// container is briefly not running, and the reconciler's container list can be
// from that moment even after the restart finished. Forgetting it then would
// reset its restarts, and an app that stays broken would restart forever
// instead of moving.
func (a *Agent) observeHealth(targets map[string]healthTarget, wanted map[string]bool, now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, t := range targets {
		if h, ok := a.health[id]; !ok || h.port != t.port {
			a.health[id] = &healthState{port: t.port, since: now, status: proto.HealthStarting, next: now}
		}
	}
	a.healthTargets = targets
	for id := range a.health {
		if !wanted[id] {
			delete(a.health, id)
		}
	}
}

// healthy reports whether a copy passed its checks and is not failing now.
func (a *Agent) healthy(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	h, ok := a.health[id]
	return ok && h.status == proto.HealthHealthy
}

// healthOf is what the next sync says about a copy's checks.
func (a *Agent) healthOf(id string) (status, lastErr string, restarts int) {
	h, ok := a.health[id] // a.mu held by the caller
	if !ok {
		return "", "", 0
	}
	return h.status, h.lastErr, h.restarts
}

// healthLoop runs the checks that are due, each in its own goroutine so a slow
// app never delays another's check.
func (a *Agent) healthLoop(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if a.paused.Load() {
			continue
		}
		now := time.Now()
		a.mu.Lock()
		for id, t := range a.healthTargets {
			h, ok := a.health[id]
			if !ok || h.probing || a.restarting[id] || a.startErr[id] != "" || now.Before(h.next) {
				continue
			}
			h.probing = true
			go a.checkOnce(ctx, t)
		}
		a.mu.Unlock()
	}
}

// checkOnce runs one check of one copy and acts on its result.
func (a *Agent) checkOnce(ctx context.Context, t healthTarget) {
	err := probe(ctx, t.check, t.port, t.appPort)
	now := time.Now()
	a.mu.Lock()
	h, ok := a.health[t.id]
	if !ok || h.port != t.port {
		a.mu.Unlock()
		return
	}
	h.probing = false
	before := h.status
	act := h.record(t.check, err, now)
	restarts := h.restarts
	if act == healthRestart {
		a.restarting[t.id] = true
	}
	if act == healthGiveUp {
		a.startErr[t.id] = fmt.Sprintf("unhealthy: %s (after %d restarts)", h.lastErr, restarts)
	}
	a.mu.Unlock()

	switch act {
	case healthChanged:
		log.Printf("%s is %s (was %s)", t.id, proto.HealthHealthy, before)
	case healthRestart:
		log.Printf("%s is unhealthy: %v; restarting it (restart %d of %d)", t.id, err, restarts+1, proto.HealthMaxRestarts)
	case healthGiveUp:
		log.Printf("%s is still unhealthy after %d restarts: %v; reporting it failed so it moves", t.id, restarts, err)
	}
	if act == healthNone {
		return
	}
	// Close (or open) its tunnel now, and tell the control plane at once.
	signal(a.reconcile)
	signal(a.kick)
	if act != healthRestart {
		return
	}
	rerr := a.rt.Restart(t.container)
	a.mu.Lock()
	delete(a.restarting, t.id)
	if h, ok := a.health[t.id]; ok {
		h.restarted(time.Now())
	}
	a.mu.Unlock()
	if rerr != nil {
		log.Printf("restart %s: %v", t.container, rerr)
	}
	signal(a.reconcile)
	signal(a.kick)
}

// probe checks a copy once, on the host port its container publishes. A
// failure names appPort, the port the app was set to: the host port means
// nothing to its owner, and changed with every restart, so the same fault
// read as a new one each time.
func probe(ctx context.Context, hc proto.HealthCheck, port, appPort int) error {
	timeout := time.Duration(hc.TimeoutS) * time.Second
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	addr := "127.0.0.1:" + strconv.Itoa(port)
	if hc.Type == proto.CheckHTTP {
		return probeHTTP(ctx, addr, hc.Path)
	}
	if appPort <= 0 {
		appPort = port
	}
	return probeTCP(ctx, addr, appPort)
}

// healthClient follows no redirects (a 3xx passes as it is: the app answered)
// and keeps no connections, so each check opens a fresh one like a visitor would.
var healthClient = &http.Client{
	Transport:     &http.Transport{DisableKeepAlives: true, Proxy: nil},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func probeHTTP(ctx context.Context, addr, path string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "meshly-health-check")
	resp, err := healthClient.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("GET %s: no answer in time", path)
		}
		return fmt.Errorf("GET %s: no answer (%s)", path, shortNetErr(err))
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 399 {
		return fmt.Errorf("GET %s: %d", path, resp.StatusCode)
	}
	return nil
}

// tcpSettle is how long a TCP check waits after connecting to see whether the
// connection is closed at once.
const tcpSettle = 300 * time.Millisecond

// probeTCP passes when the port accepts a connection and keeps it open (or
// sends something, like a greeting). Connecting alone is not enough: Docker's
// port proxy accepts every connection on the host side and closes it straight
// away when nothing listens in the container, so "connected" would pass an app
// that crashed.
func probeTCP(ctx context.Context, addr string, appPort int) error {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("port %d refuses connections: nothing in the container listens on it", appPort)
	}
	defer conn.Close()
	deadline := time.Now().Add(tcpSettle)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	conn.SetReadDeadline(deadline)
	n, err := conn.Read(make([]byte, 1))
	var ne net.Error
	switch {
	case n > 0:
		return nil // it greeted us
	case errors.As(err, &ne) && ne.Timeout():
		return nil // held open, waiting for us to speak: something listens
	default:
		return fmt.Errorf("port %d closes connections at once: nothing in the container listens on it", appPort)
	}
}

// shortNetErr keeps an error message stable between checks (no random ports),
// so a repeated failure does not count as news worth an early sync.
func shortNetErr(err error) string {
	var oe *net.OpError
	if errors.As(err, &oe) && oe.Err != nil {
		return oe.Op + ": " + oe.Err.Error()
	}
	if errors.Is(err, io.EOF) {
		return "connection closed"
	}
	return "connection error"
}
