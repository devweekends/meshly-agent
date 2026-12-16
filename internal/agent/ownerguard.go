package agent

import (
	"fmt"
	"log"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// Owner guard: the owner of a laptop can start anything at any time.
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
//     A machine shared with labs runs no apps: there the newest ready lab
//     session is stopped instead, and the learner starts it again elsewhere.

const evictCooldown = 10 * time.Second

func (a *Agent) guardOwner(h proto.HostReport) {
	if h.MemTotalMB == 0 {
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
	reason := fmt.Sprintf("owner needed memory: %d MB available, reserve is %d MB", h.MemAvailMB, reserve)
	if victim == nil {
		// A machine shared with labs runs no apps: its newest ready lab
		// session goes instead. The learner reads only that the owner needed
		// the memory, and can start the lab again on another machine.
		labs := append([]proto.LabSpec(nil), a.desired.Labs...)
		a.mu.Unlock()
		for i := len(labs) - 1; i >= 0; i-- {
			if a.labs.evict(labs[i].ID, "its machine's owner needed the memory") {
				a.lastEvict = time.Now()
				log.Printf("owner guard: stopped lab session %s: %s", labs[i].ID, reason)
				signal(a.kick)
				return
			}
		}
		return
	}
	a.evicted[victim.ID] = reason
	a.mu.Unlock()

	a.rt.Remove(running[victim.ID].Name)
	a.lastEvict = time.Now()
	log.Printf("owner guard: evicted %s (%s): %s", victim.ID, victim.Workload, reason)
	signal(a.kick)
}
