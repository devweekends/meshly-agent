package agent

// Lab sessions (contracts/labs-api.yaml): on a machine with the labs role,
// each of a session's machines is a Firecracker microVM (internal/microvm)
// with the guest agent (internal/labguest) as its init.
//
// A lab with one machine starts from a snapshot. Its first session makes the
// template, once per lab version: the image becomes a disk with the guest
// agent in it, the machine boots, runs the lab's setup and boot scripts, and
// is snapshotted. Every session then restores that snapshot on a reflink copy
// of the template's disk (the VPS disk store, internal/vpsdisk), in a
// fraction of a second.
//
// A lab with more machines (up to five) boots them, each from a reflink copy
// of its image's disk, on a private network of their own: a bridge with one
// TAP device per machine, no address on the host and no way out. Each machine
// gets 10.66.0.N and the others' names. Their setup runs as in Edorax's
// desktop app: the other machines first, in order, then the main one.
//
// A machine with vm: true (Docker and Kubernetes labs) gets Docker's engine
// started before its setup, and the images listed with -labs-vm-images loaded,
// as Edorax's own lab VM has them; its image edorax-labvm is replaced by
// -labs-vm-image, since every lab machine here is a VM already.
//
// Stopping keeps a session's disks; starting again boots from them and runs
// the boot scripts. Not yet: the jailer, and sessions that survive an agent
// restart.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"fyp/internal/labguest"
	"fyp/internal/microvm"
	"fyp/internal/proto"
	wire "fyp/internal/tunnel"
	"fyp/internal/vpsdisk"
)

const (
	labBootArgs    = "console=ttyS0 reboot=k panic=1 quiet loglevel=1 init=" + labguest.InitPath
	labSetupSecs   = 420 // as Edorax's runtimes allow a lab's setup
	labBootSecs    = 60
	labDiskMB      = 8192 // a template's disk: a sparse file, it takes only what it holds
	labStoreGB     = 100
	labGuestWait   = 90 * time.Second
	labRestoreWait = 30 * time.Second
	labNetPrefix   = "10.66.0."
	labPreloadDir  = "/var/lib/cc-labs/images" // in a VM lab's disk: images Docker loads before setup
)

// labVMStart starts Docker's engine in a vm: true machine, without systemd,
// loads the images baked into it, and waits until Docker answers. containerd
// starts first and on its own, as systemd starts it on a normal machine: a
// containerd that Docker's engine starts itself gets only 15 seconds, which a
// busy lab machine can miss. Each may take up to two minutes here: on a loaded
// host, a first boot took 28 s and containerd alone 20 s.
const labVMStart = `if command -v dockerd >/dev/null 2>&1; then
  if ! docker info >/dev/null 2>&1; then
    sock=/run/containerd/containerd.sock
    if command -v containerd >/dev/null 2>&1; then
      [ -S $sock ] || (setsid containerd >/var/log/containerd.log 2>&1 &)
      for i in $(seq 1 600); do [ -S $sock ] && break; sleep 0.2; done
    fi
    if [ -S $sock ]; then (setsid dockerd --containerd=$sock >/var/log/dockerd.log 2>&1 &)
    else (setsid dockerd >/var/log/dockerd.log 2>&1 &); fi
    for i in $(seq 1 600); do docker info >/dev/null 2>&1 && break; sleep 0.2; done
  fi
  for f in ` + labPreloadDir + `/*.tar; do [ -f "$f" ] && docker load -q -i "$f" && rm -f "$f"; done
  docker info >/dev/null 2>&1 || { echo "Docker did not start:"; tail -5 /var/log/dockerd.log; exit 1; }
fi`

// labVMStartSecs bounds labVMStart: two waits of up to two minutes, then the image loads.
const labVMStartSecs = 300

// LabsVM is how vm: true machines are made (Docker and Kubernetes labs).
type LabsVM struct {
	Image    string   // replaces the image edorax-labvm (default docker.io/library/ubuntu:24.04)
	Packages []string // added to such a machine's packages (default: Docker's engine and its tools)
	Images   []string // container images loaded into Docker before setup (the lab has no network)
}

type labManager struct {
	fc, kernel, guest, podman string
	local                     string // the only folder file:// images may come from ("" = none)
	vm                        LabsVM
	dir                       string // stateDir/labs
	notify                    func()
	key                       string // what every template's key includes: the agent's tools

	mu        sync.Mutex
	store     *vpsdisk.Store
	opened    bool // the disk store was opened (ensureOpen)
	sessions  map[string]*labSession
	templates map[string]*labTemplate

	whyMu sync.Mutex
	why   string // why this machine can't run labs, when it can't (problem)
}

type labSession struct {
	spec   proto.LabSpec
	dir    string                      // run/ID: one folder per machine, for its sockets, console and disk link
	disks  map[string]string           // each machine's disk in the store
	vms    map[string]*microvm.Machine // each running machine
	net    []string                    // its private network's devices: the bridge, then the TAPs
	cancel context.CancelFunc
	busy   bool // a start or a stop is under way
	gone   bool // no longer wanted: whoever finishes last cleans up
	report proto.LabReport
}

type labTemplate struct {
	dir  string
	done chan struct{}
	err  error
	at   time.Time
}

// LabToolsDir is where the installers put the lab tools, in the agent's state
// folder (meshly join, the Meshly app's install-agent.sh): firecracker,
// vmlinux and labguest. The -labs-* flags, when given, are used instead.
const LabToolsDir = "labs-tools"

// installedLabTools is the installers' lab tools, when all three are there.
func installedLabTools(stateDir string) (fc, kernel, guest string) {
	dir := filepath.Join(stateDir, LabToolsDir)
	paths := []string{filepath.Join(dir, "firecracker"), filepath.Join(dir, "vmlinux"), filepath.Join(dir, "labguest")}
	for _, p := range paths {
		if st, err := os.Stat(p); err != nil || !st.Mode().IsRegular() {
			return "", "", ""
		}
	}
	return paths[0], paths[1], paths[2]
}

// newLabManager returns nil when this agent has no lab tools. It only checks
// that KVM and the tools are there: the disk store opens the first time the
// owner shares the machine with labs (ensureOpen), so a laptop that never
// does sets nothing up.
func newLabManager(fc, kernel, guest, podman, local string, vm LabsVM, stateDir string, notify func()) *labManager {
	if fc == "" && kernel == "" && guest == "" {
		return nil
	}
	if vm.Image == "" {
		vm.Image = "docker.io/library/ubuntu:24.04"
	}
	if vm.Packages == nil {
		vm.Packages = []string{"docker.io", "iptables", "iproute2", "ca-certificates"}
	}
	m := &labManager{fc: fc, kernel: kernel, guest: guest, podman: podman, local: local, vm: vm, dir: filepath.Join(stateDir, "labs"),
		notify: notify, sessions: map[string]*labSession{}, templates: map[string]*labTemplate{}}
	if why := m.check(); why != "" {
		m.setProblem(why)
		log.Printf("labs: this machine can't run labs: %s", why)
	}
	return m
}

// problem is why this machine can't run labs, or "".
func (m *labManager) problem() string {
	m.whyMu.Lock()
	defer m.whyMu.Unlock()
	return m.why
}

func (m *labManager) setProblem(why string) {
	m.whyMu.Lock()
	m.why = why
	m.whyMu.Unlock()
}

// check: KVM opens, and the three tools are there, without touching the disk.
func (m *labManager) check() string {
	if !kvmWorks() {
		return kvmProblem()
	}
	for _, f := range []string{m.fc, m.kernel, m.guest} {
		if st, err := os.Stat(f); err != nil {
			return "a lab tool is missing: " + err.Error()
		} else if !st.Mode().IsRegular() {
			return "a lab tool is not a file: " + f
		}
	}
	return ""
}

// kvmProblem says why /dev/kvm doesn't open, with the likely cause in WSL,
// where Windows laptops run the agent.
func kvmProblem() string {
	why := "/dev/kvm doesn't open here"
	if b, err := os.ReadFile("/proc/version"); err == nil && strings.Contains(strings.ToLower(string(b)), "microsoft") {
		why += " (in WSL 2 it needs Windows 11, a CPU with virtualization switched on, and nestedVirtualization not turned off in .wslconfig)"
	}
	return why
}

// ensureOpen opens the disk store the first time a lab needs it (labsLoop,
// while the owner shares the machine); a failure becomes why the machine
// can't run labs.
func (m *labManager) ensureOpen() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.opened || m.problem() != "" {
		return
	}
	m.opened = true
	if why := m.open(); why != "" {
		m.setProblem(why)
		log.Printf("labs: this machine can't run labs: %s", why)
		m.notify()
	}
}

// open reads the tools for the templates' key and opens the disk store. It
// also stops machines and networks a previous run of the agent left behind:
// sessions don't survive a restart.
func (m *labManager) open() string {
	h := sha256.New()
	for _, f := range []string{m.fc, m.kernel, m.guest} {
		b, err := os.ReadFile(f)
		if err != nil {
			return err.Error()
		}
		h.Write(b)
	}
	vmCfg, _ := json.Marshal(m.vm)
	h.Write(vmCfg)
	m.key = hex.EncodeToString(h.Sum(nil))
	st, err := vpsdisk.OpenStore(m.dir, labStoreGB)
	if err != nil {
		return "the disk store: " + err.Error()
	}
	m.store = st
	run := filepath.Join(m.dir, "run")
	filepath.WalkDir(run, func(path string, d os.DirEntry, err error) error {
		if err == nil && d.Name() == "pid" {
			killLeftover(path)
		}
		return nil
	})
	removeLeftoverNets()
	os.RemoveAll(run)
	os.RemoveAll(filepath.Join(st.Dir, "sessions"))
	for _, d := range []string{run, filepath.Join(st.Dir, "sessions"), filepath.Join(st.Dir, "templates")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err.Error()
		}
	}
	return ""
}

func killLeftover(pidFile string) {
	b, err := os.ReadFile(pidFile)
	if err != nil {
		return
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	if comm, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid)); pid > 1 && err == nil && strings.HasPrefix(string(comm), "firecracker") {
		syscall.Kill(pid, syscall.SIGKILL)
	}
}

// --- private networks: device names start with ccl, which nothing else uses

func labNetNames(id string, machines int) []string {
	short := strings.TrimPrefix(id, "lab_")
	if len(short) > 8 {
		short = short[:8]
	}
	names := []string{"cclb" + short}
	for i := 0; i < machines; i++ {
		names = append(names, "cclt"+short+strconv.Itoa(i))
	}
	return names
}

func ipLink(args ...string) error {
	out, err := exec.Command("ip", append([]string{"link"}, args...)...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("ip link %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// makeNet makes a session's private network: a bridge with no address on
// the host (so the machines reach each other and nothing else), and one TAP
// device on it per machine. The host's firewall doesn't see its traffic.
func makeNet(names []string) error {
	removeNet(names)
	bridge := names[0]
	if err := ipLink("add", bridge, "type", "bridge"); err != nil {
		return err
	}
	ipLink("set", bridge, "type", "bridge", "nf_call_iptables", "0", "nf_call_ip6tables", "0", "nf_call_arptables", "0")
	if err := ipLink("set", bridge, "up"); err != nil {
		return err
	}
	for _, tap := range names[1:] {
		if out, err := exec.Command("ip", "tuntap", "add", "dev", tap, "mode", "tap").CombinedOutput(); err != nil {
			return fmt.Errorf("ip tuntap add %s: %v: %s", tap, err, strings.TrimSpace(string(out)))
		}
		if err := ipLink("set", tap, "master", bridge); err != nil {
			return err
		}
		if err := ipLink("set", tap, "up"); err != nil {
			return err
		}
	}
	return nil
}

func removeNet(names []string) {
	for i := len(names) - 1; i >= 0; i-- {
		exec.Command("ip", "link", "del", names[i]).Run()
	}
}

func removeLeftoverNets() {
	out, _ := exec.Command("ip", "-o", "link", "show").Output()
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		name, _, _ := strings.Cut(strings.TrimSuffix(f[1], ":"), "@")
		if strings.HasPrefix(name, "cclb") || strings.HasPrefix(name, "cclt") {
			exec.Command("ip", "link", "del", name).Run()
		}
	}
}

// hostInfo is what the host report says about labs.
func (m *labManager) hostInfo() (ok bool, why, arch string) {
	if m == nil {
		return false, "", runtime.GOARCH
	}
	why = m.problem()
	return why == "", why, runtime.GOARCH
}

func (m *labManager) reports() []proto.LabReport {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []proto.LabReport
	for _, s := range m.sessions {
		out = append(out, s.report)
	}
	return out
}

// reconcile makes this machine's sessions what the control plane lists.
func (m *labManager) reconcile(ctx context.Context, want []proto.LabSpec) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	wanted := map[string]bool{}
	for _, spec := range want {
		wanted[spec.ID] = true
		s := m.sessions[spec.ID]
		if s != nil && s.spec.Generation != spec.Generation { // reset: fresh machines
			m.dropLocked(s)
			s = nil
		}
		if s == nil {
			s = &labSession{spec: spec, dir: filepath.Join(m.dir, "run", spec.ID), disks: map[string]string{}, vms: map[string]*microvm.Machine{},
				report: proto.LabReport{ID: spec.ID, Generation: spec.Generation, State: proto.LabPreparing, Step: "queued"}}
			m.sessions[spec.ID] = s
			if why := m.problem(); why != "" || !m.opened {
				if why == "" {
					why = "its disk store is not open"
				}
				s.report.State, s.report.Error = proto.LabFailed, "this machine can't run labs: "+why
				continue
			}
			if spec.Power == proto.VPSOn {
				m.startLocked(ctx, s, true)
			} else {
				s.report.State = proto.LabStopped
			}
			continue
		}
		s.spec = spec
		if s.busy {
			continue
		}
		switch {
		case spec.Power != proto.VPSOn && s.report.State == proto.LabReady:
			m.stopLocked(s)
		case spec.Power == proto.VPSOn && s.report.State == proto.LabStopped:
			m.startLocked(ctx, s, len(s.disks) == 0) // a session never started starts afresh
		}
	}
	for id, s := range m.sessions {
		if !wanted[id] {
			m.dropLocked(s)
			delete(m.sessions, id)
		}
	}
}

// dropLocked throws a session's machines, network and disks away, now or,
// while a start or a stop is under way, when it ends.
func (m *labManager) dropLocked(s *labSession) {
	s.gone = true
	if s.cancel != nil {
		s.cancel()
	}
	if !s.busy {
		s.cleanup()
	}
}

func (s *labSession) stopMachines() {
	for name, vm := range s.vms {
		vm.Stop()
		delete(s.vms, name)
	}
	removeNet(s.net)
	s.net = nil
}

func (s *labSession) cleanup() {
	s.stopMachines()
	os.RemoveAll(s.dir)
	for _, d := range s.disks {
		os.Remove(d)
	}
	s.disks = map[string]string{}
}

func (m *labManager) progress(s *labSession, step string, percent int, detail string) {
	m.mu.Lock()
	s.report.State, s.report.Step, s.report.Percent, s.report.Detail, s.report.Error = proto.LabPreparing, step, percent, detail, ""
	m.mu.Unlock()
	m.notify()
}

func (m *labManager) startLocked(ctx context.Context, s *labSession, fresh bool) {
	s.busy = true
	sctx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.report.State, s.report.Error = proto.LabPreparing, ""
	go func() {
		var err error
		if len(s.spec.Machines) == 1 {
			err = m.startOne(sctx, s, fresh)
		} else {
			err = m.startMany(sctx, s, fresh)
		}
		m.mu.Lock()
		s.busy = false
		switch {
		case s.gone:
			s.cleanup()
		case err != nil:
			log.Printf("labs: %s: %v", s.spec.ID, err)
			s.stopMachines()
			s.report = proto.LabReport{ID: s.spec.ID, Generation: s.spec.Generation, State: proto.LabFailed, Error: err.Error()}
		default:
			s.report = proto.LabReport{ID: s.spec.ID, Generation: s.spec.Generation, State: proto.LabReady}
		}
		m.mu.Unlock()
		m.notify()
	}()
}

func (m *labManager) stopLocked(s *labSession) {
	s.busy = true
	vms := map[string]*microvm.Machine{}
	for k, v := range s.vms {
		vms[k] = v
	}
	spec := s.spec
	go func() {
		for _, machine := range spec.Machines {
			if vm := vms[machine.Name]; vm != nil && machine.Shutdown != "" {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				execGuest(ctx, vm, labguest.Request{Script: machine.Shutdown, Timeout: 10})
				cancel()
			}
		}
		m.mu.Lock()
		s.stopMachines()
		s.busy = false
		if s.gone {
			s.cleanup()
		} else {
			s.report = proto.LabReport{ID: s.spec.ID, Generation: s.spec.Generation, State: proto.LabStopped}
		}
		m.mu.Unlock()
		m.notify()
	}()
}

func vcpus(cpus float64) int { return int(min(2, max(1, math.Ceil(cpus)))) }

// prepared is a machine as it is made: a vm: true machine with edorax-labvm
// becomes the agent's VM image, with Docker's engine added.
func (m *labManager) prepared(machine proto.LabMachineSpec) proto.LabMachineSpec {
	if !machine.VM {
		return machine
	}
	name := machine.Image[strings.LastIndex(machine.Image, "/")+1:]
	if strings.HasPrefix(name, "edorax-labvm") {
		machine.Image = m.vm.Image
	}
	machine.Packages = append(append([]string(nil), m.vm.Packages...), machine.Packages...)
	return machine
}

// startOne brings a one-machine session up: restored from its lab's
// template, or booted from its own disk after a stop.
func (m *labManager) startOne(ctx context.Context, s *labSession, fresh bool) error {
	machine := m.prepared(s.spec.Machines[0])
	dir := filepath.Join(s.dir, machine.Name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	link := filepath.Join(dir, microvm.DiskName)
	var vm *microvm.Machine
	var err error
	if fresh {
		m.progress(s, "image", 5, "preparing the lab")
		t, err := m.template(ctx, "snap", machine, func(step string, percent int, detail string) { m.progress(s, step, percent, detail) })
		if err != nil {
			return err
		}
		m.progress(s, "boot", 90, "starting the machine")
		if _, err := m.sessionDisk(s, machine.Name, filepath.Join(t.dir, microvm.DiskName), link); err != nil {
			return err
		}
		if vm, err = microvm.Restore(ctx, m.fc, dir, filepath.Join(t.dir, "vm.snap"), filepath.Join(t.dir, "vm.mem")); err != nil {
			return err
		}
	} else {
		m.progress(s, "boot", 50, "starting the machine again")
		vm, err = microvm.Boot(ctx, microvm.Config{Firecracker: m.fc, Dir: dir, Kernel: m.kernel, BootArgs: labBootArgs,
			VCPUs: vcpus(machine.CPUs), MemMiB: machine.MemMB, GuestCID: 3})
		if err != nil {
			return err
		}
	}
	m.track(s, machine.Name, vm)
	limit := labRestoreWait
	if !fresh {
		limit = labGuestWait
	}
	if err := waitGuest(ctx, vm, limit); err != nil {
		return err
	}
	if fresh {
		// Copies of one snapshot share its identity: give this one its own.
		execGuest(ctx, vm, labguest.Request{Script: labFreshID, Timeout: 5})
		return nil
	}
	return m.bootScripts(ctx, []proto.LabMachineSpec{machine}, map[string]*microvm.Machine{machine.Name: vm})
}

const labFreshID = `tr -d - < /proc/sys/kernel/random/uuid > /etc/machine-id`

// sessionDisk makes a machine's disk for a session: a reflink copy of its
// template's, linked into the machine's folder.
func (m *labManager) sessionDisk(s *labSession, name, from, link string) (string, error) {
	disk := filepath.Join(m.store.Dir, "sessions", s.spec.ID+"-"+name+".ext4")
	os.Remove(disk)
	if err := vpsdisk.Clone(from, disk); err != nil {
		return "", err
	}
	m.mu.Lock()
	s.disks[name] = disk
	m.mu.Unlock()
	os.Remove(link)
	return disk, os.Symlink(disk, link)
}

func (m *labManager) track(s *labSession, name string, vm *microvm.Machine) {
	os.WriteFile(filepath.Join(vm.Dir, "pid"), []byte(strconv.Itoa(vm.PID())), 0o600)
	m.mu.Lock()
	s.vms[name] = vm
	m.mu.Unlock()
}

// startMany brings a session with more machines up on its private network:
// fresh disks (or, after a stop, their own), all booted together, then their
// setup (fresh only: the others first, in order, then the main machine) and
// their boot scripts.
func (m *labManager) startMany(ctx context.Context, s *labSession, fresh bool) error {
	machines := make([]proto.LabMachineSpec, len(s.spec.Machines))
	for i, mm := range s.spec.Machines {
		machines[i] = m.prepared(mm)
	}
	if fresh {
		for i, machine := range machines {
			m.progress(s, "image", 5+40*i/len(machines), "preparing "+machine.Name)
			t, err := m.template(ctx, "disk", machine, func(step string, percent int, detail string) {
				m.progress(s, step, 5+40*i/len(machines), machine.Name+": "+detail)
			})
			if err != nil {
				return fmt.Errorf("%s: %w", machine.Name, err)
			}
			dir := filepath.Join(s.dir, machine.Name)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return err
			}
			if _, err := m.sessionDisk(s, machine.Name, filepath.Join(t.dir, microvm.DiskName), filepath.Join(dir, microvm.DiskName)); err != nil {
				return err
			}
		}
	}
	m.progress(s, "boot", 50, "starting the machines")
	names := labNetNames(s.spec.ID, len(machines))
	m.mu.Lock()
	s.net = names
	m.mu.Unlock()
	if err := makeNet(names); err != nil {
		return err
	}
	var hosts []string
	for i, machine := range machines {
		hosts = append(hosts, machine.Name+"@"+labNetPrefix+strconv.Itoa(i+2))
	}
	type booted struct {
		name string
		vm   *microvm.Machine
		err  error
	}
	results := make(chan booted, len(machines))
	for i, machine := range machines {
		go func() {
			ip := labNetPrefix + strconv.Itoa(i+2)
			args := fmt.Sprintf("%s ip=%s:::255.255.255.0:%s:eth0:off labs.hostname=%s labs.hosts=%s",
				labBootArgs, ip, machine.Name, machine.Name, strings.Join(hosts, ","))
			vm, err := microvm.Boot(ctx, microvm.Config{Firecracker: m.fc, Dir: filepath.Join(s.dir, machine.Name), Kernel: m.kernel,
				BootArgs: args, VCPUs: vcpus(machine.CPUs), MemMiB: machine.MemMB, GuestCID: 3,
				TAP: names[i+1], MAC: fmt.Sprintf("02:cc:00:00:00:%02x", i+2)})
			if err == nil {
				m.track(s, machine.Name, vm)
				err = waitGuest(ctx, vm, labGuestWait)
			}
			results <- booted{machine.Name, vm, err}
		}()
	}
	vms := map[string]*microvm.Machine{}
	var firstErr error
	for range machines {
		r := <-results
		if r.err != nil && firstErr == nil {
			firstErr = fmt.Errorf("%s: %w", r.name, r.err)
		}
		vms[r.name] = r.vm
	}
	if firstErr != nil {
		return firstErr
	}
	if fresh {
		m.progress(s, "setup", 70, "running the lab's setup")
		order := []proto.LabMachineSpec{}
		var main proto.LabMachineSpec
		for _, machine := range machines {
			if machine.Main {
				main = machine
			} else {
				order = append(order, machine)
			}
		}
		order = append(order, main)
		for _, machine := range order {
			vm := vms[machine.Name]
			execGuest(ctx, vm, labguest.Request{Script: labFreshID, Timeout: 5})
			if err := m.vmStart(ctx, machine, vm); err != nil {
				return err
			}
			if machine.Setup == "" {
				continue
			}
			r, err := execGuest(ctx, vm, labguest.Request{Script: machine.Setup, Timeout: labSetupSecs})
			if err != nil {
				return fmt.Errorf("%s's setup: %w", machine.Name, err)
			}
			if r.ExitCode != 0 {
				return fmt.Errorf("%s's setup failed (exit %d): %s", machine.Name, r.ExitCode, lastLines(r.Output, 3))
			}
		}
	} else {
		for _, machine := range machines {
			if err := m.vmStart(ctx, machine, vms[machine.Name]); err != nil {
				return err
			}
		}
	}
	return m.bootScripts(ctx, machines, vms)
}

// vmStart starts Docker's engine in a vm: true machine.
func (m *labManager) vmStart(ctx context.Context, machine proto.LabMachineSpec, vm *microvm.Machine) error {
	if !machine.VM {
		return nil
	}
	r, err := execGuest(ctx, vm, labguest.Request{Script: labVMStart, Timeout: labVMStartSecs})
	if err != nil {
		return err
	}
	if r.ExitCode != 0 {
		return fmt.Errorf("%s: %s", machine.Name, lastLines(r.Output, 4))
	}
	return nil
}

// bootScripts runs each machine's boot script, as Edorax's runtimes do after
// setup and on every start; their exit codes don't stop the lab.
func (m *labManager) bootScripts(ctx context.Context, machines []proto.LabMachineSpec, vms map[string]*microvm.Machine) error {
	for _, machine := range machines {
		vm := vms[machine.Name]
		if machine.VM {
			if err := m.vmStart(ctx, machine, vm); err != nil {
				return err
			}
		}
		if machine.Boot != "" {
			execGuest(ctx, vm, labguest.Request{Script: machine.Boot, Timeout: labBootSecs})
		}
	}
	return nil
}

// templateKey is what makes two lab machines start from the same template.
// A "disk" template is the image's disk alone; a "snap" one is also booted,
// set up and snapshotted.
func (m *labManager) templateKey(kind string, machine proto.LabMachineSpec) string {
	parts := map[string]any{"v": 2, "kind": kind, "tools": m.key, "arch": runtime.GOARCH, "image": machine.Image,
		"packages": machine.Packages, "build": machine.Build, "vm": machine.VM}
	if kind == "snap" {
		parts["setup"], parts["boot"], parts["name"] = machine.Setup, machine.Boot, machine.Name
		parts["mem"], parts["vcpus"] = machine.MemMB, vcpus(machine.CPUs)
		if machine.VM {
			parts["vmstart"] = labVMStart // Docker's engine runs in the snapshot
		}
	}
	b, _ := json.Marshal(parts)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:12])
}

// template returns a lab machine's template, made once: concurrent first
// sessions of one lab wait for the same one.
func (m *labManager) template(ctx context.Context, kind string, machine proto.LabMachineSpec, progress func(string, int, string)) (*labTemplate, error) {
	key := m.templateKey(kind, machine)
	m.mu.Lock()
	t := m.templates[key]
	if t != nil {
		select {
		case <-t.done: // finished: its error is safe to read
			if t.err != nil && time.Since(t.at) > time.Minute {
				t = nil // failed a while ago: try again
			}
		default:
		}
	}
	if t == nil {
		t = &labTemplate{dir: filepath.Join(m.store.Dir, "templates", key), done: make(chan struct{})}
		m.templates[key] = t
		go func() {
			t.err = m.build(t, kind, machine, progress)
			t.at = time.Now()
			if t.err != nil {
				// Logged here too: the session that asked for it may be gone already.
				log.Printf("labs: the %s template of %s (%s) failed: %v", kind, machine.Name, key, t.err)
			}
			close(t.done)
		}()
	}
	m.mu.Unlock()
	select {
	case <-t.done:
		return t, t.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// build makes a template. A template from an earlier run of the agent is used
// as it is.
func (m *labManager) build(t *labTemplate, kind string, machine proto.LabMachineSpec, progress func(string, int, string)) error {
	ready := filepath.Join(t.dir, "ready")
	if _, err := os.Stat(ready); err == nil {
		return nil
	}
	os.RemoveAll(t.dir)
	run, mnt := filepath.Join(t.dir, "run"), filepath.Join(t.dir, "mnt")
	for _, d := range []string{run, mnt} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	disk := filepath.Join(t.dir, microvm.DiskName)
	if kind == "disk" {
		progress("image", 10, "making the lab's disk from "+machine.Image)
		if err := m.rootfs(machine, disk, mnt, filepath.Base(t.dir)); err != nil {
			return fmt.Errorf("the lab's image: %w", err)
		}
		os.RemoveAll(run)
		os.RemoveAll(mnt)
		return os.WriteFile(ready, []byte(machine.Image+"\n"), 0o600)
	}
	// A snapshot template starts from its image's disk template, made once per
	// image, packages and build script: another version of the same lab, or
	// another lab on the same image, only runs its own setup.
	ctx := context.Background()
	dt, err := m.template(ctx, "disk", machine, progress)
	if err != nil {
		return err
	}
	if err := vpsdisk.Clone(filepath.Join(dt.dir, microvm.DiskName), disk); err != nil {
		return err
	}
	if err := os.Symlink(disk, filepath.Join(run, microvm.DiskName)); err != nil {
		return err
	}
	progress("boot", 50, "starting the lab's machine for the first time")
	vm, err := microvm.Boot(ctx, microvm.Config{Firecracker: m.fc, Dir: run, Kernel: m.kernel,
		BootArgs: labBootArgs + " labs.hostname=" + machine.Name, VCPUs: vcpus(machine.CPUs), MemMiB: machine.MemMB, GuestCID: 3})
	if err != nil {
		return err
	}
	defer vm.Stop()
	if err := waitGuest(ctx, vm, labGuestWait); err != nil {
		return err
	}
	if err := m.vmStart(ctx, machine, vm); err != nil {
		return err
	}
	if machine.Setup != "" {
		progress("setup", 65, "running the lab's setup")
		r, err := execGuest(ctx, vm, labguest.Request{Script: machine.Setup, Timeout: labSetupSecs})
		if err != nil {
			return err
		}
		if r.ExitCode != 0 {
			return fmt.Errorf("the lab's setup failed (exit %d): %s", r.ExitCode, lastLines(r.Output, 3))
		}
	}
	if machine.Boot != "" {
		execGuest(ctx, vm, labguest.Request{Script: machine.Boot, Timeout: labBootSecs})
	}
	progress("setup", 85, "saving the prepared machine")
	if err := vm.Pause(ctx); err != nil {
		return err
	}
	if err := vm.Snapshot(ctx, filepath.Join(t.dir, "vm.snap"), filepath.Join(t.dir, "vm.mem")); err != nil {
		return err
	}
	vm.Stop()
	os.RemoveAll(run)
	os.RemoveAll(mnt)
	return os.WriteFile(ready, []byte(machine.Image+"\n"), 0o600)
}

// rootfs makes a template's disk: from an OCI image through Podman (its
// packages and build script run in a container with network, once), or, for
// development, from an ext4 file (image "file:///path/rootfs.ext4") in the
// folder the machine's owner allowed (-labs-local-images): anywhere else, a
// lab could read the machine's own files, another customer's VPS disk among
// them. Then the guest agent goes in as init, the machine gets its name, and
// a vm: true machine gets its container images.
func (m *labManager) rootfs(machine proto.LabMachineSpec, disk, mnt, key string) error {
	if path, ok := strings.CutPrefix(machine.Image, "file://"); ok {
		real, err := filepath.EvalSymlinks(path)
		allowed, aerr := filepath.EvalSymlinks(m.local)
		if m.local == "" || err != nil || aerr != nil || !strings.HasPrefix(real, allowed+string(filepath.Separator)) {
			return errors.New("local images (file://) are off on this machine, or this one is outside the allowed folder")
		}
		if out, err := exec.Command("cp", "--sparse=always", real, disk).CombinedOutput(); err != nil {
			return fmt.Errorf("%v: %s", err, lastLines(string(out), 2))
		}
		if err := vpsdisk.MountImage(disk, mnt); err != nil {
			return err
		}
	} else {
		if err := vpsdisk.CreateImage(disk, labDiskMB); err != nil {
			return err
		}
		if err := vpsdisk.MountImage(disk, mnt); err != nil {
			return err
		}
		if err := m.bake(machine, mnt, "fyp-labbake-"+key); err != nil {
			vpsdisk.Unmount(mnt)
			return err
		}
	}
	err := installGuest(mnt, m.guest, machine.Name)
	if err == nil && machine.VM {
		err = m.preload(mnt)
	}
	if uerr := vpsdisk.Unmount(mnt); err == nil {
		err = uerr
	}
	return err
}

// preload saves the container images vm: true machines need into the disk;
// Docker loads them before the lab's setup (the lab has no network).
func (m *labManager) preload(mnt string) error {
	if len(m.vm.Images) == 0 {
		return nil
	}
	dir := filepath.Join(mnt, labPreloadDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for i, image := range m.vm.Images {
		image = qualified(image)
		if out, err := exec.Command(m.podman, "pull", "-q", image).CombinedOutput(); err != nil {
			return fmt.Errorf("pulling %s: %s", image, lastLines(string(out), 2))
		}
		tar := filepath.Join(dir, strconv.Itoa(i)+".tar")
		if out, err := exec.Command(m.podman, "save", "--format", "docker-archive", "-o", tar, image).CombinedOutput(); err != nil {
			return fmt.Errorf("saving %s: %s", image, lastLines(string(out), 2))
		}
	}
	return nil
}

// installScript installs packages with apt or dnf, whichever the image has,
// as Edorax's desktop app does. The control plane checked the names. With
// Docker's engine in the list, iptables is set to the legacy backend: the
// guest kernel's packet filter is iptables, not nftables.
func installScript(packages []string) string {
	if len(packages) == 0 {
		return ""
	}
	p := strings.Join(packages, " ")
	return `set -e
if command -v apt-get >/dev/null 2>&1; then
  export DEBIAN_FRONTEND=noninteractive
  apt-get update
  apt-get install -y --no-install-recommends ` + p + `
  apt-get clean; rm -rf /var/lib/apt/lists/*
elif command -v dnf >/dev/null 2>&1; then
  dnf install -y ` + p + ` && dnf clean all
else
  echo "this image has neither apt-get nor dnf" >&2; exit 1
fi
if [ -x /usr/sbin/iptables-legacy ] && command -v update-alternatives >/dev/null 2>&1; then
  update-alternatives --set iptables /usr/sbin/iptables-legacy >/dev/null 2>&1 || true
  update-alternatives --set ip6tables /usr/sbin/ip6tables-legacy >/dev/null 2>&1 || true
fi
set +e
`
}

// qualified spells out an image the way Docker reads it: Edorax writes
// ubuntu:24.04, which Docker takes from Docker Hub, and Podman can refuse a
// short name when it can't ask which registry is meant.
func qualified(image string) string {
	first, rest, ok := strings.Cut(image, "/")
	switch {
	case !ok:
		return "docker.io/library/" + image
	case strings.ContainsAny(first, ".:") || first == "localhost":
		return image
	default:
		return "docker.io/" + first + "/" + rest
	}
}

// bake fills mnt with the image's files after its packages and build script.
func (m *labManager) bake(machine proto.LabMachineSpec, mnt, name string) error {
	machine.Image = qualified(machine.Image)
	podman := func(args ...string) (string, error) {
		out, err := exec.Command(m.podman, args...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	podman("rm", "-f", name)
	defer podman("rm", "-f", name)
	if script := installScript(machine.Packages) + machine.Build; strings.TrimSpace(script) != "" {
		if out, err := podman("run", "--name", name, "--network", "host", "--entrypoint", "bash", machine.Image, "-c", script); err != nil {
			return fmt.Errorf("packages and build: %s", lastLines(out, 3))
		}
	} else if out, err := podman("create", "--name", name, machine.Image); err != nil {
		return fmt.Errorf("%s", lastLines(out, 3))
	}
	export := exec.Command(m.podman, "export", name)
	untar := exec.Command("tar", "-x", "-p", "--numeric-owner", "-f", "-", "-C", mnt)
	pipe, err := export.StdoutPipe()
	if err != nil {
		return err
	}
	untar.Stdin = pipe
	var exportErr, untarErr strings.Builder
	export.Stderr, untar.Stderr = &exportErr, &untarErr
	if err := untar.Start(); err != nil {
		return err
	}
	if err := export.Run(); err != nil {
		untar.Wait()
		return fmt.Errorf("export: %v %s", err, lastLines(exportErr.String(), 2))
	}
	if err := untar.Wait(); err != nil {
		return fmt.Errorf("tar: %v %s", err, lastLines(untarErr.String(), 2))
	}
	return nil
}

// installGuest puts the guest agent in a mounted lab disk, names the machine,
// and makes the folders its init mounts on.
func installGuest(root, guest, name string) error {
	b, err := os.ReadFile(guest)
	if err != nil {
		return err
	}
	dst := filepath.Join(root, labguest.InitPath)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(dst, b, 0o755); err != nil {
		return err
	}
	for _, d := range []string{"proc", "sys", "dev", "run", "tmp", "etc"} {
		os.MkdirAll(filepath.Join(root, d), 0o755)
	}
	os.Chmod(filepath.Join(root, "tmp"), 0o1777)
	if err := os.WriteFile(filepath.Join(root, "etc/hostname"), []byte(name+"\n"), 0o644); err != nil {
		return err
	}
	hosts := "127.0.0.1 localhost\n::1 localhost ip6-localhost ip6-loopback\n127.0.1.1 " + name + "\n"
	return os.WriteFile(filepath.Join(root, "etc/hosts"), []byte(hosts), 0o644)
}

// waitGuest waits for the guest agent to answer a ping.
func waitGuest(ctx context.Context, vm *microvm.Machine, limit time.Duration) error {
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		select {
		case <-vm.Done():
			return fmt.Errorf("the machine stopped while starting; see %s", filepath.Join(vm.Dir, microvm.ConsoleLog))
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		try, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		conn, err := vm.DialVsock(try, labguest.Port)
		cancel()
		if err == nil {
			conn.SetDeadline(time.Now().Add(2 * time.Second))
			_, err = labguest.Ping(conn)
			conn.Close()
			if err == nil {
				return nil
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	return fmt.Errorf("the machine's agent did not answer within %s", limit)
}

func execGuest(ctx context.Context, vm *microvm.Machine, req labguest.Request) (labguest.ExecResult, error) {
	dial, cancel := context.WithTimeout(ctx, 5*time.Second)
	conn, err := vm.DialVsock(dial, labguest.Port)
	cancel()
	if err != nil {
		return labguest.ExecResult{}, err
	}
	defer conn.Close()
	return labguest.Exec(conn, req)
}

// vmFor is a running session's machine, for a tunnel stream: the one named,
// or the main machine.
func (m *labManager) vmFor(lab, machine string) (*microvm.Machine, error) {
	if m == nil {
		return nil, errors.New("this machine doesn't run labs")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sessions[lab]
	switch {
	case s == nil:
		return nil, errors.New("this machine doesn't keep that lab session")
	case s.report.State != proto.LabReady:
		return nil, errors.New("that lab session isn't running")
	}
	if machine == "" {
		for _, mm := range s.spec.Machines {
			if mm.Main {
				machine = mm.Name
			}
		}
	}
	vm := s.vms[machine]
	if vm == nil {
		return nil, errors.New("that lab session has no running machine " + strconv.Quote(machine))
	}
	return vm, nil
}

// evict stops a ready session's machines because the owner needs the memory
// (ownerguard.go) and reports it failed with why, so it is not started again:
// the control plane ends it, and its disks go once it is no longer listed.
// A session that is starting or stopping is left alone.
func (m *labManager) evict(id, why string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sessions[id]
	if s == nil || s.busy || s.report.State != proto.LabReady {
		return false
	}
	s.stopMachines()
	s.report = proto.LabReport{ID: s.spec.ID, Generation: s.spec.Generation, State: proto.LabFailed, Error: why}
	return true
}

// stopAll stops every lab machine and network, when the agent stops.
func (m *labManager) stopAll() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.sessions {
		s.stopMachines()
	}
}

// labsLoop keeps the lab sessions what the control plane lists.
func (a *Agent) labsLoop(ctx context.Context) {
	if a.labs == nil {
		return
	}
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		a.mu.Lock()
		want := append([]proto.LabSpec(nil), a.desired.Labs...)
		fresh := a.vpsFresh
		a.mu.Unlock()
		// The owner comes first: while sharing is paused, or they don't share
		// this machine with labs, no lab machine runs here, whatever the
		// control plane last said (it ends those sessions when it hears).
		if a.paused.Load() || !a.labsShare.Load() {
			want, fresh = nil, true
		} else {
			a.labs.ensureOpen() // the first time the owner shares: the disk store
		}
		if fresh { // only once the control plane has answered since this agent started
			a.labs.reconcile(ctx, want)
		}
		select {
		case <-ctx.Done():
			a.labs.stopAll()
			return
		case <-t.C:
		case <-a.labsKick:
		}
	}
}

// serveLab joins a tunnel stream to a lab machine's guest agent, byte for
// byte: the control plane speaks the guest's protocol through it.
func (a *Agent) serveLab(st net.Conn, open proto.TunnelOpen) {
	vm, err := a.labs.vmFor(open.Lab, open.Machine)
	if err != nil {
		wire.WriteLine(st, proto.TunnelReply{Error: err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	conn, err := vm.DialVsock(ctx, labguest.Port)
	cancel()
	if err != nil {
		wire.WriteLine(st, proto.TunnelReply{Error: "its machine's agent: " + err.Error()})
		return
	}
	defer conn.Close()
	wire.WriteLine(st, proto.TunnelReply{OK: true})
	st.SetDeadline(time.Time{})
	done := make(chan struct{}, 2)
	go func() { io.Copy(conn, st); done <- struct{}{} }()
	go func() { io.Copy(st, conn); done <- struct{}{} }()
	<-done
}
