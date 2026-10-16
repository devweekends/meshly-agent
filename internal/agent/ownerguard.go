package agent

import (
	"fmt"
	"log"
	"time"

	"fyp/internal/proto"
)

// Owner guard (Meshly only): the owner of a laptop can start anything at any time.
// Three layers protect them:
//
//  1. CPU: our containers run with the smallest CPU weight (--cpu-shares 2), so
//     when the owner needs the CPU the kernel gives it to them. Nothing to evict.
//  2. Memory, slow: the host reporter keeps a reserve (512 MB or 10% of RAM) and
//     reports only what is free beyond it, so the control plane stops sending
//     new work as soon as the owner's usage grows.
//  3. Memory, fast: if what the kernel calls available falls below the reserve,
//     the guard evicts our newest instance at once and reports it. The control
//     plane moves the work elsewhere. If memory still runs out before the guard
//     acts, --oom-score-adj 1000 makes the kernel kill our container first.

const evictCooldown = 10 * time.Second

func (a *Agent) guardOwner(h proto.HostReport) {
	if a.id.Mode != proto.ModeMeshly || h.MemTotalMB == 0 {
		return
	}
	reserve := a.host.Reserve(h.MemTotalMB)
	if h.MemAvailMB >= reserve || time.Since(a.lastEvict) < evictCooldown {
		return
	}
	cs, err := a.rt.List()
	if err != nil {
		return
	}
	running := map[string]Container{}
	for _, c := range cs {
		if c.State == "running" {
			running[c.Instance] = c
		}
	}
	a.mu.Lock()
	var victim *proto.InstanceSpec
	for i := len(a.desired.Instances) - 1; i >= 0; i-- { // newest first
		s := a.desired.Instances[i]
		if _, ok := running[s.ID]; ok && a.evicted[s.ID] == "" {
			victim = &s
			break
		}
	}
	if victim == nil {
		a.mu.Unlock()
		return
	}
	reason := fmt.Sprintf("owner needed memory: %d MB available, reserve is %d MB", h.MemAvailMB, reserve)
	a.evicted[victim.ID] = reason
	a.mu.Unlock()

	a.rt.Remove(running[victim.ID].Name)
	a.lastEvict = time.Now()
	log.Printf("owner guard: evicted %s (%s): %s", victim.ID, victim.Workload, reason)
	signal(a.kick)
}
