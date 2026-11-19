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
	"sync"
	"testing"
	"time"

	"fyp/internal/proto"
	"fyp/internal/vpsdisk"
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
}

type fakeBatch struct {
	id, from, to int64
	body         []byte
}

func newFakeHub(t *testing.T) (*fakeHub, *hubClient) {
	h := &fakeHub{gen: 1, packs: map[int64][]byte{}, diskMB: 256, refused: map[string]int{}}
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
		w.Write(h.packs[id])
	})
	srv := httptest.NewServer(mux)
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
	st := m.ensureStore()
	if st == nil {
		t.Fatalf("store: %s", m.storeErr)
	}
	t.Cleanup(func() { vpsdisk.Unmount(st.Dir) })
	return m
}

// A VPS's disk goes to the control plane as a full copy, then as what
// changed; a machine that gets it restores the very same files, and goes on
// from that copy. An old machine is fenced off, and a broken chain heals with
// a full copy.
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
