package agent

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeKernel points the agent's views of /sys and /proc at folders of a
// test's own, with loop device loop7 (7:7) backing img, and quick polling.
func fakeKernel(t *testing.T, img string) (sys, proc string) {
	t.Helper()
	root := t.TempDir()
	sys, proc = filepath.Join(root, "sys"), filepath.Join(root, "proc")
	os.MkdirAll(filepath.Join(sys, "block", "loop7", "loop"), 0o755)
	os.WriteFile(filepath.Join(sys, "block", "loop7", "loop", "backing_file"), []byte(img+"\n"), 0o644)
	os.WriteFile(filepath.Join(sys, "block", "loop7", "dev"), []byte("7:7\n"), 0o644)
	os.MkdirAll(filepath.Join(sys, "block", "loop8", "loop"), 0o755)
	os.WriteFile(filepath.Join(sys, "block", "loop8", "loop", "backing_file"), []byte("/elsewhere/other.img\n"), 0o644)
	os.MkdirAll(filepath.Join(proc, "self", "ns"), 0o755)
	os.Symlink("mnt:[4026531841]", filepath.Join(proc, "self", "ns", "mnt"))
	wasSys, wasProc, wasDev, wasPoll := sysRoot, procRoot, devRoot, releasePoll
	wasHeld, wasUnmount, wasDetach := devHeld, nsUnmount, loopDetach
	sysRoot, procRoot, devRoot, releasePoll = sys, proc, filepath.Join(root, "dev"), 10*time.Millisecond
	// Nothing here may reach the machine's own devices or mounts.
	devHeld = func(string) bool { t.Error("devHeld not stood in"); return false }
	nsUnmount = func(int, string) (string, error) { t.Error("nsUnmount not stood in"); return "", nil }
	loopDetach = func(dev string) (string, error) {
		detached = append(detached, dev)
		return "", os.Remove(filepath.Join(sys, "block", dev, "loop", "backing_file"))
	}
	detached = nil
	t.Cleanup(func() {
		sysRoot, procRoot, devRoot, releasePoll = wasSys, wasProc, wasDev, wasPoll
		devHeld, nsUnmount, loopDetach = wasHeld, wasUnmount, wasDetach
	})
	return sys, proc
}

// detached are the loop devices fakeKernel's stand-in detached.
var detached []string

// holder gives process pid a mount namespace of its own that mounts majmin
// at target.
func holder(t *testing.T, proc string, pid int, comm, majmin, target string) {
	t.Helper()
	dir := filepath.Join(proc, strconv.Itoa(pid))
	os.MkdirAll(filepath.Join(dir, "ns"), 0o755)
	os.Symlink("mnt:[40265"+strconv.Itoa(pid)+"]", filepath.Join(dir, "ns", "mnt"))
	os.WriteFile(filepath.Join(dir, "comm"), []byte(comm+"\n"), 0o644)
	line := "1503 1502 " + majmin + " / " + strings.ReplaceAll(target, " ", `\040`) + " rw,noatime - ext4 /dev/loop7 rw\n"
	os.WriteFile(filepath.Join(dir, "mountinfo"), []byte("22 1 0:21 / / rw - ext4 /dev/sda rw\n"+line), 0o644)
}

func TestImageLoops(t *testing.T) {
	dir := t.TempDir()
	img := filepath.Join(dir, "disk.img")
	os.WriteFile(img, nil, 0o600)
	fakeKernel(t, img)
	if got := imageLoops(img); len(got) != 1 || got[0] != "loop7" {
		t.Fatalf("imageLoops = %v", got)
	}
	// Reached through a symlink: the kernel gives the real path.
	link := filepath.Join(t.TempDir(), "store")
	os.Symlink(dir, link)
	if got := imageLoops(filepath.Join(link, "disk.img")); len(got) != 1 {
		t.Fatalf("through a symlink: %v", got)
	}
	if got := imageLoops(filepath.Join(dir, "other.img")); len(got) != 0 {
		t.Fatalf("another image: %v", got)
	}
}

// After the unmount the agent waits until the loop device is let go: here,
// it goes by itself (autoclear) once the filesystem is done.
func TestReleaseImageWaits(t *testing.T) {
	img := filepath.Join(t.TempDir(), "disk.img")
	sys, _ := fakeKernel(t, img)
	var mu sync.Mutex
	held := true
	devHeld = func(dev string) bool {
		mu.Lock()
		defer mu.Unlock()
		return held
	}
	go func() {
		time.Sleep(150 * time.Millisecond)
		mu.Lock()
		held = false
		mu.Unlock()
		os.Remove(filepath.Join(sys, "block", "loop7", "loop", "backing_file"))
	}()
	start := time.Now()
	if err := releaseImage("v-1", img, []string{"loop7"}, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d < 100*time.Millisecond {
		t.Fatalf("didn't wait for the device: %s", d)
	}
}

// A device still held when the time is up fails, naming what holds it; a
// copy of the mount in another namespace is unmounted there, and then the
// device goes.
func TestReleaseImageUnmountsElsewhere(t *testing.T) {
	img := filepath.Join(t.TempDir(), "disk.img")
	_, proc := fakeKernel(t, img)
	holder(t, proc, 4242, "conmon", "7:7", "/var/lib/meshly/vps-root/v-1 x")
	devHeld = func(string) bool { return true }
	var unmounted []string
	nsUnmount = func(pid int, target string) (string, error) {
		unmounted = append(unmounted, strconv.Itoa(pid)+" "+target)
		return "", nil
	}
	err := releaseImage("v-1", img, []string{"loop7"}, 300*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "conmon (process 4242)") || !strings.Contains(err.Error(), "vps-root/v-1 x") {
		t.Fatalf("err = %v", err)
	}
	if len(unmounted) != 0 {
		t.Fatalf("unmounted before a second had passed: %v", unmounted)
	}

	// Given time: unmounted in its namespace, and let go after that.
	var mu sync.Mutex
	gone := false
	devHeld = func(string) bool { mu.Lock(); defer mu.Unlock(); return !gone }
	nsUnmount = func(pid int, target string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		unmounted = append(unmounted, strconv.Itoa(pid)+" "+target)
		gone = true
		return "", nil
	}
	if err := releaseImage("v-1", img, []string{"loop7"}, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if len(unmounted) != 1 || unmounted[0] != "4242 /var/lib/meshly/vps-root/v-1 x" {
		t.Fatalf("unmounted %v", unmounted)
	}
	// Let go, and still set up (not made to go by itself): detached.
	if len(detached) != 1 || detached[0] != "loop7" {
		t.Fatalf("detached %v", detached)
	}
}

// A loop device that backs another file now is never opened: someone else's
// mount of it can't be disturbed.
func TestReleaseImageLeavesAReusedDevice(t *testing.T) {
	img := filepath.Join(t.TempDir(), "disk.img")
	sys, _ := fakeKernel(t, img)
	os.WriteFile(filepath.Join(sys, "block", "loop7", "loop", "backing_file"), []byte("/elsewhere/new.img\n"), 0o644)
	devHeld = func(string) bool { t.Fatal("opened a device that backs another file"); return true }
	if err := releaseImage("v-1", img, []string{"loop7"}, time.Second); err != nil {
		t.Fatal(err)
	}
}

func TestUnescapeMountField(t *testing.T) {
	for in, want := range map[string]string{`/a\040b`: "/a b", `/plain`: "/plain", `/tab\011x`: "/tab\tx", `/end\04`: `/end\04`} {
		if got := unescapeMountField(in); got != want {
			t.Errorf("unescapeMountField(%q) = %q, want %q", in, got, want)
		}
	}
}
