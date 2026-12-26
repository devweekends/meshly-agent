//go:build linux

package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
	"github.com/devweekends/meshly-control-plane/pkg/vpsdisk"
)

// fakeCopies fills a fake hub with packs of random blocks, and knows what
// each block of the newest copy holds.
type fakeCopies struct {
	t    *testing.T
	hub  *fakeHub
	key  []byte
	id   string
	want map[int64][]byte // block: its bytes in the newest copy
}

func newFakeCopies(t *testing.T, hub *fakeHub, id string, diskMB int) *fakeCopies {
	key := make([]byte, 32)
	rand.Read(key)
	hub.diskMB = diskMB
	return &fakeCopies{t: t, hub: hub, key: key, id: id, want: map[int64][]byte{}}
}

// pack seals a pack with new random bytes for blocks.
func (c *fakeCopies) pack(id int64, blocks ...int64) vpsdisk.PackRef {
	var bs [][]byte
	for _, b := range blocks {
		x := make([]byte, vpsdisk.BlockSize)
		rand.Read(x)
		bs = append(bs, x)
		c.want[b] = x
	}
	sealed, err := vpsdisk.SealPack(c.key, packAAD(c.id), bs)
	if err != nil {
		c.t.Fatal(err)
	}
	c.hub.mu.Lock()
	c.hub.packs[id] = sealed
	c.hub.mu.Unlock()
	return vpsdisk.PackRef{Pack: id, Blocks: blocks}
}

// copy adds a copy to the hub: its packs, and the blocks that became zeros.
func (c *fakeCopies) copy(packs []vpsdisk.PackRef, zeros ...int64) {
	for _, b := range zeros {
		delete(c.want, b)
	}
	c.hub.mu.Lock()
	c.hub.layers = append(c.hub.layers, vpsdisk.Manifest{Packs: packs, Zeros: zeros})
	c.hub.seq++
	c.hub.mu.Unlock()
}

// check says whether image holds the newest copy: its blocks, zeros elsewhere.
func (c *fakeCopies) check(image string, diskMB int) {
	c.t.Helper()
	b, err := os.ReadFile(image)
	if err != nil {
		c.t.Fatal(err)
	}
	if len(b) != diskMB<<20 {
		c.t.Fatalf("the image is %d bytes, not %d", len(b), diskMB<<20)
	}
	zero := make([]byte, vpsdisk.BlockSize)
	for i := int64(0); i < int64(len(b))/vpsdisk.BlockSize; i++ {
		got := b[i*vpsdisk.BlockSize : (i+1)*vpsdisk.BlockSize]
		want, ok := c.want[i]
		if !ok {
			want = zero
		}
		if !bytes.Equal(got, want) {
			c.t.Fatalf("block %d isn't the newest copy's (in it: %v)", i, ok)
		}
	}
}

func (h *fakeHub) servedNow() map[int64]int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return maps.Clone(h.served)
}

func quickRestoreTries(t *testing.T) {
	was := restoreWait
	restoreWait = func(int) time.Duration { return time.Millisecond }
	t.Cleanup(func() { restoreWait = was })
}

func blocks(from, to int64) []int64 {
	var out []int64
	for b := from; b <= to; b++ {
		out = append(out, b)
	}
	return out
}

// C9 in the VPS move test of 2026-12-25: a restore that stops keeps what it
// wrote, and the next try fetches only the rest; a newer copy, only what it
// changed. No root needed: the image is a plain file.
func TestRestoreGoesOn(t *testing.T) {
	quickRestoreTries(t)
	hub, client := newFakeHub(t)
	m := newVPSManager("podman", "m-1", t.TempDir(), 2, nil)
	m.hub = client
	const diskMB = 4 // 64 blocks
	c := newFakeCopies(t, hub, "v-1", diskMB)
	spec := proto.VPSSpec{ID: "v-1", Name: "box", Generation: 1, DiskMB: diskMB}
	dir := t.TempDir()
	image := filepath.Join(dir, "disk.img")
	ctx := context.Background()
	restore := func() (restoreState, error) {
		mp, err := m.copyMapOf(ctx, spec.ID, spec.Generation)
		if err != nil {
			t.Fatal(err)
		}
		var heard []string
		st, err := m.restoreInto(ctx, spec, spec.Generation, c.key, dir, mp, func(p string, _ int64) { heard = append(heard, p) })
		if len(heard) == 0 {
			t.Fatal("no progress was told")
		}
		return st, err
	}

	// Copy 1: four packs of 8 blocks. The link drops for good at pack 3.
	c.copy([]vpsdisk.PackRef{c.pack(1, blocks(0, 7)...), c.pack(2, blocks(8, 15)...), c.pack(3, blocks(16, 23)...), c.pack(4, blocks(24, 31)...)})
	hub.packFails[3] = 1000
	if _, err := restore(); err == nil || !strings.Contains(err.Error(), "pack 3") {
		t.Fatalf("a restore whose link dropped: %v", err)
	}
	st, mp := loadRestore(dir)
	if mp == nil || st.Seq != 1 || st.Done != 2 || len(st.Todo) != 4 {
		t.Fatalf("what the try that stopped noted: %+v (map %v)", st, mp != nil)
	}

	// The next try goes on: packs 1 and 2 aren't fetched again.
	hub.mu.Lock()
	hub.packFails[3] = 0
	hub.mu.Unlock()
	if st, err := restore(); err != nil || st.Done != len(st.Todo) || len(st.Todo) != 2 {
		t.Fatalf("the next try: %v %+v", err, st)
	}
	if s := hub.servedNow(); s[1] != 1 || s[2] != 1 || s[3] != 1 {
		t.Fatalf("packs handed out: %v", s)
	}
	c.check(image, diskMB)

	// A newer copy: block 9 written again with a new block 40; blocks 20 and
	// 30 became zeros. Only its new pack is fetched.
	c.copy([]vpsdisk.PackRef{c.pack(5, 9, 40)}, 20, 30)
	before := hub.servedNow()
	if st, err := restore(); err != nil || len(st.Todo) != 1 || st.Todo[0] != 5 {
		t.Fatalf("a newer copy: %v %+v", err, st)
	}
	after := hub.servedNow()
	for id, n := range after {
		if id != 5 && n != before[id] {
			t.Fatalf("pack %d was fetched again: %v then %v", id, before, after)
		}
	}
	c.check(image, diskMB)

	// A link that drops for a little while: the same try gets there.
	c.copy([]vpsdisk.PackRef{c.pack(6, 41, 42)})
	hub.mu.Lock()
	hub.packFails[6] = 2
	hub.mu.Unlock()
	if _, err := restore(); err != nil {
		t.Fatalf("a link that came back: %v", err)
	}
	if s := hub.servedNow(); s[6] != 1 {
		t.Fatalf("pack 6 handed out %d times", s[6])
	}
	c.check(image, diskMB)

	// Notes that don't go with their map can't be trusted: from the start.
	_, mapFile := restorePaths(dir)
	os.WriteFile(mapFile, []byte(`{"seq":1}`), 0o600)
	before = hub.servedNow()
	if st, err := restore(); err != nil || len(st.Todo) != len(hub.layersNow()) {
		t.Fatalf("from the start: %v %+v", err, st)
	}
	if s := hub.servedNow(); s[1] != before[1]+1 {
		t.Fatalf("pack 1 wasn't fetched again: %v", s)
	}
	c.check(image, diskMB)

	// Another machine keeps the VPS now: a pack is refused at once, not tried
	// again for minutes.
	c.copy([]vpsdisk.PackRef{c.pack(7, 50)})
	mp2, err := m.copyMapOf(ctx, spec.ID, spec.Generation)
	if err != nil {
		t.Fatal(err)
	}
	hub.mu.Lock()
	hub.gen = 2
	hub.mu.Unlock()
	start := time.Now()
	if _, err := m.restoreInto(ctx, spec, 1, c.key, dir, mp2, func(string, int64) {}); !errors.Is(err, errFenced) {
		t.Fatalf("a fenced restore: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("a fenced restore took %s", time.Since(start))
	}
}

func (h *fakeHub) layersNow() []vpsdisk.PackRef {
	h.mu.Lock()
	defer h.mu.Unlock()
	return vpsdisk.FullManifest(vpsdisk.Merge(h.layers...)).Packs
}

// Decision 0054 on real disks: a planned move's new machine fetches the VPS's
// copy ahead while it runs on where it is; when the move is done, its disk is
// made from that, fetching only what the last copy changed.
func TestPrefetchThenMove(t *testing.T) {
	quickRestoreTries(t)
	hub, client := newFakeHub(t)
	m1 := realStoreManager(t, client)
	key := make([]byte, 32)
	rand.Read(key)
	spec := proto.VPSSpec{ID: "v-1", Name: "box", Generation: 1, DiskMB: 256, CopyEvery: 1, CopyKey: base64.StdEncoding.EncodeToString(key)}
	d1, _ := m1.disk(spec.ID)
	os.MkdirAll(d1.dir, 0o700)
	if err := vpsdisk.CreateImage(d1.img, 256); err != nil {
		t.Fatal(err)
	}
	if err := vpsdisk.MountImage(d1.img, d1.mnt); err != nil {
		t.Fatal(err)
	}
	defer vpsdisk.Unmount(d1.mnt)
	big := make([]byte, 40<<20) // more than one pack
	rand.Read(big)
	os.WriteFile(filepath.Join(d1.mnt, "big"), big, 0o644)
	os.WriteFile(filepath.Join(d1.mnt, "hello"), []byte("first\n"), 0o644)
	ctx := context.Background()
	if err := m1.takeCopy(ctx, spec, d1); err != nil {
		t.Fatal(err)
	}
	first := len(hub.layersNow())
	if first < 2 {
		t.Fatalf("copy 1 is %d packs: the test wants more than one", first)
	}

	// The move is planned: machine 2 fetches copy 1 ahead.
	m2 := realStoreManager(t, client)
	m2.liveKnown = true
	ahead := proto.VPSPrefetch{ID: spec.ID, Name: spec.Name, Generation: 1, CopyKey: spec.CopyKey, DiskMB: 256, CopySeq: 1}
	waitAhead := func(seq int64) {
		t.Helper()
		deadline := time.Now().Add(time.Minute)
		for {
			m2.prefetches([]proto.VPSPrefetch{ahead})
			r := m2.prefetchReports()
			if len(r) == 1 && r[0].Seq >= seq {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("fetching ahead: %+v", r)
			}
			time.Sleep(100 * time.Millisecond)
			m2.mu.Lock()
			if run := m2.prefetch[spec.ID]; run != nil && !run.running {
				run.at = time.Time{} // try again now, not in 30 s
			}
			m2.mu.Unlock()
		}
	}
	waitAhead(1)
	pre := m2.preDir(spec.ID)
	if !hasRestore(pre) {
		t.Fatal("no restore notes in the folder fetched ahead")
	}
	if m2.preRoomMB(m2.store.Dir) == 0 {
		t.Fatal("the folder fetched ahead isn't counted as the VPS's room")
	}
	// The sweep leaves it: the move is still planned.
	m2.sweepPre()
	if !exists(pre) {
		t.Fatal("the sweep deleted a folder still being used")
	}

	// It runs on and sends a copy: machine 2 catches up with only that.
	os.WriteFile(filepath.Join(d1.mnt, "hello"), []byte("second\n"), 0o644)
	if err := m1.takeCopy(ctx, spec, d1); err != nil {
		t.Fatal(err)
	}
	before := hub.servedNow()
	ahead.CopySeq = 2
	waitAhead(2)
	after := hub.servedNow()
	for id, n := range after {
		if n > before[id] && before[id] > 0 {
			t.Fatalf("pack %d was fetched again catching up: %v then %v", id, before, after)
		}
	}

	// The drain: it stops and sends its last copy. The move is done: machine 2
	// keeps it (generation 2), and makes its disk from the folder.
	os.WriteFile(filepath.Join(d1.mnt, "last"), []byte("written just before the move\n"), 0o644)
	if err := m1.takeCopy(ctx, spec, d1); err != nil {
		t.Fatal(err)
	}
	vpsdisk.Unmount(d1.mnt)
	hub.mu.Lock()
	hub.gen = 2
	hub.mu.Unlock()
	before = hub.servedNow()
	moved := spec
	moved.Generation, moved.CopySeq = 2, hub.seq
	m2.prefetches(nil) // the control plane lists it no more
	d2, _ := m2.disk(spec.ID)
	if err := m2.makeDisk(moved, d2); err != nil {
		t.Fatalf("its disk on machine 2: %v", err)
	}
	if exists(pre) {
		t.Fatal("the folder fetched ahead is still there")
	}
	if hasRestore(d2.dir) {
		t.Fatal("its restore notes outlived the restore")
	}
	after = hub.servedNow()
	for id, n := range after {
		if n > before[id] && before[id] > 0 {
			t.Fatalf("pack %d was fetched again at the move: %v then %v", id, before, after)
		}
	}
	if err := vpsdisk.MountImage(d2.img, d2.mnt); err != nil {
		t.Fatal(err)
	}
	defer vpsdisk.Unmount(d2.mnt)
	for name, want := range map[string][]byte{"hello": []byte("second\n"), "last": []byte("written just before the move\n"), "big": big} {
		got, err := os.ReadFile(filepath.Join(d2.mnt, name))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s on machine 2: %v (%d bytes)", name, err, len(got))
		}
	}
}

// A move that is called off: the folder fetched ahead goes in the sweep.
func TestPrefetchCalledOff(t *testing.T) {
	quickRestoreTries(t)
	hub, client := newFakeHub(t)
	m := realStoreManager(t, client)
	m.liveKnown = true
	c := newFakeCopies(t, hub, "v-1", 64)
	c.copy([]vpsdisk.PackRef{c.pack(1, blocks(0, 15)...)})
	ahead := proto.VPSPrefetch{ID: "v-1", Name: "box", Generation: 1, CopyKey: base64.StdEncoding.EncodeToString(c.key), DiskMB: 64, CopySeq: 1}
	m.prefetches([]proto.VPSPrefetch{ahead})
	deadline := time.Now().Add(30 * time.Second)
	for {
		if r := m.prefetchReports(); len(r) == 1 && r[0].Seq == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("fetching ahead: %+v", m.prefetchReports())
		}
		time.Sleep(50 * time.Millisecond)
	}
	pre := m.preDir("v-1")
	c.check(filepath.Join(pre, "disk.img"), 64)
	// Another VPS's folder that nobody listed, as a crash may leave.
	stray := m.preDir("v-2")
	os.MkdirAll(stray, 0o700)
	m.prefetches(nil) // the move is off
	if r := m.prefetchReports(); len(r) != 0 {
		t.Fatalf("reports for a move that is off: %+v", r)
	}
	m.sweepPre()
	if exists(pre) || exists(stray) {
		t.Fatalf("left after the sweep: %v %v", exists(pre), exists(stray))
	}
}
