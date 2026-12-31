package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// hasGen puts one VPS container in what `ps` lists, made for placement gen.
func (f *fakeRT) hasGen(machine, id, state string, gen int64) {
	b, _ := json.Marshal([]map[string]any{{"Names": []string{vpsContainer(id)}, "State": state,
		"Labels": map[string]string{vpsLabel: id, vpsMachineLabel: machine, vpsGenLabel: fmt.Sprint(gen)}}})
	os.WriteFile(filepath.Join(f.dir, "ps.json"), b, 0o644)
}

// ownedDisk gives VPS id a made disk belonging to placement gen, whose
// newest copy (copy.json) is seq.
func ownedDisk(t *testing.T, m *vpsManager, id string, gen, seq int64) vpsDisk {
	t.Helper()
	d := readyDisk(t, m, id)
	if err := saveDiskOwner(d, gen, "m-1"); err != nil {
		t.Fatal(err)
	}
	if seq > 0 {
		saveCopyState(d.state, copyState{Generation: gen, Seq: seq})
	}
	return d
}

// Decision 0023: what a disk found for a VPS is, by the placement it
// belongs to. Only the newest one (AdoptGen) is ever taken for another
// placement's; one of unknown placement only when nothing is copied.
func TestVPSDiskVerdict(t *testing.T) {
	m := newTestVPSManager(t, newFakeRT(t))
	spec := proto.VPSSpec{ID: "v-1", Generation: 3, CopySeq: 5, AdoptGen: 1}
	d, _ := m.disk("v-1")
	if v, _ := diskVerdict(spec, d); v != diskNone {
		t.Fatalf("no disk: %s", v)
	}
	readyDisk(t, m, "v-1")
	for _, c := range []struct {
		what      string
		owner     int64 // owner.json; 0: none
		copyGen   int64 // copy.json; 0: none
		spec      proto.VPSSpec
		want      string
		sendsFrom bool // copies and batches may go from it
	}{
		{"its own", 3, 3, spec, diskOwn, true},
		{"the newest, an older placement's", 1, 1, spec, diskAdopt, false},
		{"older than the copies", 2, 2, spec, diskOld, false},
		{"older, nothing newer said", 1, 1, proto.VPSSpec{ID: "v-1", Generation: 3, CopySeq: 5}, diskOld, false},
		{"made before owner.json, its own", 0, 3, spec, diskOwn, true},
		{"made before owner.json, the newest", 0, 1, spec, diskAdopt, false},
		{"unknown, copies exist", 0, 0, spec, diskOld, false},
		{"unknown, nothing copied", 0, 0, proto.VPSSpec{ID: "v-1", Generation: 3}, diskOwn, true},
		{"an older placement's, nothing copied", 1, 0, proto.VPSSpec{ID: "v-1", Generation: 3}, diskOwn, false},
		{"a newer placement's than the spec", 4, 4, spec, diskOld, false},
	} {
		os.Remove(d.ownerFile())
		os.Remove(d.state)
		if c.owner > 0 {
			saveDiskOwner(d, c.owner, "m-1")
		}
		if c.copyGen > 0 {
			saveCopyState(d.state, copyState{Generation: c.copyGen, Seq: 5})
		}
		if v, _ := diskVerdict(c.spec, d); v != c.want {
			t.Errorf("%s: %s, want %s", c.what, v, c.want)
		}
		if got := diskFor(c.spec, d); got != c.sendsFrom {
			t.Errorf("%s: copies go from it %v, want %v", c.what, got, c.sendsFrom)
		}
	}
}

// A VPS comes back to a machine that keeps an older container and disk of
// it. A container still going is stopped first and never resumed; then its
// container goes (the name is free), and the disk is continued from when it
// is the newest, set aside when it is older. Nothing is ever copied from an
// older disk.
func TestVPSManagerOlderDisks(t *testing.T) {
	t.Run("the newest: continued", func(t *testing.T) {
		f := newFakeRT(t)
		m := newTestVPSManager(t, f)
		d := ownedDisk(t, m, "v-1", 1, 4)
		spec := proto.VPSSpec{ID: "v-1", Name: "box", Image: "docker.io/library/ubuntu:24.04", CPUMilli: 500, MemMB: 512,
			Power: proto.VPSOn, Generation: 3, CopySeq: 4, AdoptGen: 1}
		f.hasGen("m-1", "v-1", "running", 1)
		m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
		settle(t, m)
		if r, _ := reportOf(m.reports([]proto.VPSSpec{spec}, nil), "v-1"); r.State != proto.VPSCreating {
			t.Fatalf("an older placement's container reported for this one: %+v", r)
		}
		if c := f.calls(); !strings.Contains(c, "stop -t 30 fyp-vps-v-1") || strings.Contains(c, "start fyp-vps-v-1") ||
			strings.Contains(c, "create --name") {
			t.Fatalf("the older container, still going:\n%s", c)
		}
		f.hasGen("m-1", "v-1", "exited", 1)
		f.clear()
		m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
		settle(t, m)
		c := f.calls()
		rm, create := strings.Index(c, "rm -f -i -t 5 fyp-vps-v-1"), strings.Index(c, "create --name fyp-vps-v-1")
		if rm < 0 || create < rm || !strings.Contains(c, "--label fyp.vpsgen=3") || !strings.Contains(c, "start fyp-vps-v-1") {
			t.Fatalf("continuing:\n%s", c)
		}
		if gen, _ := diskGeneration(d); gen != 3 || !exists(d.img) || len(m.asideDirs("v-1")) != 0 {
			t.Fatalf("its disk: placement %d, image %v, set aside %v", gen, exists(d.img), m.asideDirs("v-1"))
		}
		if st, _ := loadCopyState(d.state); st.Generation != 3 || st.Seq != 4 {
			t.Fatalf("its copies don't go on from copy 4: %+v", st)
		}
	})

	t.Run("older: set aside", func(t *testing.T) {
		f := newFakeRT(t)
		m := newTestVPSManager(t, f)
		// Its copies open here (one whose copies don't is never set aside:
		// TestVPSWithSealedCopiesIsNotMadeBlank), and the hub then says
		// another machine has it: nothing is restored over anything.
		m.hub = fencedHub(t)
		d := ownedDisk(t, m, "v-1", 1, 4)
		os.WriteFile(filepath.Join(d.dir, "marker"), []byte("laptop-1 wrote this"), 0o600)
		spec := proto.VPSSpec{ID: "v-1", Name: "box", Image: "docker.io/library/ubuntu:24.04", CPUMilli: 500, MemMB: 512, DiskMB: 64,
			Power: proto.VPSOn, Generation: 3, CopySeq: 6, AdoptGen: 2, CopyKey: testCopyKey}
		// Nothing goes to the hub from it, while it is still in the way.
		if err := m.takeCopy(context.Background(), spec, d); !errors.Is(err, errNotOwnDisk) {
			t.Fatalf("a copy from an older disk: %v", err)
		}
		m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
		settle(t, m)
		aside := m.asideDirs("v-1")
		if len(aside) != 1 || !strings.Contains(filepath.Base(aside[0]), "v-1.old-g1-") {
			t.Fatalf("set aside: %v", aside)
		}
		if b, err := os.ReadFile(filepath.Join(aside[0], "marker")); err != nil || string(b) != "laptop-1 wrote this" {
			t.Fatalf("the set-aside disk lost its files: %v %q", err, b)
		}
		if b, _ := os.ReadFile(filepath.Join(aside[0], "aside.txt")); !strings.Contains(string(b), "newer copy") {
			t.Fatalf("why it was set aside: %q", b)
		}
		if _, err := os.Stat(filepath.Join(d.dir, "marker")); err == nil {
			t.Fatal("the new disk was made on top of the older one")
		}
		// Swept once its day is up; a newer one stays.
		newer := filepath.Join(filepath.Dir(aside[0]), fmt.Sprintf("v-1%s2-%d", asideMark, time.Now().Unix()))
		os.MkdirAll(newer, 0o700)
		m.sweepAside(time.Now().Add(setAsideKeep - time.Minute))
		if len(m.asideDirs("v-1")) != 2 {
			t.Fatalf("swept before its time: %v", m.asideDirs("v-1"))
		}
		m.sweepAside(time.Now().Add(setAsideKeep + time.Minute))
		if left := m.asideDirs(""); len(left) != 0 {
			t.Fatalf("not swept after %s: %v", setAsideKeep, left)
		}
	})

	t.Run("a container under an old identity", func(t *testing.T) {
		// This computer joined again as a new machine: the old container isn't
		// listed (another machine label) but holds the name.
		f := newFakeRT(t)
		m := newTestVPSManager(t, f)
		ownedDisk(t, m, "v-1", 3, 4)
		spec := proto.VPSSpec{ID: "v-1", Name: "box", Image: "docker.io/library/ubuntu:24.04", CPUMilli: 500, MemMB: 512,
			Power: proto.VPSOn, Generation: 3, CopySeq: 4, AdoptGen: 3}
		m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
		settle(t, m)
		c := f.calls()
		if rm, create := strings.Index(c, "rm -f -i -t 5 fyp-vps-v-1"), strings.Index(c, "create --name fyp-vps-v-1"); rm < 0 || create < rm {
			t.Fatalf("the name isn't freed first:\n%s", c)
		}
	})
}

// An older disk kept here never grows, so the room reported for new disks
// keeps none for it to grow into (only the disks of VPSs running here do);
// when the store runs short, set-aside disks go before their day is up, and
// a leftover (maybe the newest disk of its VPS) is never touched.
func TestVPSOldDisksMakeRoom(t *testing.T) {
	f := newFakeRT(t)
	m := newTestVPSManager(t, f)
	st := m.store
	disk := func(name string) string {
		dir := filepath.Join(st.Dir, name)
		os.MkdirAll(dir, 0o700)
		fh, _ := os.Create(filepath.Join(dir, "disk.img"))
		fh.Truncate(256 << 20) // sparse: it may grow into 256 MB
		fh.Close()
		return dir
	}
	disk("v-run")
	left := disk("v-left")
	old1 := disk(fmt.Sprintf("v-x%s1-%d", asideMark, time.Now().Add(-2*time.Hour).Unix()))
	old2 := disk(fmt.Sprintf("v-x%s2-%d", asideMark, time.Now().Add(-time.Hour).Unix()))

	// Until the control plane has said what runs here, every disk may grow.
	_, before, _ := m.hostInfo()
	m.reconcile([]proto.VPSSpec{{ID: "v-run", Name: "run", Power: proto.VPSOff, Generation: 1}}, nil, true, false, false)
	settle(t, m)
	_, after, _ := m.hostInfo()
	if d := after - before; d < 200 || d > 312 {
		t.Fatalf("room %d MB, then %d MB: the leftover's 256 MB should come back", before, after)
	}

	m.reclaim(1) // room enough: nothing goes
	if !exists(old1) || !exists(old2) {
		t.Fatal("set-aside disks went with room to spare")
	}
	m.reclaim(st.FreeMB() + 1<<20) // never enough: every set-aside disk goes, oldest first
	if exists(old1) || exists(old2) || !exists(left) || !exists(filepath.Join(st.Dir, "v-run")) {
		t.Fatalf("short of room: set aside %v %v (want gone), leftover %v, running %v (want kept)",
			exists(old1), exists(old2), exists(left), exists(filepath.Join(st.Dir, "v-run")))
	}
}

// A planned move (decision 0024): a VPS whose spec says Drain is stopped and
// kept so, its last copy is tried (and tried again only after a while), and
// once drained its report says so; with Drain gone, it starts again.
func TestVPSManagerDrains(t *testing.T) {
	f := newFakeRT(t)
	m := newTestVPSManager(t, f)
	ownedDisk(t, m, "v-1", 1, 3)
	spec := proto.VPSSpec{ID: "v-1", Name: "box", Image: "docker.io/library/ubuntu:24.04", CPUMilli: 500, MemMB: 512,
		Power: proto.VPSOn, Generation: 1, CopySeq: 3, Drain: true}
	f.hasGen("m-1", "v-1", "running", 1)
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	if c := f.calls(); !strings.Contains(c, "stop -t 30 fyp-vps-v-1") {
		t.Fatalf("not stopped for its move:\n%s", c)
	}
	f.hasGen("m-1", "v-1", "exited", 1)
	f.clear()
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	m.noteFailPower([]proto.VPSSpec{spec})
	if !strings.Contains(m.errs["v-1"], "draining") || strings.Contains(f.calls(), "start fyp-vps-v-1") {
		t.Fatalf("no hub here: its last copy should fail, and it should stay stopped: %q\n%s", m.errs["v-1"], f.calls())
	}
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false) // not tried again at once
	settle(t, m)
	if m.busy["v-1"] != "" || strings.Contains(f.calls(), "start fyp-vps-v-1") {
		t.Fatal("tried again at once, or started")
	}
	m.mu.Lock()
	delete(m.errs, "v-1")
	m.drained["v-1"] = drainMark{gen: 1, seq: 4}
	m.mu.Unlock()
	if r, _ := reportOf(m.reports([]proto.VPSSpec{spec}, nil), "v-1"); r.State != proto.VPSStopped || !r.Drained || r.DrainedSeq != 4 {
		t.Fatalf("drained report: %+v", r)
	}
	// The move is cancelled: it starts again.
	spec.Drain = false
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	if r, _ := reportOf(m.reports([]proto.VPSSpec{spec}, nil), "v-1"); r.Drained || !strings.Contains(f.calls(), "start fyp-vps-v-1") {
		t.Fatalf("cancelled: %+v\n%s", r, f.calls())
	}
}

// vps_remove never takes a VPS that is listed to run here, and remove leaves
// a container another machine on this computer made; set-aside disks of a
// removed VPS go with it.
func TestVPSRemoveIsCareful(t *testing.T) {
	f := newFakeRT(t)
	m := newTestVPSManager(t, f)
	d := ownedDisk(t, m, "v-1", 3, 0)
	spec := proto.VPSSpec{ID: "v-1", Name: "box", Image: "docker.io/library/ubuntu:24.04", CPUMilli: 500, MemMB: 512,
		Power: proto.VPSOn, Generation: 3}
	f.hasGen("m-1", "v-1", "running", 3)
	m.reconcile([]proto.VPSSpec{spec}, []string{"v-1"}, true, false, false)
	settle(t, m)
	if c := f.calls(); strings.Contains(c, "rm -f -v") || !exists(d.img) {
		t.Fatalf("a VPS listed to run here was removed:\n%s", c)
	}

	os.WriteFile(filepath.Join(f.dir, "inspect"), []byte("m-other\n"), 0o644)
	aside := d.dir + asideMark + "1-1"
	os.MkdirAll(aside, 0o700)
	f.clear()
	if err := m.remove("v-1"); err != nil {
		t.Fatal(err)
	}
	if c := f.calls(); strings.Contains(c, "rm -f -v") {
		t.Fatalf("another machine's container was removed:\n%s", c)
	}
	if exists(d.dir) || exists(aside) {
		t.Fatal("its disks outlived it")
	}
}
