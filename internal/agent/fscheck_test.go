package agent

import (
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
	"github.com/devweekends/meshly-control-plane/pkg/vpsdisk"
)

// fakeSuper writes an image holding nothing but an ext4 superblock: its
// state and incompat feature words as given.
func fakeSuper(t *testing.T, img string, state uint16, incompat uint32) {
	t.Helper()
	b := make([]byte, 4096)
	binary.LittleEndian.PutUint16(b[sbOffset+sbMagicAt:], ext4Magic)
	binary.LittleEndian.PutUint16(b[sbOffset+sbStateAt:], state)
	binary.LittleEndian.PutUint32(b[sbOffset+sbIncompatAt:], incompat)
	if err := os.WriteFile(img, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestReadSuper(t *testing.T) {
	img := filepath.Join(t.TempDir(), "disk.img")
	fakeSuper(t, img, 0x0001, 0x0002) // valid, no errors; filetype feature only
	if sb, err := readSuper(img); err != nil || sb.errors || sb.recover {
		t.Fatalf("clean: %+v %v", sb, err)
	}
	fakeSuper(t, img, 0x0001|ext4ErrorFS, 0x0002|ext4Recover)
	if sb, err := readSuper(img); err != nil || !sb.errors || !sb.recover {
		t.Fatalf("errors and a journal to replay: %+v %v", sb, err)
	}
	os.WriteFile(img, make([]byte, 4096), 0o600)
	if _, err := readSuper(img); err == nil {
		t.Fatal("no ext4 there, and no error")
	}
}

// Before a disk opens: one not checked here yet is checked once; one whose
// superblock records errors, every time; what e2fsck mends makes a photo go
// first; a disk e2fsck can't mend doesn't open, one it can't look at does.
func TestDiskCheckedBeforeItOpens(t *testing.T) {
	f := newFakeRT(t)
	m := newTestVPSManager(t, f)
	m.checkDisks = true
	d := readyDisk(t, m, "v-1")
	fakeSuper(t, d.img, 0x0001, 0)
	var runs int
	changed, out, ferr := false, "disk.img: 11/65536 files", error(nil)
	m.fsck = func(img string) (bool, string, error) {
		if img != d.img {
			t.Fatalf("checked %s", img)
		}
		runs++
		return changed, out, ferr
	}

	// Not checked here yet, and clean: checked once, nothing to send.
	if err := m.checkFS("v-1", d); err != nil || runs != 1 {
		t.Fatalf("first open: runs=%d err=%v", runs, err)
	}
	if !exists(d.checkedMark()) || loadDiskState(d).Mended {
		t.Fatalf("after a clean check: mark %v, state %+v", exists(d.checkedMark()), loadDiskState(d))
	}
	if err := m.checkFS("v-1", d); err != nil || runs != 1 {
		t.Fatalf("checked again: runs=%d err=%v", runs, err)
	}

	// Its superblock records errors: checked again, mended, a photo first.
	fakeSuper(t, d.img, 0x0001|ext4ErrorFS, 0)
	changed = true
	if err := m.checkFS("v-1", d); err != nil || runs != 2 || !loadDiskState(d).Mended {
		t.Fatalf("errors recorded: runs=%d err=%v state %+v", runs, err, loadDiskState(d))
	}

	// Open (mounted): never checked under its filesystem.
	saveDiskState(d, diskState{})
	m.mounted = func(dir string) bool { return dir == d.mnt }
	if err := m.checkFS("v-1", d); err != nil || runs != 2 {
		t.Fatalf("checked while mounted: runs=%d err=%v", runs, err)
	}
	m.mounted = func(string) bool { return false }

	// Errors left: it doesn't open, and says what to do.
	ferr = errFsckLeft
	err := m.checkFS("v-1", d)
	if err == nil || !strings.Contains(err.Error(), "restore a copy") || runs != 3 {
		t.Fatalf("errors left: runs=%d err=%v", runs, err)
	}

	// e2fsck can't run: it opens as before, and is checked another time.
	os.Remove(d.checkedMark())
	fakeSuper(t, d.img, 0x0001, 0)
	ferr = errors.New("e2fsck: executable file not found")
	if err := m.checkFS("v-1", d); err != nil || exists(d.checkedMark()) {
		t.Fatalf("e2fsck missing: err=%v mark=%v", err, exists(d.checkedMark()))
	}

	// A journal to replay changes the image even when e2fsck says nothing
	// else changed: a photo first.
	saveDiskState(d, diskState{})
	fakeSuper(t, d.img, 0x0001, ext4Recover)
	changed, ferr = false, nil
	if err := m.checkFS("v-1", d); err != nil || !loadDiskState(d).Mended {
		t.Fatalf("journal replayed: err=%v state %+v", err, loadDiskState(d))
	}
}

// A VPS whose disk can't be mended isn't started, and says why.
func TestDiskCheckStopsAStart(t *testing.T) {
	f := newFakeRT(t)
	m := newTestVPSManager(t, f)
	m.checkDisks = true
	spec := proto.VPSSpec{ID: "v-1", Name: "box", Power: proto.VPSOn, Generation: 1}
	d := readyDisk(t, m, "v-1")
	fakeSuper(t, d.img, 0x0001|ext4ErrorFS, 0)
	m.fsck = func(string) (bool, string, error) { return true, "", errFsckLeft }
	f.has("m-1", map[string]string{"v-1": "exited"})

	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	m.mu.Lock()
	failed := m.errs["v-1"]
	m.mu.Unlock()
	if !strings.Contains(failed, "restore a copy") || strings.Contains(f.calls(), "start fyp-vps-v-1") {
		t.Fatalf("errs = %q\n%s", failed, f.calls())
	}
}

// The real e2fsck on a real filesystem that recorded an error: the error is
// cleared, and the disk is marked checked.
func TestDiskCheckReal(t *testing.T) {
	for _, tool := range []string{"mkfs.ext4", "e2fsck", "tune2fs"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("needs %s (e2fsprogs)", tool)
		}
	}
	f := newFakeRT(t)
	m := newTestVPSManager(t, f)
	m.checkDisks, m.fsck = true, fsckImage
	d, _ := m.disk("v-1")
	os.MkdirAll(d.dir, 0o700)
	if err := vpsdisk.CreateImage(d.img, 64); err != nil {
		t.Fatal(err)
	}
	// As the kernel does when it meets an error: the superblock says so.
	if out, err := exec.Command("tune2fs", "-E", "force_fsck", d.img).CombinedOutput(); err != nil {
		t.Fatalf("tune2fs: %v %s", err, out)
	}
	if sb, err := readSuper(d.img); err != nil || !sb.errors {
		t.Fatalf("the error flag didn't take: %+v %v", sb, err)
	}

	if err := m.checkFS("v-1", d); err != nil {
		t.Fatal(err)
	}
	if sb, err := readSuper(d.img); err != nil || sb.errors {
		t.Fatalf("after the check: %+v %v", sb, err)
	}
	if !exists(d.checkedMark()) {
		t.Fatal("not marked checked")
	}
}
