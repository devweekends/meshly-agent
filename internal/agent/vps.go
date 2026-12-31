package agent

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/devweekends/meshly-agent/internal/nbd"
	"github.com/devweekends/meshly-control-plane/pkg/proto"
	"github.com/devweekends/meshly-control-plane/pkg/vpsdisk"
)

// VPS manager (decisions 0020 and 0021): keeps this machine's VPSs. Each is a
// Podman system container (fyp-vps-<id>) whose root is the VPS's own disk: an
// ext4 image in the machine's VPS store (vpsdisk), mounted at
// vps-root/<id>. The disk is one file, so it can be photographed in
// milliseconds and copied to the control plane (copies.go); a VPS that moves
// to this machine is restored from its newest copy instead of starting afresh.
//
// A VPS is not an app copy, and three rules keep its disk safe:
//
//  1. It is removed only when the control plane lists it in vps_remove (its
//     owner deleted it, or it moved away and its old disk's time is up).
//     Never because the desired state no longer lists it, never on an error,
//     never on an unknown state.
//  2. One the desired state no longer lists is stopped, not removed, and only
//     after this agent has heard from the control plane: a desired state read
//     back from state.json after a restart, or cleared on the way out, stops
//     nothing.
//  3. Its containers carry fyp.vps labels and not fyp.machine, so the app
//     reconciler, the owner guard and leave() (which remove app containers)
//     never see them.
//
// While the owner pauses sharing, VPSs are stopped, and started again on
// resume. When the agent hasn't heard from the control plane for vpsFence,
// they are paused (frozen), so a VPS the control plane may restart elsewhere
// never runs twice; they carry on the moment it answers again. The fence
// keeper, a process that outlives the agent, pauses them too when the agent
// itself is gone, and an agent that starts after a long time away keeps them
// paused until the control plane answers (vpsfence.go).

const (
	vpsLabel        = "fyp.vps"
	vpsMachineLabel = "fyp.vpsmachine"
	vpsGenLabel     = "fyp.vpsgen"
	// vpsRetry: after a VPS failed to be made or started, its machine tries
	// again this long after (sooner when its owner switches it off and on).
	vpsRetry = time.Minute
	// vpsFence: no word from the control plane for this long and VPSs pause.
	// Well below the 5 minutes after which a VPS with a copy moves elsewhere.
	vpsFence = 60 * time.Second
	// vpsPath is the PATH of a VPS's shells: a disk has no image metadata.
	vpsPath = "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
)

func vpsContainer(id string) string { return "fyp-vps-" + id }
func vpsNetwork(id string) string   { return "fyp-vpsnet-" + id }

// vpsBox is one VPS container as the runtime lists it.
type vpsBox struct {
	Name, State string
	Generation  int64
	Boot        string // proto.BootSystemd or BootBasic (one made before the label: basic)
}

// vpsDisk is where a VPS's disk and its photos live.
type vpsDisk struct {
	dir   string // in the store
	img   string // the disk
	base  string // the photo the newest copy was made from
	next  string // the photo being sent
	state string // copy.json: which copy base is
	ready string // made and seeded, or restored, in full
	mnt   string // where the disk is mounted: the container's root
}

type vpsManager struct {
	bin, machine, dir string // dir: host keys
	// wgDir is where a VPS's tunnel key is put for the moment wg reads it;
	// "" = read where it is kept. Ubuntu's AppArmor lets wg read files only
	// under /etc/wireguard, so the agent uses wgKeyDir.
	wgDir    string
	stateDir string
	storeGB  int
	notify   func() // something finished: reconcile and report again
	hub      *hubClient

	mu         sync.Mutex
	store      *vpsdisk.Store
	storeErr   string
	storeAt    time.Time         // the last try at opening the store
	storeCheck time.Time         // the last check that the open store is still there
	sweptAt    time.Time         // the last sweep of set-aside disks (vpsaside.go)
	reclaimAt  time.Time         // the last check for room running out (vpsaside.go)
	live       map[string]bool   // the VPSs the control plane last listed to run here
	liveKnown  bool              // live is from a fresh desired state
	reserveMB  int               // below this much free room, set-aside disks go early (reclaimBelowMB)
	have       map[string]vpsBox // the last listing, by VPS id
	listed     bool              // have is from a listing that worked
	busy       map[string]string // VPS id -> what is under way (creating, starting, stopping, restarting, removing, copying)
	errs       map[string]string // the last failure
	failedAt   map[string]time.Time
	failPower  map[string]string // its power when it failed: switching it off and on tries again at once
	restarted  map[string]int64  // the restart count last acted on
	signers    map[string]ssh.Signer
	copied     map[string]time.Time // when each VPS's last copy was tried (copies.go)
	copyErr    map[string]string
	drained    map[string]drainMark // VPSs stopped for a planned move, with the copy that holds everything (vpsdrain.go)
	noUserns   bool                 // the runtime can't give containers their own user namespace here
	noInit     bool                 // the runtime has no init (catatonit) to put in front

	// How VPSs boot (decision 0035, vpsboot.go). systemdHost: this machine can
	// start one with systemd as its first program. prepSystemd: new disks get
	// systemd; bootSteps: after a start, the steps inside the VPS run (tests
	// leave both off: their runtime is a stand-in). systemdAsked is the last
	// turn-on-systemd request acted on, startupDone the startup command put in
	// place, failedUnits the services that failed, notes why one boots basic.
	systemdHost  bool
	prepSystemd  bool
	bootSteps    bool
	systemdAsked map[string]int64
	startupDone  map[string]string
	failedUnits  map[string][]string
	notes        map[string]string

	// The guardrails around VPS networks (vpsguard.go): nft is the nftables
	// command; bridges each VPS network's bridge; guardKey the bridges the
	// rules were last written for, guardErr why they couldn't be, guardAt when.
	nft      string
	bridges  map[string]string
	guardKey string
	guardErr string
	guardAt  time.Time

	// pids are running VPSs' first programs, to reach their ports
	// (vpsports.go).
	pids map[string]vpsPID
	// Tunnels to Meshly's gateways (decision 0044, vpsnet.go): nets, each
	// VPS's as last made; egress, the VPSs whose traffic goes through one
	// (their networks fail closed, vpsguard.go); netCanOK and netCanWhy,
	// whether this machine can make tunnels, asked at netCanAt by netProbe;
	// netCmd runs ip, wg and nsenter (tests put stand-ins in both).
	nets      map[string]netState
	egress    map[string]bool
	netCanOK  bool
	netCanWhy string
	netCanAt  time.Time
	netProbe  func() (bool, string)
	netCmd    func(stdin, name string, args ...string) (string, error)
	// setup is how each VPS's setup script goes, as last read inside it
	// (vpsinside.go); sized, the CPU and memory last given to each one's
	// container (sizeKey).
	setup map[string]setupInfo
	sized map[string]string
	// copyNowDone is, by VPS, the copy-now request (Spec.CopyNow) its last
	// copy answered (decision 0039, copies.go).
	copyNowDone map[string]int64
	// grown is, by VPS, the disk size (MB) its filesystem was last grown to
	// (vpsgrow.go); growDisks turns that on (off in tests with stand-in disks).
	grown     map[string]int
	growDisks bool

	// The write log (decision 0022): writeLog asks for it; useNBD says this
	// machine can serve disks through NBD (decided when the store opens);
	// servers are the disks served now.
	writeLog bool
	useNBD   bool
	servers  map[string]*diskServer
	stopping atomic.Bool // the agent is stopping: devices stay for the next one

	// mountDisk and unmountDisk are vpsdisk's (tests put stand-ins here).
	mountDisk   func(img, mnt string) error
	unmountDisk func(mnt string) error
	// After an agent restart (vpsrecover.go): mounted says whether a disk is
	// mounted at its folder, takeOver serves one whose server is gone
	// (attach). readOnly says whether a mounted disk's filesystem went
	// read-only, checkDisk mends an image's filesystem, and mendedAt is when
	// each VPS's disk was last mended. Tests put stand-ins in the first four.
	mounted   func(dir string) bool
	takeOver  func(s proto.VPSSpec, d vpsDisk) error
	readOnly  func(dir string) bool
	checkDisk func(img string) (string, error)
	mendedAt  map[string]time.Time
	// Before a disk opens (fscheck.go): checkDisks turns the check on (tests
	// with folders for disks leave it off), fsck runs e2fsck.
	checkDisks bool
	fsck       func(img string) (changed bool, out string, err error)
	// The store gives its free room back (vpstrim.go): trim runs fstrim;
	// trimAt is the last trim, trimming says one runs, trimWanted that a disk
	// was deleted (at deletedAt) since.
	trim       func(dir string) error
	trimAt     time.Time
	trimming   bool
	trimWanted bool
	deletedAt  time.Time
	// doing is, by VPS, how far the step under way is, for its page
	// (Report.Doing): a restore's progress (restore.go).
	doing map[string]string
	// Planned moves that copy first (decision 0054, prefetch.go): prefetch
	// the restores ahead of moves here, by VPS; prefetchListed the ones the
	// control plane lists now.
	prefetch       map[string]*prefetchRun
	prefetchListed map[string]proto.VPSPrefetch
	// failing is, by VPS, since when its tries to make or start it here
	// have failed with nothing gained (Report.FailingSince): the control
	// plane moves one that fails long enough (O-5 in the VPS move test of
	// 2026-12-25).
	failing map[string]failMark
	// orphanFails counts, by VPS not listed here, failed takeovers of its
	// disk (vpsrecover.go); lastListed is what the last reconcile listed,
	// so an error from before a VPS left goes when it comes back (O-17).
	orphanFails map[string]int
	lastListed  map[string]bool
}

// failMark: placement gen has failed to make or start here since since.
type failMark struct {
	gen   int64
	since time.Time
}

// noteTry notes how a try to make or start VPS s went, and returns its error.
func (m *vpsManager) noteTry(s proto.VPSSpec, err error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch fm, ok := m.failing[s.ID]; {
	case err == nil:
		delete(m.failing, s.ID)
	case !ok || fm.gen != s.Generation:
		m.failing[s.ID] = failMark{gen: s.Generation, since: time.Now()}
	}
	return err
}

// gained notes that a try to make VPS id got somewhere (a restore wrote
// some of its disk): its failing starts again from its next failure.
func (m *vpsManager) gained(id string) {
	m.mu.Lock()
	delete(m.failing, id)
	m.mu.Unlock()
}

// setDoing says how far the step under way on a VPS is ("" when done).
func (m *vpsManager) setDoing(id, what string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if what == "" {
		delete(m.doing, id)
	} else {
		m.doing[id] = what
	}
}

func newVPSManager(bin, machine, stateDir string, storeGB int, notify func()) *vpsManager {
	m := &vpsManager{bin: bin, machine: machine, dir: filepath.Join(stateDir, "vps"), stateDir: stateDir, storeGB: storeGB, notify: notify,
		have: map[string]vpsBox{}, busy: map[string]string{}, errs: map[string]string{}, failedAt: map[string]time.Time{},
		failPower: map[string]string{}, restarted: map[string]int64{}, signers: map[string]ssh.Signer{},
		copied: map[string]time.Time{}, copyErr: map[string]string{}, servers: map[string]*diskServer{}, drained: map[string]drainMark{},
		reserveMB: reclaimBelowMB, mountDisk: vpsdisk.MountImage, unmountDisk: vpsdisk.Unmount,
		systemdHost: !isDocker(bin) && cgroup2(), prepSystemd: true, bootSteps: true,
		systemdAsked: map[string]int64{}, startupDone: map[string]string{}, failedUnits: map[string][]string{}, notes: map[string]string{},
		nft: "nft", bridges: map[string]string{}, pids: map[string]vpsPID{}, setup: map[string]setupInfo{}, sized: map[string]string{},
		copyNowDone: map[string]int64{}, grown: map[string]int{}, growDisks: true,
		nets: map[string]netState{}, egress: map[string]bool{}, netCmd: execNet,
		mounted: vpsdisk.Mounted, readOnly: vpsdisk.ReadOnly, checkDisk: vpsdisk.Repair, mendedAt: map[string]time.Time{},
		checkDisks: true, fsck: fsckImage, trim: trimStore, trimAt: time.Now().Add(trimFirst - trimEvery),
		doing: map[string]string{}, prefetch: map[string]*prefetchRun{}, prefetchListed: map[string]proto.VPSPrefetch{},
		failing: map[string]failMark{}, orphanFails: map[string]int{}, lastListed: map[string]bool{}}
	m.netProbe = m.probeNet
	m.takeOver = func(s proto.VPSSpec, d vpsDisk) error { _, err := m.attach(s, d); return err }
	return m
}

// guardIDs are the VPSs whose networks the guardrails cover: those listed to
// run here and those with a container here, and extra.
func (m *vpsManager) guardIDs(extra string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	seen := map[string]bool{}
	var ids []string
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for id := range m.live {
		add(id)
	}
	for id := range m.have {
		add(id)
	}
	add(extra)
	return ids
}

func (m *vpsManager) run(args ...string) (string, error) {
	out, err := exec.Command(m.bin, args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// listWait is the longest a listing of the VPS containers may take.
const listWait = 2 * time.Minute

// runFor is run with a time limit: a call stuck behind a container whose
// disk doesn't answer gives up, rather than hold up every VPS step after it.
func (m *vpsManager) runFor(limit time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, m.bin, args...)
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		err = fmt.Errorf("no answer in %s", limit)
	}
	return strings.TrimSpace(string(out)), err
}

// --- the store

// storeCheckEvery is how often an open store is checked to still be there.
const storeCheckEvery = 30 * time.Second

// storeThere says whether an open store is still what it was: its XFS image
// mounted on its folder, or (on a disk that clones) its folder there. One
// unmounted or deleted under the agent would have disks made in a plain
// folder that can't clone them.
func storeThere(st *vpsdisk.Store) bool {
	if st.Image != "" {
		return vpsdisk.Mounted(st.Dir)
	}
	_, err := os.Stat(st.Dir)
	return err == nil
}

// ensureStore opens the VPS store (while it fails, again every minute), and
// checks every storeCheckEvery that the open one is still there: one that
// went (unmounted, deleted) is opened again. A store left frozen by an agent
// that stopped mid-photo is thawed.
func (m *vpsManager) ensureStore() *vpsdisk.Store {
	m.mu.Lock()
	st := m.store
	check := st != nil && time.Since(m.storeCheck) >= storeCheckEvery
	if check {
		m.storeCheck = time.Now()
	}
	m.mu.Unlock()
	if check && !storeThere(st) {
		log.Printf("vps: the VPS store %s isn't there any more (unmounted or deleted): opening it again", st.Dir)
		m.mu.Lock()
		if m.store == st {
			m.store, m.storeAt = nil, time.Time{}
		}
		m.mu.Unlock()
	}
	m.mu.Lock()
	st = m.store
	due := st == nil && time.Since(m.storeAt) >= time.Minute
	if due {
		m.storeAt = time.Now()
	}
	m.mu.Unlock()
	if st != nil || !due {
		return st
	}
	st, err := vpsdisk.OpenStore(m.stateDir, m.storeGB)
	// The write log needs disks served through NBD (decision 0022); without
	// it, VPSs run the way they did before, copied by photos.
	useNBD := false
	if err == nil && m.writeLog {
		if nerr := nbd.Available(); nerr != nil {
			log.Printf("vps: no NBD here (%v): VPS disks are copied by photos only", nerr)
		} else {
			useNBD = true
			if ferr := nbd.SetIOFlusher(); ferr != nil {
				log.Printf("vps: PR_SET_IO_FLUSHER: %v", ferr)
			}
			log.Printf("vps: VPS disks are served through NBD, every write logged and sent within seconds")
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		if m.storeErr != err.Error() {
			log.Printf("vps: no VPS store here: %v", err)
		}
		m.storeErr = err.Error()
		return nil
	}
	// The machine's root only: the folder above lets others pass (prepDisk),
	// and an XFS store's own root is made 0755.
	if err := os.Chmod(st.Dir, 0o700); err != nil {
		log.Printf("vps: making the VPS store private: %v", err)
	}
	m.store, m.storeErr, m.useNBD, m.storeCheck = st, "", useNBD, time.Now()
	if m.notify != nil {
		go m.notify() // the next host report says this machine can keep VPSs
	}
	log.Printf("vps: VPS disks are kept in %s (%d MB free)", st.Dir, st.FreeMB())
	entries, _ := os.ReadDir(st.Dir)
	for _, e := range entries {
		if e.IsDir() {
			vpsdisk.Thaw(filepath.Join(m.stateDir, "vps-root", e.Name()))
		}
	}
	return st
}

func (m *vpsManager) disk(id string) (vpsDisk, bool) {
	m.mu.Lock()
	st := m.store
	m.mu.Unlock()
	if st == nil {
		return vpsDisk{}, false
	}
	dir := filepath.Join(st.Dir, id)
	return vpsDisk{dir: dir, img: filepath.Join(dir, "disk.img"), base: filepath.Join(dir, "base.img"), next: filepath.Join(dir, "next.img"),
		state: filepath.Join(dir, "copy.json"), ready: filepath.Join(dir, "ready"), mnt: filepath.Join(m.stateDir, "vps-root", id)}, true
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// hostInfo is what the host report says about VPS disks here: whether this
// machine can keep them, and the room left for new ones (its store's free
// space, less what the disks of VPSs running here may still grow into). An
// older disk kept here (set aside, or a leftover of a VPS that moved away)
// never grows: what it holds is in the free space already (decision 0023).
func (m *vpsManager) hostInfo() (ok bool, roomMB int, why string) {
	m.mu.Lock()
	st, why := m.store, m.storeErr
	live, liveKnown := m.live, m.liveKnown
	m.mu.Unlock()
	if st == nil {
		if why == "" {
			why = "the VPS store isn't open yet"
		}
		return false, 0, why
	}
	room := st.FreeMB()
	entries, _ := os.ReadDir(st.Dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), asideMark) || (liveKnown && !live[e.Name()]) {
			continue
		}
		img := filepath.Join(st.Dir, e.Name(), "disk.img")
		if fi, err := os.Stat(img); err == nil {
			room -= max(0, int(fi.Size()>>20)-vpsdisk.UsedMB(img))
		}
	}
	room += m.preRoomMB(st.Dir) // decision 0054 (prefetch.go)
	return true, max(0, room), ""
}

// list reads this machine's VPS containers.
func (m *vpsManager) list() (map[string]vpsBox, error) {
	out, err := m.runFor(listWait, "ps", "-a", "--filter", "label="+vpsMachineLabel+"="+m.machine, "--format", "json")
	if err != nil {
		return nil, fmt.Errorf("%s ps: %v: %s", m.bin, err, lastLines(out, 2))
	}
	var raw []struct {
		Names  []string
		State  string
		Labels map[string]string
	}
	if out != "" && out != "null" {
		if err := json.Unmarshal([]byte(out), &raw); err != nil {
			return nil, fmt.Errorf("parse ps: %v", err)
		}
	}
	have := map[string]vpsBox{}
	for _, c := range raw {
		id := c.Labels[vpsLabel]
		if id == "" || len(c.Names) == 0 {
			continue
		}
		gen, _ := strconv.ParseInt(c.Labels[vpsGenLabel], 10, 64)
		boot := c.Labels[vpsBootLabel]
		if boot != proto.BootSystemd && boot != proto.BootRescue {
			boot = proto.BootBasic
		}
		have[id] = vpsBox{Name: c.Names[0], State: c.State, Generation: gen, Boot: boot}
	}
	return have, nil
}

// hasDisk says whether VPS id has a disk here (made, or being made).
func (m *vpsManager) hasDisk(id string) bool {
	d, ok := m.disk(id)
	return ok && exists(d.dir)
}

// --- keeping VPSs in step

// reconcile makes this machine's VPSs match what the control plane wants.
// fresh says the desired state came from the control plane since this agent
// started (rule 2); fenced, that it hasn't answered for vpsFence. Slow steps
// run in the background, one per VPS at a time.
func (m *vpsManager) reconcile(specs []proto.VPSSpec, remove []string, fresh, paused, fenced bool) {
	if len(specs) > 0 || len(remove) > 0 {
		m.ensureStore()
	}
	// Before anything that asks the runtime: one call stuck on a VPS whose
	// disk nobody serves held up the takeover until too late (vpsrecover.go).
	m.takeOverOrphans(specs)
	m.sweepIfDue()
	have, err := m.list()
	// A VPS whose traffic goes through a gateway (decision 0044) fails closed:
	// its network gets no further than this machine but through its tunnel.
	m.mu.Lock()
	m.egress = map[string]bool{}
	for _, s := range specs {
		if s.Net != nil && s.Net.Egress {
			m.egress[s.ID] = true
		}
	}
	m.mu.Unlock()
	// The guardrails cover every VPS network here (vpsguard.go): written again
	// when the networks change, and now and then anyway.
	if err == nil && (len(specs) > 0 || len(have) > 0) {
		ids := make([]string, 0, len(specs)+len(have))
		for _, s := range specs {
			ids = append(ids, s.ID)
		}
		for id := range have {
			ids = append(ids, id)
		}
		m.guard(ids)
	}
	// A VPS listed to run here is never removed, whatever else the list says
	// (decision 0023: the control plane never asks; this makes sure).
	listed := map[string]bool{}
	for _, s := range specs {
		listed[s.ID] = true
	}
	// A VPS listed here again: an error from before it left was about an
	// older placement, and showed as this one's until its first try (O-17
	// in the VPS move test of 2026-12-28).
	m.mu.Lock()
	for id := range listed {
		if !m.lastListed[id] && m.busy[id] == "" {
			delete(m.errs, id)
			delete(m.failedAt, id)
			delete(m.failPower, id)
		}
	}
	m.lastListed = listed
	m.mu.Unlock()
	var rm []string
	for _, id := range remove {
		if listed[id] {
			log.Printf("vps: %s is listed to run here and to be removed: it is kept", id)
			continue
		}
		rm = append(rm, id)
	}
	remove = rm
	disks := map[string]bool{}
	for _, id := range remove {
		disks[id] = m.hasDisk(id)
	}
	// A disk made before owner.json, whose container was made for this very
	// placement, is this placement's: say so, so its copies go on.
	for _, s := range specs {
		if box, ok := have[s.ID]; ok && box.Generation == s.Generation && s.Generation > 0 {
			if d, ok := m.disk(s.ID); ok && exists(d.ready) {
				if _, known := diskGeneration(d); !known {
					saveDiskOwner(d, s.Generation, m.machine)
				}
			}
		}
	}
	// What each VPS can read about itself (vpsinside.go): written before
	// anything starts, so a new container has it from its first moment.
	for _, s := range specs {
		if err := m.writeMetadata(s); err != nil {
			log.Printf("vps: %s's metadata file: %v", s.Name, err)
		}
	}
	// Disks whose filesystem went read-only (vpsrecover.go): looked at here,
	// as m.disk takes the lock.
	readOnly := map[string]bool{}
	for _, s := range specs {
		if d, ok := m.disk(s.ID); ok && m.readOnly(d.mnt) {
			readOnly[s.ID] = true
		}
	}
	// A VPS moving away with no container here (one that failed to start, say:
	// O-5 in the VPS move test of 2026-12-25) drains from its disk, if this
	// placement has a whole one.
	ownDisk := map[string]bool{}
	for _, s := range specs {
		if d, ok := m.disk(s.ID); ok && s.Drain && exists(d.ready) && diskFor(s, d) {
			ownDisk[s.ID] = true
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if fresh {
		m.live, m.liveKnown = listed, true
	}
	if err != nil {
		log.Printf("vps: %v", err)
		m.listed = false
		return
	}
	m.have, m.listed = have, true
	wanted := map[string]bool{}
	for _, id := range remove {
		wanted[id] = true
		if _, ok := have[id]; (ok || disks[id]) && m.busy[id] == "" {
			m.do(id, "removing", func() error { return m.remove(id) })
		}
	}
	for _, s := range specs {
		wanted[s.ID] = true
		if m.busy[s.ID] != "" {
			continue
		}
		// Its disk went read-only: nothing in it can be written, and every
		// start fails ("Read-only file system", incident 2026-12-24). It is
		// stopped and mended, then starts as any stopped VPS does.
		if readOnly[s.ID] && !fenced && time.Since(m.mendedAt[s.ID]) >= mendEvery {
			m.mendedAt[s.ID] = time.Now()
			id := s.ID
			m.do(id, "repairing its disk", func() error { return m.repairDisk(id) })
			continue
		}
		// A container made for an older placement is not this one's: it is
		// never started or resumed (one still going is stopped first), and
		// create decides about it and its disk.
		box, ok := boxFor(have, s)
		if old, had := have[s.ID]; had && !ok && (old.State == "running" || old.State == "paused") {
			log.Printf("vps: %s: its container here was made for placement %d, not %d: stopping it", s.ID, old.Generation, s.Generation)
			m.do(s.ID, "stopping", func() error { return m.stop(s.ID) })
			continue
		}
		running := ok && (box.State == "running" || box.State == "paused")
		// A planned move (decision 0024): it is kept stopped, and once it is,
		// a last copy goes that holds everything it saved.
		on := s.Power == proto.VPSOn && !paused && !s.Drain
		if !s.Drain {
			delete(m.drained, s.ID)
		} else if (ok && !running || !ok && ownDisk[s.ID]) && !fenced && m.drained[s.ID].gen != s.Generation {
			if m.mayTry(s.ID, s.Power) { // a last copy that failed is tried again after vpsRetry
				s := s
				m.do(s.ID, "draining", func() error { return m.drain(s) })
			}
			continue
		}
		if _, seen := m.restarted[s.ID]; !seen {
			m.restarted[s.ID] = s.Restart // a reboot asked before this agent started is not repeated
		}
		// The owner asked for a reboot, or (after a failure) to try again now.
		asked := s.Restart > m.restarted[s.ID]
		// The owner asked to turn systemd on (decision 0035): once per request,
		// and, as for reboots, not one asked before this agent started.
		if _, seen := m.systemdAsked[s.ID]; !seen {
			m.systemdAsked[s.ID] = s.Systemd
		}
		turnOn := s.Systemd > m.systemdAsked[s.ID] && ok && !fenced
		done, known := m.startupDone[s.ID]
		// Rescue mode turned on or off (decision 0037): its container is made
		// again, the way it is wanted now.
		remake := ok && !fenced && (box.Boot == proto.BootRescue) != s.Rescue && m.mayTry(s.ID, s.Power)
		switch {
		case turnOn:
			m.systemdAsked[s.ID] = s.Systemd
			s := s
			m.do(s.ID, proto.DoingSystemd, func() error { return m.turnOnSystemd(s) })
		case remake:
			s, on := s, on
			m.do(s.ID, "remaking", func() error { return m.remake(s, on) })
		case !on && running:
			m.do(s.ID, "stopping", func() error { return m.stop(s.ID) })
		case !on:
			delete(m.errs, s.ID) // switched off: a failure to run it no longer stands
		case fenced && box.State == "running":
			m.do(s.ID, "pausing", func() error { return m.pause(s.ID, true) })
		case fenced:
		case box.State == "paused":
			m.do(s.ID, "resuming", func() error { return m.pause(s.ID, false) })
		case !asked && !m.mayTry(s.ID, s.Power):
		case !ok:
			m.restarted[s.ID] = s.Restart
			s := s
			m.do(s.ID, "creating", func() error { return m.noteTry(s, m.create(s)) })
		case !running:
			m.restarted[s.ID] = s.Restart
			s := s
			m.do(s.ID, "starting", func() error { return m.noteTry(s, m.startMade(s)) })
		case asked:
			m.restarted[s.ID] = s.Restart
			s := s
			m.do(s.ID, "restarting", func() error { return m.restart(s) })
		case m.netWanted(s, box):
			// Its tunnel to its gateway (decision 0044): made, looked at, or
			// taken down. One that fails doesn't fail the VPS (vpsnet.go).
			s := s
			m.do(s.ID, "connecting its network", func() error { m.connectNet(s); return nil })
		case m.sized[s.ID] != sizeKey(s):
			// It runs, with a new size (decision 0038), or one not applied since
			// this agent started: changed in place.
			s, on := s, on
			m.do(s.ID, "resizing", func() error { return m.resize(s, on) })
		case m.growDisks && s.DiskMB > 0 && m.grown[s.ID] != s.DiskMB:
			// It runs, and its disk is to be bigger (decision 0038), or this
			// agent hasn't checked since it started: grown in place.
			s := s
			m.do(s.ID, "growing its disk", func() error { return m.growDisk(s) })
		case m.bootSteps && box.State == "running" && box.Boot != proto.BootRescue && (!known || done != configKey(s)):
			// Its startup command or setup script changed while it runs, or this
			// agent started after it did: put them in place (nothing restarts if
			// they are the same).
			s, mode := s, box.Boot
			m.do(s.ID, "configuring", func() error { return m.configureVPS(s, mode) })
		case m.bootSteps && box.State == "running" && box.Boot != proto.BootRescue && m.setupDue(s.ID):
			// Its setup script waits or runs: how it goes, for its page.
			id := s.ID
			m.do(id, "checking", func() error { return m.checkSetup(id) })
		}
	}
	// Not listed at all: stop it, keep its disk (rule 2).
	for id, box := range have {
		if !wanted[id] && (box.State == "running" || box.State == "paused") && m.busy[id] == "" && (fresh || paused) {
			log.Printf("vps: %s is no longer listed for this machine: stopping it, keeping its disk", id)
			m.do(id, "stopping", func() error { return m.stop(id) })
		}
	}
	// A disk still served for a VPS not listed here, with no container running
	// on it (one removed under the agent, or stopped some other way): closed,
	// so its device and mount don't stay until the agent restarts (O-4 in the
	// VPS move test of 2026-12-25). The disk itself stays (rule 2).
	for id := range m.servers {
		box, ok := have[id]
		if wanted[id] || (ok && (box.State == "running" || box.State == "paused")) || m.busy[id] != "" || !(fresh || paused) || !m.mayTry(id, "") {
			continue
		}
		log.Printf("vps: %s is no longer listed for this machine and nothing runs on its disk: closing the disk, keeping it", id)
		m.do(id, "closing its disk", func() error {
			d, ok := m.disk(id)
			if !ok {
				return nil
			}
			return m.closeDisk(id, d)
		})
	}
}

// boxFor is VPS s's container, if the listing has one made for its
// placement (one made for an older placement doesn't count; one with no
// placement label, from before the label, does).
func boxFor(have map[string]vpsBox, s proto.VPSSpec) (vpsBox, bool) {
	box, ok := have[s.ID]
	if ok && box.Generation > 0 && box.Generation != s.Generation {
		return vpsBox{}, false
	}
	return box, ok
}

// sweepIfDue deletes set-aside disks past their time, every 10 minutes, and
// sooner, oldest first, when the store runs out of room (every minute); and
// gives the store's free room back to the machine's disk (vpstrim.go).
func (m *vpsManager) sweepIfDue() {
	m.mu.Lock()
	due := time.Since(m.sweptAt) >= 10*time.Minute
	if due {
		m.sweptAt = time.Now()
	}
	low := time.Since(m.reclaimAt) >= time.Minute
	if low {
		m.reclaimAt = time.Now()
	}
	m.mu.Unlock()
	if due {
		m.sweepAside(time.Now())
		m.sweepPre() // decision 0054 (prefetch.go)
	}
	if low {
		m.reclaim(m.reserveMB)
	}
	m.trimIfDue()
}

// mayTry says whether a VPS that failed may be tried again now. Call with m.mu held.
func (m *vpsManager) mayTry(id, power string) bool {
	if m.errs[id] == "" || m.failPower[id] != power {
		return true
	}
	return time.Since(m.failedAt[id]) >= vpsRetry
}

// do runs step for VPS id in the background. Call with m.mu held.
func (m *vpsManager) do(id, what string, step func() error) {
	m.busy[id] = what
	go func() {
		err := step()
		m.mu.Lock()
		delete(m.busy, id)
		if err != nil {
			log.Printf("vps: %s %s failed: %v", id, what, err)
			m.errs[id], m.failedAt[id] = what+": "+err.Error(), time.Now()
		} else {
			delete(m.errs, id)
		}
		m.mu.Unlock()
		if m.notify != nil {
			m.notify()
		}
	}()
}

// noteFailPower remembers a failed VPS's power when it fails (see mayTry).
func (m *vpsManager) noteFailPower(specs []proto.VPSSpec) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range specs {
		if m.errs[s.ID] != "" && m.failPower[s.ID] == "" {
			m.failPower[s.ID] = s.Power
		}
		if m.errs[s.ID] == "" {
			delete(m.failPower, s.ID)
		}
	}
}

// --- one VPS

// create makes a VPS here and starts it: its disk (restored from its newest
// copy when it has one, made from its system's image otherwise), then its
// container. Two of the container's options depend on the host: a user
// namespace of its own (root inside is then nobody outside) and an init that
// reaps orphans; when the runtime says a host can't do one, it is left out
// from then on.
func (m *vpsManager) create(s proto.VPSSpec) error {
	if _, err := m.signer(s); err != nil { // its SSH host key, made once
		return err
	}
	d, ok := m.disk(s.ID)
	if !ok {
		m.mu.Lock()
		why := m.storeErr
		m.mu.Unlock()
		return fmt.Errorf("this machine has no VPS store: %s", why)
	}
	// A container of it already here was made for an older placement, or by
	// this machine under an identity it had before it joined again: it would
	// take the name. Its disk is decided on next (vpsaside.go).
	m.dropContainer(s.ID)
	verdict, gen := diskVerdict(s, d)
	if verdict == diskOld || verdict == diskNone {
		// Its disk is to be made again from its copies: when they don't open
		// here, it fails before an older disk of it is set aside, which may
		// be all that is left of it, and which goes once its day is up.
		if err := m.sealedCopies(s); err != nil {
			return err
		}
	}
	switch verdict {
	case diskAdopt:
		if err := m.adoptDisk(s, d, gen); err != nil {
			return fmt.Errorf("continuing from its own disk: %w", err)
		}
	case diskOld:
		why := "the platform has a newer copy of it"
		if gen == 0 {
			why = "it isn't known which placement it belongs to"
		}
		if err := m.setAside(s.ID, d, gen, why); err != nil {
			return fmt.Errorf("setting an older disk of it aside: %w", err)
		}
	}
	if !exists(d.ready) {
		if err := m.makeDisk(s, d); err != nil {
			return err
		}
	}
	if err := m.openDisk(s, d); err != nil {
		return err
	}
	m.prepDisk(s.Name, d) // for user ids of its own (incident 2026-12-11)
	// systemd as its first program when its disk has it and this machine can
	// (decision 0035); Meshly's own init otherwise.
	mode, systemd, note := m.bootMode(d)
	switch {
	case s.Rescue:
		mode, systemd = proto.BootRescue, "" // nothing of its own starts (decision 0037)
	case note != "" || mode == proto.BootSystemd:
		m.setNote(s.ID, note) // a basic one keeps the note on why systemd isn't installed
	}
	// What it can read about itself, at /run/meshly (vpsinside.go).
	if err := m.writeMetadata(s); err != nil {
		return fmt.Errorf("its metadata file: %w", err)
	}
	name := vpsContainer(s.ID)
	// No "no new privileges", unlike apps: sudo and people's crontabs need
	// setuid programs, as on any server.
	args := []string{"create", "--name", name, "--hostname", s.Name,
		"--label", vpsLabel + "=" + s.ID, "--label", vpsMachineLabel + "=" + m.machine,
		"--label", vpsGenLabel + "=" + strconv.FormatInt(s.Generation, 10), "--label", vpsBootLabel + "=" + mode,
		"--cpus", fmt.Sprintf("%.3f", float64(s.CPUMilli)/1000),
		"--memory", fmt.Sprintf("%dm", s.MemMB), "--memory-swap", fmt.Sprintf("%dm", s.MemMB),
		"--pids-limit", "4096",
		// The owner of the machine comes first, as for apps (runtime.go).
		"--cpu-shares", "2", "--oom-score-adj", "1000",
		"-e", vpsPath, "-e", "HOME=/root",
		"-v", m.metaDir(s.ID) + ":/run/meshly:ro"}
	if n := m.network(s.ID); n != "" {
		args = append(args, "--network", n)
	}
	// Its network is fenced before anything runs on it (vpsguard.go).
	m.guard(m.guardIDs(s.ID))
	if mode == proto.BootSystemd {
		// Podman's systemd mode puts /run, /run/lock, /tmp and the journal in
		// memory. /tmp gets a size, so it can't take all of the VPS's memory;
		// the journal goes on the disk, so logs outlive a reboot; and a boot
		// id of its own, new at each start, tells its boots apart.
		if err := m.newBootID(s.ID); err != nil {
			return err
		}
		args = append(args, "--systemd=always", "-e", "container=podman",
			"--tmpfs", fmt.Sprintf("/tmp:rw,nosuid,nodev,mode=1777,size=%dm", tmpSize(s.MemMB)),
			"-v", m.bootIDPath(s.ID)+":/proc/sys/kernel/random/boot_id:ro")
		if journal, err := diskDir(d.mnt, "/var/log/journal"); err == nil {
			args = append(args, "-v", journal+":/var/log/journal")
		} else {
			log.Printf("vps: %s: its journal stays in memory: %v", s.Name, err)
		}
	}
	for try := 0; try < 3; try++ {
		m.mu.Lock()
		userns, init := !m.noUserns && !isDocker(m.bin), !m.noInit && mode != proto.BootSystemd
		m.mu.Unlock()
		full := append([]string{}, args...)
		root := d.mnt
		if userns {
			// The disk's files belong to root; an idmapped mount shows them to the
			// container's own root, which is nobody on the machine.
			full = append(full, "--userns=auto:size=65536")
			root += ":idmap"
		}
		if init {
			full = append(full, "--init")
		}
		full = append(full, "--rootfs", root)
		switch mode {
		case proto.BootSystemd:
			full = append(full, systemd)
		case proto.BootRescue:
			full = append(full, "/bin/sh", "-c", rescueInit)
		default:
			full = append(full, "/bin/sh", "-c", meshlyInit)
		}
		out, err := m.run(full...)
		if err == nil {
			m.mu.Lock()
			m.sized[s.ID] = sizeKey(s) // made with its size (decision 0038)
			m.mu.Unlock()
			// The runtime takes a user namespace at create and may refuse it
			// only at start (incident 2026-12-11): made again without one.
			err = m.start(s)
			if err == nil || !userns || !usernsRefused(err.Error(), d.mnt) {
				return err
			}
			out = err.Error()
		}
		low := strings.ToLower(out)
		m.mu.Lock()
		switch {
		case userns && usernsRefused(out, d.mnt):
			m.noUserns = true
			log.Printf("vps: no user namespaces for containers here (%s): VPSs run without one", lastLines(out, 1))
		case init && (strings.Contains(low, "catatonit") || strings.Contains(low, "init binary") || strings.Contains(low, "--init")):
			m.noInit = true
			log.Printf("vps: the runtime has no init here (%s): VPSs run without one", lastLines(out, 1))
		default:
			m.mu.Unlock()
			return fmt.Errorf("%s", lastLines(out, 3))
		}
		m.mu.Unlock()
		m.run("rm", "-f", name) // in case the refused try left one behind; it was made here, just now
	}
	return errors.New("the runtime refused its container, with and without the options it can do without")
}

// makeDisk makes a VPS's disk: restored from its newest copy when the control
// plane has one, otherwise a new ext4 image filled from its system's image.
// Nothing a half-finished earlier try left was ever the VPS's: a new image is
// made again from the start, but a restore goes on from what it had fetched
// (restore.go), or from what a planned move fetched ahead (prefetch.go).
func (m *vpsManager) makeDisk(s proto.VPSSpec, d vpsDisk) error {
	if err := m.sealedCopies(s); err != nil {
		return err
	}
	m.unmountDisk(d.mnt)
	restoring := s.CopySeq > 0
	pre := m.stopPrefetch(s.ID)
	switch {
	case restoring && pre != "" && hasRestore(pre):
		os.RemoveAll(d.dir)
		if err := os.Rename(pre, d.dir); err != nil {
			log.Printf("vps: %s: taking what was fetched ahead of its move: %v", s.Name, err)
			os.RemoveAll(pre)
		} else {
			log.Printf("vps: %s: its restore goes on from what was fetched ahead of its move", s.Name)
		}
		keepRestore(d.dir)
	case restoring && hasRestore(d.dir):
		keepRestore(d.dir)
	default:
		os.RemoveAll(d.dir)
	}
	if pre != "" {
		os.RemoveAll(pre) // what is left of it is of no use now
	}
	m.reclaim(m.reserveMB) // set-aside disks give way first if room is short
	if err := os.MkdirAll(d.dir, 0o700); err != nil {
		return err
	}
	size := s.DiskMB
	if size == 0 {
		size = 10 << 10
	}
	how := "made from " + s.Image
	if restoring {
		seq, err := m.restore(s, d)
		if err != nil {
			return fmt.Errorf("restoring its newest copy: %w", err)
		}
		how = fmt.Sprintf("restored from copy %d", seq)
	} else {
		if err := vpsdisk.CreateImage(d.img, size); err != nil {
			return err
		}
		if err := m.mountDisk(d.img, d.mnt); err != nil {
			return err
		}
		if err := m.seed(s, d); err != nil {
			return fmt.Errorf("filling its disk from %s: %w", s.Image, err)
		}
		// systemd from the start (decision 0035), so its services come back by
		// themselves. A disk it can't be installed in still makes a VPS, which
		// boots basic; its owner can try again from its page.
		if m.prepSystemd {
			if err := m.installSystemdInto(s, d); err != nil {
				log.Printf("vps: %s: systemd not installed: %v", s.Name, err)
				m.setNote(s.ID, "systemd couldn't be installed when it was made ("+err.Error()+
					"), so Meshly's own init starts it. Turn systemd on from its page to try again.")
			}
		}
		if m.nbdOn() {
			// Filled through a loop device; served through NBD from now on, but
			// not before the kernel has let the loop device go: the one-off
			// container that installed systemd may keep the filesystem going a
			// while, and two mounts of one image damaged every new disk (F-1 in
			// the VPS move test of 2026-12-25). A disk that isn't let go of in
			// time is made again at the next try.
			if err := m.unmountImage(s.ID, d); err != nil {
				return err
			}
		}
		markChecked(s.ID, d) // made whole: no check before it opens (fscheck.go)
	}
	log.Printf("vps: %s's disk %s (%d MB)", s.Name, how, size)
	if err := saveDiskOwner(d, s.Generation, m.machine); err != nil {
		return err
	}
	if err := os.WriteFile(d.ready, []byte(how+"\n"), 0o600); err != nil {
		return err
	}
	dropRestore(d.dir) // whole now
	return nil
}

// seed fills a new disk with the system image's files: podman export, into tar.
func (m *vpsManager) seed(s proto.VPSSpec, d vpsDisk) error {
	tmp := "fyp-vpsseed-" + s.ID
	m.run("rm", "-f", tmp)
	if out, err := m.run("create", "--name", tmp, s.Image); err != nil {
		return fmt.Errorf("%s", lastLines(out, 3))
	}
	defer m.run("rm", "-f", tmp)
	export := exec.Command(m.bin, "export", tmp)
	untar := exec.Command("tar", "-x", "-p", "--numeric-owner", "-f", "-", "-C", d.mnt)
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

// network gives a VPS a network of its own, cut off from the machine's other
// containers (apps, other people's VPSs). With none to be had, it shares the
// runtime's default network, as apps do.
func (m *vpsManager) network(id string) string {
	name := vpsNetwork(id)
	if _, err := m.run("network", "inspect", name); err == nil {
		return name
	}
	if !isDocker(m.bin) {
		if _, err := m.run("network", "create", "--opt", "isolate=true", name); err == nil {
			return name
		}
	}
	if out, err := m.run("network", "create", name); err != nil {
		log.Printf("vps: no network of its own for %s (%s): it shares the default one", id, lastLines(out, 1))
		return ""
	}
	return name
}

// start starts a VPS's container, its disk opened first (a reboot of the
// machine unmounts it), and readied for user ids of its own: a container an
// older agent made on an unready disk starts now (incident 2026-12-11).
func (m *vpsManager) start(s proto.VPSSpec) error {
	if d, ok := m.disk(s.ID); ok && exists(d.img) {
		if err := m.openDisk(s, d); err != nil {
			return err
		}
		m.prepDisk(s.Name, d)
	}
	name := vpsContainer(s.ID)
	mode := proto.BootBasic
	if out, err := m.run("container", "inspect", "--format", `{{index .Config.Labels "`+vpsBootLabel+`"}}`, name); err == nil {
		switch strings.TrimSpace(out) {
		case proto.BootSystemd:
			mode = proto.BootSystemd
			if err := m.newBootID(s.ID); err != nil { // its journal tells this boot from the last
				return err
			}
		case proto.BootRescue:
			mode = proto.BootRescue
		}
	}
	if out, err := m.run("start", name); err != nil {
		return fmt.Errorf("%s", lastLines(out, 3))
	}
	m.mu.Lock()
	delete(m.failedUnits, s.ID) // what failed in its last boot says nothing about this one
	m.mu.Unlock()
	if s.Net != nil {
		m.connectNet(s) // its tunnel at once, in its new namespace (decision 0044)
	}
	go m.afterStart(s, mode)
	return nil
}

// startMade starts VPS s's container, made earlier and stopped. One whose
// user namespace the runtime refuses (incident 2026-12-11) is made again
// without one, as create does: else its VPS would stay Failed, refused again
// at every try. Its files are on its disk; the container holds none.
func (m *vpsManager) startMade(s proto.VPSSpec) error {
	err := m.start(s)
	d, _ := m.disk(s.ID)
	if err == nil || isDocker(m.bin) || !usernsRefused(err.Error(), d.mnt) {
		return err
	}
	m.mu.Lock()
	m.noUserns = true
	m.mu.Unlock()
	log.Printf("vps: no user namespaces for containers here (%s): VPSs run without one", lastLines(err.Error(), 1))
	m.run("rm", "-f", vpsContainer(s.ID))
	return m.create(s)
}

// stop gives the VPS vpsStopWait to finish, then stops it; its files stay. A
// disk served through NBD is closed cleanly: its log synced, its device let go.
func (m *vpsManager) stop(id string) error {
	m.run("unpause", vpsContainer(id)) // a paused one can't be stopped
	if out, err := m.run("stop", "-t", vpsStopWait, vpsContainer(id)); err != nil {
		return fmt.Errorf("%s", lastLines(out, 3))
	}
	if d, ok := m.disk(id); ok {
		if err := m.closeDisk(id, d); err != nil {
			return fmt.Errorf("closing its disk: %w", err)
		}
	}
	return nil
}

// restart reboots a VPS: stopped (its disk stays open), then started, as a
// start does it (a new boot id, its startup command put in place).
func (m *vpsManager) restart(s proto.VPSSpec) error {
	name := vpsContainer(s.ID)
	m.run("unpause", name)
	if out, err := m.run("stop", "-t", vpsStopWait, name); err != nil {
		return fmt.Errorf("%s", lastLines(out, 3))
	}
	return m.start(s)
}

// pause freezes (or thaws) a VPS's processes where they are.
func (m *vpsManager) pause(id string, on bool) error {
	verb := "unpause"
	if on {
		verb = "pause"
		log.Printf("vps: %s paused: no word from the control plane for %s", id, vpsFence)
	}
	if out, err := m.run(verb, vpsContainer(id)); err != nil && !pausedAlready(out, on) {
		return fmt.Errorf("%s", lastLines(out, 2))
	}
	if !on {
		log.Printf("vps: %s resumed: the control plane answers again", id)
	}
	return nil
}

// pausedAlready says whether the runtime refused to pause (on) or resume a
// container because it already is so: the fence keeper may pause it in the
// same second as the agent (vpsfence.go), and the page showed the VPS
// failed until it resumed (O-20 in the VPS move test of 2026-12-28).
func pausedAlready(out string, on bool) bool {
	low := strings.ToLower(out)
	if on {
		return strings.Contains(low, "already paused")
	}
	return strings.Contains(low, "is not paused")
}

// remove deletes a VPS for good: its container, its disk and photos, any
// older disk of it set aside, its network, its host key. Only for a VPS
// listed in vps_remove (rule 1). A container of it made by another machine
// on this computer (another agent, or an identity this one had before it
// joined again) is not this machine's to remove.
func (m *vpsManager) remove(id string) error {
	name := vpsContainer(id)
	if owner := m.containerMachine(name); owner != "" && owner != m.machine {
		log.Printf("vps: %s's container here was made by machine %s, not this one: it is left alone", id, owner)
	} else {
		m.run("unpause", name)
		if out, err := m.run("rm", "-f", "-v", "-t", "5", name); err != nil && !strings.Contains(strings.ToLower(out), "no such") {
			return fmt.Errorf("%s", lastLines(out, 3))
		}
	}
	if d, ok := m.disk(id); ok {
		if err := m.closeDisk(id, d); err != nil {
			return err
		}
		if err := m.unmountDisk(d.mnt); err != nil {
			return err
		}
		os.RemoveAll(d.dir)
		os.Remove(d.mnt)
	}
	for _, dir := range m.asideDirs(id) {
		os.RemoveAll(dir)
	}
	m.noteDeleted() // the room it took goes back to the machine's disk (vpstrim.go)
	m.run("network", "rm", vpsNetwork(id))
	os.RemoveAll(filepath.Join(m.dir, id))
	m.mu.Lock()
	delete(m.signers, id)
	delete(m.restarted, id)
	delete(m.copied, id)
	delete(m.copyErr, id)
	delete(m.drained, id)
	delete(m.systemdAsked, id)
	delete(m.startupDone, id)
	delete(m.failedUnits, id)
	delete(m.notes, id)
	delete(m.bridges, id) // its network is gone: the next reconcile writes the guardrails without it
	delete(m.pids, id)
	delete(m.setup, id)
	delete(m.sized, id)
	delete(m.copyNowDone, id)
	delete(m.grown, id)
	m.mu.Unlock()
	log.Printf("vps: %s removed, disk included", id)
	return nil
}

// reports says how each listed VPS is, from the last listing.
func (m *vpsManager) reports(specs []proto.VPSSpec, remove []string) []proto.VPSReport {
	gone := map[string]bool{}
	for _, id := range remove {
		gone[id] = !m.hasDisk(id)
	}
	listen := m.listenings(specs) // before taking the lock: it may ask the runtime
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.listed {
		return nil // nothing known yet: report nothing rather than something wrong
	}
	out := []proto.VPSReport{}
	for _, s := range specs {
		r := proto.VPSReport{ID: s.ID, Generation: s.Generation}
		box, ok := boxFor(m.have, s) // an older placement's container says nothing about this one
		switch busy := m.busy[s.ID]; {
		case busy == "creating":
			r.State, r.Doing = proto.VPSCreating, m.doing[s.ID] // a restore's progress
		case m.errs[s.ID] != "" && busy == "":
			r.State, r.Error = proto.VPSFailed, m.errs[s.ID]
		case !ok:
			r.State = proto.VPSCreating // about to be made (an older placement's container may be stopping first)
			if s.Power != proto.VPSOn || s.Drain {
				r.State = proto.VPSStopped // never made, and switched off (or moving away)
			}
		case box.State == "running" || box.State == "paused" || busy == "stopping" || busy == "restarting" || busy == "pausing":
			r.State = proto.VPSRunning
		default:
			r.State = proto.VPSStopped
		}
		if dm := m.drained[s.ID]; s.Drain && dm.gen == s.Generation && r.State == proto.VPSStopped {
			r.Drained, r.DrainedSeq = true, dm.seq
		}
		if fm, ok := m.failing[s.ID]; ok && fm.gen == s.Generation && (r.State == proto.VPSFailed || r.State == proto.VPSCreating) {
			r.FailingSince = fm.since.UnixMilli() // O-5 (noteTry)
		}
		// How it boots (decision 0035).
		if ok {
			r.Boot = box.Boot
		}
		if m.busy[s.ID] == proto.DoingSystemd {
			r.State, r.Doing = proto.VPSCreating, proto.DoingSystemd
		}
		r.FailedUnits, r.Note = m.failedUnits[s.ID], m.notes[s.ID]
		r.Setup, r.SetupExit = m.setup[s.ID].state, m.setup[s.ID].exit // decision 0037
		r.Listening = listen[s.ID]                                     // decision 0036
		m.netReport(s, &r)                                             // decision 0044
		if sg := m.signers[s.ID]; sg != nil {
			r.HostKey = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sg.PublicKey())))
		} else if sg, err := m.loadSigner(s.ID); err == nil {
			m.signers[s.ID] = sg
			r.HostKey = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sg.PublicKey())))
		}
		// How far behind the hub its disk is (decision 0022).
		if srv := m.servers[s.ID]; srv != nil {
			needCopy, lag, backlog, drain, throttled := srv.state()
			r.DiskMode, r.LagMS, r.BacklogBytes, r.UploadBps, r.Throttled = proto.DiskLog, lag.Milliseconds(), backlog, int64(drain), throttled
			if needCopy {
				r.DiskMode = proto.DiskPhotos
			}
		} else if ok && s.CopyKey != "" {
			r.DiskMode = proto.DiskPhotos
		}
		out = append(out, r)
	}
	for _, id := range remove {
		if _, ok := m.have[id]; !ok && m.busy[id] == "" && gone[id] {
			out = append(out, proto.VPSReport{ID: id, State: proto.VPSRemoved})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// runningBoxes are the VPS containers running here (from the last listing),
// by VPS id: their CPU and memory go into the machine's readings.
func (m *vpsManager) runningBoxes() map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]string{}
	for id, box := range m.have {
		if box.State == "running" {
			out[id] = box.Name
		}
	}
	return out
}

// running says whether a VPS's container runs right now (from the last listing).
func (m *vpsManager) running(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.have[id].State == "running" && m.busy[id] != "stopping"
}

// --- SSH host keys: one per VPS, so its fingerprint stays the same wherever
// it is reached from.

func (m *vpsManager) keyPath(id string) string {
	return filepath.Join(m.dir, id, "ssh_host_ed25519_key")
}

// hostKeySeed is a VPS's host key seed, from its copy key: HMAC-SHA256 with
// a label of its own, so it reveals nothing about the key packs are sealed
// with.
func hostKeySeed(copyKey []byte, id string) []byte {
	h := hmac.New(sha256.New, copyKey)
	h.Write([]byte("meshly-vps-ssh-host-key:" + id))
	return h.Sum(nil)
}

func (m *vpsManager) loadSigner(id string) (ssh.Signer, error) {
	b, err := os.ReadFile(m.keyPath(id))
	if err != nil {
		return nil, err
	}
	return ssh.ParsePrivateKey(b)
}

// signer is the VPS's host key, made the first time it is needed. A VPS with
// copies gets one made from its copy key, so every machine that keeps it
// (after a move too) has the same key and ssh doesn't warn that it changed;
// one without copies gets a random key.
func (m *vpsManager) signer(s proto.VPSSpec) (ssh.Signer, error) {
	id := s.ID
	m.mu.Lock()
	sg := m.signers[id]
	m.mu.Unlock()
	if sg != nil {
		return sg, nil
	}
	if sg, err := m.loadSigner(id); err == nil {
		m.mu.Lock()
		m.signers[id] = sg
		m.mu.Unlock()
		return sg, nil
	}
	var priv ed25519.PrivateKey
	if k, err := copyKey(s); err == nil {
		priv = ed25519.NewKeyFromSeed(hostKeySeed(k, id))
	} else if _, priv, err = ed25519.GenerateKey(rand.Reader); err != nil {
		return nil, err
	}
	block, err := ssh.MarshalPrivateKey(priv, "meshly vps "+id)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(m.keyPath(id)), 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(m.keyPath(id), pem.EncodeToMemory(block), 0o600); err != nil {
		return nil, err
	}
	sg, err = ssh.NewSignerFromKey(priv)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.signers[id] = sg
	m.mu.Unlock()
	return sg, nil
}

// --- the agent's side

// vpsFenced says the control plane hasn't answered for vpsFence: not this
// agent since its last sync, and before its first, not the agent before it
// either (its beat is this one's lease, vpsfence.go).
func (a *Agent) vpsFenced() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return vpsFencedAt(a.lastSyncOK, a.leaseFrom, a.startedAt, time.Now())
}

// retryMaxVPS is the longest wait between tries at the control plane (a
// sync, the tunnel) while this machine keeps VPSs; a minute otherwise. A
// VPS is paused while the control plane doesn't answer (vpsFence), and
// after a hard cut, where every try fails at once, the wait grew to a
// minute and more: a VPS stayed paused up to two minutes after the link
// was back (O-10 in the VPS move test of 2026-12-25).
const retryMaxVPS = 4 * time.Second

// retryMax is the longest wait between tries at the control plane: a wait
// is between it and twice it.
func (a *Agent) retryMax() time.Duration {
	if a.vps != nil && (a.vps.anyBoxes() || len(a.desiredVPS()) > 0) {
		return retryMaxVPS
	}
	return time.Minute
}

// desiredVPS is the VPSs this machine keeps, as last told.
func (a *Agent) desiredVPS() []proto.VPSSpec {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.desired.VPS
}

// vpsLoop keeps the VPSs in step: every 3 s, and at once when the desired
// state changes or a step finishes.
func (a *Agent) vpsLoop(ctx context.Context) {
	t := time.NewTicker(3 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.vpsKick:
		case <-t.C:
		}
		a.mu.Lock()
		specs := append([]proto.VPSSpec(nil), a.desired.VPS...)
		remove := append([]string(nil), a.desired.VPSRemove...)
		prefetch := append([]proto.VPSPrefetch(nil), a.desired.VPSPrefetch...)
		fresh := a.vpsFresh
		a.mu.Unlock()
		if !isDocker(a.cfg.RuntimeBin) {
			// Opened before any VPS comes: the control plane gives VPSs only to
			// machines whose host report says they have a store (and its room).
			// Builders (Docker) host none: VPSs need Podman.
			a.vps.ensureStore()
		}
		fenced := a.vpsFenced()
		a.vps.reconcile(specs, remove, fresh, a.paused.Load(), fenced)
		a.vps.noteFailPower(specs)
		if fresh {
			a.vps.prefetches(prefetch) // VPSs moving here, fetched ahead (decision 0054)
		}
		// The fence keeper, for when this agent is gone (vpsfence.go). While the
		// control plane doesn't answer, this agent pauses its VPSs itself.
		if !fenced && (len(specs) > 0 || a.vps.anyBoxes()) {
			a.ensureFenceKeeper()
		}
	}
}

// anyBoxes says whether the last listing found VPS containers here.
func (m *vpsManager) anyBoxes() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.have) > 0
}

// vpsReports is what the next sync says about this machine's VPSs.
func (a *Agent) vpsReports() []proto.VPSReport {
	if a.vps == nil {
		return nil
	}
	a.mu.Lock()
	specs, remove := a.desired.VPS, a.desired.VPSRemove
	a.mu.Unlock()
	return a.vps.reports(specs, remove)
}

// prefetchReports is what the next sync says about the VPSs moving here
// that are fetched ahead of their moves (decision 0054).
func (a *Agent) prefetchReports() []proto.VPSPrefetchReport {
	if a.vps == nil {
		return nil
	}
	return a.vps.prefetchReports()
}

// vpsSpec is a VPS this machine keeps, by id.
func (a *Agent) vpsSpec(id string) (proto.VPSSpec, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, s := range a.desired.VPS {
		if s.ID == id {
			return s, true
		}
	}
	return proto.VPSSpec{}, false
}

var errFenced = errors.New("another machine keeps this VPS now")

// errCopiesSealed: a VPS with copies came with no key to open them (O-15).
var errCopiesSealed = errors.New("its copies are sealed with a key the platform can't open now (was its SECRETS_KEY changed?)")

// sealedCopies says why VPS s, which has copies, can't be made again from
// them here: their key didn't come (the control plane couldn't open it: its
// SECRETS_KEY changed), or this machine can't reach them. Such a VPS waits,
// and what a restore of it had fetched stays. It was made blank from its
// image instead, with nothing to say so (O-15 in the VPS move test of
// 2026-12-28).
func (m *vpsManager) sealedCopies(s proto.VPSSpec) error {
	if s.CopySeq > 0 && (s.CopyKey == "" || m.hub == nil) {
		return fmt.Errorf("%w: it isn't made new over copy %d of it, and starts once the platform can open them again", errCopiesSealed, s.CopySeq)
	}
	return nil
}
