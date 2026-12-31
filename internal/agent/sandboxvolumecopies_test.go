//go:build linux

package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
	"github.com/devweekends/meshly-control-plane/pkg/vpsdisk"
)

// copyLab is a lab manager whose store is vm's (a real one, which clones
// files), and whose volumes' copies go through vm's hub.
func copyLab(t *testing.T, vm *vpsManager) *labManager {
	t.Helper()
	m := &labManager{sessions: map[string]*labSession{}, store: vm.ensureStore(), opened: true, copier: vm, copyKick: make(chan struct{}, 1)}
	m.sandboxOnce.Do(func() { m.sandboxOK, m.sandboxVolOK = true, true })
	return m
}

// Decision 0067 on real disks: a volume's copies go from the machine that
// keeps it, what changed only, nothing while it doesn't change, on the
// volumes' paths; another machine makes it from them, as it was, and its
// copies go on from that copy; the old machine's copies are refused.
func TestVolumeCopiesAndRestore(t *testing.T) {
	reserve := labStoreReserveMB
	labStoreReserveMB = 0 // a test store is small
	defer func() { labStoreReserveMB = reserve }()
	hub, client := newFakeHub(t)
	m1 := copyLab(t, realStoreManager(t, client))
	if !m1.canSandboxCopies() {
		t.Fatal("a store that clones files can't copy volumes")
	}
	ctx := context.Background()
	key := make([]byte, 32)
	rand.Read(key)
	id := "sv_test0volume0copies"
	vc := proto.VolumeCopy{ID: id, Generation: 1, CopyKey: base64.StdEncoding.EncodeToString(key), SizeMB: hub.diskMB}
	os.MkdirAll(m1.volumesDir(), 0o700)
	if err := vpsdisk.CreateImage(m1.volumeFile(id), vc.SizeMB); err != nil {
		t.Fatal(err)
	}
	// write puts a file on the volume, as a sandbox would, and lets it go.
	write := func(m *labManager, name string, b []byte) {
		t.Helper()
		mnt := t.TempDir()
		if err := vpsdisk.MountImage(m.volumeFile(id), mnt); err != nil {
			t.Fatal(err)
		}
		defer vpsdisk.Unmount(mnt)
		if err := os.WriteFile(filepath.Join(mnt, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	read := func(m *labManager, name string) []byte {
		t.Helper()
		mnt := t.TempDir()
		if err := vpsdisk.MountImage(m.volumeFile(id), mnt); err != nil {
			t.Fatal(err)
		}
		defer vpsdisk.Unmount(mnt)
		b, _ := os.ReadFile(filepath.Join(mnt, name))
		return b
	}
	big, more := make([]byte, 3<<20), make([]byte, 1<<20)
	rand.Read(big)
	rand.Read(more)
	write(m1, "a", big)

	// The first copy is the whole volume; then nothing while it is as it was.
	if err := m1.copyVolume(ctx, vc); err != nil {
		t.Fatal(err)
	}
	if hub.seq != 1 || hub.fulls != 1 || hub.volumeCalls == 0 {
		t.Fatalf("the first copy: seq %d, %d full, %d calls on the volumes' paths", hub.seq, hub.fulls, hub.volumeCalls)
	}
	calls := hub.volumeCalls
	if err := m1.copyVolume(ctx, vc); err != nil || hub.volumeCalls != calls {
		t.Fatalf("an unchanged volume: %v, %d more calls", err, hub.volumeCalls-calls)
	}
	// Then what changed.
	write(m1, "b", more)
	if err := m1.copyVolume(ctx, vc); err != nil {
		t.Fatal(err)
	}
	if hub.seq != 2 || hub.fulls != 1 || hub.blocks[1] >= hub.blocks[0] {
		t.Fatalf("the second copy: seq %d, %d full, blocks %v", hub.seq, hub.fulls, hub.blocks)
	}

	// Its machine is gone: it moves (a new generation), and the old one's
	// copies are refused.
	hub.mu.Lock()
	hub.gen = 2
	hub.mu.Unlock()
	write(m1, "c", []byte("after its last copy"))
	if err := m1.copyVolume(ctx, vc); !errors.Is(err, errFenced) {
		t.Fatalf("the old machine's copy: %v", err)
	}
	m2 := copyLab(t, realStoreManager(t, client))
	lv := proto.LabVolume{ID: id, Slot: 1, Path: "/data", SizeMB: vc.SizeMB, Generation: 2, CopyKey: vc.CopyKey, CopySeq: 2, Restore: true}
	if err := m2.restoreVolume(ctx, lv, func(string) {}); err != nil {
		t.Fatal(err)
	}
	served := len(hub.served)
	if err := m2.restoreVolume(ctx, lv, func(string) {}); err != nil || len(hub.served) != served {
		t.Fatalf("made again: %v", err)
	}
	// Its copies go on from the copy it was made from: none while it is as
	// that copy left it (before it is mounted: a mount writes to it).
	vc2 := proto.VolumeCopy{ID: id, Generation: 2, CopySeq: 2, CopyKey: vc.CopyKey, SizeMB: vc.SizeMB}
	calls = hub.volumeCalls
	if err := m2.copyVolume(ctx, vc2); err != nil || hub.volumeCalls != calls {
		t.Fatalf("just made, unchanged: %v, %d calls", err, hub.volumeCalls-calls)
	}
	if !bytes.Equal(read(m2, "a"), big) || !bytes.Equal(read(m2, "b"), more) || read(m2, "c") != nil {
		t.Fatal("the volume made from its copies isn't as its last copy left it")
	}
	write(m2, "d", []byte("on its new machine"))
	if err := m2.copyVolume(ctx, vc2); err != nil {
		t.Fatal(err)
	}
	if hub.seq != 3 || hub.fulls != 1 {
		t.Fatalf("its new machine's copy: seq %d, %d full", hub.seq, hub.fulls)
	}

	// Moved off the first machine for good, its files there go.
	m1.removeVolumes([]string{id})
	if exists(m1.volumeFile(id)) || exists(m1.volumeCopyDir(id)) {
		t.Fatal("the old machine kept the volume")
	}
}
