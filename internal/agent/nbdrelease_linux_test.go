//go:build linux

package agent

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/devweekends/meshly-agent/internal/nbd"
)

// A disk's device that a program kept, through its own copy of the machine's
// mounts, is let go of: the copy is unmounted where it is (as on 2026-11-30,
// when polkitd, a sandboxed service, kept three VPSs' old devices and their
// next disks could get none). Needs root, the nbd module and
// MESHLY_VPS_REAL=1; it makes its own device and folder only.
func TestReleaseDeviceHeldElsewhere(t *testing.T) {
	if os.Getenv("MESHLY_VPS_REAL") == "" || os.Geteuid() != 0 {
		t.Skip("set MESHLY_VPS_REAL=1, as root with the nbd module")
	}
	if err := nbd.Available(); err != nil {
		t.Skip(err)
	}
	b := make([]byte, 4)
	rand.Read(b)
	id := "v-reltest" + hex.EncodeToString(b)
	dir := t.TempDir()
	img := filepath.Join(dir, "disk.img")
	f, err := os.Create(img)
	if err != nil {
		t.Fatal(err)
	}
	f.Truncate(64 << 20)
	f.Close()
	if out, err := exec.Command("mkfs.ext4", "-q", "-F", img).CombinedOutput(); err != nil {
		t.Skipf("mkfs.ext4: %v %s", err, out)
	}
	fh, err := os.OpenFile(img, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	ident := nbdIdentifier(id, dir)
	dev, err := nbd.Attach(nbd.NewFile(fh), 64<<20, nbdOptions(ident))
	if err != nil {
		t.Fatal(err)
	}
	mnt := filepath.Join(dir, "mnt")
	os.Mkdir(mnt, 0o755)
	if out, err := exec.Command("mount", dev.Path, mnt).CombinedOutput(); err != nil {
		nbd.Release(dev.Index)
		t.Fatalf("mount: %v %s", err, out)
	}
	// A program with a private copy of the machine's mounts, taken while the
	// disk is mounted: what a service sandboxed by systemd gets when it starts.
	holder := exec.Command("unshare", "-m", "--propagation", "private", "sleep", "300")
	if err := holder.Start(); err != nil {
		exec.Command("umount", mnt).Run()
		nbd.Release(dev.Index)
		t.Skipf("unshare: %v", err)
	}
	defer func() { holder.Process.Kill(); holder.Wait() }()
	time.Sleep(500 * time.Millisecond)
	if out, err := exec.Command("umount", mnt).CombinedOutput(); err != nil {
		t.Fatalf("umount: %v %s", err, out)
	}
	if err := dev.Disconnect(); err == nil {
		t.Skip("the device went at once: this kernel doesn't keep it for another namespace's mount")
	}
	if nbd.BackendID(dev.Index) != ident {
		t.Fatalf("nbd%d: backend %q", dev.Index, nbd.BackendID(dev.Index))
	}
	held, _ := nbd.MountedElsewhere(dev.Index)
	if len(held) != 1 || held[0].PID != holder.Process.Pid || held[0].Target != mnt {
		t.Fatalf("who holds it: %+v (holder %d, %s)", held, holder.Process.Pid, mnt)
	}
	if !releaseDevice(id, dev.Index, ident) {
		t.Fatalf("nbd%d is still held after letting it go", dev.Index)
	}
	if nbd.BackendID(dev.Index) == ident {
		t.Fatal("still set up")
	}
}
