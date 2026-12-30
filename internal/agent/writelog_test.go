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

// Writes slow down only past 70% of the budget, by the lag or by how long
// the backlog takes to leave; then to a share of what leaves, smaller the
// further over, and only the floor at the budget. A write that has waited
// paceHold goes on at once.
func TestPaceFor(t *testing.T) {
	const mb = 1 << 20
	b := 10 * time.Second
	for _, c := range []struct {
		name    string
		budget  time.Duration
		lag     time.Duration
		backlog int64
		drain   float64
		want    float64
	}{
		{"no budget", 0, time.Hour, 100 * mb, mb, 0},
		{"within, by the lag", b, 6 * time.Second, 0, 0, 0},
		{"within, by the backlog", b, time.Second, 6 * mb, mb, 0},
		{"over by the lag, nothing known leaves", b, 8 * time.Second, 0, 0, throttleFloor},
		{"just past 70%", b, 0, 7*mb + mb/100, mb, 0.8 * mb * (1 - 0.701) / 0.3},
		{"at 90%", b, 0, 9 * mb, mb, 0.8 * mb / 3},
		{"the lag counts when it says more", b, 9 * time.Second, mb, mb, 0.8 * mb / 3},
		{"past the budget", b, 0, 20 * mb, mb, throttleFloor},
	} {
		got := paceFor(c.budget, c.lag, c.backlog, c.drain)
		if d := got - c.want; d > c.want/50+1 || d < -c.want/50-1 {
			t.Errorf("%s: %.0f bytes a second, want %.0f", c.name, got, c.want)
		}
	}
}

// What leaves is what the uploads answered in the window cleared, over the
// wall clock from the first of them; known only once a big one is among
// them; older ones don't count.
func TestDrain(t *testing.T) {
	now := time.Unix(1e9, 0)
	s := &diskServer{}
	if d := s.drainLocked(now); d != 0 {
		t.Fatalf("no uploads: %.0f", d)
	}
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	s.uploads = []upload{{start: ago(10 * time.Second), end: ago(9 * time.Second), bytes: 1000}}
	if d := s.drainLocked(now); d != 0 {
		t.Fatalf("small uploads only: %.0f", d)
	}
	s.uploads = []upload{
		{start: ago(5 * time.Minute), end: ago(4 * time.Minute), bytes: 100 << 20, big: true}, // too old
		{start: ago(20 * time.Second), end: ago(12 * time.Second), bytes: 8 << 20, big: true},
		{start: ago(10 * time.Second), end: ago(2 * time.Second), bytes: 8 << 20, big: true},
	}
	if d, want := s.drainLocked(now), float64(16<<20)/20; d < want*0.99 || d > want*1.01 {
		t.Fatalf("drain %.0f, want %.0f (16 MB over 20 s)", d, want)
	}
	// With a budget, a batch is small enough to go in a quarter of it.
	s.budget = 40 * time.Second
	if got, want := s.batchMaxAt(now), int64(float64(16<<20)/20*10); got < want-1 || got > want+1 {
		t.Fatalf("batch max %d, want %d", got, want)
	}
	s.budget = 0
	if got := s.batchMaxAt(now); got != bundleMax {
		t.Fatalf("batch max without a budget: %d", got)
	}
}

// slow holds a write only past the budget, never one that has waited
// paceHold, and never with a budget of 0; lag is the age of the oldest
// flushed write the hub lacks.
func TestThrottleAndLag(t *testing.T) {
	dir := t.TempDir()
	lg, err := wlog.Open(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lg.Close()
	s := &diskServer{id: "v-1", log: lg}
	now := time.Now()
	// 1 MB/s leaves; 9 MB waits: 9 s of a 10 s budget.
	s.uploads = []upload{{start: now.Add(-10 * time.Second), end: now, bytes: 10 << 20, big: true}}
	s.budget, s.appended = 10*time.Second, 9<<20
	start := time.Now()
	s.slow(64<<10, 0)
	// 0.8 × (1 − 0.9)/0.3 of 1 MB/s: 64 KB takes about 0.23 s.
	if d := time.Since(start); d < 150*time.Millisecond || d > time.Second || !s.throttled {
		t.Fatalf("a write past 70%% of the budget waited %s (throttled %v), want about 0.23 s", d, s.throttled)
	}
	start = time.Now()
	s.slow(64<<10, paceHold)
	if d := time.Since(start); d > 10*time.Millisecond {
		t.Fatalf("a write that had waited %s already was held %s more", paceHold, d)
	}
	s.appended = 6 << 20 // 6 s: within the budget
	start = time.Now()
	s.slow(64<<10, 0)
	if d := time.Since(start); d > 10*time.Millisecond || s.throttled {
		t.Fatalf("a write within the budget waited %s", d)
	}
	s.budget, s.appended = 0, 100<<20 // never slowed
	start = time.Now()
	s.slow(64<<10, 0)
	if time.Since(start) > 10*time.Millisecond {
		t.Fatal("a budget of 0 slowed a write")
	}
	// Lag: from the oldest unsent flush; gone once the hub has it.
	s.appended, s.acked, s.uploads = 0, 0, nil
	s.appended = 1000
	s.noteFlush(5)
	time.Sleep(60 * time.Millisecond) // flushes closer than 50 ms share a mark
	s.appended = 3000
	s.noteFlush(9)
	if lag, backlog := s.lag(); lag < 55*time.Millisecond || backlog != 3000 {
		t.Fatalf("lag %s, backlog %d", lag, backlog)
	}
	sent := time.Now()
	s.hubHas(5, &upload{start: sent.Add(-100 * time.Millisecond), end: sent, big: true})
	if lag, backlog := s.lag(); lag > 25*time.Millisecond || backlog != 2000 || len(s.uploads) != 1 || s.uploads[0].bytes != 1000 {
		t.Fatalf("after the hub got 5: lag %s, backlog %d, uploads %+v", lag, backlog, s.uploads)
	}
	s.hubHas(9, nil) // a copy: it isn't an upload of the log
	if lag, backlog := s.lag(); lag != 0 || backlog != 0 || len(s.uploads) != 1 {
		t.Fatalf("after the hub got all: lag %s, backlog %d", lag, backlog)
	}
}

// The lag budget holds (F-2 in the VPS move test of 2026-12-25): a VPS that
// would write 3 MB/s on a 1.25 MB/s upload, with a budget of 30 s, and for
// three minutes a copy taking half the link. Simulated in steps of 10 ms:
// the shipper sends one batch at a time, as logLoop does, each taking the
// round trip and its bytes over the link; the VPS writes at the pace slow
// allows, with a flush twice a second.
func TestThrottleHoldsTheBudget(t *testing.T) {
	const (
		step   = 10 * time.Millisecond
		link   = 1.25e6 // bytes a second
		wants  = 3e6    // what the VPS would write a second
		budget = 30 * time.Second
		rtt    = 300 * time.Millisecond
	)
	s := &diskServer{budget: budget}
	t0 := time.Unix(1e9, 0)
	type inFlight struct {
		start      time.Time
		upto       uint64
		left       float64 // bytes still to go
		big        bool
		answeredAt time.Time
	}
	var (
		seq          uint64
		lastFlush    = t0
		lastBundle   = t0
		cur          *inFlight
		worst        [3]time.Duration // before the copy, while it goes, after it
		wroteSteady  float64
		steadyFrom   = t0.Add(time.Minute)
		throttledFor time.Duration
	)
	for now := t0; now.Sub(t0) < 10*time.Minute; now = now.Add(step) {
		share := 1.0 // of the link, for the log
		at := now.Sub(t0)
		if at >= 2*time.Minute && at < 5*time.Minute {
			share = 0.5 // a copy goes alongside
		}
		lag, backlog := s.lagLocked(now)
		switch {
		case at >= time.Minute && at < 2*time.Minute:
			worst[0] = max(worst[0], lag)
		case at >= 2*time.Minute && at < 5*time.Minute:
			worst[1] = max(worst[1], lag)
		case at >= 6*time.Minute:
			worst[2] = max(worst[2], lag)
		}
		rate := wants
		if bps := paceFor(s.budget, lag, backlog, s.drainLocked(now)); bps > 0 {
			rate = min(wants, bps)
			throttledFor += step
		}
		n := rate * step.Seconds()
		s.appended += int64(n)
		if now.After(steadyFrom) {
			wroteSteady += n
		}
		if now.Sub(lastFlush) >= 500*time.Millisecond {
			seq++
			s.marks = append(s.marks, flushMark{seq: seq, at: now, cum: s.appended})
			lastFlush = now
		}
		if cur != nil {
			if cur.left > 0 {
				cur.left -= link * share * step.Seconds()
				if cur.left <= 0 {
					cur.answeredAt = now.Add(rtt)
				}
			}
			if cur.left <= 0 && !now.Before(cur.answeredAt) {
				s.hubHas(cur.upto, &upload{start: cur.start, end: now, big: cur.big})
				cur, lastBundle = nil, now
			}
		}
		if cur == nil && len(s.marks) > 0 && (backlog >= bundleSoon || now.Sub(lastBundle) >= bundleEvery) {
			// The marks a batch of at most batchMax covers (at least one).
			limit := s.batchMaxAt(now)
			upto, size := s.marks[0].seq, s.marks[0].cum-s.acked
			for _, m := range s.marks[1:] {
				if m.cum-s.acked > limit {
					break
				}
				upto, size = m.seq, m.cum-s.acked
			}
			cur = &inFlight{start: now, upto: upto, left: float64(size), big: backlog >= bundleSoon}
		}
	}
	steady := wroteSteady / (9 * 60)
	r := func(d time.Duration) time.Duration { return d.Round(100 * time.Millisecond) }
	t.Logf("worst lag %s before the copy, %s while it goes, %s after (budget %s); wrote %.2f MB/s once steady (the link carries %.2f); slowed %s of 10 min",
		r(worst[0]), r(worst[1]), r(worst[2]), budget, steady/1e6, link/1e6, throttledFor.Round(time.Second))
	// While the link stays as it is, the budget holds.
	if worst[0] > budget || worst[2] > budget {
		t.Fatalf("with the link steady the lag reached %s and %s, budget %s", worst[0], worst[2], budget)
	}
	// When half of it goes at once, what waited already takes twice as long
	// to leave: the lag may pass the budget for a while, never by double.
	if worst[1] > 2*budget {
		t.Fatalf("with half the link gone the lag reached %s, budget %s", worst[1], budget)
	}
	// It is slowed to about what the link carries, not far below it: the
	// copy took half of it for three minutes of the nine.
	if steady < 0.6*link {
		t.Fatalf("it wrote %.2f MB/s once steady, on a link that carries %.2f", steady/1e6, link/1e6)
	}
}
