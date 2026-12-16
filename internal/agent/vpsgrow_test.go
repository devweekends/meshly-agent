package agent

import (
	"context"
	"encoding/base64"
	mrand "math/rand/v2"
	"os"
	"os/exec"
	"syscall"
	"testing"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
	"github.com/devweekends/meshly-control-plane/pkg/vpsdisk"
)

// A disk grows while mounted, through its NBD device (decision 0038): the
// grow's own writes and a file written into the new room reach the hub as
// log batches, and a restore on another machine, from the copy made before
// the grow and the log, is the grown disk, whole and clean.
func TestGrowDiskThroughTheLog(t *testing.T) {
	g := newNBDRig(t, 64)
	if _, err := exec.LookPath("resize2fs"); err != nil {
		t.Skip("needs resize2fs")
	}
	g.open()
	r := mrand.New(mrand.NewPCG(5, 5))
	files := map[string][]byte{"before": randomBytes(r, 1<<20)}
	saveFile(t, g.d.mnt, "before", files["before"])
	g.copy(g.m) // the hub's copy: the 64 MB disk
	g.shipAll(g.m)

	g.spec.DiskMB = 160
	g.hub.mu.Lock()
	g.hub.diskMB = 160 // what the control plane says now
	g.hub.mu.Unlock()
	if err := g.m.growDisk(g.spec); err != nil {
		t.Fatalf("grow: %v", err)
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(g.d.mnt, &st); err != nil || int64(st.Blocks)*st.Bsize < 140<<20 {
		t.Fatalf("its filesystem after the grow: %d bytes (%v)", int64(st.Blocks)*st.Bsize, err)
	}
	files["after"] = randomBytes(r, 72<<20) // more than the old disk could hold
	saveFile(t, g.d.mnt, "after", files["after"])
	g.shipAll(g.m)
	if err := g.m.growDisk(g.spec); err != nil { // again: nothing to do
		t.Fatalf("grow again: %v", err)
	}

	// Another machine restores it: the copy from before the grow, then the log.
	g.hub.mu.Lock()
	g.hub.gen = 2
	g.hub.mu.Unlock()
	m2 := realStoreManager(t, g.m.hub)
	g.refresh()
	spec2 := g.spec
	spec2.Generation = 2
	d2, _ := m2.disk(spec2.ID)
	os.MkdirAll(d2.dir, 0o700)
	if _, err := m2.restore(spec2, d2); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if fi, err := os.Stat(d2.img); err != nil || fi.Size() != 160<<20 {
		t.Fatalf("the restored disk's size: %v", err)
	}
	runCmd(t, "e2fsck", "-fn", d2.img)
	checkFiles(t, d2.img, files)
}

// Without NBD, a disk mounted over a loop device grows the same way (the
// loop device told its file grew), and the next copy holds the grow.
func TestGrowDiskLoop(t *testing.T) {
	hub, client := newFakeHub(t)
	m := realStoreManager(t, client)
	if _, err := exec.LookPath("resize2fs"); err != nil {
		t.Skip("needs resize2fs")
	}
	key := make([]byte, 32)
	spec := proto.VPSSpec{ID: "v-1", Name: "box", Generation: 1, DiskMB: 64, CopyEvery: 60, CopyKey: base64.StdEncoding.EncodeToString(key)}
	d, _ := m.disk(spec.ID)
	os.MkdirAll(d.dir, 0o700)
	if err := vpsdisk.CreateImage(d.img, 64); err != nil {
		t.Fatal(err)
	}
	if err := vpsdisk.MountImage(d.img, d.mnt); err != nil {
		t.Fatal(err)
	}
	defer vpsdisk.Unmount(d.mnt)
	saveDiskOwner(d, 1, m.machine)
	if err := m.takeCopy(context.Background(), spec, d); err != nil {
		t.Fatal(err)
	}
	spec.DiskMB = 160
	hub.mu.Lock()
	hub.diskMB = 160
	hub.mu.Unlock()
	if err := m.growDisk(spec); err != nil {
		t.Fatalf("grow: %v", err)
	}
	r := mrand.New(mrand.NewPCG(6, 6))
	files := map[string][]byte{"after": randomBytes(r, 72<<20)}
	saveFile(t, d.mnt, "after", files["after"])
	spec.CopySeq = hub.seq
	if err := m.takeCopy(context.Background(), spec, d); err != nil {
		t.Fatalf("a copy after the grow: %v", err)
	}
	hub.mu.Lock()
	hub.gen = 2
	hub.mu.Unlock()
	m2 := realStoreManager(t, client)
	spec2 := spec
	spec2.Generation, spec2.CopySeq = 2, hub.seq
	d2, _ := m2.disk(spec.ID)
	os.MkdirAll(d2.dir, 0o700)
	if _, err := m2.restore(spec2, d2); err != nil {
		t.Fatalf("restore: %v", err)
	}
	runCmd(t, "e2fsck", "-fn", d2.img)
	checkFiles(t, d2.img, files)
}
