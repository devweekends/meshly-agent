package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"sync"
	"time"
)

// Device sampler: every 2 s it reads the whole computer's CPU and memory from
// Windows (inside WSL the agent only sees its virtual machine), hands them to
// the agent, asks the agent how much Meshly uses, and keeps the last 10 minutes
// for the live graphs.

const (
	deviceEvery = 2 * time.Second
	deviceKeep  = 300 // 10 minutes of points
)

type devicePoint struct {
	T         int64   `json:"t"`
	CPUPct    float64 `json:"cpu_pct"`     // whole computer
	MemUsedMB int     `json:"mem_used_mb"` // whole computer
	MemTotal  int     `json:"mem_total_mb"`
	MeshlyCPU float64 `json:"meshly_cpu_pct"` // Meshly's containers, share of the whole computer
	MeshlyMem int     `json:"meshly_mem_mb"`
	Agent     bool    `json:"agent"` // the agent answered
}

var history struct {
	mu  sync.Mutex
	pts []devicePoint
}

func deviceLoop() {
	client := &http.Client{Timeout: 1500 * time.Millisecond}
	t := time.NewTicker(deviceEvery)
	defer t.Stop()
	for range t.C {
		p := devicePoint{T: time.Now().UnixMilli()}
		cpu, total, avail, ok := readDevice()
		if ok {
			p.CPUPct, p.MemTotal, p.MemUsedMB = cpu, total, total-avail
			body, _ := json.Marshal(map[string]any{"cpu_busy_pct": cpu, "mem_total_mb": total, "mem_avail_mb": avail, "disk_free_mb": diskFreeMB()})
			if resp, err := client.Post(currentConfig().AgentAPI+"/local/device", "application/json", bytes.NewReader(body)); err == nil {
				resp.Body.Close()
			}
		}
		if resp, err := client.Get(currentConfig().AgentAPI + "/local/status"); err == nil {
			var st struct {
				Host struct {
					CPUBusyPct float64 `json:"cpu_busy_pct"`
					MemTotalMB int     `json:"mem_total_mb"`
					MemAvailMB int     `json:"mem_avail_mb"`
				} `json:"host"`
				MeshlyCPUPct float64 `json:"meshly_cpu_pct"`
				MeshlyMemMB  int     `json:"meshly_mem_mb"`
			}
			if json.NewDecoder(resp.Body).Decode(&st) == nil {
				p.Agent, p.MeshlyCPU, p.MeshlyMem = true, st.MeshlyCPUPct, st.MeshlyMemMB
				if !ok { // no Windows numbers: show the agent's own machine
					p.CPUPct, p.MemTotal, p.MemUsedMB = st.Host.CPUBusyPct, st.Host.MemTotalMB, st.Host.MemTotalMB-st.Host.MemAvailMB
				}
			}
			resp.Body.Close()
		}
		history.mu.Lock()
		history.pts = append(history.pts, p)
		if over := len(history.pts) - deviceKeep; over > 0 {
			history.pts = history.pts[over:]
		}
		history.mu.Unlock()
	}
}

func handleDeviceHistory(w http.ResponseWriter, r *http.Request) {
	history.mu.Lock()
	pts := append([]devicePoint{}, history.pts...)
	history.mu.Unlock()
	writeJSON(w, 200, pts)
}
