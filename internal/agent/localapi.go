package agent

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/devweekends/meshly-agent/internal/labsvm"
	"github.com/devweekends/meshly-agent/internal/version"
	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// Local API: how the desktop app on the same machine talks to the agent. It
// listens on loopback only. The agent, not the app, enforces every limit: if the
// app is closed or misbehaves, the agent's rules still hold.
//
//	GET  /local/status   machine, offer, measurements, what runs here and its usage
//	POST /local/pause    stop sharing until a resume, restarts included: tell the
//	                     control plane, stop everything
//	POST /local/resume   share again
//	POST /local/limits   change the offer {cpu_milli, mem_mb}
//	POST /local/labs     run Edorax's lab sessions here, or stop {share}
//	POST /local/labs/disk  the most disk prepared labs may take {limit_gb}
//	POST /local/labs/internet  let agent sandboxes here reach the internet (the default), or not {internet}
//	POST /local/device   the whole computer's numbers, from the desktop app (Windows)

func (a *Agent) serveLocal() {
	srv := &http.Server{Addr: a.cfg.LocalAddr, Handler: a.localMux(), ReadHeaderTimeout: 5 * time.Second}
	log.Printf("local API for the desktop app on %s", a.cfg.LocalAddr)
	if err := srv.ListenAndServe(); err != nil {
		log.Printf("local API: %v", err)
	}
}

// localMux answers the local API's calls.
func (a *Agent) localMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /local/status", func(w http.ResponseWriter, r *http.Request) {
		writeLocal(w, a.sharedLocalStatus()) // statuscache.go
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
			signal(a.labsKick) // lab machines stop at once (labsLoop)
			go a.leave("owner paused sharing")
		}
		// Kept, so a restart stays paused. Sharing stops even when it can't be:
		// the owner asked for that now.
		if err := a.saveOwner(); err != nil {
			log.Printf("the pause could not be saved: %v", err)
			localError(w, http.StatusInternalServerError, "sharing is paused, but that could not be saved, so it starts again when this computer restarts: "+err.Error())
			return
		}
		writeLocal(w, a.freshLocalStatus())
	})
	mux.HandleFunc("POST /local/resume", func(w http.ResponseWriter, r *http.Request) {
		if a.paused.Swap(false) {
			log.Printf("owner resumed sharing")
			select {
			case a.resume <- struct{}{}:
			default:
			}
		}
		if err := a.saveOwner(); err != nil {
			log.Printf("the end of the pause could not be saved: %v", err)
			localError(w, http.StatusInternalServerError, "sharing is on again, but that could not be saved, so it is paused when this computer restarts: "+err.Error())
			return
		}
		writeLocal(w, a.freshLocalStatus())
	})
	// Edorax's labs: with the owner's yes, this machine runs learners' lab
	// sessions (each a set of microVMs with no internet) and nothing else, and
	// the owner earns credits for them. The control plane gives the machine
	// the labs role when it hears; turning it off ends the sessions here.
	mux.HandleFunc("POST /local/labs", func(w http.ResponseWriter, r *http.Request) {
		var c struct {
			Share *bool `json:"share"`
		}
		if err := json.NewDecoder(r.Body).Decode(&c); err != nil || c.Share == nil {
			localError(w, http.StatusBadRequest, "share (true or false) is required")
			return
		}
		if *c.Share {
			if ok, why := a.labsPossible(); !ok {
				localError(w, http.StatusConflict, "this computer can't run labs: "+why)
				return
			}
		}
		if a.labsShare.Swap(*c.Share) != *c.Share {
			if err := a.saveOwner(); err != nil {
				a.labsShare.Store(!*c.Share)
				localError(w, http.StatusInternalServerError, "could not save the choice: "+err.Error())
				return
			}
			if *c.Share {
				log.Printf("owner shares this machine with labs: it runs lab sessions and no apps")
			} else {
				log.Printf("owner stopped sharing this machine with labs: its lab sessions end")
			}
			signal(a.labsKick)
			signal(a.kick) // tell the control plane at once
		}
		writeLocal(w, a.freshLocalStatus())
	})
	mux.HandleFunc("POST /local/labs/disk", a.handleLabsDisk) // labsdisk.go
	// Agent sandboxes here reach the internet through Meshly's gateway
	// (decisions 0049, 0081): websites see the gateway's address, never this
	// machine's. It is on unless the owner turns it off; off takes the
	// running ones off at once (reconcile, within two seconds).
	mux.HandleFunc("POST /local/labs/internet", func(w http.ResponseWriter, r *http.Request) {
		var c struct {
			Internet *bool `json:"internet"`
		}
		if err := json.NewDecoder(r.Body).Decode(&c); err != nil || c.Internet == nil {
			localError(w, http.StatusBadRequest, "internet (true or false) is required")
			return
		}
		if *c.Internet {
			if why := a.labs.sandboxNetProblem(); why != "" {
				localError(w, http.StatusConflict, "this computer can't give sandboxes the internet: "+why)
				return
			}
		}
		if a.sandboxInternet.Swap(*c.Internet) != *c.Internet {
			if err := a.saveOwner(); err != nil {
				a.sandboxInternet.Store(!*c.Internet)
				localError(w, http.StatusInternalServerError, "could not save the choice: "+err.Error())
				return
			}
			if *c.Internet {
				log.Printf("owner lets agent sandboxes here reach the internet again, through Meshly's gateway")
			} else {
				log.Printf("owner took agent sandboxes here off the internet")
			}
			signal(a.labsKick)
			signal(a.kick) // tell the control plane at once
		}
		writeLocal(w, a.freshLocalStatus())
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
		was, wasChanged := [2]int{a.cfg.CPUMilli, a.cfg.MemMB}, a.offerChanged
		a.cfg.CPUMilli, a.cfg.MemMB, a.offerChanged = l.CPUMilli, l.MemMB, true
		a.mu.Unlock()
		if err := a.saveOwner(); err != nil { // kept, so a restart offers the same
			a.mu.Lock()
			a.cfg.CPUMilli, a.cfg.MemMB, a.offerChanged = was[0], was[1], wasChanged
			a.mu.Unlock()
			localError(w, http.StatusInternalServerError, "could not save the offer: "+err.Error())
			return
		}
		log.Printf("owner changed the offer to %d mCPU, %d MB", l.CPUMilli, l.MemMB)
		signal(a.kick)
		writeLocal(w, a.freshLocalStatus())
	})
	return mux
}

func writeLocal(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func localError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// labsPossible says whether this machine can run lab sessions, and why not.
// On a Mac the agent runs in the Meshly app's VM, which the app sets up again.
func (a *Agent) labsPossible() (bool, string) {
	if a.labs == nil {
		const missing = "the lab tools (Firecracker, the lab kernel and the guest agent) aren't installed"
		if osName() == "mac" {
			return false, missing + " in Meshly's VM: update the Meshly app and press Set up this Mac again in its Edorax labs card (labs need an Apple M3 chip or later, macOS 15 or later and Lima 1.0 or later)"
		}
		// Without KVM the tools wouldn't help: that is the reason to give.
		switch c := labsVM(); c.Kind {
		case labsvm.None:
			return false, c.Problem
		case labsvm.PVM:
			return false, "/dev/kvm is PVM's here, and the lab tools for it (Cloud Hypervisor and the PVM lab kernel) aren't installed: sudo meshly labs pvm installs them"
		}
		return false, missing + ": the newest Meshly app installs them the next time it starts sharing (on a server, meshly join)"
	}
	why := a.labs.problem()
	return why == "", why
}

// The owner's choices that outlive a restart, in owner.json: whether lab
// sessions may run here, and what the machine offers and the disk prepared
// labs may take once the owner changed them (0: not changed, the -cpu, -mem
// and -labs-store-gb flags say). Until the owner chooses, the flags say. meshly join drops the offer and
// a pause (cmd/meshly forgetOffer): what join asked for is the newer choice.
type ownerChoices struct {
	LabsShare bool `json:"labs_share"`
	// Paused: the owner paused sharing and hasn't resumed it. The agent then
	// starts paused, whatever started it (the computer, an update, the app).
	Paused     bool `json:"paused,omitempty"`
	CPUMilli   int  `json:"cpu_milli,omitempty"`
	MemMB      int  `json:"mem_mb,omitempty"`
	LabsDiskGB int  `json:"labs_disk_gb,omitempty"`
	// SandboxInternetOff: the owner turned agent sandboxes' internet off
	// here (meshly labs internet off). It is on by default, through Meshly's
	// gateway (decision 0081); an older agent's sandbox_internet is ignored.
	SandboxInternetOff bool `json:"sandbox_internet_off,omitempty"`
}

func (a *Agent) loadOwner() {
	a.labsShare.Store(a.cfg.LabsShare)
	a.sandboxInternet.Store(true)
	if b, err := os.ReadFile(filepath.Join(a.cfg.StateDir, "owner.json")); err == nil {
		var c ownerChoices
		if json.Unmarshal(b, &c) == nil {
			a.labsShare.Store(c.LabsShare)
			a.paused.Store(c.Paused)
			a.sandboxInternet.Store(!c.SandboxInternetOff)
			if c.CPUMilli > 0 && c.MemMB > 0 { // Run caps it at what the machine has
				a.mu.Lock()
				a.cfg.CPUMilli, a.cfg.MemMB, a.offerChanged = c.CPUMilli, c.MemMB, true
				a.mu.Unlock()
			}
			if c.LabsDiskGB > 0 {
				a.mu.Lock()
				a.labsDiskGB = c.LabsDiskGB
				a.mu.Unlock()
				if a.labs != nil {
					a.labs.setDiskLimit(c.LabsDiskGB)
				}
			}
		}
	}
	if a.labsShare.Load() {
		if ok, why := a.labsPossible(); !ok {
			log.Printf("labs: shared with labs, but this machine can't run them: %s", why)
		}
	}
}

// startPaused applies a pause kept from before this agent started. A machine
// that has just joined shares: its owner set it up again after the pause.
func (a *Agent) startPaused(joined bool) {
	if !a.paused.Load() {
		return
	}
	if joined {
		a.paused.Store(false)
		if err := a.saveOwner(); err != nil {
			log.Printf("the end of the pause could not be saved: %v", err)
		}
		return
	}
	log.Printf("sharing is paused, as the owner left it: nothing runs here until they resume it (the Meshly app, or meshly resume)")
	// As leave does: nothing the control plane asked for before stands.
	a.mu.Lock()
	a.desired = proto.SyncResponse{Version: a.desired.Version, Mode: a.desired.Mode}
	a.mu.Unlock()
}

func (a *Agent) saveOwner() error {
	// One at a time, each reading the choices once it may write: a pause and a
	// resume close together must not leave the older one in the file.
	a.ownerMu.Lock()
	defer a.ownerMu.Unlock()
	c := ownerChoices{LabsShare: a.labsShare.Load(), Paused: a.paused.Load(), SandboxInternetOff: !a.sandboxInternet.Load()}
	a.mu.Lock()
	if a.offerChanged {
		c.CPUMilli, c.MemMB = a.cfg.CPUMilli, a.cfg.MemMB
	}
	c.LabsDiskGB = a.labsDiskGB
	a.mu.Unlock()
	b, _ := json.MarshalIndent(c, "", "  ")
	tmp := filepath.Join(a.cfg.StateDir, "owner.json.tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(a.cfg.StateDir, "owner.json"))
}

func (a *Agent) localStatus() localStatus {
	reports := map[string]string{}
	for _, r := range a.report() {
		reports[r.ID] = r.State
	}
	vpsStates := map[string]string{}
	for _, r := range a.vpsReports() {
		vpsStates[r.ID] = r.State
	}
	labStates := map[string]string{}
	for _, r := range a.labs.reports() {
		labStates[r.ID] = r.State
	}
	labsOK, labsWhy := a.labsPossible()
	labsDisk := a.labs.disk()
	var labsDownloads *labsDownloads
	if a.labsShare.Load() {
		labsDownloads = a.labs.downloads()
	}
	host := a.host.Last()
	cores := float64(runtime.NumCPU())
	maxCPU, maxMem := a.host.MaxOffer()
	a.mu.Lock()
	defer a.mu.Unlock()
	st := localStatus{Version: version.String(), LocalStatus: proto.LocalStatus{
		MachineID: a.id.MachineID, Name: a.cfg.Name, Paused: a.paused.Load(),
		LastSyncOK: a.lastSyncOK, LastError: a.lastErr, RuntimeError: a.runtimeErr,
		OfferCPUMilli: a.cfg.CPUMilli, OfferMemMB: a.cfg.MemMB, MaxCPUMilli: maxCPU, MaxMemMB: maxMem,
		ReserveMemMB: a.host.Reserve(host.MemTotalMB), Host: host,
		Instances: []proto.LocalInstance{},
	}}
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
	// Lab sessions kept here (labs.go): the size of their machines, not
	// whose they are. While paused or not shared, none run (labsLoop).
	st.Labs = localLabs{Disk: labsDisk, Downloads: labsDownloads, LocalLabs: proto.LocalLabs{Share: a.labsShare.Load(), Possible: labsOK, Problem: labsWhy, NoTools: a.labs == nil, Waiting: a.labs.diskWait(),
		Internet: a.sandboxInternet.Load(), InternetProblem: a.labs.sandboxNetProblem()}}
	if !st.Paused && st.Labs.Share {
		for _, l := range a.desired.Labs {
			cpu, mem := 0, 0
			for _, m := range l.Machines {
				cpu += 1000 * vcpus(m.CPUs)
				mem += m.MemMB
			}
			state := labStates[l.ID]
			if state == "" {
				state = proto.LabPreparing
			}
			if l.Power == proto.VPSOff {
				state = proto.LabStopped
			} else {
				st.Labs.Running++
				st.Labs.MemMB += mem
			}
			st.Instances = append(st.Instances, proto.LocalInstance{ID: l.ID, Kind: "lab", State: state, CPUMilli: cpu, MemMB: mem})
		}
	}
	return st
}
