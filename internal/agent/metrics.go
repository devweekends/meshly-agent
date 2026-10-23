package agent

import (
	"context"
	"log"
	"runtime"
	"time"

	"fyp/internal/proto"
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

	a.mu.Lock()
	a.usage = usage
	a.samples = append(a.samples, samples...)
	if over := len(a.samples) - maxSamples; over > 0 {
		a.samples = a.samples[over:]
	}
	a.mu.Unlock()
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
