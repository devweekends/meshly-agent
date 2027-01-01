package agent

import (
	"context"
	"log"
	"net"
	"strconv"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// Reconciler: compares the desired state with what is running and makes the
// smallest change that closes the gap. Running it twice does no harm.

func (a *Agent) reconcileLoop(ctx context.Context) {
	t := time.NewTicker(3 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.reconcile:
		case <-t.C:
		}
		a.reconcileOnce()
	}
}

// runtimeFailLimit: this many failed checks in a row (one every 3 s) and the
// runtime counts as broken, so one hiccup does not move every app away.
const runtimeFailLimit = 3

func (a *Agent) reconcileOnce() {
	cs, err := a.rt.List()
	a.noteRuntime(err)
	if err != nil {
		log.Printf("runtime: %v", err)
		return
	}
	if g, ok := a.rt.(interface{ KeepGuard() }); ok {
		g.KeepGuard()
	}
	a.mu.Lock()
	desired := a.desired
	want := map[string]proto.InstanceSpec{}
	for _, s := range desired.Instances {
		want[s.ID] = s
	}
	for id := range a.startErr {
		if _, ok := want[id]; !ok {
			delete(a.startErr, id)
		}
	}
	for id := range a.evicted {
		if _, ok := want[id]; !ok {
			delete(a.evicted, id)
		}
	}
	paused := a.paused.Load()
	a.mu.Unlock()

	have := map[string]Container{}
	var gone []Container // removed at the end, once their tunnels are closed
	for _, c := range cs {
		if _, ok := want[c.Instance]; !ok || paused {
			gone = append(gone, c)
			continue
		}
		have[c.Instance] = c
	}

	if !paused {
		for _, s := range desired.Instances {
			if _, ok := have[s.ID]; ok {
				continue
			}
			a.mu.Lock()
			skip := a.starting[s.ID] || a.startErr[s.ID] != "" || a.evicted[s.ID] != ""
			if !skip {
				a.starting[s.ID] = true
			}
			a.mu.Unlock()
			if !skip {
				go a.start(s)
			}
		}
	}

	// Tunnels: one per primary copy that runs and whose app answers on its port
	// (a standby stays warm without one). Before the app answers, visitors would
	// only meet errors, and during a redeploy the old copy still serves them.
	// Fencing: with no successful sync for syncFence, this machine may have been
	// declared down and its apps moved, so it serves nothing until the control
	// plane confirms its work again.
	a.mu.Lock()
	fenced := a.lastSyncOK > 0 && time.Since(time.UnixMilli(a.lastSyncOK)) > syncFence
	for id, port := range a.answered {
		if c, ok := have[id]; !ok || c.State != "running" || c.HostPort != port {
			delete(a.answered, id) // stopped or restarted: ask again
		}
	}
	a.mu.Unlock()
	// Copies with a health check (health.go) are checked all the time, standbys
	// too, and a primary's tunnel is open only while it passes. Without one
	// (a control plane before health checks) its port is checked once.
	targets := map[string]healthTarget{}
	for _, s := range desired.Instances {
		if c, ok := have[s.ID]; ok && s.Health != nil && s.Kind == proto.KindService && c.State == "running" && c.HostPort > 0 {
			targets[s.ID] = healthTarget{id: s.ID, container: c.Name, port: c.HostPort, appPort: s.Port, check: fillHealth(*s.Health)}
		}
	}
	wanted := map[string]bool{}
	for _, s := range desired.Instances {
		wanted[s.ID] = true
	}
	a.observeHealth(targets, wanted, time.Now())
	endpoints := map[string]int{}
	waiting := false
	for _, s := range desired.Instances {
		primary := s.Role == "" || s.Role == proto.RolePrimary
		if c, ok := have[s.ID]; ok && primary && s.Endpoint != "" && c.State == "running" && c.HostPort > 0 && !paused && !fenced {
			ready := false
			if s.Health != nil {
				ready = a.healthy(s.ID)
			} else {
				ready = a.answers(s.ID, c.HostPort)
			}
			if ready {
				endpoints[s.Endpoint] = c.HostPort
			} else if s.Health == nil {
				waiting = true // the health loop signals us itself when a check passes
			}
		}
	}
	a.tun.Sync(endpoints, desired.PikoToken, desired.PikoTokenExp)
	if waiting {
		time.AfterFunc(time.Second, func() { signal(a.reconcile) }) // look again in a second, not three
	}

	// A copy no longer wanted goes after its tunnel closed (just above: it
	// serves on until its requests finish, goneDrain at most, then shuts) and
	// the requests in flight had a moment to finish: Piko never sends a visitor
	// to a container that is gone, so a redeploy's old copy stops without an
	// error.
	if len(gone) > 0 {
		time.Sleep(drainFor)
		for _, c := range gone {
			log.Printf("removing %s: no longer in the desired state", c.Name)
			a.rt.Remove(c.Name)
		}
	}
}

// drainFor is how long requests in flight get after a copy's tunnel closes.
const drainFor = 2 * time.Second

// answers reports whether the app in an instance's container accepts
// connections on its host port yet. Once it has, it is not asked again while
// the container runs.
func (a *Agent) answers(id string, port int) bool {
	a.mu.Lock()
	ok := a.answered[id] == port
	a.mu.Unlock()
	if ok {
		return true
	}
	conn, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), 500*time.Millisecond)
	if err != nil {
		return false
	}
	conn.Close()
	a.mu.Lock()
	a.answered[id] = port
	a.mu.Unlock()
	log.Printf("%s answers on port %d: its tunnel can open", id, port)
	return true
}

// syncFence: no successful sync for this long and the tunnels close.
const syncFence = 60 * time.Second

func (a *Agent) start(s proto.InstanceSpec) {
	// The reconciler's container list can be older than a start that has just
	// finished: a first image download can take minutes. This goroutine now owns
	// the start, so look again before running a second copy under the same name.
	if a.containerExists(s.ID) {
		a.mu.Lock()
		delete(a.starting, s.ID)
		a.mu.Unlock()
		signal(a.reconcile)
		return
	}
	port := 0
	var err error
	if s.Kind == proto.KindService {
		port, err = freePort()
	}
	if err == nil {
		log.Printf("starting %s (%s attempt %d): %s, %d mCPU, %d MB", s.ID, s.Workload, s.Attempt, s.Image, s.CPUMilli, s.MemMB)
		err = a.rt.Start(s, port, true)
	}
	a.mu.Lock()
	delete(a.starting, s.ID)
	if err != nil {
		a.startErr[s.ID] = err.Error()
		log.Printf("start %s failed: %v", s.ID, err)
	}
	a.mu.Unlock()
	signal(a.kick)
	signal(a.reconcile)
}

// noteRuntime keeps track of whether the container runtime works. After
// runtimeFailLimit failures in a row the next sync says so, and the control
// plane marks this laptop unhealthy; the first success clears it.
func (a *Agent) noteRuntime(err error) {
	a.mu.Lock()
	before := a.runtimeErr
	if err == nil {
		a.listFails, a.runtimeErr = 0, ""
	} else if a.listFails++; a.listFails >= runtimeFailLimit {
		a.runtimeErr = "the container runtime is not working: " + err.Error()
	}
	changed := a.runtimeErr != before
	a.mu.Unlock()
	if changed {
		if err != nil {
			log.Printf("runtime broken: telling the control plane, so it moves this laptop's work")
		} else {
			log.Printf("runtime works again")
		}
		signal(a.kick)
	}
}

// containerExists reports whether the runtime already has this instance's container.
func (a *Agent) containerExists(instanceID string) bool {
	cs, err := a.rt.List()
	if err != nil {
		return false
	}
	for _, c := range cs {
		if c.Instance == instanceID {
			return true
		}
	}
	return false
}
