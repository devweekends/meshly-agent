package agent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devweekends/meshly-agent/internal/microvm"
	"github.com/devweekends/meshly-control-plane/pkg/proto"
	"github.com/devweekends/meshly-control-plane/pkg/vpsdisk"
)

// volumeLab is a lab manager whose guest agent mounts volumes, with a store
// in a temporary folder.
func volumeLab(t *testing.T) *labManager {
	t.Helper()
	m := &labManager{sessions: map[string]*labSession{}, store: &vpsdisk.Store{Dir: t.TempDir()}, opened: true, key: "tools-1"}
	m.sandboxOnce.Do(func() { m.sandboxOK, m.sandboxVolOK = true, true })
	return m
}

// A sandbox's template has spare disks only where its guest agent mounts
// them; a template without them keeps its key.
func TestSpareDisksInTheTemplate(t *testing.T) {
	m := volumeLab(t)
	plain := proto.LabMachineSpec{Name: "sandbox", Image: "docker.io/library/python:3.12-slim", MemMB: 512, CPUs: 1, NIC: true}
	slots := plain
	slots.VolumeSlots = 2
	if got := m.prepared(slots); got.VolumeSlots != 2 {
		t.Fatalf("prepared: %d slots", got.VolumeSlots)
	}
	many := slots
	many.VolumeSlots = 9
	if got := m.prepared(many); got.VolumeSlots != proto.LabVolumeSlotsMax {
		t.Fatalf("at most %d spare disks, got %d", proto.LabVolumeSlotsMax, got.VolumeSlots)
	}
	if m.templateKey("snap", plain) == m.templateKey("snap", slots) {
		t.Fatal("spare disks didn't count in the snapshot's key")
	}
	if m.templateKey("disk", plain) != m.templateKey("disk", slots) {
		t.Fatal("spare disks counted in the disk's key: it has none")
	}
	if got := m.templateKey("snap", plain); got != (&labManager{key: "tools-1"}).templateKey("snap", plain) {
		t.Fatal("a template without spare disks changed its key")
	}
	old := &labManager{key: "tools-1"}
	old.sandboxOnce.Do(func() { old.sandboxOK = true }) // a guest agent from before volumes
	if got := old.prepared(slots); got.VolumeSlots != 0 {
		t.Fatalf("a guest agent that can't mount volumes got %d spare disks", got.VolumeSlots)
	}
	vm := slots
	vm.VM = true
	if got := m.prepared(vm); got.VolumeSlots != 0 {
		t.Fatal("a vm: true machine got spare disks")
	}
}

// Not jailed, a sandbox's machine links to its volume, and has an empty
// spare disk of its own in each other slot.
func TestSlotFiles(t *testing.T) {
	m := volumeLab(t)
	os.MkdirAll(m.volumesDir(), 0o700)
	vol := m.volumeFile("sv_data")
	os.WriteFile(vol, []byte("ext4"), 0o600)
	run := t.TempDir()
	s := &labSession{spec: proto.LabSpec{ID: "sbx_a"}}
	vols := []proto.LabVolume{{ID: "sv_data", Slot: 2, Path: "/data", SizeMB: 1024}}
	os.WriteFile(filepath.Join(run, "vol1.img"), []byte("another sandbox's"), 0o600) // a leftover goes
	if err := m.slotFiles(s, microvm.Config{Dir: run}, 0, 2, vols); err != nil {
		t.Fatal(err)
	}
	st, err := os.Lstat(filepath.Join(run, "vol1.img"))
	if err != nil || !st.Mode().IsRegular() || st.Size() != volumeSpareMB<<20 {
		t.Fatalf("the empty spare disk: %v %v", st, err)
	}
	if b, _ := os.ReadFile(filepath.Join(run, "vol1.img")); strings.Contains(string(b), "another") {
		t.Fatal("a spare disk kept what was in another's")
	}
	if to, err := os.Readlink(filepath.Join(run, "vol2.img")); err != nil || to != vol {
		t.Fatalf("the volume's link: %q %v", to, err)
	}
	if s.slots != 2 {
		t.Fatalf("slots %d", s.slots)
	}
}

// One session at a time has a volume: another waits for it to let it go.
func TestTakeVolumesWaitsForTheOtherSession(t *testing.T) {
	m := volumeLab(t)
	vols := []proto.LabVolume{{ID: "sv_data", Slot: 1, Path: "/data", SizeMB: 1024}}
	if err := m.takeVolumes(context.Background(), "sbx_old", vols); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(300 * time.Millisecond)
		m.mu.Lock()
		m.releaseVolumes(&labSession{spec: proto.LabSpec{ID: "sbx_old"}})
		m.mu.Unlock()
	}()
	start := time.Now()
	if err := m.takeVolumes(context.Background(), "sbx_new", vols); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < 250*time.Millisecond || m.volBusy["sv_data"] != "sbx_new" {
		t.Fatalf("took it from a session that had it: %v", m.volBusy)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := m.takeVolumes(ctx, "sbx_third", vols); err == nil {
		t.Fatal("a third session took a volume another has")
	}
}

// A volume that isn't new must be on the machine; the checks a sandbox's
// volumes go through before it starts.
func TestSessionVolumesChecks(t *testing.T) {
	m := volumeLab(t)
	machine := proto.LabMachineSpec{Name: "sandbox", VolumeSlots: 2}
	try := func(vols ...proto.LabVolume) error {
		s := &labSession{spec: proto.LabSpec{ID: "sbx_a", Volumes: vols}}
		_, err := m.sessionVolumes(context.Background(), s, machine)
		m.mu.Lock()
		m.releaseVolumes(s)
		m.mu.Unlock()
		return err
	}
	if err := try(proto.LabVolume{ID: "sv_gone", Slot: 1, Path: "/data", SizeMB: 1024}); err == nil || !strings.Contains(err.Error(), "gone from this machine") {
		t.Fatalf("a volume whose file isn't here: %v", err)
	}
	for _, bad := range []proto.LabVolume{
		{ID: "../etc", Slot: 1, Path: "/data", SizeMB: 1},
		{ID: "sv_a", Slot: 3, Path: "/data", SizeMB: 1},
		{ID: "sv_a", Slot: 0, Path: "/data", SizeMB: 1},
		{ID: "sv_a", Slot: 1, Path: "/data"},
	} {
		if err := try(bad); err == nil || !strings.Contains(err.Error(), "not as this machine takes them") {
			t.Errorf("%+v: %v", bad, err)
		}
	}
	if err := try(proto.LabVolume{ID: "sv_a", Slot: 1, SizeMB: 1}, proto.LabVolume{ID: "sv_b", Slot: 1, SizeMB: 1}); err == nil {
		t.Error("two volumes in one slot")
	}
	machine.VolumeSlots = 0
	if err := try(proto.LabVolume{ID: "sv_a", Slot: 1, Path: "/data", SizeMB: 1}); err == nil || !strings.Contains(err.Error(), "need an update") {
		t.Fatalf("a machine without spare disks: %v", err)
	}
	if vols, err := m.sessionVolumes(context.Background(), &labSession{spec: proto.LabSpec{ID: "sbx_b"}}, machine); vols != nil || err != nil {
		t.Fatalf("no volumes: %v %v", vols, err)
	}
}

// A deleted volume's file goes, unless a session here has it; nothing else
// in the folder is touched.
func TestRemoveVolumes(t *testing.T) {
	m := volumeLab(t)
	os.MkdirAll(m.volumesDir(), 0o700)
	for _, id := range []string{"sv_a", "sv_b", "sv_c", "sv_d"} {
		os.WriteFile(m.volumeFile(id), []byte("x"), 0o600)
	}
	m.sessions["sbx_1"] = &labSession{spec: proto.LabSpec{ID: "sbx_1", Volumes: []proto.LabVolume{{ID: "sv_b", Slot: 1}}}}
	m.volBusy = map[string]string{"sv_c": "sbx_gone"} // a dropped session still letting it go
	m.dropVolumes([]string{"sv_a", "sv_b", "sv_c", "../sv_d", "sv_missing"})
	for id, want := range map[string]bool{"sv_a": false, "sv_b": true, "sv_c": true, "sv_d": true} {
		if _, err := os.Stat(m.volumeFile(id)); (err == nil) != want {
			t.Errorf("%s kept: %v, want %v", id, err == nil, want)
		}
	}
}

// Volumes are people's own: their files don't count as the templates'.
func TestVolumesUsedMB(t *testing.T) {
	m := volumeLab(t)
	os.MkdirAll(m.volumesDir(), 0o700)
	os.WriteFile(m.volumeFile("sv_a"), make([]byte, 3<<20), 0o600)
	if used := m.volumesUsedMB(); used < 2 || used > 4 {
		t.Fatalf("used %d MB", used)
	}
	if used := m.storeUsedMB(); used != 0 {
		t.Fatalf("the templates' store counted a volume: %d MB", used)
	}
}

// Decision 0067: cut off from the control plane past the fence, a machine
// stops the sandboxes that start again elsewhere, and only those; a
// volume's copies go on its own paths, sealed for it alone.
func TestRestartFence(t *testing.T) {
	want := []proto.LabSpec{{ID: "sbx_a", Restart: true}, {ID: "sbx_b"}, {ID: "lab_c"}}
	now := time.Now()
	if got := restartFenced(slices.Clone(want), now.Add(-time.Minute).UnixMilli(), now); len(got) != 3 {
		t.Fatalf("a minute without an answer: %v", got)
	}
	if got := restartFenced(slices.Clone(want), 0, now); len(got) != 3 {
		t.Fatalf("no answer yet since it started: %v", got)
	}
	got := restartFenced(slices.Clone(want), now.Add(-proto.SandboxRestartFence-time.Second).UnixMilli(), now)
	if len(got) != 2 || got[0].ID != "sbx_b" || got[1].ID != "lab_c" {
		t.Fatalf("past the fence: %v", got)
	}
	if p, c, m := copyPaths("sv_abc"); p != proto.VolumePackPath || c != proto.VolumeCopiesPath || m != proto.VolumeCopyPath {
		t.Fatal("a volume's copies on the VPS paths")
	}
	if p, _, _ := copyPaths("v-1234abcd"); p != proto.VPSPackPath {
		t.Fatal("a VPS's copies on the volumes' paths")
	}
	if packAAD("sv_abc") == packAAD("v-abc") || !strings.HasPrefix(packAAD("sv_abc"), "meshly-volume:") || packAAD("v-1") != "meshly-vps:v-1" {
		t.Fatal("packs aren't bound to what they are of")
	}
}

// A machine whose lab machines run in Cloud Hypervisor (PVM) offers no
// volumes: their spare disks and the swap at restore are Firecracker's.
func TestNoVolumesUnderCloudHypervisor(t *testing.T) {
	m := &labManager{vmm: microvm.CloudHypervisor}
	m.sandboxOnce.Do(func() { m.sandboxOK, m.sandboxVolOK = true, true })
	if m.canSandboxVolumes() {
		t.Fatal("a Cloud Hypervisor machine offers volumes")
	}
	m.vmm = microvm.Firecracker
	if !m.canSandboxVolumes() {
		t.Fatal("a Firecracker machine with the mount op offers none")
	}
}
