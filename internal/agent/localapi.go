package agent

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"runtime"
	"time"

	"fyp/internal/proto"
)

// Local API: how the desktop app on the same machine talks to the agent. It
// listens on loopback only. The agent, not the app, enforces every limit: if the
// app is closed or misbehaves, the agent's rules still hold.
//
//	GET  /local/status   machine, offer, measurements, what runs here and its usage
//	POST /local/pause    stop sharing: tell the control plane, stop everything
//	POST /local/resume   share again
//	POST /local/limits   change the offer {cpu_milli, mem_mb}
//	POST /local/device   the whole computer's numbers, from the desktop app (Windows)

func (a *Agent) serveLocal() {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /local/status", func(w http.ResponseWriter, r *http.Request) {
		writeLocal(w, a.localStatus())
	})
	mux.HandleFunc("POST /local/device", func(w http.ResponseWriter, r *http.Request) {
		var d proto.DeviceReport
		if err := json.NewDecoder(r.Body).Decode(&d); err != nil || d.MemTotalMB <= 0 || d.CPUBusyPct < 0 || d.CPUBusyPct > 100 {
			http.Error(w, `{"error":"cpu_busy_pct (0 to 100) and mem_total_mb are required"}`, http.StatusBadRequest)
			return
		}
		a.host.SetDevice(d)
		writeLocal(w, map[string]string{"ok": "device noted"})
	})
	mux.HandleFunc("POST /local/pause", func(w http.ResponseWriter, r *http.Request) {
		if !a.paused.Swap(true) {
			signal(a.kick)
			go a.leave("owner paused sharing")
		}
		writeLocal(w, a.localStatus())
	})
	mux.HandleFunc("POST /local/resume", func(w http.ResponseWriter, r *http.Request) {
		if a.paused.Swap(false) {
			log.Printf("owner resumed sharing")
			select {
			case a.resume <- struct{}{}:
			default:
			}
		}
		writeLocal(w, a.localStatus())
	})
	mux.HandleFunc("POST /local/limits", func(w http.ResponseWriter, r *http.Request) {
		var l proto.LocalLimits
		if err := json.NewDecoder(r.Body).Decode(&l); err != nil || l.CPUMilli <= 0 || l.MemMB <= 0 {
			http.Error(w, `{"error":"cpu_milli and mem_mb must be positive"}`, http.StatusBadRequest)
			return
		}
		// What is offered must be possible: no more than this machine has.
		if maxCPU, maxMem := a.host.MaxOffer(); l.CPUMilli > maxCPU || l.MemMB > maxMem {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]any{"error": fmt.Sprintf("this machine can share at most %d mCPU and %d MB", maxCPU, maxMem),
				"max_cpu_milli": maxCPU, "max_mem_mb": maxMem})
			return
		}
		a.mu.Lock()
		a.cfg.CPUMilli, a.cfg.MemMB = l.CPUMilli, l.MemMB
		a.mu.Unlock()
		log.Printf("owner changed the offer to %d mCPU, %d MB", l.CPUMilli, l.MemMB)
		signal(a.kick)
		writeLocal(w, a.localStatus())
	})
	srv := &http.Server{Addr: a.cfg.LocalAddr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	log.Printf("local API for the desktop app on %s", a.cfg.LocalAddr)
	if err := srv.ListenAndServe(); err != nil {
		log.Printf("local API: %v", err)
	}
}

func writeLocal(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (a *Agent) localStatus() proto.LocalStatus {
	reports := map[string]string{}
	for _, r := range a.report() {
		reports[r.ID] = r.State
	}
	vpsStates := map[string]string{}
	for _, r := range a.vpsReports() {
		vpsStates[r.ID] = r.State
	}
	host := a.host.Last()
	cores := float64(runtime.NumCPU())
	maxCPU, maxMem := a.host.MaxOffer()
	a.mu.Lock()
	defer a.mu.Unlock()
	st := proto.LocalStatus{
		MachineID: a.id.MachineID, Name: a.cfg.Name, Paused: a.paused.Load(),
		LastSyncOK: a.lastSyncOK, LastError: a.lastErr, RuntimeError: a.runtimeErr,
		OfferCPUMilli: a.cfg.CPUMilli, OfferMemMB: a.cfg.MemMB, MaxCPUMilli: maxCPU, MaxMemMB: maxMem,
		ReserveMemMB: a.host.Reserve(host.MemTotalMB), Host: host,
		Instances: []proto.LocalInstance{},
	}
	// The owner sees sizes and usage, not whose apps run here.
	for _, s := range a.desired.Instances {
		state := reports[s.ID]
		if state == "" {
			state = proto.StateAssigned
		}
		u := a.usage[s.ID]
		st.Instances = append(st.Instances, proto.LocalInstance{ID: s.ID, Kind: s.Kind, State: state,
			CPUMilli: s.CPUMilli, MemMB: s.MemMB, CPUPct: u.CPUPct / cores, MemUsed: u.MemMB})
		st.MeshlyCPUPct += u.CPUPct / cores
		st.MeshlyMemMB += u.MemMB
	}
	// VPSs kept here, with the room they hold (vps.go).
	for _, s := range a.desired.VPS {
		state := vpsStates[s.ID]
		if state == "" {
			state = proto.VPSCreating
		}
		st.Instances = append(st.Instances, proto.LocalInstance{ID: s.ID, Kind: "vps", State: state, CPUMilli: s.CPUMilli, MemMB: s.MemMB})
	}
	return st
}
