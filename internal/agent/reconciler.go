package agent

import (
	"context"
	"log"
	"time"

	"fyp/internal/proto"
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

func (a *Agent) reconcileOnce() {
	cs, err := a.rt.List()
	if err != nil {
		log.Printf("runtime: %v", err)
		return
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
	for _, c := range cs {
		if _, ok := want[c.Instance]; !ok || paused {
			log.Printf("removing %s: no longer in the desired state", c.Name)
			a.rt.Remove(c.Name)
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

	endpoints := map[string]int{}
	for _, s := range desired.Instances {
		if c, ok := have[s.ID]; ok && s.Endpoint != "" && c.State == "running" && c.HostPort > 0 && !paused {
			endpoints[s.Endpoint] = c.HostPort
		}
	}
	a.tun.Sync(endpoints, desired.PikoToken, desired.PikoTokenExp)
}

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
		where := ""
		if s.Unit != "" {
			where = " in " + s.Unit
		}
		log.Printf("starting %s (%s attempt %d%s): %s, %d mCPU, %d MB", s.ID, s.Workload, s.Attempt, where, s.Image, s.CPUMilli, s.MemMB)
		err = a.rt.Start(s, port, a.id.Mode == proto.ModeMeshly)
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
