//go:build linux

package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	mrand "math/rand/v2"
	"os"
	"testing"
	"time"

	"github.com/devweekends/meshly-agent/internal/nbd"
	"github.com/devweekends/meshly-agent/internal/wlog"
	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// logRig is a VPS disk served by a disk server (without the kernel: tests
// call it the way the NBD line would), its model, and the hub it ships to.
type logRig struct {
	t     *testing.T
	m     *vpsManager
	hub   *fakeHub
	srv   *diskServer
	d     vpsDisk
	spec  proto.VPSSpec
	model []byte
	r     *mrand.Rand
	flush []byte // the model at the newest flush
}

const rigMB = 64

func newLogRig(t *testing.T, seed uint64) *logRig {
	hub, client := newFakeHub(t)
	hub.diskMB = rigMB
	m := realStoreManager(t, client)
	key := make([]byte, 32)
	rand.Read(key)
	spec := proto.VPSSpec{ID: "v-1", Name: "box", Generation: 1, DiskMB: rigMB, CopyEvery: 60,
		CopyKey: base64.StdEncoding.EncodeToString(key), LagBudget: 0}
	g := &logRig{t: t, m: m, hub: hub, spec: spec, model: make([]byte, rigMB<<20), r: mrand.New(mrand.NewPCG(seed, 1))}
	g.d, _ = m.disk(spec.ID)
	os.MkdirAll(g.d.dir, 0o700)
	f, err := os.OpenFile(g.d.img, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	f.Truncate(rigMB << 20)
	f.Close()
	g.serve(0, true)
	return g
}

// serve starts a disk server on the rig's image, its log going on after
// `after`, as attach would after a restart.
func (g *logRig) serve(after uint64, needCopy bool) {
	g.t.Helper()
	img, err := os.OpenFile(g.d.img, os.O_RDWR, 0)
	if err != nil {
		g.t.Fatal(err)
	}
	lg, err := wlog.Open(g.d.logDir(), after)
	if err != nil {
		g.t.Fatal(err)
	}
	if needCopy {
		lg.Reset(lg.Next() - 1)
	}
	g.srv = &diskServer{id: g.spec.ID, imgPath: g.d.img, img: img, file: nbd.NewFile(img), size: rigMB << 20, log: lg,
		needCopy: needCopy, ceiling: 1 << 40}
	g.m.mu.Lock()
	g.m.servers[g.spec.ID] = g.srv
	g.m.mu.Unlock()
	g.t.Cleanup(func() { lg.Close(); img.Close() })
}

// work does n random writes, trims and zeroings, flushing now and then,
// and ends with a flush.
func (g *logRig) work(n int) {
	g.t.Helper()
	blocks := int64(len(g.model) / wlog.BlockSize)
	for i := 0; i < n; i++ {
		first := g.r.Int64N(blocks - 16)
		count := 1 + g.r.Int64N(16)
		off, size := first*wlog.BlockSize, count*wlog.BlockSize
		var err error
		switch k := g.r.IntN(10); {
		case k < 8:
			b := make([]byte, size)
			for j := range b {
				b[j] = byte(g.r.Uint32())
			}
			copy(g.model[off:], b)
			err = g.srv.WriteAt(b, off)
		case k < 9:
			clear(g.model[off : off+size])
			err = g.srv.Trim(off, size)
		default:
			clear(g.model[off : off+size])
			err = g.srv.WriteZeroes(off, size)
		}
		if err != nil {
			g.t.Fatal(err)
		}
		if g.r.IntN(10) == 0 {
			g.doFlush()
		}
	}
	g.doFlush()
}

func (g *logRig) doFlush() {
	if err := g.srv.Flush(); err != nil {
		g.t.Fatal(err)
	}
	g.flush = append(g.flush[:0], g.model...)
}

// refresh gives the spec what the hub says now, as a sync would.
func (g *logRig) refresh() {
	g.hub.mu.Lock()
	g.spec.CopySeq, g.spec.LogSeq = g.hub.seq, g.hub.logSeq
	g.hub.mu.Unlock()
}

// ship sends batches until the hub has everything flushed (or err).
func (g *logRig) ship() error {
	for i := 0; i < 1000; i++ {
		g.refresh()
		g.srv.mu.Lock()
		g.srv.lastBundle = time.Time{}
		g.srv.mu.Unlock()
		if err := g.m.shipIfDue(context.Background(), g.spec, g.srv); err != nil {
			return err
		}
		st := g.srv.log.State()
		g.srv.mu.Lock()
		done, needCopy := g.srv.hubSeq >= st.Flushed, g.srv.needCopy
		g.srv.mu.Unlock()
		if done || needCopy {
			return nil
		}
	}
	g.t.Fatal("the log never caught up")
	return nil
}

func (g *logRig) copy() {
	g.t.Helper()
	g.refresh()
	if err := g.m.takeCopy(context.Background(), g.spec, g.d); err != nil {
		g.t.Fatalf("copy: %v", err)
	}
}

// restoreElsewhere moves the VPS to another machine (generation 2) and
// returns the disk restored there.
func (g *logRig) restoreElsewhere() ([]byte, uint64) {
	g.t.Helper()
	g.hub.mu.Lock()
	g.hub.gen = 2
	g.hub.mu.Unlock()
	_, client := g.hub, g.m.hub
	m2 := realStoreManager(g.t, client)
	g.refresh()
	spec2 := g.spec
	spec2.Generation = 2
	d2, _ := m2.disk(spec2.ID)
	os.MkdirAll(d2.dir, 0o700)
	if _, err := m2.restore(spec2, d2); err != nil {
		g.t.Fatalf("restore: %v", err)
	}
	b, err := os.ReadFile(d2.img)
	if err != nil {
		g.t.Fatal(err)
	}
	return b, loadDiskState(d2).LogAfter
}

func firstDiff(a, b []byte) int {
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return i
		}
	}
	return -1
}

// The write log end to end: a first copy, batches every few seconds, a
// block written and written back (A, X, A), a later copy, more batches, and
// writes no flush covered: a restore on another machine is the disk exactly
// as it was at its last flush, and the old machine is fenced off.
func TestWriteLogShipsAndRestores(t *testing.T) {
	g := newLogRig(t, 1)
	g.work(200)
	g.copy() // the first: the whole disk, the log starting over at the photo
	if g.hub.seq != 1 || g.srv.needCopy {
		t.Fatalf("first copy: hub copy %d, still needs a copy: %v", g.hub.seq, g.srv.needCopy)
	}
	for round := 0; round < 4; round++ {
		g.work(150)
		if err := g.ship(); err != nil {
			t.Fatal(err)
		}
	}
	if len(g.hub.batches) == 0 || g.hub.logSeq != int64(g.srv.log.State().Flushed) {
		t.Fatalf("after shipping: %d batches, hub at %d, flushed %d", len(g.hub.batches), g.hub.logSeq, g.srv.log.State().Flushed)
	}
	// A block written to X and back to A between two copies.
	off := int64(12345) * wlog.BlockSize
	a := append([]byte(nil), g.model[off:off+wlog.BlockSize]...)
	x := bytes.Repeat([]byte{'X'}, wlog.BlockSize)
	g.srv.WriteAt(x, off)
	copy(g.model[off:], x)
	g.doFlush()
	g.ship()
	g.srv.WriteAt(a, off)
	copy(g.model[off:], a)
	g.doFlush()
	g.ship()
	g.copy() // a later copy: what changed since the first
	if g.hub.seq != 2 || g.hub.photoLog == 0 {
		t.Fatalf("second copy: hub copy %d, its log_seq %d", g.hub.seq, g.hub.photoLog)
	}
	g.work(150)
	g.ship()
	want := append([]byte(nil), g.flush...)
	// Writes no flush covered: not sent, and not in the restore.
	for i := 0; i < 20; i++ {
		b := bytes.Repeat([]byte{'U'}, wlog.BlockSize)
		g.srv.WriteAt(b, int64(i)*wlog.BlockSize)
	}
	if err := g.ship(); err != nil {
		t.Fatal(err)
	}
	got, logAfter := g.restoreElsewhere()
	if i := firstDiff(got, want); i >= 0 || len(got) != len(want) {
		t.Fatalf("the restored disk differs from the disk at its last flush at byte %d", i)
	}
	if logAfter != uint64(g.hub.logSeq) {
		t.Fatalf("the new machine's log goes on after %d, the hub is at %d", logAfter, g.hub.logSeq)
	}
	// The old machine can't send any more.
	g.srv.WriteAt(bytes.Repeat([]byte{'O'}, wlog.BlockSize), 0)
	g.doFlush()
	if err := g.ship(); !errors.Is(err, errFenced) {
		t.Fatalf("the old machine's batch: %v, want fenced", err)
	}
}

// The spec's copy_seq lags behind the copies the machine made (a copy
// doesn't change the desired state's version, so a sync may bring it much
// later). Batches must go on anyway, and no extra copies may be taken: the
// dev stack caught a machine sending a "first" copy every 5 s and no batch.
func TestWriteLogDoesntWaitForTheSpec(t *testing.T) {
	g := newLogRig(t, 5)
	os.WriteFile(g.d.ready, []byte("test\n"), 0o600)
	g.work(50)
	g.copy()
	g.m.mu.Lock()
	g.m.copied[g.spec.ID] = time.Now() // as copyIfDue does when it sends one
	g.m.mu.Unlock()
	stale := g.spec // what the agent still believes: no copy yet
	stale.CopySeq, stale.LogSeq = 0, 0
	ctx := context.Background()
	for round := 0; round < 5; round++ {
		g.work(60)
		for i := 0; i < 50; i++ {
			g.srv.mu.Lock()
			g.srv.lastBundle = time.Time{}
			g.srv.mu.Unlock()
			if err := g.m.shipIfDue(ctx, stale, g.srv); err != nil {
				t.Fatal(err)
			}
		}
		g.m.copyIfDue(ctx, stale)
	}
	if g.hub.seq != 1 {
		t.Fatalf("%d copies taken while the spec lagged, want just the first", g.hub.seq)
	}
	if len(g.hub.batches) == 0 || g.hub.logSeq != int64(g.srv.log.State().Flushed) {
		t.Fatalf("batches while the spec lagged: %d, hub at %d of %d", len(g.hub.batches), g.hub.logSeq, g.srv.log.State().Flushed)
	}
}

// Each way the log can't go on ends in a photo that tells the hub to start
// its log over, and the hub's copy is the disk again: a log past its
// ceiling, a restart that lost the log (its numbers start over below what
// the hub has, so old batches must not be mistaken for new ones), and a hub
// that lost its batches.
func TestWriteLogFallbacks(t *testing.T) {
	g := newLogRig(t, 2)
	g.work(100)
	g.copy()

	// 1. Past the ceiling: the unsent log is dropped, a photo goes instead.
	g.srv.ceiling = 1 << 20
	g.work(300) // several MiB, none sent
	g.refresh()
	g.m.shipIfDue(context.Background(), g.spec, g.srv)
	if !g.srv.needCopy || g.srv.log.State().Bytes > 1<<20 {
		t.Fatalf("past the ceiling: needs a copy %v, log %d bytes", g.srv.needCopy, g.srv.log.State().Bytes)
	}
	batchesBefore := len(g.hub.batches)
	if g.ship(); len(g.hub.batches) != batchesBefore {
		t.Fatal("a batch went while a photo was due")
	}
	g.copy()
	if g.srv.needCopy {
		t.Fatal("still needs a copy after one")
	}
	g.srv.ceiling = 1 << 40
	g.work(100)
	if err := g.ship(); err != nil {
		t.Fatal(err)
	}
	hubAt := g.hub.logSeq

	// 2. The computer restarted without a clean stop, and the log's numbers
	// start over below the hub's (its state said less than the hub has).
	g.srv.log.Close()
	g.srv.img.Close()
	os.RemoveAll(g.d.logDir())
	if hubAt < 100 {
		t.Fatalf("the hub's log is only at %d", hubAt)
	}
	g.serve(uint64(hubAt)-60, true)
	g.work(10)
	g.copy() // the photo is below the hub's newest record: it must forget those past it
	if g.hub.logSeq >= hubAt || g.srv.needCopy {
		t.Fatalf("after the restart's photo the hub's log is at %d (was %d)", g.hub.logSeq, hubAt)
	}
	// New records reuse numbers the old log had: they must be taken, not
	// mistaken for batches the hub has.
	g.work(150)
	if err := g.ship(); err != nil {
		t.Fatal(err)
	}
	if g.hub.logSeq <= hubAt {
		t.Fatalf("the new log didn't pass the old numbers: hub at %d, old %d", g.hub.logSeq, hubAt)
	}

	// 3. The hub lost its newest batches: a gap, then a photo.
	g.hub.mu.Lock()
	g.hub.batches = g.hub.batches[:0]
	g.hub.logSeq = g.hub.photoLog
	g.hub.mu.Unlock()
	g.work(50)
	g.ship()
	if !g.srv.needCopy || g.hub.refused["gap"] == 0 {
		t.Fatalf("a hub that lost batches: needs a copy %v, gaps %d", g.srv.needCopy, g.hub.refused["gap"])
	}
	g.copy()
	g.work(60)
	if err := g.ship(); err != nil {
		t.Fatal(err)
	}
	want := append([]byte(nil), g.flush...)
	got, _ := g.restoreElsewhere()
	if i := firstDiff(got, want); i >= 0 {
		t.Fatalf("after the fallbacks the restored disk differs at byte %d", i)
	}
}

// Writes slow down only while the backlog would take longer than 70% of
// the budget to send, to 80% of the upload rate; lag is the age of the
// oldest flushed write the hub lacks.
func TestThrottleAndLag(t *testing.T) {
	dir := t.TempDir()
	lg, err := wlog.Open(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lg.Close()
	s := &diskServer{id: "v-1", log: lg}
	s.rate, s.budget, s.appended = 1<<20, 10*time.Second, 9<<20 // 9 s to send, past 7 s
	start := time.Now()
	s.slow(64 << 10)
	if d := time.Since(start); d < 60*time.Millisecond || !s.throttled {
		t.Fatalf("a write past the budget waited %s (throttled %v), want about 78 ms", d, s.throttled)
	}
	s.appended = 6 << 20 // 6 s: within the budget
	start = time.Now()
	s.slow(64 << 10)
	if d := time.Since(start); d > 10*time.Millisecond || s.throttled {
		t.Fatalf("a write within the budget waited %s", d)
	}
	s.budget, s.appended = 0, 100<<20 // never slowed
	start = time.Now()
	s.slow(64 << 10)
	if time.Since(start) > 10*time.Millisecond {
		t.Fatal("a budget of 0 slowed a write")
	}
	// Lag: from the oldest unsent flush; gone once the hub has it.
	s.appended, s.acked, s.rate = 0, 0, 0
	s.appended = 1000
	s.noteFlush(5)
	time.Sleep(60 * time.Millisecond) // flushes closer than 50 ms share a mark
	s.appended = 3000
	s.noteFlush(9)
	if lag, backlog := s.lag(); lag < 55*time.Millisecond || backlog != 3000 {
		t.Fatalf("lag %s, backlog %d", lag, backlog)
	}
	s.hubHas(5, 100*time.Millisecond)
	if lag, backlog := s.lag(); lag > 25*time.Millisecond || backlog != 2000 || s.rate != 10000 {
		t.Fatalf("after the hub got 5: lag %s, backlog %d, rate %.0f", lag, backlog, s.rate)
	}
	s.hubHas(9, 0)
	if lag, backlog := s.lag(); lag != 0 || backlog != 0 {
		t.Fatalf("after the hub got all: lag %s, backlog %d", lag, backlog)
	}
}
