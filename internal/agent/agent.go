// Package agent runs on every machine that shares capacity: a provider's laptop
// (inside WSL on Windows) or an organization's Linux server. It asks the control
// plane what to run (long-polled sync), makes the machine match, reports back
// with metrics, and keeps one Piko tunnel per app it serves. It only ever dials out.
//
// Files map to the parts in the design (LLD):
//
//	enroller.go    enroller and identity file
//	hostreport.go  host reporter (CPU and memory of the machine and the device)
//	metrics.go     metrics collector (device, the platform's share, each container)
//	ownerguard.go  owner guard: owner priority and eviction
//	syncclient.go  sync client (long-poll)
//	state.go       local state cache
//	reconciler.go  reconciler
//	runtime.go     runtime driver (Podman)
//	tunnel.go      tunnel manager (Piko's Go library)
//	localapi.go    local API for the desktop app
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/devweekends/meshly-agent/internal/labsvm"
	"github.com/devweekends/meshly-agent/internal/microvm"
	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

type Config struct {
	CP           string // control plane URL
	Key          string // enrollment key, used once
	Name         string
	CPUMilli     int // what the owner offers
	MemMB        int
	ReserveMemMB int // kept free for the owner (Meshly); 0 = automatic
	StateDir     string
	RuntimeBin   string
	PikoURL      string // Piko's upstream address, where tunnels connect
	LocalAddr    string // local API for the desktop app
	// Builder machines (builder.go): Railpack, and the BuildKit it builds on.
	RailpackBin  string
	BuildKitHost string // e.g. docker-container://buildkit
	// VPSStoreGB is the most the VPS store may grow to when it is an XFS
	// image (vpsdisk.OpenStore); it takes only what its disks use.
	VPSStoreGB int
	// VPSWriteLog serves VPS disks through NBD, every write logged and sent
	// to the hub within seconds (decision 0022), where the machine can.
	VPSWriteLog bool
	// Lab machines (labs.go): Firecracker, the guest kernel and the guest
	// agent (cmd/labguest) built for this machine's CPU. All three or none.
	LabsFirecracker string
	LabsKernel      string
	LabsGuest       string
	// LabsJailer is Firecracker's jailer, which starts each lab machine in
	// a jail of its own inside a Podman container; "": the one beside
	// Firecracker. LabsUnjailed runs them as root on the host instead
	// (development only).
	LabsJailer   string
	LabsUnjailed bool
	// LabsVMM picks what runs lab machines: "" picks by /dev/kvm (labTools),
	// "firecracker" or "cloud-hypervisor" for development. LabsCloudHypervisor
	// is Cloud Hypervisor's binary, used in place of LabsFirecracker then.
	LabsVMM             string
	LabsCloudHypervisor string
	// LabsLocalImages is the one folder lab images may come from as files
	// (file://, for development); empty: none.
	LabsLocalImages string
	// LabsVM is how vm: true lab machines (Docker, systemd, storage) are made.
	LabsVM LabsVM
	// LabsStoreGB is the most the lab store keeps: past it, the least
	// recently used lab templates go. 0: DefaultLabsStoreGB; below 0: no limit.
	LabsStoreGB int
	// LabsPodman bakes lab images (a labs-only machine runs no app
	// containers, so its RuntimeBin may be a stand-in).
	LabsPodman string
	// LabsShare: run lab sessions from the first start, until the owner
	// chooses otherwise (their choice is kept in owner.json and wins).
	LabsShare bool
}

type Agent struct {
	cfg  Config
	id   identity
	rt   Driver
	host *HostReporter
	tun  *Tunnels
	http *http.Client

	status statusCache // the local API's status, shared by its callers (statuscache.go)

	mu            sync.Mutex
	offerChanged  bool // the owner set the offer (POST /local/limits): owner.json keeps it
	labsDiskGB    int  // the owner's limit for the labs' disk (POST /local/labs/disk); 0: not set
	desired       proto.SyncResponse
	trafficCarry  map[string]proto.Traffic // by endpoint, until a copy's reading carries it (metrics.go)
	starting      map[string]bool
	startErr      map[string]string
	evicted       map[string]string
	lastSent      string
	lastSentHost  proto.HostReport
	lastSyncOK    int64
	lastErr       string
	lastEvict     time.Time
	lastHostKick  time.Time
	logCursor     map[string]int64 // per instance: its newest log line the control plane has (Unix ns)
	runtimeErr    string           // set while the container runtime keeps failing
	listFails     int
	samples       []proto.Sample           // metrics readings not yet delivered
	usage         map[string]ContainerStat // latest reading per instance
	answered      map[string]int           // instance -> host port its app answered on (reconciler.go)
	health        map[string]*healthState  // per copy with a health check (health.go)
	healthTargets map[string]healthTarget  // the copies to check, as the reconciler last saw them
	restarting    map[string]bool          // copies being restarted for failing their checks
	builds        map[string]*buildRun     // builder machines: the builds given (builder.go)
	registry      string                   // the control plane's registry this machine has a login for
	lastBuildKick time.Time
	vps           *vpsManager // this machine's VPSs (vps.go)
	labs          *labManager // this machine's lab sessions (labs.go); nil unless it was given the tools
	// vpsFresh: the desired state came from the control plane since this agent
	// started, so a VPS it no longer lists may be stopped (vps.go, rule 2).
	vpsFresh bool
	// The fence outside the agent (vpsfence.go): startedAt is when this agent
	// started; leaseFrom, the beat an earlier agent left (zero: none); beatAt,
	// when this one last touched it (all three under mu). fenceAt and
	// fenceStarted are the VPS loop's own: when it last made sure the fence
	// keeper runs, and whether it started one.
	startedAt    time.Time
	leaseFrom    time.Time
	beatAt       time.Time
	beatFailed   atomic.Bool
	fenceAt      time.Time
	fenceStarted bool
	fenceNoScope atomic.Bool // systemd-run couldn't start the fence keeper in a scope here

	ownerMu   sync.Mutex  // held while owner.json is written (localapi.go)
	paused    atomic.Bool // the owner paused sharing: kept in owner.json
	labsShare atomic.Bool // the owner lets lab sessions run here (localapi.go)
	// sandboxInternet: agent sandboxes here may reach the internet, through
	// their filter and Meshly's gateway (decisions 0049, 0081, localapi.go):
	// on unless the owner turned it off.
	sandboxInternet atomic.Bool
	resume          chan struct{}
	kick            chan struct{} // ends the held sync early to report a change
	reconcile       chan struct{}
	vpsKick         chan struct{} // the VPS manager looks again at once
	labsKick        chan struct{} // the lab manager looks again at once
	tunnelKick      chan struct{} // the tunnel loop looks again at once (a new VPS or lab session)
}

func New(cfg Config) *Agent {
	os.MkdirAll(cfg.StateDir, 0o700)
	return &Agent{
		cfg:        cfg,
		startedAt:  time.Now(),
		http:       &http.Client{},
		host:       &HostReporter{ReserveMemMB: cfg.ReserveMemMB},
		starting:   map[string]bool{},
		startErr:   map[string]string{},
		evicted:    map[string]string{},
		answered:   map[string]int{},
		health:     map[string]*healthState{},
		restarting: map[string]bool{},
		logCursor:  map[string]int64{},
		builds:     map[string]*buildRun{},
		resume:     make(chan struct{}, 1),
		kick:       make(chan struct{}, 1),
		reconcile:  make(chan struct{}, 1),
		vpsKick:    make(chan struct{}, 1),
		labsKick:   make(chan struct{}, 1),
		tunnelKick: make(chan struct{}, 1),
		tun:        &Tunnels{URL: cfg.PikoURL},
	}
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (a *Agent) Run(ctx context.Context) error {
	joined, err := a.loadOrEnroll(ctx)
	if err != nil {
		return err
	}
	a.rt = &Podman{Bin: a.cfg.RuntimeBin, Machine: a.id.MachineID, EnvDir: filepath.Join(a.cfg.StateDir, "env"),
		GuardApps: !orgServer(a.cfg.Key)}
	if a.cfg.VPSStoreGB <= 0 {
		a.cfg.VPSStoreGB = 200
	}
	a.vps = newVPSManager(a.cfg.RuntimeBin, a.id.MachineID, a.cfg.StateDir, a.cfg.VPSStoreGB, func() {
		signal(a.vpsKick)
		signal(a.kick) // report the change at once
	})
	a.vps.wgDir = wgKeyDir
	a.vps.hub = &hubClient{base: strings.TrimSuffix(a.cfg.CP, "/"), token: a.id.Token, http: &http.Client{Timeout: 10 * time.Minute}}
	a.vps.writeLog = a.cfg.VPSWriteLog
	// Stopping, the agent leaves VPS disks' devices to the next one: the
	// kernel holds their I/O until it takes them over.
	defer a.vps.stopServers()
	a.labs = newLabManager(a.labTools(), a.cfg.LabsPodman, a.cfg.LabsLocalImages, a.cfg.LabsVM, a.cfg.StateDir, func() {
		signal(a.labsKick)
		signal(a.kick) // report the change at once
	})
	if a.labs != nil && a.cfg.LabsStoreGB != 0 {
		a.labs.storeMB = max(0, a.cfg.LabsStoreGB) << 10
	}
	if a.labs != nil {
		a.labs.copier = a.vps                      // volumes' copies go through its copy endpoints (decision 0067)
		a.labs.internetOK = a.sandboxInternet.Load // on unless the owner said meshly labs internet off
		// The app reports every few seconds; a figure some minutes old still
		// says more about the owner's disk than none, an older one doesn't
		// (the app was quit, and the owner may have freed or filled the disk).
		a.labs.hostFreeMB = func() int {
			if d, _ := a.host.Device(); d.DiskFreeMB > 0 && time.Since(time.UnixMilli(d.At)) < labDiskReportFresh {
				return d.DiskFreeMB
			}
			return -1
		}
	}
	defer a.labs.stopAll()
	a.loadState()
	// The beat an earlier agent left is this one's lease (vpsfence.go): its VPSs
	// stay fenced from the start when the control plane last answered over
	// vpsFence ago.
	if lease, ok := readBeat(a.cfg.StateDir); ok {
		a.mu.Lock()
		a.leaseFrom = lease
		a.mu.Unlock()
		if age := time.Since(lease); age > vpsFence {
			log.Printf("the control plane last answered %s ago: VPSs here stay paused or stopped until it answers again", age.Round(time.Second))
		}
	}
	a.loadOwner()
	a.startPaused(joined)
	a.host.Read()
	time.Sleep(time.Second)
	a.host.Read() // two readings give a first CPU figure
	if maxCPU, maxMem := a.host.MaxOffer(); a.cfg.CPUMilli > maxCPU || a.cfg.MemMB > maxMem {
		a.cfg.CPUMilli, a.cfg.MemMB = min(a.cfg.CPUMilli, maxCPU), min(a.cfg.MemMB, maxMem)
		log.Printf("offer capped to what this machine has: %d mCPU, %d MB", a.cfg.CPUMilli, a.cfg.MemMB)
	}
	log.Printf("agent for %s starting; desired version %d", a.id.MachineID, a.desired.Version)

	go a.reconcileLoop(ctx)
	go a.watchLoop(ctx)
	go a.metricsLoop(ctx)
	go a.healthLoop(ctx)
	go a.vpsLoop(ctx)
	go a.labsLoop(ctx)
	go a.copyLoop(ctx)
	go a.autoUpdateLoop(ctx) // servers keep themselves current (autoupdate.go)
	go a.volumeCopyLoop(ctx) // sandbox volumes' copies (decision 0067)
	go a.logLoop(ctx)
	go a.tunnelLoop(ctx)
	if a.cfg.LocalAddr != "" {
		go a.serveLocal()
	}
	signal(a.reconcile)

	backoff := time.Second
	removedSaid := false // the control plane doesn't know this machine: said once
	for ctx.Err() == nil {
		if a.paused.Load() {
			select {
			case <-a.resume:
			case <-ctx.Done():
			}
			continue
		}
		resp, kicked, err := a.syncOnce(ctx, false)
		if kicked || a.paused.Load() {
			continue
		}
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			a.mu.Lock()
			a.lastErr = err.Error()
			a.mu.Unlock()
			backoff = min(backoff, a.retryMax())
			wait := backoff + time.Duration(rand.Int64N(int64(backoff)))
			if errors.Is(err, errRemoved) { // syncclient.go: say how to join again, once, and wait longer
				a.mu.Lock()
				a.lastErr = a.removedHelp()
				a.mu.Unlock()
				if !removedSaid {
					log.Print(a.removedHelp())
					removedSaid = true
				}
				wait = removedRetry
			}
			log.Printf("sync failed: %v; keeping current work, retrying in %s", err, wait.Round(time.Second))
			select {
			case <-time.After(wait):
			case <-ctx.Done():
			}
			backoff = min(backoff*2, a.retryMax())
			continue
		}
		backoff, removedSaid = time.Second, false
		a.apply(resp)
	}
	a.stopping()
	return nil
}

func (a *Agent) apply(resp proto.SyncResponse) {
	now := time.Now()
	a.mu.Lock()
	changed := resp.Version != a.desired.Version
	a.desired = resp
	a.vpsFresh = true
	a.lastSyncOK, a.lastErr = now.UnixMilli(), ""
	beat := now.Sub(a.beatAt) >= beatEvery
	if beat {
		a.beatAt = now
	}
	if changed {
		a.saveState()
		wanted := map[string]bool{}
		for _, s := range resp.Instances {
			wanted[s.ID] = true
		}
		maps.DeleteFunc(a.logCursor, func(id string, _ int64) bool { return !wanted[id] })
	}
	a.applyBuilds(resp.Builds)
	registry := resp.Registry != a.registry
	a.registry = resp.Registry
	a.mu.Unlock()
	if beat {
		a.touchBeat(now)
	}
	if registry {
		a.loginRegistry(resp.Registry)
	}
	if changed {
		log.Printf("desired state version %d: %d instance(s), %d VPS", resp.Version, len(resp.Instances), len(resp.VPS))
	}
	signal(a.reconcile)
	signal(a.vpsKick)
	signal(a.labsKick)
	signal(a.tunnelKick)
}

// report describes every desired instance as the machine sees it right now.
func (a *Agent) report() []proto.InstanceReport {
	var cs []Container
	if a.rt != nil {
		var err error
		if cs, err = a.rt.List(); err != nil {
			log.Printf("runtime: %v", err)
		}
	}
	byID := map[string]Container{}
	for _, c := range cs {
		byID[c.Instance] = c
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	out := []proto.InstanceReport{}
	for _, s := range a.desired.Instances {
		r := proto.InstanceReport{ID: s.ID}
		c, ok := byID[s.ID]
		switch {
		case a.evicted[s.ID] != "":
			r.State, r.Error = proto.StateEvicted, a.evicted[s.ID]
		case a.startErr[s.ID] != "":
			r.State, r.Error = proto.StateFailed, a.startErr[s.ID]
			r.Health, r.HealthError, r.Restarts = a.healthOf(s.ID) // set when it failed its checks
		case ok && c.State == "running":
			r.State = proto.StateRunning
			r.Tunnel = s.Endpoint != "" && a.tun.Up(s.Endpoint)
			if s.Kind == proto.KindService && c.Pid > 0 {
				if ports, err := listening(c.Pid); err == nil {
					r.Listening = ports // what the app really listens on (listening.go)
				}
			}
			if s.Health != nil {
				r.Health, r.HealthError, r.Restarts = a.healthOf(s.ID)
			}
		case ok && a.restarting[s.ID]:
			// Restarted for failing its checks: still this copy, starting over.
			r.State = proto.StateRunning
			r.Health, r.HealthError, r.Restarts = a.healthOf(s.ID)
		case ok && c.State == "exited" && s.Kind == proto.KindJob:
			code := c.ExitCode
			r.State, r.ExitCode, r.Output = proto.StateExited, &code, a.rt.Logs(c.Name)
		case ok && c.State == "exited":
			r.State, r.Error, r.Output = proto.StateFailed, fmt.Sprintf("service exited with code %d after restarts", c.ExitCode), a.rt.Logs(c.Name)
		case a.starting[s.ID] || ok:
			r.State = proto.StateStarting
		default:
			continue
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// watchLoop runs every 2 s: it measures the host, lets the owner guard act, and
// ends the held sync early when something worth reporting changed.
func (a *Agent) watchLoop(ctx context.Context) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		h := a.host.Read()
		if a.paused.Load() {
			continue
		}
		a.guardOwner(h)
		key := a.reportKey(a.report())
		labsOK, _, _ := a.labs.hostInfo()
		a.mu.Lock()
		// What runs here changed: report at once. Free capacity moved a lot: report
		// too, but at most every hostKickEvery, since a busy laptop's numbers move
		// all the time and every early report restarts the held sync.
		hostMoved := abs(h.FreeMemMB-a.lastSentHost.FreeMemMB) >= 256 ||
			abs(h.FreeCPUMilli-a.lastSentHost.FreeCPUMilli) >= max(500, runtime.NumCPU()*1000/8)
		hostKick := hostMoved && time.Since(a.lastHostKick) >= hostKickEvery
		if hostKick {
			a.lastHostKick = time.Now()
		}
		// Someone watching an app's logs needs no early report: the control plane
		// then holds each sync for a second only, and every sync carries the new
		// lines. Ending the held sync every round meant no sync ever finished, and
		// after syncFence the tunnels closed.
		// Whether lab sessions may come here changed (the owner's disk filled,
		// or has room again): report at once, so none is placed here meanwhile.
		changed := key != a.lastSent || hostKick || labsOK != a.lastSentHost.Labs
		a.mu.Unlock()
		if changed {
			signal(a.kick)
		}
	}
}

// hostKickEvery limits early reports caused only by the host's numbers moving.
const hostKickEvery = 10 * time.Second

// reportKey is what the watch loop compares with the last sync, to end the
// held sync early when something worth reporting changed.
func (a *Agent) reportKey(insts []proto.InstanceReport) string {
	return reportKeyOf(insts, a.vpsReports(), a)
}

// reportKeyOf leaves out the VPS figures that move all the time (how far
// behind its disk is): they go with every sync, at most -hold apart, and a
// sync cut short each time one moved would never finish, until the VPSs
// paused for want of word from the control plane. A change of disk mode or
// of slowing still counts.
func reportKeyOf(insts []proto.InstanceReport, vps []proto.VPSReport, a *Agent) string {
	steady := make([]proto.VPSReport, len(vps))
	for i, r := range vps {
		r.LagMS, r.BacklogBytes, r.UploadBps = 0, 0, 0
		steady[i] = r
	}
	vps = steady
	a.mu.Lock()
	runtimeErr := a.runtimeErr
	a.mu.Unlock()
	b, _ := json.Marshal(struct {
		I []proto.InstanceReport
		V []proto.VPSReport
		R string
	}{insts, vps, runtimeErr})
	return string(b)
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// touchBeat notes that the control plane answered at t, in the beat the fence
// keeper watches (vpsfence.go). A failure is logged once, until it works
// again: while it fails, the fence keeper pauses this machine's VPSs.
func (a *Agent) touchBeat(t time.Time) {
	err := touchFile(fenceBeatPath(a.cfg.StateDir), t)
	if err != nil && !a.beatFailed.Load() {
		log.Printf("vps: noting the control plane's answer for the fence keeper: %v (it pauses this machine's VPSs while this fails)", err)
	}
	a.beatFailed.Store(err != nil)
}

// leave is a planned departure (owner paused, or the agent is stopping and not
// coming back: stopping.go): tell the
// control plane first so work moves at once, then stop tunnels and containers.
func (a *Agent) leave(why string) {
	log.Printf("leaving (%s): telling the control plane, stopping tunnels and containers", why)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := a.syncOnce(ctx, true); err != nil {
		log.Printf("could not say goodbye: %v", err)
	}
	a.tun.StopAll()
	if cs, err := a.rt.List(); err == nil {
		for _, c := range cs {
			a.rt.Remove(c.Name)
		}
	}
	a.mu.Lock()
	// VPSs are left as they are (vps.go): on a pause the VPS manager stops them,
	// and an agent that is only restarting leaves them running. Clearing the
	// desired state stops nothing, since it no longer counts as fresh.
	a.desired = proto.SyncResponse{Version: a.desired.Version, Mode: a.desired.Mode}
	a.vpsFresh = false
	a.saveState()
	a.mu.Unlock()
	signal(a.vpsKick)
}

// labTools picks what runs lab machines here (internal/labsvm): Firecracker
// and the lab kernel where /dev/kvm is the CPU's, Cloud Hypervisor and the
// PVM lab kernel where it is PVM's. -labs-vmm picks one for development
// (Cloud Hypervisor on a machine with KVM, to test it). The -labs-* flags
// name the tools; without them, the installers' are used (labs.go).
func (a *Agent) labTools() labTools {
	c := a.cfg
	vmm := microvm.Firecracker
	switch c.LabsVMM {
	case string(microvm.CloudHypervisor):
		vmm = microvm.CloudHypervisor
	case "firecracker":
	default:
		if labsVM().Kind == labsvm.PVM {
			vmm = microvm.CloudHypervisor
		}
	}
	t := labTools{VMM: vmm, Bin: c.LabsFirecracker, Kernel: c.LabsKernel, Guest: c.LabsGuest, Jail: !c.LabsUnjailed}
	if vmm == microvm.CloudHypervisor {
		t.Bin = c.LabsCloudHypervisor
	}
	if t.Bin == "" && t.Kernel == "" && t.Guest == "" {
		t.Bin, t.Kernel, t.Guest = installedLabTools(c.StateDir, vmm)
	}
	if t.Jail && vmm == microvm.Firecracker {
		t.Jailer = c.LabsJailer
		if t.Jailer == "" && t.Bin != "" {
			t.Jailer = filepath.Join(filepath.Dir(t.Bin), "jailer") // the lab tools have it beside Firecracker
		}
	}
	return t
}
