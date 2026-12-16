//go:build linux

package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	mrand "math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/devweekends/meshly-agent/internal/nbd"
	"github.com/devweekends/meshly-agent/internal/wlog"
	"github.com/devweekends/meshly-control-plane/pkg/proto"
	"github.com/devweekends/meshly-control-plane/pkg/vpsdisk"
)

// needNBD skips unless this test can serve disks through NBD (root, the
// module, ext4 tools, an XFS store).
func needNBD(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	if err := nbd.Available(); err != nil {
		t.Skipf("no NBD here: %v", err)
	}
	for _, tool := range []string{"mkfs.ext4", "e2fsck", "mkfs.xfs"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("needs %s", tool)
		}
	}
}

func runCmd(t *testing.T, name string, args ...string) {
	t.Helper()
	if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
}

// nbdRig is a VPS disk with ext4, served through NBD by a manager with a
// real store, shipping to a fake hub.
type nbdRig struct {
	t    *testing.T
	hub  *fakeHub
	m    *vpsManager
	spec proto.VPSSpec
	d    vpsDisk
}

func newNBDRig(t *testing.T, sizeMB int) *nbdRig {
	needNBD(t)
	hub, client := newFakeHub(t)
	hub.diskMB = sizeMB
	m := realStoreManager(t, client)
	m.writeLog, m.useNBD = true, true
	key := make([]byte, 32)
	rand.Read(key)
	spec := proto.VPSSpec{ID: fmt.Sprintf("v-%d", time.Now().UnixNano()%1e9), Name: "box", Generation: 1, DiskMB: sizeMB,
		CopyEvery: 60, CopyKey: base64.StdEncoding.EncodeToString(key)}
	d, _ := m.disk(spec.ID)
	os.MkdirAll(d.dir, 0o700)
	if err := vpsdisk.CreateImage(d.img, sizeMB); err != nil {
		t.Fatal(err)
	}
	return &nbdRig{t: t, hub: hub, m: m, spec: spec, d: d}
}

func (g *nbdRig) open() *diskServer {
	g.t.Helper()
	if err := g.m.openDisk(g.spec, g.d); err != nil {
		g.t.Fatalf("open disk: %v", err)
	}
	g.t.Cleanup(func() {
		vpsdisk.Unmount(g.d.mnt)
		if srv := g.m.server(g.spec.ID); srv != nil {
			g.m.detach(g.spec.ID, g.d, true)
		}
	})
	return g.m.server(g.spec.ID)
}

func (g *nbdRig) refresh() {
	g.hub.mu.Lock()
	g.spec.CopySeq, g.spec.LogSeq = g.hub.seq, g.hub.logSeq
	g.hub.mu.Unlock()
}

// shipAll sends batches until the hub has every flushed record.
func (g *nbdRig) shipAll(m *vpsManager) {
	g.t.Helper()
	srv := m.server(g.spec.ID)
	for i := 0; i < 2000; i++ {
		g.refresh()
		srv.mu.Lock()
		srv.lastBundle = time.Time{}
		srv.mu.Unlock()
		if err := m.shipIfDue(context.Background(), g.spec, srv); err != nil {
			g.t.Fatalf("ship: %v", err)
		}
		srv.mu.Lock()
		done := srv.hubSeq >= srv.log.State().Flushed
		srv.mu.Unlock()
		if done {
			return
		}
	}
	g.t.Fatal("the log never caught up")
}

func (g *nbdRig) copy(m *vpsManager) {
	g.t.Helper()
	g.refresh()
	if err := m.takeCopy(context.Background(), g.spec, g.d); err != nil {
		g.t.Fatalf("copy: %v", err)
	}
}

// saveFile writes a file in the VPS's disk and fsyncs it.
func saveFile(t *testing.T, dir, name string, b []byte) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	f.Close()
}

func randomBytes(r *mrand.Rand, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return b
}

// checkFiles mounts img and checks each file's bytes.
func checkFiles(t *testing.T, img string, files map[string][]byte) {
	t.Helper()
	mnt := t.TempDir()
	runCmd(t, "mount", "-o", "loop", img, mnt)
	defer exec.Command("umount", mnt).Run()
	for name, want := range files {
		got, err := os.ReadFile(filepath.Join(mnt, name))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s: %v (%d bytes, want %d)", name, err, len(got), len(want))
		}
	}
}

// A real ext4 on NBD: files saved with fsync go to the hub as a copy and
// then as batches; the agent restarts in the middle (a save made meanwhile
// waits, then finishes, the VPS's disk never failing); the VPS moves to
// another machine, whose restored disk holds every saved file.
func TestNBDDiskEndToEnd(t *testing.T) {
	g := newNBDRig(t, 128)
	srv := g.open()
	r := mrand.New(mrand.NewPCG(3, 3))
	files := map[string][]byte{}
	save := func(n int, prefix string) {
		for i := 0; i < n; i++ {
			name := fmt.Sprintf("%s-%d", prefix, i)
			files[name] = randomBytes(r, 4096+r.IntN(200<<10))
			saveFile(t, g.d.mnt, name, files[name])
		}
	}
	save(5, "before-copy")
	g.copy(g.m)
	if g.hub.seq != 1 || srv.needCopy {
		t.Fatalf("first copy: hub at copy %d, needs another %v", g.hub.seq, srv.needCopy)
	}
	save(8, "batched")
	g.shipAll(g.m)
	if len(g.hub.batches) == 0 {
		t.Fatal("no batches went")
	}

	// The agent stops: its devices stay, the kernel holds their I/O.
	g.m.stopServers()
	saved := make(chan error, 1)
	late := randomBytes(r, 64<<10)
	go func() {
		f, err := os.OpenFile(filepath.Join(g.d.mnt, "during-restart"), os.O_WRONLY|os.O_CREATE, 0o644)
		if err == nil {
			_, err = f.Write(late)
			if err == nil {
				err = f.Sync()
			}
			f.Close()
		}
		saved <- err
	}()
	select {
	case err := <-saved:
		t.Fatalf("a save finished with no agent: %v", err)
	case <-time.After(time.Second):
	}
	// The next agent takes the disk over.
	m2 := newVPSManager("podman", "m-1", g.m.stateDir, 2, nil)
	m2.hub, m2.writeLog = g.m.hub, true
	if m2.ensureStore() == nil || !m2.nbdOn() {
		t.Fatalf("the next agent has no store or no NBD: %s", m2.storeErr)
	}
	if _, err := m2.attach(g.spec, g.d); err != nil {
		t.Fatalf("taking the disk over: %v", err)
	}
	t.Cleanup(func() {
		vpsdisk.Unmount(g.d.mnt)
		m2.detach(g.spec.ID, g.d, true)
	})
	select {
	case err := <-saved:
		if err != nil {
			t.Fatalf("the save made during the restart: %v", err)
		}
	case <-time.After(2 * nbdTimeout):
		t.Fatal("the save made during the restart never finished")
	}
	files["during-restart"] = late
	save(8, "after-restart")
	g.shipAll(m2)
	g.copy(m2)
	save(5, "after-second-copy")
	g.shipAll(m2)

	// The VPS moves: the other machine restores it from the hub.
	g.hub.mu.Lock()
	g.hub.gen = 2
	g.hub.mu.Unlock()
	m3 := realStoreManager(t, g.m.hub)
	g.refresh()
	spec3 := g.spec
	spec3.Generation = 2
	d3, _ := m3.disk(spec3.ID)
	os.MkdirAll(d3.dir, 0o700)
	if _, err := m3.restore(spec3, d3); err != nil {
		t.Fatalf("restore: %v", err)
	}
	checkFiles(t, d3.img, files)
	runCmd(t, "e2fsck", "-fn", d3.img)
}

// The strongest check the research found: replay the log to many of its
// flush points, and at each one the disk mounts, e2fsck finds it clean, and
// every file saved (fsynced) before that point is whole. The hub only ever
// holds such points, so this covers every disk a restore can give.
func TestFlushPrefixesAreConsistent(t *testing.T) {
	g := newNBDRig(t, 128)
	base0 := filepath.Join(g.d.dir, "base0.img")
	if err := vpsdisk.Clone(g.d.img, base0); err != nil {
		t.Fatal(err)
	}
	srv := g.open()
	var mu sync.Mutex
	var flushes []uint64
	srv.onFlush = func(seq uint64) {
		mu.Lock()
		flushes = append(flushes, seq)
		mu.Unlock()
	}
	type saved struct {
		data []byte
		at   uint64 // flushed up to here once its fsync returned
	}
	files := map[string]saved{}
	r := mrand.New(mrand.NewPCG(4, 4))
	os.Mkdir(filepath.Join(g.d.mnt, "dir"), 0o755)
	for i := 0; i < 60; i++ {
		name := fmt.Sprintf("dir/f%02d", i)
		data := randomBytes(r, 1+r.IntN(256<<10))
		saveFile(t, g.d.mnt, name, data)
		files[name] = saved{data, srv.log.State().Flushed}
		// Some churn the journal has to get right: temporary files written,
		// renamed and deleted, a growing file.
		tmp := filepath.Join(g.d.mnt, fmt.Sprintf("tmp%d", i%5))
		os.WriteFile(tmp, randomBytes(r, r.IntN(64<<10)), 0o644)
		os.Rename(tmp, tmp+".old")
		if i%3 == 0 {
			os.Remove(tmp + ".old")
		}
		if f, err := os.OpenFile(filepath.Join(g.d.mnt, "grow"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644); err == nil {
			f.Write(randomBytes(r, 8192))
			f.Close()
		}
	}
	if err := g.m.closeDisk(g.spec.ID, g.d); err != nil {
		t.Fatalf("close: %v", err)
	}
	lg, err := wlog.Open(g.d.logDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lg.Close()
	lg.MarkFlushed(lg.Next()) // a clean close: all of it is durable
	recs, err := lg.Read(1, 1<<40)
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	points := append([]uint64(nil), flushes...)
	mu.Unlock()
	if len(points) < 10 || len(recs) == 0 {
		t.Fatalf("%d flushes, %d records: too few to test", len(points), len(recs))
	}
	// Up to 24 points spread over the history, the last one included.
	var pick []uint64
	step := max(1, len(points)/24)
	for i := 0; i < len(points); i += step {
		pick = append(pick, points[i])
	}
	pick = append(pick, points[len(points)-1])
	img := filepath.Join(g.d.dir, "replay.img")
	for _, p := range pick {
		os.Remove(img)
		if err := vpsdisk.Clone(base0, img); err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(img, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		file := nbd.NewFile(f)
		for _, rec := range recs {
			if rec.Seq > p {
				break
			}
			switch rec.Kind {
			case wlog.KindWrite:
				err = file.WriteAt(rec.Data, rec.Off)
			case wlog.KindTrim:
				err = file.Trim(rec.Off, rec.N)
			case wlog.KindZeroes:
				err = file.WriteZeroes(rec.Off, rec.N)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		f.Close()
		want := map[string][]byte{}
		for name, s := range files {
			if s.at <= p {
				want[name] = s.data
			}
		}
		// Mounting replays the journal, as after a power cut; then the
		// files saved by then are whole and the filesystem is clean.
		checkFiles(t, img, want)
		if out, err := exec.Command("e2fsck", "-fn", img).CombinedOutput(); err != nil {
			t.Fatalf("at flush %d of %d, e2fsck: %v\n%s", p, points[len(points)-1], err, out)
		}
	}
	t.Logf("%d flush points of %d checked, %d records", len(pick), len(points), len(recs))
}
