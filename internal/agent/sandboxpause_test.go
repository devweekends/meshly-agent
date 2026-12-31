package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/devweekends/meshly-agent/internal/microvm"
	"github.com/devweekends/meshly-control-plane/pkg/proto"
	"github.com/devweekends/meshly-control-plane/pkg/vpsdisk"
)

// A paused folder's meta is written whole and read back, and names only
// files in its folder.
func TestPausedMeta(t *testing.T) {
	dir := t.TempDir()
	if _, ok := readPausedMeta(dir); ok {
		t.Fatal("a folder without a meta has one")
	}
	meta := pausedMeta{Key: "k1", Snap: "p1.snap", Mem: "p1.mem", At: 42}
	if err := writePausedMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	if got, ok := readPausedMeta(dir); !ok || got != meta {
		t.Fatalf("read back: %+v %v", got, ok)
	}
	for _, bad := range []pausedMeta{{Snap: "../x.snap", Mem: "p.mem"}, {Snap: "p.snap"}, {Mem: "p.mem"}, {Snap: "..", Mem: "p.mem"}, {Snap: "p.snap", Mem: "."}} {
		writePausedMeta(dir, bad)
		if _, ok := readPausedMeta(dir); ok {
			t.Fatalf("a meta naming %+v is read", bad)
		}
	}
	// A disk kept alone (no memory, or memory already used) reads.
	if err := writePausedMeta(dir, pausedMeta{Key: "k1"}); err != nil {
		t.Fatal(err)
	}
	if got, ok := readPausedMeta(dir); !ok || got.Key != "k1" {
		t.Fatalf("a meta with no memory: %+v %v", got, ok)
	}
	if _, err := os.Stat(filepath.Join(dir, pausedMetaName+".new")); err == nil {
		t.Fatal("the meta written aside stays")
	}
}

// pausedLab is a lab manager with a store in a test folder, open, and a
// paused sandbox's folder in it when disk is true.
func pausedLab(t *testing.T, id string, disk bool) (*labManager, string) {
	t.Helper()
	m := &labManager{sessions: map[string]*labSession{}, store: &vpsdisk.Store{Dir: t.TempDir()}, opened: true, key: "tools-1"}
	dir := m.pausedDir(id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if disk {
		os.WriteFile(filepath.Join(dir, microvm.DiskName), []byte("disk"), 0o600)
		os.WriteFile(filepath.Join(dir, "p1.snap"), []byte("state"), 0o600)
		os.WriteFile(filepath.Join(dir, "p1.mem"), make([]byte, 2<<20), 0o600)
		os.WriteFile(filepath.Join(dir, "p0.mem"), []byte("a save that didn't finish"), 0o600)
		if err := writePausedMeta(dir, pausedMeta{Key: "tools-1", Snap: "p1.snap", Mem: "p1.mem"}); err != nil {
			t.Fatal(err)
		}
	}
	return m, dir
}

func sandboxSpec(id string, power string, paused bool) proto.LabSpec {
	return proto.LabSpec{ID: id, Generation: 1, Power: power, Sandbox: true, Paused: paused,
		Machines: []proto.LabMachineSpec{{Name: "sandbox", Main: true, Image: "docker.io/library/python:3.12-slim", MemMB: 512, CPUs: 1, NIC: true}}}
}

// After the agent restarts, the control plane lists a paused sandbox again:
// it is found in its folder (what a save that didn't finish left goes), and
// reported paused with what its memory takes.
func TestFindPausedAfterRestart(t *testing.T) {
	m, dir := pausedLab(t, "sbx_a", true)
	m.reconcile(context.Background(), []proto.LabSpec{sandboxSpec("sbx_a", proto.VPSOff, true)}, true)
	s := m.sessions["sbx_a"]
	if s == nil || s.paused != dir || s.disks["sandbox"] != filepath.Join(dir, microvm.DiskName) {
		t.Fatalf("the paused sandbox: %+v", s)
	}
	if s.report.State != proto.LabStopped || s.report.PausedMB < 2 {
		t.Fatalf("its report: %+v", s.report)
	}
	if _, err := os.Stat(filepath.Join(dir, "p0.mem")); err == nil {
		t.Fatal("what a save that didn't finish left stays")
	}
	for _, f := range []string{"p1.snap", "p1.mem", microvm.DiskName, pausedMetaName} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Fatalf("%s went: %v", f, err)
		}
	}
}

// A paused sandbox whose folder is gone fails, and never starts afresh from
// its template.
func TestPausedSandboxWithoutItsFolder(t *testing.T) {
	m, _ := pausedLab(t, "sbx_other", false)
	m.reconcile(context.Background(), []proto.LabSpec{sandboxSpec("sbx_b", proto.VPSOn, true)}, true)
	s := m.sessions["sbx_b"]
	if s == nil || s.report.State != proto.LabFailed || s.busy {
		t.Fatalf("a paused sandbox without its folder: %+v", s)
	}
}

// While the owner doesn't share the machine, paused folders stay; once they
// share it again, the folders the control plane no longer lists go.
func TestPausedFoldersWhileNotSharing(t *testing.T) {
	m, dir := pausedLab(t, "sbx_c", true)
	m.reconcile(context.Background(), []proto.LabSpec{sandboxSpec("sbx_c", proto.VPSOff, true)}, true)
	m.reconcile(context.Background(), nil, false) // the owner paused sharing
	if len(m.sessions) != 0 {
		t.Fatal("sessions stay while the owner doesn't share")
	}
	if _, err := os.Stat(filepath.Join(dir, microvm.DiskName)); err != nil {
		t.Fatalf("the paused folder went while the owner didn't share: %v", err)
	}
	m.reconcile(context.Background(), []proto.LabSpec{sandboxSpec("sbx_c", proto.VPSOff, true)}, true) // sharing again
	if s := m.sessions["sbx_c"]; s == nil || s.report.State != proto.LabStopped {
		t.Fatalf("the paused sandbox after sharing again: %+v", s)
	}
	m.reconcile(context.Background(), nil, true) // the control plane ended it
	if _, err := os.Stat(dir); err == nil {
		t.Fatal("an ended sandbox's folder stays")
	}
	// A folder nobody claims (an agent that was away when it ended) goes too.
	os.MkdirAll(m.pausedDir("sbx_gone"), 0o700)
	m.reconcile(context.Background(), nil, true)
	if _, err := os.Stat(m.pausedDir("sbx_gone")); err == nil {
		t.Fatal("an unclaimed folder stays")
	}
}

// A paused folder older than any paused sandbox is kept goes as the store opens.
func TestRemoveOldPaused(t *testing.T) {
	m, dir := pausedLab(t, "sbx_old", true)
	young := filepath.Join(m.pausedRoot(), "sbx_young")
	os.MkdirAll(young, 0o700)
	writePausedMeta(young, pausedMeta{Key: "tools-1"})
	old := time.Now().Add(-sandboxPausedDirKeep - time.Hour)
	os.Chtimes(filepath.Join(dir, pausedMetaName), old, old)
	m.removeOldPaused()
	if _, err := os.Stat(dir); err == nil {
		t.Fatal("an old paused folder stays")
	}
	if _, err := os.Stat(young); err != nil {
		t.Fatalf("a young paused folder went: %v", err)
	}
}

// Taking a used snapshot away leaves the disk and a meta without it.
func TestForgetMemory(t *testing.T) {
	_, dir := pausedLab(t, "sbx_d", true)
	meta, _ := readPausedMeta(dir)
	forgetMemory(dir, meta)
	got, ok := readPausedMeta(dir)
	if !ok || got.Snap != "" || got.Key != "tools-1" {
		t.Fatalf("the meta after: %+v %v", got, ok)
	}
	for _, f := range []string{"p1.snap", "p1.mem"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			t.Fatalf("%s stays", f)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, microvm.DiskName)); err != nil {
		t.Fatal("the disk went")
	}
	if pausedMB(dir, got) != 0 {
		t.Fatal("a folder without memory takes memory")
	}
}
