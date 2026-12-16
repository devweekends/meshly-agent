package agent

import (
	"context"
	"log"
	"runtime"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// Metrics collector: every 5 s it measures the whole device (the desktop app's
// Windows numbers when it reports them, else this machine) and each of Meshly's
// containers, and keeps the readings. The next sync carries them to the control
// plane; the latest ones also feed the desktop app's live graphs.

const (
	sampleEvery = 5 * time.Second
	maxSamples  = 1000 // kept while the control plane is unreachable, oldest dropped first
)

func (a *Agent) metricsLoop(ctx context.Context) {
	t := time.NewTicker(sampleEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		a.sample()
	}
}

func (a *Agent) sample() {
	now := time.Now().UnixMilli()
	cores := float64(runtime.NumCPU())
	byName := map[string]string{} // container name -> instance
	var names []string
	if cs, err := a.rt.List(); err == nil {
		for _, c := range cs {
			if c.State == "running" {
				byName[c.Name] = c.Instance
				names = append(names, c.Name)
			}
		}
	}
	// VPSs too, under their ids: their own graphs, and the machine's share
	// for Meshly (they were missing from both).
	if a.vps != nil {
		for id, name := range a.vps.runningBoxes() {
			byName[name] = id
			names = append(names, name)
		}
	}
	stats, err := a.rt.Stats(names)
	if err != nil {
		log.Printf("metrics: %v", err)
	}

	var samples []proto.Sample
	usage := map[string]ContainerStat{}
	var meshlyPct float64
	var meshlyMem int
	for name, st := range stats {
		id := byName[name]
		if id == "" {
			continue
		}
		usage[id] = st
		meshlyPct += st.CPUPct
		meshlyMem += st.MemMB
		samples = append(samples, proto.Sample{At: now, Instance: id, CPUPct: st.CPUPct / cores,
			CPUMilli: int(st.CPUPct*10 + 0.5), MemMB: st.MemMB})
	}
	h := a.host.Last()
	dev := proto.Sample{At: now, CPUPct: h.CPUBusyPct, MemMB: h.MemTotalMB - h.MemAvailMB, MemTotalMB: h.MemTotalMB}
	if d, ok := a.host.Device(); ok {
		dev.CPUPct, dev.MemMB, dev.MemTotalMB = d.CPUBusyPct, d.MemTotalMB-d.MemAvailMB, d.MemTotalMB
	}
	dev.CPUMilli = int(dev.CPUPct/100*cores*1000 + 0.5)
	samples = append(samples, dev, proto.Sample{At: now, Instance: "*", CPUPct: meshlyPct / cores,
		CPUMilli: int(meshlyPct*10 + 0.5), MemMB: meshlyMem, MemTotalMB: dev.MemTotalMB})

	traffic := a.tun.TakeTraffic()
	a.mu.Lock()
	a.attachTraffic(samples, traffic)
	a.usage = usage
	a.samples = append(a.samples, samples...)
	if over := len(a.samples) - maxSamples; over > 0 {
		a.samples = a.samples[over:]
	}
	a.mu.Unlock()
}

// attachTraffic puts what visitors asked each app (by endpoint) on the reading
// of its copy here: a machine runs at most one copy of an app. A copy with no
// reading this time (its stats failed) keeps it for the next one; an app no
// longer here is dropped. a.mu held.
func (a *Agent) attachTraffic(samples []proto.Sample, traffic map[string]proto.Traffic) {
	if a.trafficCarry == nil {
		a.trafficCarry = map[string]proto.Traffic{}
	}
	for ep, t := range traffic {
		c := a.trafficCarry[ep]
		c.Add(t)
		a.trafficCarry[ep] = c
	}
	if len(a.trafficCarry) == 0 {
		return
	}
	endpointOf, here := map[string]string{}, map[string]bool{}
	for _, s := range a.desired.Instances {
		if s.Endpoint != "" {
			endpointOf[s.ID] = s.Endpoint
			here[s.Endpoint] = true
		}
	}
	for i := range samples {
		ep := endpointOf[samples[i].Instance]
		if t, ok := a.trafficCarry[ep]; ok && ep != "" {
			samples[i].Traffic = &t
			delete(a.trafficCarry, ep)
		}
	}
	for ep := range a.trafficCarry {
		if !here[ep] {
			delete(a.trafficCarry, ep)
		}
	}
}

// sentUpTo drops the readings a sync delivered: everything up to and including at.
func (a *Agent) sentUpTo(at int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	i := 0
	for i < len(a.samples) && a.samples[i].At <= at {
		i++
	}
	a.samples = a.samples[i:]
}
