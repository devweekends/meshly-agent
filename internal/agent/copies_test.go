//go:build linux

package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
	"github.com/devweekends/meshly-control-plane/pkg/vpsdisk"
)

// fakeHub is the control plane's copy endpoints in memory: the same rules
// (the generation that keeps the VPS, the base a copy builds on), none of the
// database.
type fakeHub struct {
	mu        sync.Mutex
	gen, seq  int64
	packs     map[int64][]byte
	layers    []vpsdisk.Manifest
	unchanged int
	fulls     int
	blocks    []int // blocks sent per copy
	diskMB    int
	// the write log (decision 0022), with the control plane's rules
	logSeq   int64 // the newest record it has
	photoLog int64 // the newest copy's log_seq
	batches  []fakeBatch
	refused  map[string]int // log answers other than 200, by error
	nows     []int64        // each copy's (or unchanged copy's) Now (decision 0039)
	// packFails: how many more times a pack's fetch fails (503), by pack;
	// served: how many times each was handed out.
	packFails map[int64]int
	served    map[int64]int
	// volumeCalls: requests on a sandbox volume's paths (decision 0067),
	// which it answers as a VPS's.
	volumeCalls int
}

type fakeBatch struct {
	id, from, to int64
	body         []byte
}

func newFakeHub(t *testing.T) (*fakeHub, *hubClient) {
	h := &fakeHub{gen: 1, packs: map[int64][]byte{}, diskMB: 256, refused: map[string]int{}, packFails: map[int64]int{}, served: map[int64]int{}}
	logReply := func(w http.ResponseWriter, code int, a proto.VPSLogAnswer) {
		if code != 200 {
			h.refused[a.Error]++
		}
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(a)
	}
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, code int, a proto.VPSCopyAnswer) {
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(a)
	}
	fenced := func(r *http.Request) bool {
		g, _ := strconv.ParseInt(r.URL.Query().Get("generation"), 10, 64)
		return g != h.gen
	}
	mux.HandleFunc("PUT /agent/v1/vps/{id}/packs/{name}", func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		if fenced(r) {
			reply(w, 409, proto.VPSCopyAnswer{Error: "fenced"})
			return
		}
		b, _ := io.ReadAll(r.Body)
		id := int64(len(h.packs) + 1)
		h.packs[id] = b
		reply(w, 200, proto.VPSCopyAnswer{PackID: id, CopySeq: h.seq})
	})
	mux.HandleFunc("POST /agent/v1/vps/{id}/copies", func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		var c proto.VPSCopy
		json.NewDecoder(r.Body).Decode(&c)
		h.nows = append(h.nows, c.Now)
		switch {
		case c.Generation != h.gen:
			reply(w, 409, proto.VPSCopyAnswer{Error: "fenced", CopySeq: h.seq})
			return
		case c.Base != h.seq || (!c.Unchanged && c.Seq != h.seq+1):
			reply(w, 409, proto.VPSCopyAnswer{Error: "base", CopySeq: h.seq})
			return
		case c.Unchanged:
			h.unchanged++
			reply(w, 200, proto.VPSCopyAnswer{CopySeq: h.seq})
			return
		}
		m := vpsdisk.Manifest{Zeros: c.Zeros}
		for _, p := range c.Packs {
			m.Packs = append(m.Packs, vpsdisk.PackRef{Pack: p.Pack, Blocks: p.Blocks})
		}
		if c.Full {
			h.layers = nil
			h.fulls++
		}
		h.layers = append(h.layers, m)
		h.blocks = append(h.blocks, m.Blocks())
		h.seq = c.Seq
		h.photoLog = c.LogSeq
		if c.LogReset {
			h.logSeq = c.LogSeq
			var keep []fakeBatch
			for _, b := range h.batches {
				if b.to <= c.LogSeq {
					keep = append(keep, b)
				}
			}
			h.batches = keep
		} else {
			h.logSeq = max(h.logSeq, c.LogSeq)
		}
		reply(w, 200, proto.VPSCopyAnswer{CopySeq: h.seq})
	})
	mux.HandleFunc("GET /agent/v1/vps/{id}/copy", func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		out := proto.VPSCopyMap{Seq: h.seq, DiskMB: h.diskMB, BlockSize: vpsdisk.BlockSize, LogSeq: h.photoLog}
		for _, p := range vpsdisk.FullManifest(vpsdisk.Merge(h.layers...)).Packs {
			out.Packs = append(out.Packs, proto.VPSPackRef{Pack: p.Pack, Blocks: p.Blocks, Pos: p.Pos})
		}
		end := h.photoLog
		for _, b := range h.batches { // in the order kept, which is log order
			if b.to <= end {
				continue
			}
			if b.from > end+1 {
				break
			}
			out.Log = append(out.Log, proto.VPSLogRef{ID: b.id, From: b.from, To: b.to})
			end = b.to
		}
		json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("POST /agent/v1/vps/{id}/log", func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		q := r.URL.Query()
		from, _ := strconv.ParseInt(q.Get("from"), 10, 64)
		to, _ := strconv.ParseInt(q.Get("to"), 10, 64)
		switch {
		case fenced(r):
			logReply(w, 409, proto.VPSLogAnswer{Error: "fenced"})
			return
		case h.seq == 0:
			logReply(w, 409, proto.VPSLogAnswer{Error: "base", LogSeq: h.logSeq})
			return
		case to <= h.logSeq:
			logReply(w, 200, proto.VPSLogAnswer{LogSeq: h.logSeq})
			return
		case from > h.logSeq+1:
			logReply(w, 409, proto.VPSLogAnswer{Error: "gap", LogSeq: h.logSeq})
			return
		}
		b, _ := io.ReadAll(r.Body)
		h.batches = append(h.batches, fakeBatch{id: int64(len(h.batches) + 1000), from: from, to: to, body: b})
		h.logSeq = to
		logReply(w, 200, proto.VPSLogAnswer{LogSeq: to})
	})
	mux.HandleFunc("GET /agent/v1/vps/{id}/log/{batch}", func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		id, _ := strconv.ParseInt(r.PathValue("batch"), 10, 64)
		for _, b := range h.batches {
			if b.id == id {
				w.Write(b.body)
				return
			}
		}
		http.NotFound(w, r)
	})
	mux.HandleFunc("GET /agent/v1/vps/{id}/packs/{pack}", func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		id, _ := strconv.ParseInt(r.PathValue("pack"), 10, 64)
		if fenced(r) {
			reply(w, 409, proto.VPSCopyAnswer{Error: "fenced"})
			return
		}
		if h.packFails[id] > 0 {
			h.packFails[id]--
			reply(w, 503, proto.VPSCopyAnswer{Error: "the link dropped"})
			return
		}
		b, ok := h.packs[id]
		if !ok {
			http.NotFound(w, r)
			return
		}
		h.served[id]++
		w.Write(b)
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rest, ok := strings.CutPrefix(r.URL.Path, "/agent/v1/volumes/"); ok {
			h.mu.Lock()
			h.volumeCalls++
			h.mu.Unlock()
			r.URL.Path = "/agent/v1/vps/" + rest
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return h, &hubClient{base: srv.URL, token: "t", http: srv.Client()}
}

// realStoreManager is a VPS manager with a real store (an XFS image, as in
// WSL): it needs root and mkfs.xfs.
func realStoreManager(t *testing.T, hub *hubClient) *vpsManager {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root (loop devices and mounts)")
	}
	if _, err := exec.LookPath("mkfs.xfs"); err != nil {
		t.Skip("needs mkfs.xfs (xfsprogs)")
	}
	m := newVPSManager("podman", "m-1", t.TempDir(), 2, nil)
	m.hub = hub
	m.reserveMB = 0 // a 2 GB store is always "short": set-aside disks stay until a test says
	st := m.ensureStore()
	if st == nil {
		t.Fatalf("store: %s", m.storeErr)
	}
	t.Cleanup(func() { vpsdisk.Unmount(st.Dir) })
	return m
}

// Decision 0023 on real disks. laptop-1 keeps the disk of the placement that
// saved last, with a file it never sent: when the VPS comes back, it
// continues from that disk and keeps the file, its copies going on as
// changes. Then laptop-2 runs it and saves; when it comes back to laptop-1
// once more, laptop-1's disk is older: it is set aside (its unsent file kept
// there) and the VPS is restored from the newest copy, laptop-2's work in it.
func TestOlderDiskContinuedOrSetAside(t *testing.T) {
	hub, client := newFakeHub(t)
	m := realStoreManager(t, client)
	key := make([]byte, 32)
	rand.Read(key)
	spec := proto.VPSSpec{ID: "v-1", Name: "box", Generation: 1, DiskMB: 256, CopyEvery: 1, CopyKey: base64.StdEncoding.EncodeToString(key)}
	d, _ := m.disk(spec.ID)
	os.MkdirAll(d.dir, 0o700)
	if err := vpsdisk.CreateImage(d.img, 256); err != nil {
		t.Fatal(err)
	}
	saveDiskOwner(d, 1, "m-1")
	os.WriteFile(d.ready, []byte("made\n"), 0o600)
	files := func(dd vpsDisk, write map[string]string, want map[string]bool) {
		t.Helper()
		if err := vpsdisk.MountImage(dd.img, dd.mnt); err != nil {
			t.Fatal(err)
		}
		defer vpsdisk.Unmount(dd.mnt)
		for name, body := range write {
			if err := os.WriteFile(filepath.Join(dd.mnt, name), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		for name, there := range want {
			if _, err := os.Stat(filepath.Join(dd.mnt, name)); (err == nil) != there {
				t.Fatalf("%s: there %v, want %v", name, err == nil, there)
			}
		}
	}
	ctx := context.Background()
	files(d, map[string]string{"saved": "in copy 1"}, nil)
	if err := m.takeCopy(ctx, spec, d); err != nil || hub.seq != 1 {
		t.Fatalf("first copy: %v (hub at %d)", err, hub.seq)
	}
	files(d, map[string]string{"unsent": "laptop-1 went offline before sending this"}, nil)

	// The VPS went to laptop-2 (2), which saved nothing, and is back (3).
	hub.gen = 3
	back := spec
	back.Generation, back.CopySeq, back.AdoptGen = 3, 1, 1
	if v, gen := diskVerdict(back, d); v != diskAdopt || gen != 1 {
		t.Fatalf("laptop-1's disk, the newest: %s %d", v, gen)
	}
	if err := m.adoptDisk(back, d, 1); err != nil {
		t.Fatal(err)
	}
	files(d, map[string]string{"more": "after coming back"}, map[string]bool{"saved": true, "unsent": true})
	if err := m.takeCopy(ctx, back, d); err != nil || hub.seq != 2 || hub.fulls != 1 {
		t.Fatalf("its next copy: %v (hub at %d, %d full): changes only, on the same chain", err, hub.seq, hub.fulls)
	}

	// laptop-2 gets it (4), restores, and saves its own work.
	m2 := realStoreManager(t, client)
	hub.gen = 4
	l2 := spec
	l2.Generation, l2.CopySeq, l2.AdoptGen = 4, 2, 3
	d2, _ := m2.disk(spec.ID)
	if err := m2.makeDisk(l2, d2); err != nil {
		t.Fatalf("laptop-2's restore: %v", err)
	}
	files(d2, map[string]string{"laptop-2": "work on laptop-2"}, map[string]bool{"unsent": true, "more": true})
	if err := m2.takeCopy(ctx, l2, d2); err != nil || hub.seq != 3 {
		t.Fatalf("laptop-2's copy: %v (hub at %d)", err, hub.seq)
	}

	// Back on laptop-1 (5): its disk is older now. Set aside, then restored.
	files(d, map[string]string{"unsent-2": "laptop-1 never sent this either"}, nil)
	hub.gen = 5
	again := spec
	again.Generation, again.CopySeq, again.AdoptGen = 5, 3, 4
	v, gen := diskVerdict(again, d)
	if v != diskOld || gen != 3 {
		t.Fatalf("laptop-1's disk, older now: %s %d", v, gen)
	}
	if err := m.takeCopy(ctx, again, d); !errors.Is(err, errNotOwnDisk) {
		t.Fatalf("a copy from the older disk: %v", err)
	}
	if err := m.setAside(again.ID, d, gen, "test"); err != nil {
		t.Fatal(err)
	}
	if err := m.makeDisk(again, d); err != nil {
		t.Fatalf("the restore: %v", err)
	}
	files(d, nil, map[string]bool{"saved": true, "unsent": true, "more": true, "laptop-2": true, "unsent-2": false})
	aside := m.asideDirs(again.ID)
	if len(aside) != 1 {
		t.Fatalf("set aside: %v", aside)
	}
	old := vpsDisk{img: filepath.Join(aside[0], "disk.img"), mnt: filepath.Join(t.TempDir(), "old")}
	files(old, nil, map[string]bool{"unsent-2": true, "laptop-2": false})
}

// A planned move's last copy (decision 0024) holds everything the stopped
// disk saved, even what never went in a batch; the hub's log starts over
// after it, so no older batch is applied on top of it in the restore.
func TestDrainSendsEverything(t *testing.T) {
	hub, client := newFakeHub(t)
	m := realStoreManager(t, client)
	key := make([]byte, 32)
	rand.Read(key)
	spec := proto.VPSSpec{ID: "v-1", Name: "box", Generation: 1, DiskMB: 256, CopyEvery: 1, CopyKey: base64.StdEncoding.EncodeToString(key)}
	d, _ := m.disk(spec.ID)
	os.MkdirAll(d.dir, 0o700)
	if err := vpsdisk.CreateImage(d.img, 256); err != nil {
		t.Fatal(err)
	}
	saveDiskOwner(d, 1, "m-1")
	os.WriteFile(d.ready, []byte("made\n"), 0o600)
	write := func(name, body string) {
		t.Helper()
		if err := vpsdisk.MountImage(d.img, d.mnt); err != nil {
			t.Fatal(err)
		}
		defer vpsdisk.Unmount(d.mnt)
		if err := os.WriteFile(filepath.Join(d.mnt, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("first", "in copy 1")
	if err := m.takeCopy(context.Background(), spec, d); err != nil {
		t.Fatal(err)
	}
	write("first", "rewritten, and only in a batch (as if): an old batch must not undo the last copy")
	write("unsent", "never in a batch")
	// As if its disk had been served through NBD: the hub has a batch.
	saveDiskState(d, diskState{Mode: "nbd", Clean: true, LogAfter: 7})
	hub.mu.Lock()
	hub.batches = append(hub.batches, fakeBatch{id: 1000, from: 1, to: 7, body: []byte("old")})
	hub.logSeq = 7
	hub.mu.Unlock()

	spec.Drain, spec.CopySeq = true, 1
	if err := m.drain(spec); err != nil {
		t.Fatal(err)
	}
	if dm := m.drained["v-1"]; dm.gen != 1 || dm.seq != 2 || hub.seq != 2 || len(hub.batches) != 0 || hub.logSeq != 0 {
		t.Fatalf("drained %+v; hub at copy %d, %d batches, log %d", dm, hub.seq, len(hub.batches), hub.logSeq)
	}
	// The other machine restores it: every file, as it was when it stopped.
	m2 := realStoreManager(t, client)
	hub.gen = 2
	moved := spec
	moved.Generation, moved.CopySeq, moved.Drain = 2, 2, false
	d2, _ := m2.disk(spec.ID)
	if err := m2.makeDisk(moved, d2); err != nil {
		t.Fatal(err)
	}
	if err := vpsdisk.MountImage(d2.img, d2.mnt); err != nil {
		t.Fatal(err)
	}
	defer vpsdisk.Unmount(d2.mnt)
	for name, want := range map[string]string{"first": "rewritten, and only in a batch (as if): an old batch must not undo the last copy",
		"unsent": "never in a batch"} {
		if b, err := os.ReadFile(filepath.Join(d2.mnt, name)); err != nil || string(b) != want {
			t.Fatalf("%s after the move: %v %q", name, err, b)
		}
	}
}

// A VPS's disk goes to the control plane as a full copy, then as what
// changed; a machine that gets it restores the very same files, and goes on
// from that copy. An old machine is fenced off, and a broken chain heals with
// a full copy.
// A snapshot waits for a copy (decision 0039): one goes at once, whatever
// the usual time, says which request it answers, and isn't sent again.
func TestCopyNow(t *testing.T) {
	hub, client := newFakeHub(t)
	m := realStoreManager(t, client)
	key := make([]byte, 32)
	rand.Read(key)
	spec := proto.VPSSpec{ID: "v-1", Name: "box", Generation: 1, DiskMB: 256, CopyEvery: 3600, CopyKey: base64.StdEncoding.EncodeToString(key)}
	d, _ := m.disk(spec.ID)
	os.MkdirAll(d.dir, 0o700)
	if err := vpsdisk.CreateImage(d.img, 256); err != nil {
		t.Fatal(err)
	}
	if err := vpsdisk.MountImage(d.img, d.mnt); err != nil {
		t.Fatal(err)
	}
	defer vpsdisk.Unmount(d.mnt)
	os.WriteFile(d.ready, []byte("test\n"), 0o600)
	saveDiskOwner(d, 1, m.machine)
	ctx := context.Background()
	m.copyIfDue(ctx, spec) // its first copy: due
	m.copyIfDue(ctx, spec) // the next isn't, for an hour
	if hub.seq != 1 || len(hub.nows) != 1 || hub.nows[0] != 0 {
		t.Fatalf("usual copies: seq %d, nows %v", hub.seq, hub.nows)
	}
	os.WriteFile(filepath.Join(d.mnt, "after"), []byte("written after the request\n"), 0o644)
	spec.CopyNow = 1
	m.copyIfDue(ctx, spec)
	if len(hub.nows) != 2 || hub.nows[1] != 1 || hub.seq != 2 {
		t.Fatalf("a copy now: seq %d, nows %v", hub.seq, hub.nows)
	}
	m.copyIfDue(ctx, spec) // answered: not again
	if len(hub.nows) != 2 {
		t.Fatalf("answered twice: %v", hub.nows)
	}
	// Nothing written since: an unchanged copy answers too.
	spec.CopyNow = 2
	m.copyIfDue(ctx, spec)
	if len(hub.nows) != 3 || hub.nows[2] != 2 {
		t.Fatalf("an unchanged copy now: %v (unchanged %d)", hub.nows, hub.unchanged)
	}
}

func TestCopiesAndRestore(t *testing.T) {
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
	write := func(root, name string, b []byte) {
		if err := os.WriteFile(filepath.Join(root, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	big, more := make([]byte, 3<<20), make([]byte, 1<<20)
	rand.Read(big)
	rand.Read(more)
	write(d1.mnt, "a", big)
	write(d1.mnt, "hello", []byte("first\n"))
	ctx := context.Background()

	if err := m1.takeCopy(ctx, spec, d1); err != nil {
		t.Fatalf("first copy: %v", err)
	}
	if hub.seq != 1 || hub.fulls != 1 {
		t.Fatalf("first copy: seq %d, %d full", hub.seq, hub.fulls)
	}
	write(d1.mnt, "b", more)
	write(d1.mnt, "hello", []byte("second\n"))
	os.Remove(filepath.Join(d1.mnt, "a"))
	if err := m1.takeCopy(ctx, spec, d1); err != nil {
		t.Fatalf("second copy: %v", err)
	}
	if hub.seq != 2 || hub.fulls != 1 || hub.blocks[1] >= hub.blocks[0] {
		t.Fatalf("second copy: seq %d, %d full, blocks %v", hub.seq, hub.fulls, hub.blocks)
	}
	// Nothing written: no copy, or only the few blocks ext4 itself rewrites
	// when it is frozen and thawed (its superblock: a flag and a time).
	if err := m1.takeCopy(ctx, spec, d1); err != nil {
		t.Fatalf("a copy with nothing changed: %v", err)
	}
	if n := len(hub.blocks); hub.unchanged != 1 && (n != 3 || hub.blocks[2] > 4) {
		t.Fatalf("a copy with nothing changed sent %v blocks (%d unchanged)", hub.blocks, hub.unchanged)
	}

	// Another machine keeps it now: this one is fenced off.
	hub.gen = 2
	if err := m1.takeCopy(ctx, spec, d1); !errors.Is(err, errFenced) {
		t.Fatalf("an old machine's copy: %v", err)
	}

	// The other machine restores the newest copy: the same files.
	m2 := realStoreManager(t, client)
	newest := hub.seq
	spec2 := spec
	spec2.Generation, spec2.CopySeq = 2, newest
	d2, _ := m2.disk(spec.ID)
	os.MkdirAll(d2.dir, 0o700)
	seq, err := m2.restore(spec2, d2)
	if err != nil || seq != newest {
		t.Fatalf("restore: %d (newest %d) %v", seq, newest, err)
	}
	if err := vpsdisk.MountImage(d2.img, d2.mnt); err != nil {
		t.Fatal(err)
	}
	defer vpsdisk.Unmount(d2.mnt)
	for name, want := range map[string][]byte{"hello": []byte("second\n"), "b": more} {
		got, err := os.ReadFile(filepath.Join(d2.mnt, name))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("restored %s: %v (%d bytes)", name, err, len(got))
		}
	}
	if _, err := os.Stat(filepath.Join(d2.mnt, "a")); !os.IsNotExist(err) {
		t.Fatal("a deleted file came back")
	}
	// It goes on from the restored copy: changes only, not the whole disk.
	write(d2.mnt, "third", []byte("on the new machine\n"))
	if err := m2.takeCopy(ctx, spec2, d2); err != nil || hub.seq != newest+1 || hub.fulls != 1 {
		t.Fatalf("a copy after the restore: %v, seq %d, %d full", err, hub.seq, hub.fulls)
	}
	// A chain that doesn't match (the control plane has other copies): the next
	// copy is the whole disk, built on the control plane's newest.
	hub.seq = 99
	if err := m2.takeCopy(ctx, spec2, d2); !errors.Is(err, errBase) {
		t.Fatalf("a copy on the wrong base: %v", err)
	}
	time.Sleep(10 * time.Millisecond)
	if err := m2.takeCopy(ctx, spec2, d2); err != nil || hub.seq != 100 || hub.fulls != 2 {
		t.Fatalf("the healing copy: %v, seq %d, %d full", err, hub.seq, hub.fulls)
	}
}
