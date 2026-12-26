package agent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// orphanDisk gives VPS id a disk served through NBD whose server is gone, as
// an agent that stopped while it ran leaves it.
func orphanDisk(t *testing.T, m *vpsManager, id string, gen int64) vpsDisk {
	t.Helper()
	d := readyDisk(t, m, id)
	if err := saveDiskState(d, diskState{Mode: "nbd", BootID: "this boot", LogAfter: 41}); err != nil {
		t.Fatal(err)
	}
	if gen > 0 {
		saveDiskOwner(d, gen, m.machine)
	}
	return d
}

// After an agent restart, the disks it served are taken over before the
// runtime is asked anything: a listing stuck behind a container whose disk
// nobody serves held the takeover up until the kernel failed the disks'
// I/O (incident 2026-12-24). A VPS not listed yet (the agent forgot its
// desired state when it stopped) is taken over too, with what its disk says.
func TestOrphanDisksTakenOverFirst(t *testing.T) {
	f := newFakeRT(t)
	m := newTestVPSManager(t, f)
	m.useNBD = true
	listedDisk := orphanDisk(t, m, "v-1", 0)
	unlistedDisk := orphanDisk(t, m, "v-2", 3)
	stopped := readyDisk(t, m, "v-3") // stopped cleanly: unmounted, nothing to take over
	saveDiskState(stopped, diskState{Mode: "nbd", Clean: true})
	os.MkdirAll(filepath.Join(m.store.Dir, "v-4"+asideMark+"2-1"), 0o700) // set aside: never
	m.mounted = func(dir string) bool { return dir == listedDisk.mnt || dir == unlistedDisk.mnt }

	got := make(chan proto.VPSSpec, 4)
	release := make(chan struct{})
	m.takeOver = func(s proto.VPSSpec, d vpsDisk) error {
		got <- s
		<-release // still taking over while reconcile goes on: it stays "attaching"
		return nil
	}
	hang := filepath.Join(f.dir, "psHang")
	os.WriteFile(hang, nil, 0o644)
	spec := proto.VPSSpec{ID: "v-1", Name: "box", Power: proto.VPSOn, Generation: 1, LogSeq: 7}
	done := make(chan struct{})
	go func() {
		m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
		close(done)
	}()

	seen := map[string]proto.VPSSpec{}
	for len(seen) < 2 {
		select {
		case s := <-got:
			seen[s.ID] = s
		case <-time.After(5 * time.Second):
			t.Fatalf("the disks were not taken over while the runtime hung: %v", seen)
		}
	}
	if s := seen["v-1"]; s.LogSeq != 7 || s.Name != "box" {
		t.Fatalf("a listed VPS is taken over with its spec, got %+v", s)
	}
	if s := seen["v-2"]; s.Generation != 3 {
		t.Fatalf("a VPS not listed is taken over with its disk's placement, got %+v", s)
	}
	select {
	case <-done:
		t.Fatal("reconcile went on while the runtime hung")
	default:
	}
	os.Remove(hang)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("reconcile never finished")
	}
	if c := f.calls(); strings.Contains(c, "create ") || strings.Contains(c, "start ") {
		t.Fatalf("a VPS being taken over was touched:\n%s", c)
	}
	close(release)
	settle(t, m)
	select {
	case s := <-got:
		t.Fatalf("taken over: %+v", s)
	default:
	}

	// An agent that is stopping takes nothing over: it is letting the devices go.
	m.stopping.Store(true)
	m.reconcile(nil, nil, false, false, false)
	settle(t, m)
	select {
	case s := <-got:
		t.Fatalf("a stopping agent took over %s", s.ID)
	default:
	}
}

// The listing of VPS containers gives up after its time limit.
func TestRuntimeCallGivesUp(t *testing.T) {
	f := newFakeRT(t)
	m := newTestVPSManager(t, f)
	os.WriteFile(filepath.Join(f.dir, "psHang"), nil, 0o644)
	start := time.Now()
	_, err := m.runFor(300*time.Millisecond, "ps", "-a")
	if err == nil || !strings.Contains(err.Error(), "no answer in 300ms") {
		t.Fatalf("err = %v", err)
	}
	if took := time.Since(start); took > 4*time.Second {
		t.Fatalf("it took %s to give up", took)
	}
}

// A disk whose filesystem went read-only is mended: its VPS stopped, its
// image checked, its next server told the hub's copy lacks what e2fsck
// changed. Then the VPS starts as any stopped one does. One that goes
// read-only again isn't mended again at once.
func TestReadOnlyDiskMended(t *testing.T) {
	f := newFakeRT(t)
	m := newTestVPSManager(t, f)
	spec := proto.VPSSpec{ID: "v-1", Name: "box", Image: "docker.io/library/ubuntu:24.04", Tier: proto.VPSTierContainer,
		CPUMilli: 500, MemMB: 512, Power: proto.VPSOn, Generation: 1}
	d := readyDisk(t, m, "v-1")
	saveDiskState(d, diskState{Mode: "nbd", Clean: true, LogAfter: 41})
	f.has("m-1", map[string]string{"v-1": "running"})
	ro := true
	m.readOnly = func(dir string) bool { return dir == d.mnt && ro }
	var checked []string
	m.checkDisk = func(img string) (string, error) {
		checked = append(checked, img)
		ro = false
		return "disk.img: 11/65536 files", nil
	}

	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	if c := f.calls(); !strings.Contains(c, "stop -t 30 fyp-vps-v-1") {
		t.Fatalf("not stopped before mending:\n%s", c)
	}
	if len(checked) != 1 || checked[0] != d.img {
		t.Fatalf("checked %v", checked)
	}
	if st := loadDiskState(d); !st.Mended || st.LogAfter != 41 {
		t.Fatalf("disk state after mending: %+v", st)
	}
	m.mu.Lock()
	failed := m.errs["v-1"]
	m.mu.Unlock()
	if failed != "" {
		t.Fatalf("mended, and still failed: %s", failed)
	}

	// Stopped now: started again.
	f.has("m-1", map[string]string{"v-1": "exited"})
	f.clear()
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	if c := f.calls(); !strings.Contains(c, "start fyp-vps-v-1") {
		t.Fatalf("not started after mending:\n%s", c)
	}

	// Read-only again at once: not mended again before mendEvery.
	ro = true
	f.has("m-1", map[string]string{"v-1": "running"})
	f.clear()
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	if len(checked) != 1 || strings.Contains(f.calls(), "stop -t") {
		t.Fatalf("mended again at once: %v\n%s", checked, f.calls())
	}
}

// A disk e2fsck can't mend leaves its VPS failed, saying so.
func TestReadOnlyDiskNotMended(t *testing.T) {
	f := newFakeRT(t)
	m := newTestVPSManager(t, f)
	spec := proto.VPSSpec{ID: "v-1", Name: "box", Power: proto.VPSOn, Generation: 1}
	d := readyDisk(t, m, "v-1")
	f.has("m-1", map[string]string{"v-1": "running"})
	m.readOnly = func(dir string) bool { return dir == d.mnt }
	m.checkDisk = func(string) (string, error) { return "", errors.New("e2fsck: exit status 4: UNEXPECTED INCONSISTENCY") }

	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	m.mu.Lock()
	failed := m.errs["v-1"]
	m.mu.Unlock()
	if !strings.Contains(failed, "repairing its disk") || !strings.Contains(failed, "restore a copy") {
		t.Fatalf("errs = %q", failed)
	}
	if st := loadDiskState(d); st.Mended {
		t.Fatal("a disk that wasn't mended is marked mended")
	}
}
