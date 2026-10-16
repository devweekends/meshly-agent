package agent

import (
	"encoding/json"
	"log"
	"net/http"
	"time"

	"fyp/internal/proto"
)

// Local API: how the desktop app on the same machine talks to the agent. It
// listens on loopback only. The agent, not the app, enforces every limit: if the
// app is closed or misbehaves, the agent's rules still hold.
//
//	GET  /local/status   machine, mode, offer, host measurements, what runs here
//	POST /local/pause    stop sharing: tell the control plane, stop everything
//	POST /local/resume   share again
//	POST /local/limits   change the offer {cpu_milli, mem_mb}

func (a *Agent) serveLocal() {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /local/status", func(w http.ResponseWriter, r *http.Request) {
		writeLocal(w, a.localStatus())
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
	host := a.host.Last()
	a.mu.Lock()
	defer a.mu.Unlock()
	st := proto.LocalStatus{
		MachineID: a.id.MachineID, Name: a.cfg.Name, Mode: a.id.Mode, Paused: a.paused.Load(),
		LastSyncOK: a.lastSyncOK, LastError: a.lastErr,
		OfferCPUMilli: a.cfg.CPUMilli, OfferMemMB: a.cfg.MemMB,
		ReserveMemMB: a.host.Reserve(host.MemTotalMB), Host: host,
		Instances: []proto.LocalInstance{},
	}
	for _, s := range a.desired.Instances {
		state := reports[s.ID]
		if state == "" {
			state = proto.StateAssigned
		}
		st.Instances = append(st.Instances, proto.LocalInstance{ID: s.ID, Workload: s.Workload, Kind: s.Kind,
			State: state, CPUMilli: s.CPUMilli, MemMB: s.MemMB})
	}
	return st
}
