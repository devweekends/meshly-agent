package agent

// Lab sessions (contracts/labs-api.yaml): on a machine with the labs role,
// each of a session's machines is a Firecracker microVM (internal/microvm)
// with the guest agent (the control plane's pkg/labguest) as its init.
//
// A lab with one machine starts from a snapshot. Its first session makes the
// template, once per lab version: the image becomes a disk with the guest
// agent in it, the machine boots, runs the lab's setup and boot scripts, and
// is snapshotted. Every session then restores that snapshot on a reflink copy
// of the template's disk (the VPS disk store, the control plane's pkg/vpsdisk), in a
// fraction of a second.
//
// A lab with more machines (up to five) boots them, each from a reflink copy
// of its image's disk, on a private network of their own: a bridge with one
// TAP device per machine, no address on the host and no way out. Each machine
// gets 10.66.0.N and the others' names. Their setup runs as in Edorax's
// desktop app: the other machines first, in order, then the main one.
//
// A machine with vm: true (Docker, systemd and storage labs) boots its own
// systemd, with the guest agent as one of its services, as Edorax's own lab
// VM boots: its image edorax-labvm is replaced by -labs-vm-image with
// -labs-vm-packages (systemd, LVM, Docker's engine and the tools those labs
// use), since every lab machine here is a VM already, and Docker gets the
// images listed with -labs-vm-images loaded before the lab's setup. Its disk
// template is booted once (a "vmdisk" template) to load those images, so the
// minutes that takes on a slow host are spent once per disk, not per lab.
//
// Every machine runs jailed (unless the agent runs with -labs-jail=false, for
// development): Firecracker's jailer starts it inside a locked-down Podman
// container (microvm.Jail), in a chroot that holds only that machine's files,
// as a user of its own, with no capabilities, no network but its lab's own
// namespace, and limits on memory, processes and CPU weight.
//
// Stopping keeps a session's disks; starting again boots from them and runs
// the boot scripts. Not yet: sessions that survive an agent restart.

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
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/devweekends/meshly-agent/internal/labsvm"
	"github.com/devweekends/meshly-agent/internal/microvm"
	"github.com/devweekends/meshly-control-plane/pkg/labguest"
	"github.com/devweekends/meshly-control-plane/pkg/proto"
	wire "github.com/devweekends/meshly-control-plane/pkg/tunnel"
	"github.com/devweekends/meshly-control-plane/pkg/vpsdisk"
)

const (
	labBootArgs = "console=ttyS0 reboot=k panic=1 quiet loglevel=1 init=" + labguest.InitPath
	// labSystemdBootArgs boots a vm: true machine's own systemd, which starts
	// the guest agent (labguest.SystemdUnit).
	labSystemdBootArgs = "console=ttyS0 reboot=k panic=1 quiet loglevel=1 init=/lib/systemd/systemd systemd.show_status=false"
	labSetupSecs       = 420 // as Edorax's runtimes allow a lab's setup
	labBootSecs        = 60
	labDiskMB          = 8192 // a template's disk: a sparse file, it takes only what it holds
	labStoreGB         = 100
	// labGuestWait is how long a machine that boots (not one restored from a
	// snapshot) has for its guest agent to answer. It returns at the first
	// answer, so it costs nothing on a fast machine; on a laptop that runs labs
	// under nested virtualization (a Mac's Lima VM), a VM lab's systemd can take
	// minutes to get there while other labs run.
	labGuestWait   = 5 * time.Minute
	labRestoreWait = 30 * time.Second
	labNetPrefix   = "10.66.0."
	labPreloadDir  = "/var/lib/cc-labs/images" // in a VM lab's disk: images Docker loads before setup
	// Jailed machines each run as a user of their own, from labJailUID on:
	// far above people's users and the ranges Podman and systemd-nspawn
	// give containers, and below 2^31. Their group reads what they share:
	// the kernel, a template's snapshot.
	labJailUID  = 1_900_000_000
	labJailUIDs = 1 << 16
	labJailGID  = labJailUID - 1
)

// labVMStart readies a vm: true machine its systemd has booted, before the
// lab's setup and boot scripts: it waits for the boot to finish, has systemd
// start Docker's engine when the machine has one, and loads any images still
// saved in the disk (-labs-vm-images: the lab has no network; a disk's first
// boot, prepareVMDisk, loads them). It says how far it got, so a run that
// runs out of time says where. Slow hosts take long: in a VM inside a VM on
// a Mac the boot took 98 s, Docker 35 s of it, and the six images 4 minutes.
//
// Docker 29's containerd image store keeps a moby-dangling@ record of each
// image loaded from Podman's docker-archive files, and docker images -f
// dangling=true lists these records as dangling images, unlike a machine
// that pulled the images (docker-limits-and-cleanup failed on it). A prune
// right after the loads removes the records and keeps the images. Only after
// loads: at later boots a prune would take the learner's dangling images.
const labVMStart = `t0=$(date +%s)
state=$(timeout 300 systemctl is-system-running --wait 2>/dev/null)
echo "boot: ${state:-unknown} after $(( $(date +%s) - t0 )) s"
if command -v dockerd >/dev/null 2>&1; then
  timeout 240 systemctl start docker.service || { echo "Docker did not start:"; journalctl -u docker -n 5 --no-pager -o cat; exit 1; }
  for i in $(seq 1 300); do docker info >/dev/null 2>&1 && break; sleep 0.2; done
  echo "docker: up after $(( $(date +%s) - t0 )) s"
  loaded=0
  for f in ` + labPreloadDir + `/*.tar; do
    [ -f "$f" ] || continue
    docker load -q -i "$f" >/dev/null && rm -f "$f" && loaded=1 && echo "loaded $f after $(( $(date +%s) - t0 )) s"
  done
  if [ "$loaded" = 1 ]; then
    docker image prune -f >/dev/null 2>&1 && echo "pruned the loads' dangling records, $(docker images -q -f dangling=true | wc -l) left"
  fi
  docker info >/dev/null 2>&1 || { echo "Docker did not answer:"; journalctl -u docker -n 5 --no-pager -o cat; exit 1; }
fi`

// labVMStartSecs bounds labVMStart: the waits for the boot and for Docker,
// then the image loads.
const labVMStartSecs = 900

// labVMPrepareSecs is the most a new VM disk's clean-up after its first boot
// may take (it syncs the disk): 120 s was too little under nested virtualization.
const labVMPrepareSecs = 600

// labVMPrepareDone ends a vm: true disk's first boot (prepareVMDisk): Docker
// stops cleanly with the images loaded, and the machine forgets this boot, as
// a cloud image does after its build: no journal, and no machine id, so each
// machine booted from the disk makes its own.
const labVMPrepareDone = `systemctl stop docker.service docker.socket containerd.service >/dev/null 2>&1 || true
journalctl --rotate >/dev/null 2>&1 || true
rm -rf /var/log/journal/*/* 2>/dev/null
: > /etc/machine-id
sync`

// LabsVM is how vm: true machines are made (Docker, systemd and storage labs).
type LabsVM struct {
	Image    string   // replaces the image edorax-labvm (default docker.io/library/ubuntu:24.04)
	Packages []string // added to such a machine's packages (default DefaultLabsVMPackages)
	Images   []string // container images loaded into Docker before setup (the lab has no network)
}

// DefaultLabsVMPackages is what a vm: true machine gets on its image, to be
// what Edorax's lab VM is (an Ubuntu cloud image with docker.io,
// docker-compose-v2 and docker-buildx) as far as Edorax's labs can tell:
// systemd, which it boots; LVM, partitions and the tools its systemd and
// storage labs use; and Docker's engine with compose and buildx.
//
// The second group are tools an Ubuntu cloud image has and ubuntu:24.04 has
// not: wget, which a check of docker-debugging-containers runs on the machine
// (the only command of the 16 VM labs the image lacked, found by mounting it
// on 2026-12-08), and common ones a learner may type (killall, fuser, lsof,
// strace, file, dig, jq, fdisk, rsync, ssh, tcpdump, lsmod, xz, bc).
var DefaultLabsVMPackages = []string{
	"systemd", "systemd-sysv", "dbus", "udev", "lvm2", "parted", "xfsprogs", "sudo", "cron",
	"python3", "curl", "iproute2", "iputils-ping", "netcat-openbsd", "less", "nano", "vim-tiny",
	"docker.io", "docker-compose-v2", "docker-buildx", "iptables", "ca-certificates",
	"wget", "psmisc", "lsof", "strace", "file", "bind9-dnsutils", "jq", "fdisk", "rsync",
	"openssh-client", "tcpdump", "kmod", "xz-utils", "bc",
}

// DefaultLabsVMImages is what Edorax's Docker labs run: the six images
// Edorax's lab VM has baked in (labs/vm in Edorax-core).
var DefaultLabsVMImages = []string{
	"alpine:3.20", "nginx:1.27-alpine", "busybox:1.36", "redis:7-alpine", "python:3.12-alpine", "node:22-alpine",
}

// DefaultLabsStoreGB is the most the lab store keeps by default: past it,
// the least recently used templates go (-labs-store-gb).
const DefaultLabsStoreGB = 20

type labManager struct {
	fc, kernel, guest, podman string      // fc: the VMM's binary, Firecracker's or Cloud Hypervisor's
	vmm                       microvm.VMM // what runs the machines (labTools)
	jail                      bool        // machines run jailed, each in a locked-down Podman container; false: as root on the host
	jailer                    string      // Firecracker's jailer, which starts it in its jail
	local                     string      // the only folder file:// images may come from ("" = none)
	vm                        LabsVM
	dir                       string // stateDir/labs
	notify                    func()
	key                       string // what every template's key includes: the agent's tools
	storeMB                   int    // the most the store keeps before old templates go (0: no limit); under mu once it runs (labsdisk.go)
	// hostFreeMB is the free space on the disk under the agent's machine as
	// the desktop app last measured it (a Mac's VM grows on the Mac's disk),
	// or -1 when nothing measures it there.
	hostFreeMB func() int
	// openBuildNet makes a bake's network (buildnet.go, decision 0068);
	// nil: startBuildNet. Tests give one without a namespace.
	openBuildNet func(name string) (*buildNet, error)

	mu        sync.Mutex
	store     *vpsdisk.Store
	opened    bool // the disk store was opened (ensureOpen)
	sessions  map[string]*labSession
	templates map[string]*labTemplate

	whyMu sync.Mutex
	why   string // why this machine can't run labs, when it can't (problem)

	vmmRoot    string // jailed: the root of the machines' containers (open)
	jailKernel string // jailed: the kernel, in the store, hard-linked into each jail
	ids        labIDs // jailed: the users the machines run as

	// bakeMu: one bake at a time, since bakes share the download caches;
	// pre: the labs' downloads, made ahead (labsprefetch.go).
	bakeMu sync.Mutex
	pre    labPrefetchState

	sandboxOnce  sync.Once
	sandboxOK    bool // the guest agent answers the sandbox ops (canSandbox)
	sandboxNetOK bool // and the net op (canSandboxNet)
	sandboxDial  bool // and the dial op (canSandboxPreview)
	sandboxEnvOK bool // and an init's CA and variables (canSandboxSecrets)
	sandboxVolOK bool // and the mount op (canSandboxVolumes)
	warming      bool // warm's goroutine is making templates
	warmTried    map[string]time.Time
	buildLogs    map[string]string // the end of each Dockerfile's last build here, by its image (sandboxdockerfile.go)
	volBusy      map[string]string // each volume a session here has, and that session (sandboxvolumes.go)
	// Volumes' copies (decision 0067, sandboxvolumecopies.go): they go
	// through the VPS manager's copy endpoints (copier); copyKick has them
	// sent at once, when a sandbox with volumes stops.
	copier      *vpsManager
	copyKick    chan struct{}
	volCopies   volumeCopies
	reflinkOnce sync.Once
	reflinkOK   bool
	// internetOK says whether the machine's owner lets sandboxes reach the
	// internet from it (meshly labs internet on; the agent's owner choices).
	internetOK func() bool

	// The certificate authority that signs for the websites sandboxes have
	// API keys for (sandboxkeys.go), read or made once.
	caOnce sync.Once
	ca     *sandboxCA
}

type labSession struct {
	spec   proto.LabSpec
	dir    string                      // run/ID: one folder per machine, for its sockets, console and disk link (not jailed)
	disks  map[string]string           // each machine's disk in the store
	vms    map[string]*microvm.Machine // each running machine
	jails  map[string]string           // jailed: each machine's jail, while it has one (claim)
	uids   map[string]int              // jailed: the user each machine runs as, while it has one
	net    []string                    // its private network's devices: the bridge, then the TAPs
	netns  string                      // jailed: the network namespace they are in (a sandbox's: its TAP's)
	cancel context.CancelFunc
	busy   bool // a start or a stop is under way
	gone   bool // no longer wanted: whoever finishes last cleans up
	report proto.LabReport
	// A sandbox's internet (sandboxnet.go): its filter while it has one, and
	// what setInternet last made it (internetKey).
	inet     *sandboxNet
	inetKey  string
	inetBusy atomic.Bool // a setInternet is under way (kickInternet)
	// A paused sandbox (sandboxpause.go): its folder in store/paused, where
	// its disk is once it has paused; whether that folder stays when the
	// session goes (the owner stopped sharing for a while); and how it last
	// woke, for its ready report.
	paused     string
	keepPaused bool
	woke       string
	// A template's build (LabSpec.TemplateOnly, sandboxdockerfile.go): the
	// end of its Dockerfile's build output, for its report.
	buildLog string
	// A sandbox's volumes (sandboxvolumes.go): how many spare disks its
	// machine has, and the volumes mounted in it while it runs.
	slots   int
	mounted []proto.LabVolume
}

type labTemplate struct {
	dir  string
	done chan struct{}
	err  error
	at   time.Time
}

// LabToolsDir is where the installers put the lab tools, in the agent's state
// folder (meshly join, the Meshly app's install-agent.sh): firecracker,
// vmlinux and labguest, and Firecracker's jailer beside them. The -labs-*
// flags, when given, are used instead.
const LabToolsDir = "labs-tools"

// LabPVMToolsDir is where a server whose /dev/kvm is PVM's keeps what runs
// its lab machines instead (meshly labs pvm, scripts/labs-pvm-tools.sh):
// cloud-hypervisor, the PVM lab kernel (vmlinux) and the guest agent.
const LabPVMToolsDir = "labs-pvm"

// installedLabTools is the installers' lab tools for vmm, when all three are
// there.
func installedLabTools(stateDir string, vmm microvm.VMM) (bin, kernel, guest string) {
	dir, bin := filepath.Join(stateDir, LabToolsDir), "firecracker"
	if vmm == microvm.CloudHypervisor {
		dir, bin = filepath.Join(stateDir, LabPVMToolsDir), "cloud-hypervisor"
	}
	paths := []string{filepath.Join(dir, bin), filepath.Join(dir, "vmlinux"), filepath.Join(dir, "labguest")}
	for _, p := range paths {
		if st, err := os.Stat(p); err != nil || !st.Mode().IsRegular() {
			return "", "", ""
		}
	}
	return paths[0], paths[1], paths[2]
}

// labTools is what runs lab machines here (Agent.labTools picks it).
type labTools struct {
	VMM                microvm.VMM
	Bin, Kernel, Guest string // the VMM's binary, the lab kernel, the guest agent
	Jail               bool   // machines run jailed (false: as root on the host, for development only)
	Jailer             string // Firecracker's jailer, when Firecracker runs them jailed
}

// newLabManager returns nil when this agent has no lab tools. It only checks
// that KVM and the tools are there: the disk store opens the first time the
// owner shares the machine with labs (ensureOpen), so a laptop that never
// does sets nothing up.
func newLabManager(t labTools, podman, local string, vm LabsVM, stateDir string, notify func()) *labManager {
	if t.Bin == "" && t.Kernel == "" && t.Guest == "" {
		return nil
	}
	fc, kernel, guest, jailer := t.Bin, t.Kernel, t.Guest, t.Jailer
	if vm.Image == "" {
		vm.Image = "docker.io/library/ubuntu:24.04"
	}
	if vm.Packages == nil {
		vm.Packages = DefaultLabsVMPackages
	}
	m := &labManager{fc: fc, kernel: kernel, guest: guest, vmm: t.VMM, jail: t.Jail, jailer: jailer, podman: podman, local: local, vm: vm, dir: filepath.Join(stateDir, "labs"),
		notify: notify, sessions: map[string]*labSession{}, templates: map[string]*labTemplate{}, storeMB: DefaultLabsStoreGB << 10,
		copyKick: make(chan struct{}, 1)}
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

// check: KVM opens, and the tools are there, without touching the disk.
func (m *labManager) check() string {
	switch c := labsVM(); {
	case c.Kind == labsvm.None:
		return c.Problem
	case c.Kind == labsvm.PVM && m.vmm != microvm.CloudHypervisor:
		// Firecracker's snapshots leave out PVM's registers (internal/labsvm).
		return "/dev/kvm is PVM's here, and Firecracker can't restore lab machines under PVM: start the agent without -labs-vmm firecracker"
	}
	for _, f := range []string{m.fc, m.kernel, m.guest} {
		if st, err := os.Stat(f); err != nil {
			return "a lab tool is missing: " + err.Error()
		} else if !st.Mode().IsRegular() {
			return "a lab tool is not a file: " + f
		}
	}
	if m.jail {
		if st, err := os.Stat(m.jailer); m.vmm == microvm.Firecracker && (err != nil || !st.Mode().IsRegular()) {
			return "Firecracker's jailer is missing (" + m.jailer + "): lab machines run jailed; install the lab tools again, or start the agent with -labs-jail=false"
		}
		if _, err := exec.LookPath(m.podman); err != nil {
			return "Podman is missing: lab machines run jailed in Podman containers"
		}
	}
	return ""
}

// labsVM is how this machine can run lab machines (internal/labsvm): what
// its CPU and kernel offer, read once. Tests set it.
var labsVM = labsvm.Current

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

// guestKey is what the templates' key takes for the guest agent: the
// "labguest code" line of the VERSIONS the bundle put beside it
// (scripts/labguest-code.sh), which names what it is made of. Its bytes change
// with every go.mod bump, as Go writes module versions into it, though its
// code may not. Without that line (a guest given with -labs-guest, or an older
// bundle), its bytes.
func guestKey(guest string) ([]byte, error) {
	if v, err := os.ReadFile(filepath.Join(filepath.Dir(guest), "VERSIONS")); err == nil {
		for _, line := range strings.Split(string(v), "\n") {
			if code, ok := strings.CutPrefix(strings.TrimSpace(line), "labguest code "); ok && len(code) == 64 && strings.Trim(code, "0123456789abcdef") == "" {
				return []byte("labguest code " + code), nil
			}
		}
	}
	return os.ReadFile(guest)
}

// open reads the tools for the templates' key and opens the disk store. It
// also stops machines and networks a previous run of the agent left behind:
// sessions don't survive a restart. Paused sandboxes do (sandboxpause.go):
// their folders stay, unless they are older than any paused sandbox is kept.
func (m *labManager) open() string {
	h := sha256.New()
	for _, f := range []string{m.fc, m.kernel} {
		b, err := os.ReadFile(f)
		if err != nil {
			return err.Error()
		}
		h.Write(b)
	}
	g, err := guestKey(m.guest)
	if err != nil {
		return err.Error()
	}
	h.Write(g)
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
	removeLabContainers(m.podman, "cc.labs=1") // jailed machines: their containers
	removeLeftoverNetNS()
	sessions, jails, tools := filepath.Join(st.Dir, "sessions"), filepath.Join(st.Dir, "jails"), filepath.Join(st.Dir, "tools")
	for _, d := range []string{run, sessions, jails, tools} {
		os.RemoveAll(d)
	}
	for _, d := range []string{run, sessions, filepath.Join(st.Dir, "templates"), jails, tools, m.pausedRoot()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err.Error()
		}
	}
	m.removeOldPaused()
	if m.jail {
		vmm := filepath.Join(m.dir, "vmm")
		makeRoot := func() error { return microvm.MakeVMMRoot(vmm, m.jailer, m.fc) }
		if m.vmm == microvm.CloudHypervisor {
			makeRoot = func() error { return microvm.MakeCHRoot(vmm, m.fc) }
		}
		if err := makeRoot(); err != nil {
			return "the jailed machines' root: " + err.Error()
		}
		// The kernel goes in the store once: each jail gets a hard link to it.
		kernel := filepath.Join(tools, "vmlinux")
		if out, err := exec.Command("cp", m.kernel, kernel).CombinedOutput(); err != nil {
			return "the kernel for the jails: " + lastLines(string(out), 2)
		}
		if err := ownFile(kernel, 0, labJailGID, 0o640); err != nil {
			return "the kernel for the jails: " + err.Error()
		}
		m.vmmRoot, m.jailKernel = vmm, kernel
	}
	return ""
}

func killLeftover(pidFile string) {
	b, err := os.ReadFile(pidFile)
	if err != nil {
		return
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	if comm, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid)); pid > 1 && err == nil && (strings.HasPrefix(string(comm), "firecracker") || strings.HasPrefix(string(comm), "cloud-hyperviso")) {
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

// labNetNS names a jailed session's network namespace.
// liveSessions counts the lab sessions and sandboxes here: an automatic
// update waits while there are any (autoupdate.go), since the restart ends
// them.
func (m *labManager) liveSessions() int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sessions)
}

func labNetNS(id string) string { return "cclab-" + jailSafe(strings.TrimPrefix(id, "lab_")) }

// makeNetNS makes a jailed session's private network: a network namespace of
// its own, with the bridge and one TAP device per machine in it, each TAP its
// machine's user's, as Firecracker opens it as that user. Nothing else is in
// the namespace: no way out, and the host's firewall never sees its traffic.
func makeNetNS(ns string, names []string, uids []int) error {
	removeNetNS(ns)
	if out, err := exec.Command("ip", "netns", "add", ns).CombinedOutput(); err != nil {
		return fmt.Errorf("ip netns add %s: %v: %s", ns, err, strings.TrimSpace(string(out)))
	}
	ip := func(args ...string) error {
		out, err := exec.Command("ip", append([]string{"-n", ns}, args...)...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("ip -n %s %s: %v: %s", ns, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	bridge := names[0]
	if err := ip("link", "add", bridge, "type", "bridge"); err != nil {
		return err
	}
	if err := ip("link", "set", bridge, "up"); err != nil {
		return err
	}
	for i, tap := range names[1:] {
		if err := ip("tuntap", "add", "dev", tap, "mode", "tap", "user", strconv.Itoa(uids[i])); err != nil {
			return err
		}
		if err := ip("link", "set", tap, "master", bridge); err != nil {
			return err
		}
		if err := ip("link", "set", tap, "up"); err != nil {
			return err
		}
	}
	return nil
}

// removeNetNS removes a network namespace and the devices in it.
func removeNetNS(ns string) { exec.Command("ip", "netns", "del", ns).Run() }

func removeLeftoverNetNS() {
	out, _ := exec.Command("ip", "netns", "list").Output()
	for _, line := range strings.Split(string(out), "\n") {
		if f := strings.Fields(line); len(f) > 0 && strings.HasPrefix(f[0], "cclab-") {
			removeNetNS(f[0])
		}
	}
}

// removeLabContainers removes the containers of jailed machines that carry
// label (key=value), running or not.
func removeLabContainers(podman, label string) {
	out, err := exec.Command(podman, "ps", "-aq", "--filter", "label="+label).Output()
	if ids := strings.Fields(string(out)); err == nil && len(ids) > 0 {
		exec.Command(podman, append([]string{"rm", "-f"}, ids...)...).Run()
	}
}

// --- jails: each machine in a jail of its own (microvm.Jail)

// labIDs hands out the users jailed machines run as: no two running machines
// the same. It goes round the range, so a user given back is the last to be
// given again.
type labIDs struct {
	mu   sync.Mutex
	next int
	used map[int]bool
}

func (p *labIDs) take() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.used == nil {
		p.used = map[int]bool{}
	}
	for i := 0; p.used[p.next] && i < labJailUIDs; i++ {
		p.next = (p.next + 1) % labJailUIDs
	}
	n := p.next
	p.used[n] = true
	p.next = (n + 1) % labJailUIDs
	return labJailUID + n
}

func (p *labIDs) give(uid int) {
	p.mu.Lock()
	delete(p.used, uid-labJailUID)
	p.mu.Unlock()
}

// labJailID names a session's machine's jail, and its container: the
// session's id and the machine's place in the lab.
func labJailID(session string, i int) string {
	return "cclab-" + jailSafe(strings.TrimPrefix(session, "lab_")) + "-" + strconv.Itoa(i)
}

// jailSafe keeps a name to what a jail's id may hold, letters, digits and
// dashes, and to 40 of them.
func jailSafe(name string) string {
	b := []byte(name)
	for i, c := range b {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
			b[i] = '-'
		}
	}
	return string(b[:min(len(b), 40)])
}

// claim gives a session's machine (the i-th of its lab) its folder and,
// jailed, its jail and a user of its own, kept in the session so that
// stopping it gives them back (stopMachines).
func (m *labManager) claim(s *labSession, i int, name string) (dir string, uid int) {
	if !m.jail {
		return filepath.Join(s.dir, name), 0
	}
	dir, uid = filepath.Join(m.store.Dir, "jails", labJailID(s.spec.ID, i)), m.ids.take()
	m.mu.Lock()
	if old, ok := s.uids[name]; ok {
		m.ids.give(old)
	}
	s.jails[name], s.uids[name] = dir, uid
	m.mu.Unlock()
	return dir, uid
}

// machineConfig readies the folder a machine runs in (claim, or a template's)
// and returns its Config, all but how it boots. Not jailed, the folder links
// to its disk. Jailed, it is a fresh jail: the disk, the kernel and the
// files in share (a snapshot to restore) hard-linked into its chroot, the
// disk its user's alone, the rest the jails' group's to read.
func (m *labManager) machineConfig(dir string, uid int, disk string, share ...string) (microvm.Config, error) {
	cfg := microvm.Config{VMM: m.vmm, Firecracker: m.fc, Dir: dir, Kernel: m.kernel}
	if !m.jail {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return cfg, err
		}
		link := filepath.Join(dir, microvm.DiskName)
		os.Remove(link)
		return cfg, os.Symlink(disk, link)
	}
	cfg.Jail = &microvm.Jail{Podman: m.podman, VMMRoot: m.vmmRoot, UID: uid, GID: labJailGID, Labels: []string{"cc.labs=1"}}
	root := cfg.Root()
	cfg.Kernel = filepath.Join(root, "vmlinux")
	os.RemoveAll(dir) // what the jailer made in it last time goes
	if err := os.MkdirAll(root, 0o700); err != nil {
		return cfg, err
	}
	if p := filepath.Join(root, microvm.VsockSocket); len(p) > 100 {
		return cfg, fmt.Errorf("the agent's state folder's path is too long for a lab machine's sockets (%s)", p)
	}
	if err := ownFile(disk, uid, labJailGID, 0o600); err != nil {
		return cfg, err
	}
	links := map[string]string{disk: microvm.DiskName, m.jailKernel: "vmlinux"}
	for _, f := range share {
		if err := ownFile(f, 0, labJailGID, 0o640); err != nil {
			return cfg, err
		}
		links[f] = filepath.Base(f)
	}
	for from, name := range links {
		if err := os.Link(from, filepath.Join(root, name)); err != nil {
			return cfg, err
		}
	}
	return cfg, nil
}

// inRoot is where a file shared with a machine (machineConfig) is for it.
func inRoot(cfg microvm.Config, file string) string {
	if cfg.Jail == nil {
		return file
	}
	return filepath.Join(cfg.Root(), filepath.Base(file))
}

// labelJail labels a session's jailed machine's container, to find it again.
func labelJail(cfg *microvm.Config, s *labSession, name string) {
	if cfg.Jail != nil {
		cfg.Jail.Labels = append(cfg.Jail.Labels, "cc.lab="+s.spec.ID, "cc.machine="+name)
	}
}

// ownFile gives a file to a user and group with a mode, never through a
// symbolic link, and only a file.
func ownFile(path string, uid, gid int, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return fmt.Errorf("%s is not a file", path)
	}
	if err := f.Chown(uid, gid); err != nil {
		return err
	}
	return f.Chmod(mode)
}

// adopt moves a file a stopped machine made in its folder (a snapshot) to
// to. Jailed, the machine's user made it: it must be a file of its own (one
// link, not one to the disk or the kernel), and it becomes root's, the
// jails' group's to read.
func (m *labManager) adopt(from, to string) error {
	if m.jail {
		var st syscall.Stat_t
		if err := syscall.Lstat(from, &st); err != nil {
			return err
		}
		if st.Mode&syscall.S_IFMT != syscall.S_IFREG || st.Nlink != 1 {
			return fmt.Errorf("%s is not a file of the machine's own", filepath.Base(from))
		}
		if err := ownFile(from, 0, labJailGID, 0o640); err != nil {
			return err
		}
	}
	return os.Rename(from, to)
}

// buildConfig readies the folder a template's machine runs in while the
// template is made: its run folder, or a jail of its own. A machine with a
// network card (an agent sandbox's) gets its TAP in a namespace of its own
// with nothing else in it, as each sandbox restored from it will.
func (m *labManager) buildConfig(t *labTemplate, disk string, machine proto.LabMachineSpec) (microvm.Config, error) {
	dir, uid := filepath.Join(t.dir, "run"), 0
	if m.jail {
		dir, uid = filepath.Join(m.store.Dir, "jails", "cclab-t-"+filepath.Base(t.dir)), m.ids.take()
	}
	cfg, err := m.machineConfig(dir, uid, disk)
	if cfg.Jail != nil {
		cfg.Jail.Labels = append(cfg.Jail.Labels, "cc.template="+filepath.Base(t.dir))
		cfg.Jail.Snapshots = true // it saves the template's snapshot (microvm.SnapshotMemoryLimitMiB)
		if err == nil && machine.NIC {
			ns := templateNetNS(t)
			if err = makeSandboxNetNS(ns, uid); err == nil {
				cfg.TAP, cfg.MAC, cfg.Jail.NetNS = sandboxTAP, sandboxMAC, "/run/netns/"+ns
			}
		}
	}
	if err != nil {
		m.releaseBuild(cfg, disk)
	}
	return cfg, err
}

// templateNetNS names the network namespace a template's machine has while
// it is made, when it has a network card.
func templateNetNS(t *labTemplate) string { return "cclab-t-" + jailSafe(filepath.Base(t.dir)) }

// releaseBuild gives back what a template's machine had, once it has
// stopped: its jail, its user and its network namespace. The disk is root's
// alone again.
func (m *labManager) releaseBuild(cfg microvm.Config, disk string) {
	if cfg.Jail == nil {
		return
	}
	os.RemoveAll(cfg.Dir)
	m.ids.give(cfg.Jail.UID)
	if ns, ok := strings.CutPrefix(cfg.Jail.NetNS, "/run/netns/"); ok {
		removeNetNS(ns)
	}
	ownFile(disk, 0, 0, 0o600)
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
	if why = m.problem(); why == "" {
		why = m.diskWait()
	}
	return why == "", why, runtime.GOARCH
}

// diskWait says why no new lab session should come here, though this machine
// can run them: the owner's own disk (a Mac's, as its app measures it) has
// less free than labs leave for its owner (labHostReserveMB). Sessions already
// here go on; the control plane places new ones elsewhere until there is room.
func (m *labManager) diskWait() string {
	if m == nil || m.hostFreeMB == nil {
		return ""
	}
	if free := m.hostFreeMB(); free >= 0 && free < labHostReserveMB {
		return fmt.Sprintf("this computer's disk has %.1f GB free, and labs leave %d GB free for its owner: no new lab session comes here until more is free",
			float64(free)/1024, labHostReserveMB>>10)
	}
	return ""
}

func (m *labManager) reports() []proto.LabReport {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []proto.LabReport
	for _, s := range m.sessions {
		r := s.report
		if s.inet != nil {
			r.Blocked = s.inet.blockedNames()
		}
		out = append(out, r)
	}
	return out
}

// reconcile makes this machine's sessions what the control plane lists.
// sharing says the owner shares the machine with labs now: when not (want
// is then nil), paused sandboxes' folders stay for when they share again;
// when they do, folders no listed sandbox claims go (sweepPaused).
func (m *labManager) reconcile(ctx context.Context, want []proto.LabSpec, sharing bool) {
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
				jails: map[string]string{}, uids: map[string]int{},
				report: proto.LabReport{ID: spec.ID, Generation: spec.Generation, State: proto.LabPreparing, Step: "queued"}}
			m.sessions[spec.ID] = s
			if why := m.problem(); why != "" || !m.opened {
				if why == "" {
					why = "its disk store is not open"
				}
				s.report.State, s.report.Error = proto.LabFailed, "this machine can't run labs: "+why
				continue
			}
			if spec.Sandbox {
				m.findPaused(s) // a paused sandbox, after the agent's restart (sandboxpause.go)
				if spec.Paused && s.paused == "" {
					s.report.State, s.report.Error = proto.LabFailed, "its saved memory and disk are gone from this machine"
					continue
				}
			}
			if spec.Power == proto.VPSOn {
				m.startLocked(ctx, s, len(s.disks) == 0)
			} else {
				s.report.State = proto.LabStopped
			}
			continue
		}
		s.spec = spec
		if s.busy {
			continue
		}
		m.kickInternet(s)
		switch {
		case spec.Power != proto.VPSOn && s.report.State == proto.LabReady && spec.Sandbox && len(spec.Machines) == 1:
			m.pauseLocked(s) // a sandbox switched off pauses (sandboxpause.go)
		case spec.Power != proto.VPSOn && s.report.State == proto.LabReady:
			m.stopLocked(s)
		case spec.Power == proto.VPSOn && s.report.State == proto.LabStopped:
			m.startLocked(ctx, s, len(s.disks) == 0) // a session never started starts afresh
		}
	}
	for id, s := range m.sessions {
		if !wanted[id] {
			s.keepPaused = !sharing
			m.dropLocked(s)
			delete(m.sessions, id)
		}
	}
	if sharing && m.opened && m.problem() == "" {
		m.sweepPaused()
	}
}

// dropLocked throws a session's machines, network and disks away, now or,
// while a start or a stop is under way, when it ends.
func (m *labManager) dropLocked(s *labSession) {
	s.gone = true
	if s.cancel != nil {
		s.cancel()
	}
	if s.busy {
		return
	}
	// A sandbox's volumes are written out before its machine stops
	// (sandboxvolumes.go): what it wrote last is kept.
	if vm, vols := volumeMachine(s); vm != nil {
		s.busy = true
		go func() {
			letGoVolumes(vm, vols, 0)
			m.mu.Lock()
			s.busy = false
			m.cleanup(s)
			m.mu.Unlock()
			m.notify()
		}()
		return
	}
	m.cleanup(s)
}

// stopMachines stops a session's machines, all at once, and gives back what
// they had: their network and, jailed, their jails and users. Their disks
// stay.
func (m *labManager) stopMachines(s *labSession) {
	var wg sync.WaitGroup
	for name, vm := range s.vms {
		wg.Add(1)
		go func() {
			defer wg.Done()
			vm.Stop()
		}()
		delete(s.vms, name)
	}
	wg.Wait()
	if s.inet != nil {
		s.inet.close()
		s.inet, s.inetKey = nil, ""
	}
	for name, dir := range s.jails {
		os.RemoveAll(dir)
		delete(s.jails, name)
	}
	for name, uid := range s.uids {
		m.ids.give(uid)
		delete(s.uids, name)
	}
	removeNet(s.net)
	s.net = nil
	if s.netns != "" {
		removeNetNS(s.netns)
		s.netns = ""
	}
	m.releaseVolumes(s)
}

func (m *labManager) cleanup(s *labSession) {
	m.stopMachines(s)
	os.RemoveAll(s.dir)
	for _, d := range s.disks {
		if s.keepPaused && s.paused != "" && filepath.Dir(d) == s.paused {
			continue
		}
		os.Remove(d)
	}
	s.disks = map[string]string{}
	if s.paused != "" && !s.keepPaused {
		os.RemoveAll(s.paused)
	}
	s.paused = ""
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
		switch {
		case s.spec.TemplateOnly:
			err = m.buildOnly(sctx, s) // decision 0065 (sandboxdockerfile.go)
		case len(s.spec.Machines) == 1:
			err = m.startOne(sctx, s, fresh)
		default:
			err = m.startMany(sctx, s, fresh)
		}
		m.mu.Lock()
		s.busy = false
		switch {
		case s.gone:
			m.cleanup(s)
		case err != nil:
			log.Printf("labs: %s: %v", s.spec.ID, err)
			m.stopMachines(s)
			s.report = proto.LabReport{ID: s.spec.ID, Generation: s.spec.Generation, State: proto.LabFailed, Error: err.Error(), Log: s.buildLog}
		default:
			s.report = proto.LabReport{ID: s.spec.ID, Generation: s.spec.Generation, State: proto.LabReady, Woke: s.woke, Log: s.buildLog}
			s.woke = ""
			m.kickInternet(s) // its list may have changed while it started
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
			vm := vms[machine.Name]
			if vm == nil {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			if machine.Shutdown != "" {
				execGuest(ctx, vm, labguest.Request{Script: machine.Shutdown, Timeout: 10})
			}
			// The machine stops at once, without shutting down: what the
			// learner did last may still be only in its memory (ext4 writes
			// it out within seconds), so it goes to the disk first, or a
			// start after the stop would have lost it.
			execGuest(ctx, vm, labguest.Request{Script: "sync", Timeout: 30})
			cancel()
		}
		m.mu.Lock()
		m.stopMachines(s)
		s.busy = false
		if s.gone {
			m.cleanup(s)
		} else {
			s.report = proto.LabReport{ID: s.spec.ID, Generation: s.spec.Generation, State: proto.LabStopped}
		}
		m.mu.Unlock()
		m.notify()
	}()
}

func vcpus(cpus float64) int { return int(min(2, max(1, math.Ceil(cpus)))) }

// bootArgs is how a machine boots: a vm: true machine boots its image's
// systemd, as Edorax's lab VM does (systemd, storage and Docker labs need
// it); any other machine boots the guest agent as its init, as a container
// starts without systemd. name, when given, names the machine on this boot
// (a template's first boot, a lab with more machines).
func bootArgs(machine proto.LabMachineSpec, name string) string {
	if !machine.VM {
		if name == "" {
			return labBootArgs
		}
		return labBootArgs + " labs.hostname=" + name
	}
	if name == "" {
		return labSystemdBootArgs
	}
	return labSystemdBootArgs + " systemd.hostname=" + name + " labs.hostname=" + name
}

// prepared is a machine as it is made: a vm: true machine with edorax-labvm
// becomes the agent's VM image, with Docker's engine added.
func (m *labManager) prepared(machine proto.LabMachineSpec) proto.LabMachineSpec {
	if !m.jail {
		// A network card's TAP lives in a jail's own namespace (a sandbox's,
		// sandboxnet.go): machines not jailed have none, nor the internet.
		machine.NIC = false
	}
	// Spare disks for volumes (sandboxvolumes.go), only where its guest
	// agent mounts them: elsewhere its template keeps its key.
	machine.VolumeSlots = min(max(machine.VolumeSlots, 0), proto.LabVolumeSlotsMax)
	if machine.VolumeSlots > 0 && (machine.VM || !m.canSandboxVolumes()) {
		machine.VolumeSlots = 0
	}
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
	dir, uid := m.claim(s, 0, machine.Name)
	var vm *microvm.Machine
	var vols []proto.LabVolume
	if fresh {
		m.progress(s, "image", 5, "preparing the lab")
		t, err := m.template(ctx, "snap", machine, func(step string, percent int, detail string) { m.progress(s, step, percent, detail) })
		if err != nil {
			return err
		}
		m.progress(s, "boot", 90, "starting the machine")
		if vols, err = m.sessionVolumes(ctx, s, machine); err != nil {
			return err
		}
		disk, err := m.sessionDisk(s, machine.Name, filepath.Join(t.dir, microvm.DiskName))
		if err != nil {
			return err
		}
		snap, mem := filepath.Join(t.dir, "vm.snap"), filepath.Join(t.dir, "vm.mem")
		cfg, err := m.machineConfig(dir, uid, disk, snap, mem)
		if err != nil {
			return err
		}
		labelJail(&cfg, s, machine.Name)
		cfg.MemMiB = machine.MemMB
		// Its snapshot opens its spare disks by name: its volumes', or
		// empty ones of its own (sandboxvolumes.go).
		if err := m.slotFiles(s, cfg, uid, machine.VolumeSlots, vols); err != nil {
			return err
		}
		// Its snapshot opens its network card's TAP by name: in a namespace
		// of its own, with nothing else (sandboxnet.go).
		if err := m.sandboxNIC(s, machine, &cfg, uid); err != nil {
			return err
		}
		if vm, err = microvm.Restore(ctx, cfg, inRoot(cfg, snap), inRoot(cfg, mem)); err != nil {
			return err
		}
	} else if s.spec.Sandbox {
		return m.resumeOne(ctx, s, machine, dir, uid) // a paused sandbox (sandboxpause.go)
	} else {
		m.progress(s, "boot", 50, "starting the machine again")
		m.mu.Lock()
		disk := s.disks[machine.Name]
		m.mu.Unlock()
		cfg, err := m.machineConfig(dir, uid, disk)
		if err != nil {
			return err
		}
		labelJail(&cfg, s, machine.Name)
		cfg.BootArgs, cfg.VCPUs, cfg.MemMiB, cfg.GuestCID = bootArgs(machine, ""), vcpus(machine.CPUs), machine.MemMB, 3
		if vm, err = microvm.Boot(ctx, cfg); err != nil {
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
	if fresh && s.spec.Sandbox {
		if err := m.sandboxStart(ctx, s, machine, vm); err != nil {
			return err
		}
		return m.mountVolumes(ctx, s, vm, vols, true)
	}
	if fresh {
		return m.freshCopy(ctx, s.spec, machine, vm)
	}
	return m.bootScripts(ctx, []proto.LabMachineSpec{machine}, map[string]*microvm.Machine{machine.Name: vm})
}

// labFreshID gives a copy of a snapshot a machine id of its own. Not in a
// machine that runs systemd: its journal is kept under the machine id it
// booted with, and journalctl shows only the current id's, so a new id
// would hide every log line the lab's checks and the learner look for.
const labFreshID = `tr -d - < /proc/sys/kernel/random/uuid > /etc/machine-id`

// freshCopy readies a machine just restored from its lab's snapshot: copies
// of one snapshot share its identity, so this one gets its own (labFreshID).
// An agent sandbox gets more instead (sandboxStart), and fails if it can't.
func (m *labManager) freshCopy(ctx context.Context, spec proto.LabSpec, machine proto.LabMachineSpec, vm *microvm.Machine) error {
	if !machine.VM {
		execGuest(ctx, vm, labguest.Request{Script: labFreshID, Timeout: 5})
	}
	return nil
}

// sessionDisk makes a machine's disk for a session: a reflink copy of its
// template's, in the store.
func (m *labManager) sessionDisk(s *labSession, name, from string) (string, error) {
	disk := filepath.Join(m.store.Dir, "sessions", s.spec.ID+"-"+name+".ext4")
	os.Remove(disk)
	if err := vpsdisk.Clone(from, disk); err != nil {
		return "", err
	}
	m.mu.Lock()
	s.disks[name] = disk
	m.mu.Unlock()
	return disk, nil
}

func (m *labManager) track(s *labSession, name string, vm *microvm.Machine) {
	if pid := vm.PID(); pid > 0 { // a jailed machine's container is found by its labels instead (open)
		os.WriteFile(filepath.Join(vm.Dir, "pid"), []byte(strconv.Itoa(pid)), 0o600)
	}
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
			t, err := m.template(ctx, diskKind(machine), machine, func(step string, percent int, detail string) {
				m.progress(s, step, 5+40*i/len(machines), machine.Name+": "+detail)
			})
			if err != nil {
				return fmt.Errorf("%s: %w", machine.Name, err)
			}
			if _, err := m.sessionDisk(s, machine.Name, filepath.Join(t.dir, microvm.DiskName)); err != nil {
				return err
			}
		}
	}
	m.progress(s, "boot", 50, "starting the machines")
	names := labNetNames(s.spec.ID, len(machines))
	dirs, uids := make([]string, len(machines)), make([]int, len(machines))
	for i, machine := range machines {
		dirs[i], uids[i] = m.claim(s, i, machine.Name)
	}
	ns := ""
	if m.jail {
		ns = labNetNS(s.spec.ID)
		m.mu.Lock()
		s.netns = ns
		m.mu.Unlock()
		if err := makeNetNS(ns, names, uids); err != nil {
			return err
		}
	} else {
		m.mu.Lock()
		s.net = names
		m.mu.Unlock()
		if err := makeNet(names); err != nil {
			return err
		}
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
			m.mu.Lock()
			disk := s.disks[machine.Name]
			m.mu.Unlock()
			cfg, err := m.machineConfig(dirs[i], uids[i], disk)
			var vm *microvm.Machine
			if err == nil {
				labelJail(&cfg, s, machine.Name)
				cfg.BootArgs = fmt.Sprintf("%s ip=%s:::255.255.255.0:%s:eth0:off labs.hosts=%s",
					bootArgs(machine, machine.Name), ip, machine.Name, strings.Join(hosts, ","))
				cfg.VCPUs, cfg.MemMiB, cfg.GuestCID = vcpus(machine.CPUs), machine.MemMB, 3
				cfg.TAP, cfg.MAC = names[i+1], fmt.Sprintf("02:cc:00:00:00:%02x", i+2)
				if cfg.Jail != nil {
					cfg.Jail.NetNS = "/run/netns/" + ns
				}
				vm, err = microvm.Boot(ctx, cfg)
			}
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
			if err := m.freshCopy(ctx, s.spec, machine, vm); err != nil {
				return err
			}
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
				return fmt.Errorf("%s's setup failed (exit %d): %s", machine.Name, r.ExitCode, execDetail(r, 3))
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
	switch {
	case r.TimedOut:
		return fmt.Errorf("%s: starting its systemd and Docker took more than %d s: %s", machine.Name, labVMStartSecs, lastLines(r.Output, 4))
	case r.ExitCode != 0:
		return fmt.Errorf("%s: %s", machine.Name, lastLines(r.Output, 4))
	}
	return nil
}

// prepareVMDisk boots a vm: true machine's new disk template once, so every
// lab's template that starts from it starts with Docker's images loaded and
// the image's first-boot work done: on a slow host loading the six images
// takes minutes, and it is done once per disk, not once per lab.
func (m *labManager) prepareVMDisk(machine proto.LabMachineSpec, t *labTemplate, disk string, progress func(string, int, string)) error {
	cfg, err := m.buildConfig(t, disk, machine)
	if err != nil {
		return err
	}
	defer m.releaseBuild(cfg, disk)
	progress("image", 30, "starting the lab's VM once to load its container images")
	ctx := context.Background()
	cfg.BootArgs, cfg.VCPUs, cfg.MemMiB, cfg.GuestCID = bootArgs(machine, machine.Name), 2, max(1024, min(machine.MemMB, 2048)), 3
	vm, err := microvm.Boot(ctx, cfg)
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
	r, err := execGuest(ctx, vm, labguest.Request{Script: labVMPrepareDone, Timeout: labVMPrepareSecs})
	if err != nil {
		return err
	}
	if r.ExitCode != 0 {
		return fmt.Errorf("finishing its first boot (exit %d): %s", r.ExitCode, lastLines(r.Output, 3))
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
	if machine.Dockerfile != "" { // only then: every other template keeps its key (decision 0065)
		parts["dockerfile"], parts["files"] = machine.Dockerfile, machine.Files
	}
	if machine.VM {
		parts["init"] = "systemd" // its disk has the guest agent's service, and it boots systemd
	}
	if kwokBuild(machine.Build) {
		parts["kwok"] = bakeKwokKey // made from a bake that kept kwokctl's cache (bakeKwokKey)
	}
	if kind != "disk" && machine.VM {
		// It starts from the disk booted once to load Docker's images
		// (a "vmdisk" template, prepareVMDisk).
		parts["prepare"] = labVMStart + labVMPrepareDone
	}
	if kind == "snap" {
		if machine.NIC { // only then: every other template keeps its key
			parts["nic"] = sandboxTAP + " " + sandboxMAC // its snapshot has the card, and opens the TAP by name
		}
		if machine.VolumeSlots > 0 { // only then (decision 0066)
			parts["slots"] = machine.VolumeSlots // its snapshot has the spare disks, and opens them by name
		}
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

// baseKind is the template a template of kind starts from: a snapshot from
// its machine's disk (a vm: true machine's, booted once: "vmdisk"), a vmdisk
// from the disk; a disk from nothing ("").
func baseKind(kind string, machine proto.LabMachineSpec) string {
	switch {
	case kind == "snap" && machine.VM:
		return "vmdisk"
	case kind == "snap" || kind == "vmdisk":
		return "disk"
	}
	return ""
}

// diskKind is the template a machine of a lab with more machines boots from.
func diskKind(machine proto.LabMachineSpec) string {
	if machine.VM {
		return "vmdisk"
	}
	return "disk"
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
				// What it made goes now: nothing uses an unfinished template,
				// and a Docker lab's left 1.7 GB each time (2027-01-01).
				// makeRoom only removed such folders once the store was full.
				// The next try starts afresh in the same folder anyway (build).
				if _, ok := readyMark(t.dir); !ok {
					os.RemoveAll(t.dir)
				}
			}
			close(t.done)
		}()
	}
	m.mu.Unlock()
	select {
	case <-t.done:
		if t.err == nil {
			// Used now: makeRoom removes the least recently used first, and
			// never one used in the last labTemplateInUse.
			now := time.Now()
			os.Chtimes(filepath.Join(t.dir, "ready"), now, now)
		}
		return t, t.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// labTemplateInUse is how long after its last use a template stays even past
// the store's budget: a session that has just been given it copies its disk
// and loads its snapshot in that time.
const labTemplateInUse = 10 * time.Minute

// labStoreReserveMB is the room makeRoom keeps free on the store's disk (a
// variable for tests).
var labStoreReserveMB = 3072

// labHostReserveMB is the room labs leave free on the owner's own disk, when
// the desktop app measures it (hostFreeMB): a Mac's VM grows on the Mac's
// disk, and what the VM frees goes back to the Mac (its disk is discarded
// through). Below it idle templates go, no new one is made, and the control
// plane sends no new session here (diskWait); sessions already here go on.
// A variable for tests.
var labHostReserveMB = 10240

// labDiskReportFresh is how long the desktop app's figure of the owner's free
// disk counts (it reports every few seconds while it runs).
const labDiskReportFresh = 5 * time.Minute

// makeRoom keeps the lab store within its budget (storeMB) before a template
// is made, and room free on its disk and on the owner's (labHostReserveMB):
// the least recently used templates go first, never one being made, used in
// the last labTemplateInUse, or named in keep. A session restored from a
// template that goes keeps running: its disk is its own copy, and the
// template's memory file stays readable until the session ends. It returns
// the owner's free disk as it reckons it after that (-1: not measured): the
// desktop app's figure only catches up a few seconds later.
func (m *labManager) makeRoom(keep ...string) (hostFree int) {
	hostFree = -1
	if m.hostFreeMB != nil {
		hostFree = m.hostFreeMB()
	}
	budget := m.budgetMB()
	if budget <= 0 || m.store == nil {
		return hostFree
	}
	dir := filepath.Join(m.store.Dir, "templates")
	type candidate struct {
		key  string
		used time.Time
	}
	var old []candidate
	entries, _ := os.ReadDir(dir)
	m.mu.Lock()
	for _, e := range entries {
		key := e.Name()
		if slices.Contains(keep, key) {
			continue
		}
		if t := m.templates[key]; t != nil {
			select {
			case <-t.done:
			default:
				continue // being made
			}
		}
		fi, ok := readyMark(filepath.Join(dir, key))
		if !ok {
			// Unfinished and not being made: a build that failed, or one an
			// earlier run of the agent left (or a crash, with an empty mark).
			// It goes first, once it is old enough not to be one just starting.
			if di, err := os.Stat(filepath.Join(dir, key)); err == nil && time.Since(di.ModTime()) >= labTemplateInUse {
				old = append(old, candidate{key, time.Time{}})
			}
			continue
		}
		if time.Since(fi.ModTime()) < labTemplateInUse {
			continue // in use
		}
		old = append(old, candidate{key, fi.ModTime()})
	}
	m.mu.Unlock()
	sort.Slice(old, func(i, j int) bool { return old[i].used.Before(old[j].used) })
	for _, c := range old {
		used := m.storeUsedMB()
		if used <= budget && m.store.FreeMB() >= labStoreReserveMB && (hostFree < 0 || hostFree >= labHostReserveMB) {
			return hostFree
		}
		m.mu.Lock()
		delete(m.templates, c.key)
		m.mu.Unlock()
		os.RemoveAll(filepath.Join(dir, c.key))
		if m.store.Image != "" {
			// The image file only gets smaller on the machine's disk once
			// the space its files freed is trimmed.
			exec.Command("fstrim", m.store.Dir).Run()
		}
		if hostFree >= 0 {
			hostFree += max(0, used-m.storeUsedMB())
		}
		log.Printf("labs: removed the template %s, last used %s, to keep the lab store under %d GB and room on the disk", c.key, c.used.Format(time.RFC3339), budget>>10)
	}
	return hostFree
}

// storeUsedMB is how much the lab store holds: its file system's use when it
// is an image of its own, else the sizes of its files (where a copy shares
// blocks with its template, both count, so this errs high).
func (m *labManager) storeUsedMB() int {
	if m.store.Image != "" {
		var st syscall.Statfs_t
		if syscall.Statfs(m.store.Dir, &st) == nil {
			// Volumes are people's own (sandboxvolumes.go): templates never
			// go to make room for them.
			return max(0, int((st.Blocks-st.Bfree)*uint64(st.Bsize)>>20)-m.volumesUsedMB())
		}
	}
	used := 0
	for _, d := range []string{"templates", "sessions", "paused"} {
		filepath.WalkDir(filepath.Join(m.store.Dir, d), func(path string, e os.DirEntry, err error) error {
			if err == nil && e.Type().IsRegular() {
				used += vpsdisk.UsedMB(path)
			}
			return nil
		})
	}
	return used
}

// build makes a template. A template from an earlier run of the agent is used
// as it is.
func (m *labManager) build(t *labTemplate, kind string, machine proto.LabMachineSpec, progress func(string, int, string)) error {
	if _, ok := readyMark(t.dir); ok {
		return nil
	}
	base := baseKind(kind, machine) // what it starts from ("" for a disk)
	keep := []string{filepath.Base(t.dir)}
	if base != "" {
		keep = append(keep, m.templateKey(base, machine))
	}
	if free := m.makeRoom(keep...); free >= 0 && free < labHostReserveMB {
		return fmt.Errorf("this computer's disk has %.1f GB free, and labs leave %d GB free for its owner: no lab can be made here until more is free", float64(free)/1024, labHostReserveMB>>10)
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
		return markReady(t.dir, machine.Image)
	}
	// A snapshot template starts from its image's disk template, made once per
	// image, packages and build script: another version of the same lab, or
	// another lab on the same image, only runs its own setup. A vm: true
	// machine's starts from that disk booted once (a "vmdisk" template).
	ctx := context.Background()
	dt, err := m.template(ctx, base, machine, progress)
	if err != nil {
		return err
	}
	if err := vpsdisk.Clone(filepath.Join(dt.dir, microvm.DiskName), disk); err != nil {
		return err
	}
	if kind == "vmdisk" {
		if err := m.prepareVMDisk(machine, t, disk, progress); err != nil {
			return fmt.Errorf("the lab's VM disk: %w", err)
		}
		os.RemoveAll(run)
		os.RemoveAll(mnt)
		return markReady(t.dir, machine.Image)
	}
	cfg, err := m.buildConfig(t, disk, machine)
	if err != nil {
		return err
	}
	defer m.releaseBuild(cfg, disk)
	progress("boot", 50, "starting the lab's machine for the first time")
	cfg.BootArgs, cfg.VCPUs, cfg.MemMiB, cfg.GuestCID = bootArgs(machine, machine.Name), vcpus(machine.CPUs), machine.MemMB, 3
	// A sandbox's spare disks, for volumes (sandboxvolumes.go): empty, in
	// the machine's folder only while it is made.
	for _, id := range slotDrives(machine.VolumeSlots) {
		uid := 0
		if cfg.Jail != nil {
			uid = cfg.Jail.UID
		}
		if err := spareDisk(filepath.Join(cfg.Root(), microvm.DriveFile(id)), uid, cfg.Jail != nil); err != nil {
			return fmt.Errorf("the lab's spare disks: %w", err)
		}
		cfg.Drives = append(cfg.Drives, id)
	}
	vm, err := microvm.Boot(ctx, cfg)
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
			return fmt.Errorf("the lab's setup failed (exit %d): %s", r.ExitCode, execDetail(r, 3))
		}
	}
	if machine.Boot != "" {
		execGuest(ctx, vm, labguest.Request{Script: machine.Boot, Timeout: labBootSecs})
	}
	progress("setup", 85, "saving the prepared machine")
	if err := vm.Pause(ctx); err != nil {
		return err
	}
	// The snapshot is made in the machine's folder (jailed, all it can
	// write), and moved into the template once the machine has stopped.
	snap, mem := filepath.Join(cfg.Root(), "vm.snap"), filepath.Join(cfg.Root(), "vm.mem")
	// How long the save takes is logged: it is the one step that writes the
	// machine's whole memory, and on a busy disk it can take minutes.
	saving := time.Now()
	if err := vm.Snapshot(ctx, snap, mem); err != nil {
		return fmt.Errorf("saving the prepared machine (%d MB) failed after %s: %w", cfg.MemMiB, time.Since(saving).Round(time.Second), err)
	}
	log.Printf("labs: saved the prepared machine %s (%d MB) in %s", machine.Name, cfg.MemMiB, time.Since(saving).Round(100*time.Millisecond))
	vm.Stop()
	for _, f := range []string{snap, mem} {
		if err := m.adopt(f, filepath.Join(t.dir, filepath.Base(f))); err != nil {
			return err
		}
	}
	os.RemoveAll(run)
	os.RemoveAll(mnt)
	return markReady(t.dir, machine.Image)
}

// readyMark is a template's ready mark, when it is whole. An empty mark is
// what a crash leaves of one written without a sync (by agents before
// markReady): its template is made again.
func readyMark(dir string) (os.FileInfo, bool) {
	fi, err := os.Stat(filepath.Join(dir, "ready"))
	return fi, err == nil && fi.Size() > 0
}

// markReady marks a template ready once its files are on disk: the disk, the
// snapshot and the memory file are synced first, and the mark is written
// whole (a file of its own, synced, renamed, and the folder synced). After a
// crash or a power cut, which volunteers' machines have, a template is then
// either complete or made again, never half written behind its mark. On
// 2026-12-08 a VM crash on a test laptop left a VM disk template marked
// ready whose Docker no longer started, and another template's mark empty.
func markReady(dir, image string) error {
	for _, name := range []string{microvm.DiskName, "vm.snap", "vm.mem"} {
		if err := syncPath(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("the template's %s: %w", name, err)
		}
	}
	tmp := filepath.Join(dir, ".ready")
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(image + "\n")
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, filepath.Join(dir, "ready"))
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	// The folder too, so the rename is on disk (Linux; others may not sync folders).
	if err := syncPath(dir); err != nil && runtime.GOOS == "linux" {
		return err
	}
	return nil
}

// syncPath flushes a file or a folder to disk.
func syncPath(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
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
	err := installGuest(mnt, m.guest, machine.Name, machine.VM)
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
		// An image this machine has already is used as it is, as a bake's
		// result is (bakedImage): podman pull would ask the registry again,
		// and download the tag again whenever it has moved.
		if exec.Command(m.podman, "image", "exists", image).Run() != nil {
			if out, err := exec.Command(m.podman, "pull", "-q", image).CombinedOutput(); err != nil {
				return fmt.Errorf("pulling %s: %s", image, lastLines(string(out), 2))
			}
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

// bakedImage is the local image a bake keeps its result in: named by the
// image and the script, not by the agent's tools, so a new guest agent or
// kernel makes new templates from it without downloading anything again.
func bakedImage(image, script string) string {
	sum := sha256.Sum256([]byte(runtime.GOARCH + "\n" + image + "\n" + script))
	return "localhost/cc-labs-bake:" + hex.EncodeToString(sum[:12])
}

// bakeTrap goes before a bake's script (not into its cache key): when a line
// stops the script, its last line of output says which, even when the line
// sent its own output to /dev/null, as a build's warm-up often does.
const bakeTrap = `trap 's=$?; echo "the build stopped at: $BASH_COMMAND (exit $s)" >&2' ERR
`

// bake fills mnt with the image's files after its packages and build script,
// or, for a template from a Dockerfile (decision 0065), with the image that
// Dockerfile builds (bakeDockerfile). The first bake of an image and script
// keeps its result (bakedImage); later ones start from that, with no network.
// Whichever it starts from must be built for this machine's CPU
// (imageForThisCPU). Either way the image's ENV goes in the disk for the
// guest agent's commands (writeImageEnv). One bake of a lab's image runs at a
// time: they share the download caches (labsprefetch.go).
func (m *labManager) bake(machine proto.LabMachineSpec, mnt, name string) error {
	if machine.Dockerfile != "" {
		return m.bakeDockerfile(machine, mnt, name) // decision 0065 (sandboxdockerfile.go)
	}
	m.bakeMu.Lock()
	defer m.bakeMu.Unlock()
	// Its pulls and its script have the internet through the filter, on a
	// network of their own (buildnet.go, decision 0068).
	p := &bakePodman{m: m, name: name}
	defer p.close()
	podman := p.run
	podman("rm", "-f", name)
	defer podman("rm", "-f", name)
	src, ran, err := m.bakeSource(p, machine)
	if err != nil {
		return err
	}
	if !ran { // the container name holds the result of a bake that ran
		args := []string{"create", "--name", name, src}
		if src != qualified(machine.Image) {
			args = append(args, "/bin/true") // never run: only exported
		}
		if out, err := podman(args...); err != nil {
			return fmt.Errorf("%s", lastLines(out, 3))
		}
	}
	if err := m.export(name, mnt); err != nil {
		return err
	}
	// The download caches were mounted on empty folders: not the lab's files.
	for _, d := range bakeMountPoints {
		os.Remove(filepath.Join(mnt, d))
	}
	if src == "" { // its bake ran but could not be kept: its variables are its image's
		src = qualified(machine.Image)
	}
	return writeImageEnv(podman, src, mnt)
}

// export fills mnt with the files of the container name.
func (m *labManager) export(name, mnt string) error {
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
	// The download caches were mounted on empty folders: not the lab's files.
	for _, d := range bakeMountPoints {
		os.Remove(filepath.Join(mnt, d))
	}
	return nil
}

// podmanOut runs podman and returns its output, trimmed.
func (m *labManager) podmanOut(args ...string) (string, error) {
	out, err := exec.Command(m.podman, args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// bakeSource makes sure the image a lab machine's disk comes from is on this
// machine, built for its CPU, and names it: the lab's image itself, pulled
// when missing, or with packages or a build script its bake (bakedImage),
// made when missing in the bake's container (p.name), on the bake's network
// (buildnet.go, decision 0068). ran says it was made now:
// the container then holds the result; with src "", its image could not be
// kept, so the next bake downloads again.
func (m *labManager) bakeSource(p *bakePodman, machine proto.LabMachineSpec) (src string, ran bool, err error) {
	machine.Image = qualified(machine.Image)
	podman := p.run
	script := installScript(machine.Packages) + machine.Build
	if kwokBuild(machine.Build) {
		script += bakeKwokKey
	}
	if strings.TrimSpace(script) == "" {
		if err := imageForThisCPU(podman, machine.Image, machine.Image); err != nil {
			return "", false, p.failed(err)
		}
		return machine.Image, false, nil
	}
	baked := bakedImage(machine.Image, script)
	if _, err := podman("image", "exists", baked); err == nil {
		return baked, false, imageForThisCPU(podman, baked, machine.Image)
	}
	if err := imageForThisCPU(podman, machine.Image, machine.Image); err != nil {
		return "", false, p.failed(err)
	}
	// The script run is the one named in the bake's key, but for how it
	// fetches: with this machine's caches, each package list, package and
	// release file comes down once for every lab (labsprefetch.go).
	run := append([]string{"run", "--name", p.name}, m.bakeMounts(machine.Image)...)
	run = append(run, "--entrypoint", "bash", machine.Image, "-c", bakeTrap+m.bakeScript(machine.Packages)+m.bakeKwok(machine.Build)+machine.Build)
	if out, err := podman(run...); err != nil {
		return "", false, p.failed(fmt.Errorf("packages and build: %s", lastLines(out, 3)))
	}
	if out, err := podman("commit", "-q", p.name, baked); err != nil {
		log.Printf("labs: keeping the bake of %s: %s", machine.Image, lastLines(out, 2)) // the next bake downloads again
		return "", true, nil
	}
	return baked, true, nil
}

// imageForThisCPU makes sure image (pulled first when this machine lacks it)
// is built for this machine's CPU, linux/runtime.GOARCH: lab machines are
// amd64 or arm64 (a Mac's VM), and an image for the other CPU makes a disk
// whose programs can't run in the lab's machine (exec format error). The
// control plane places labs by what their registries listed; this checks the
// image this machine has. name is the lab's image, for the message. An image
// that doesn't say what it was built for is let through, as before.
func imageForThisCPU(podman func(...string) (string, error), image, name string) error {
	want := "linux/" + runtime.GOARCH
	if _, err := podman("image", "exists", image); err != nil {
		if out, err := podman("pull", "-q", image); err != nil {
			// Podman's words for a multi-platform image without this CPU's build:
			// "no image found in image index (or manifest list) for architecture ...".
			if strings.Contains(out, "no image found in") {
				return fmt.Errorf("%s has no build for this machine's CPU (%s)", name, want)
			}
			return fmt.Errorf("pulling %s: %s", image, lastLines(out, 2))
		}
	}
	out, err := podman("image", "inspect", "--format", "{{.Os}}/{{.Architecture}}", image)
	if err != nil {
		log.Printf("labs: can't read what %s is built for: %s", image, lastLines(out, 2)) // the bake goes on, as before this check
		return nil
	}
	got := out[strings.LastIndex(out, "\n")+1:] // the last line: Podman's warnings come before it
	goos, arch, _ := strings.Cut(got, "/")
	switch arch { // as some image builders spell them
	case "aarch64":
		arch = "arm64"
	case "x86_64", "x86-64":
		arch = "amd64"
	}
	if (goos != "" && goos != "linux") || (arch != "" && arch != runtime.GOARCH) {
		return fmt.Errorf("%s is built for %s, not for this machine's CPU (%s)", name, got, want)
	}
	return nil
}

// installGuest puts the guest agent in a mounted lab disk, names the machine,
// and makes the folders its init mounts on.
func installGuest(root, guest, name string, systemd bool) error {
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
	if err := os.WriteFile(filepath.Join(root, "etc/hosts"), []byte(hosts), 0o644); err != nil {
		return err
	}
	if systemd {
		return labBootSystemd(root)
	}
	return nil
}

// labSystemdLinks are what a machine that boots systemd gets in
// /etc/systemd/system: the guest agent's service enabled, the multi-user
// target, and units masked that a lab VM has no use for: the wait for a
// network it doesn't have (Edorax's lab VM masks it too), a login prompt on a
// console nobody reads, and the first-boot questions nobody would answer.
var labSystemdLinks = map[string]string{
	"sysinit.target.wants/" + labguest.UnitName: "/etc/systemd/system/" + labguest.UnitName,
	"default.target":                       "/lib/systemd/system/multi-user.target",
	"systemd-networkd-wait-online.service": "/dev/null",
	"serial-getty@ttyS0.service":           "/dev/null",
	"serial-getty@hvc0.service":            "/dev/null", // the console under Cloud Hypervisor
	"systemd-firstboot.service":            "/dev/null",
}

// labBootSystemd makes a lab disk boot as a lab server under its own systemd
// (a vm: true machine): the guest agent as its service, and what a cloud
// image has and a container image doesn't, which Edorax's labs rely on: an
// /etc/fstab line for the root disk, and Docker's logs kept small.
func labBootSystemd(root string) error {
	if !fileIn(root, "usr/lib/systemd/systemd") && !fileIn(root, "lib/systemd/systemd") {
		return errors.New("a vm: true machine boots systemd, and its image has none: add systemd to -labs-vm-packages")
	}
	etc := filepath.Join(root, "etc/systemd/system")
	if err := os.MkdirAll(filepath.Join(etc, "sysinit.target.wants"), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(etc, labguest.UnitName), []byte(labguest.SystemdUnit), 0o644); err != nil {
		return err
	}
	for link, target := range labSystemdLinks {
		p := filepath.Join(etc, link)
		os.Remove(p)
		if err := os.Symlink(target, p); err != nil {
			return err
		}
	}
	if fi, err := os.Stat(filepath.Join(root, "etc/docker")); err == nil && fi.IsDir() {
		daemon := filepath.Join(root, "etc/docker/daemon.json")
		if _, err := os.Stat(daemon); err != nil {
			os.WriteFile(daemon, []byte(`{"log-driver":"json-file","log-opts":{"max-size":"10m","max-file":"2"}}`+"\n"), 0o644)
		}
	}
	return ensureRootFstab(filepath.Join(root, "etc/fstab"))
}

// fileIn says whether rel is a file in the tree at root, following only
// symbolic links that stay inside it (an image's /lib may be one to usr/lib).
func fileIn(root, rel string) bool {
	p, err := filepath.EvalSymlinks(filepath.Join(root, rel))
	if err != nil {
		return false
	}
	r, err := filepath.EvalSymlinks(root)
	if err != nil || !strings.HasPrefix(p, r+string(filepath.Separator)) {
		return false
	}
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}

// ensureRootFstab adds a line for the root disk to an fstab that has none: a
// cloud image has one, a container image doesn't, and Edorax's storage labs
// check that the learner kept it.
func ensureRootFstab(path string) error {
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && !strings.HasPrefix(f[0], "#") && f[1] == "/" {
			return nil
		}
	}
	s := string(b)
	if s != "" && !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	return os.WriteFile(path, []byte(s+"/dev/vda / ext4 defaults 0 1\n"), 0o644)
}

// waitGuest waits for the guest agent to answer a ping.
func waitGuest(ctx context.Context, vm *microvm.Machine, limit time.Duration) error {
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		select {
		case <-vm.Done():
			return fmt.Errorf("the machine stopped while starting; see %s", vm.Console)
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

// execDetail says how a script the guest ran ended: why it could not start,
// when it couldn't (bash from an image built for another CPU gives "exec
// format error", and no output at all), else the last lines of its output.
func execDetail(r labguest.ExecResult, lines int) string {
	if r.Error != "" {
		return r.Error
	}
	return lastLines(r.Output, lines)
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
	if vm, vols := volumeMachine(s); vm != nil {
		letGoVolumes(vm, vols, volumeLetGo) // the owner needs the memory: a little while only
	}
	m.stopMachines(s)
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
	var wg sync.WaitGroup
	for _, s := range m.sessions {
		if vm, vols := volumeMachine(s); vm != nil {
			wg.Add(1)
			go func() {
				defer wg.Done()
				letGoVolumes(vm, vols, volumeLetGo)
			}()
		}
	}
	wg.Wait()
	for _, s := range m.sessions {
		m.stopMachines(s)
	}
}

// labsLoop keeps the lab sessions what the control plane lists.
func (a *Agent) labsLoop(ctx context.Context) {
	if a.labs == nil {
		return
	}
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	var lastRoom time.Time
	for {
		a.mu.Lock()
		want := append([]proto.LabSpec(nil), a.desired.Labs...)
		warm := a.desired.SandboxTemplates
		prefetch := a.desired.LabPrefetch
		gone := a.desired.VolumesGone
		fresh := a.vpsFresh
		want = restartFenced(want, a.lastSyncOK, time.Now()) // decision 0067 (sandboxvolumecopies.go)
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
			a.labs.reconcile(ctx, want, !a.paused.Load() && a.labsShare.Load())
			if !a.paused.Load() && a.labsShare.Load() {
				a.labs.warm(ctx, warm)   // agent sandboxes' templates, made ahead (sandboxes.go)
				a.labs.dropVolumes(gone) // deleted volumes' files (sandboxvolumes.go)
				// The labs' downloads, made before this machine takes lab sessions (labsprefetch.go).
				a.labs.prefetch(ctx, prefetch, func() bool { return !a.paused.Load() && a.labsShare.Load() })
			}
		}
		// Short of room on the owner's disk, idle templates go, once a minute
		// at most: the desktop app's figure takes a few seconds to show what
		// the last one freed.
		if a.labs.diskWait() != "" && time.Since(lastRoom) >= time.Minute {
			lastRoom = time.Now()
			a.labs.makeRoom()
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
