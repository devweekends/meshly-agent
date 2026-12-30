package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/devweekends/meshly-agent/internal/nbd"
	"github.com/devweekends/meshly-agent/internal/wlog"
	"github.com/devweekends/meshly-control-plane/pkg/vpsdisk"
)

// diskServer serves one VPS's disk through NBD (decision 0022): the VPS's
// filesystem sits on /dev/nbdX, and every write it makes passes through
// here, into the write log and then into the disk image, in the order the
// kernel sent them. The log is what the shipper sends the hub every couple
// of seconds; photos for copies are taken between two writes, without
// freezing the filesystem.
//
// The log is only a way to the hub, never the truth about the disk: when it
// can't go on (it overflows, it is damaged, the computer restarted without
// a clean stop, or the hub misses part of it), it is dropped and a photo
// sends the disk instead ("needCopy"). Writes never fail because of the log.
type diskServer struct {
	id      string
	imgPath string
	img     *os.File
	file    *nbd.File
	size    int64
	log     *wlog.Log
	dev     *nbd.Device
	ident   string // its device's name (nbdIdentifier, or an older agent's)

	// line is held by each write, trim, zeroing and flush, and by a photo
	// or a log reset: they happen between two of them.
	line sync.Mutex

	mu         sync.Mutex
	marks      []flushMark // flushed points the hub doesn't have yet, oldest first
	appended   int64       // data bytes written since the server started
	acked      int64       // of those, the bytes the hub has
	hubSeq     uint64      // the hub's newest record
	hasCopy    bool        // the hub has a copy to build batches on (known here: the spec's copy_seq lags)
	needCopy   bool        // send a photo before any more batches
	logBroken  bool        // appends fail: skip them until the photo
	uploads    []upload    // the last batches the hub took, oldest first: what leaves (drainLocked)
	budget     time.Duration
	throttled  bool
	lastBundle time.Time
	sinceCopy  int64            // bytes sent in batches since the last copy
	ceiling    int64            // the log's most, on disk
	onFlush    func(seq uint64) // tests: each flush, with the newest record it covered
}

type flushMark struct {
	seq uint64    // the newest record this flush covered
	at  time.Time // when
	cum int64     // appended bytes by then
}

// upload is one batch the hub took: when it was sent and answered, the
// bytes of the backlog it cleared, and whether it was a big one (sent
// because much waited, so the link, not the VPS, set its pace).
type upload struct {
	start, end time.Time
	bytes      int64
	big        bool
}

// keepUploads is how many uploads drainLocked looks back over at most.
const keepUploads = 16

// What the shipper and the photos go by.
const (
	bundleEvery  = 2 * time.Second // at most one batch this often...
	bundleSoon   = 4 << 20         // ...unless this much waits
	bundleMax    = 32 << 20        // data per batch, before merging
	logCeilingHi = 8 << 30         // the log's most on disk...
	logMaxAge    = 6 * time.Hour   // ...and the oldest record it may hold
	// copyEveryLog: with the log carrying every write, photos go to the hub
	// this seldom, to keep restores short (and after every fallback).
	copyEveryLog   = 15 * time.Minute
	copyAfterBytes = 1 << 30   // or once this much went in batches since the last
	copyDeferMax   = time.Hour // the longest a due copy waits for the log to catch up
	// The lag budget (paceFor): past throttleFrom of it, writes get at most
	// throttleTo of what leaves, less the further over they are, down to
	// throttleFloor at the budget. What leaves is measured over drainWindow
	// of the wall clock. A write is never held once it has waited paceHold
	// (the kernel gives up on a request after nbdTimeout, and the ones
	// behind a held write wait as long).
	throttleFrom  = 0.7
	throttleTo    = 0.8
	throttleFloor = 64 << 10 // bytes a second
	drainWindow   = 30 * time.Second
	paceHold      = 20 * time.Second
)

// --- nbd.Backend: the ordered line calls these one at a time

func (s *diskServer) ReadAt(p []byte, off int64) error { return s.file.ReadAt(p, off) }

// Pace holds a write back while the hub falls behind (nbd.Paced): called by
// the ordered line before WriteAt, with how long the write has waited.
func (s *diskServer) Pace(n int, waited time.Duration) { s.slow(n, waited) }

func (s *diskServer) WriteAt(p []byte, off int64) error {
	s.line.Lock()
	defer s.line.Unlock()
	s.append(wlog.KindWrite, off, int64(len(p)), p)
	return s.file.WriteAt(p, off)
}

func (s *diskServer) Trim(off, n int64) error {
	s.line.Lock()
	defer s.line.Unlock()
	s.append(wlog.KindTrim, off, n, nil)
	return s.file.Trim(off, n)
}

func (s *diskServer) WriteZeroes(off, n int64) error {
	s.line.Lock()
	defer s.line.Unlock()
	s.append(wlog.KindZeroes, off, n, nil)
	return s.file.WriteZeroes(off, n)
}

// Flush makes the image durable, and with it every record before it: the
// shipper may send those now.
func (s *diskServer) Flush() error {
	s.line.Lock()
	defer s.line.Unlock()
	next := s.log.Next()
	if err := s.file.Flush(); err != nil {
		return err
	}
	s.log.MarkFlushed(next)
	s.noteFlush(next - 1)
	if s.onFlush != nil {
		s.onFlush(next - 1)
	}
	return nil
}

// append logs a change before it is made. A log that fails is no reason to
// fail the VPS's write: the disk goes as a photo instead.
func (s *diskServer) append(kind uint8, off, n int64, data []byte) {
	s.mu.Lock()
	broken := s.logBroken
	s.mu.Unlock()
	if broken {
		return
	}
	if _, err := s.log.Append(kind, off, n, data); err != nil {
		log.Printf("vps %s: its write log failed (%v): its disk goes as a photo instead", s.id, err)
		s.mu.Lock()
		s.logBroken, s.needCopy = true, true
		s.mu.Unlock()
		return
	}
	if kind == wlog.KindWrite {
		s.mu.Lock()
		s.appended += n
		s.mu.Unlock()
	}
}

func (s *diskServer) noteFlush(seq uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if seq <= s.hubSeq {
		return
	}
	if n := len(s.marks); n > 0 && (s.marks[n-1].seq >= seq || time.Since(s.marks[n-1].at) < 50*time.Millisecond) {
		if s.marks[n-1].seq < seq {
			s.marks[n-1].seq, s.marks[n-1].cum = seq, s.appended
		}
		return
	}
	s.marks = append(s.marks, flushMark{seq: seq, at: time.Now(), cum: s.appended})
}

// hubHas records that the hub has every record up to seq. sent is the
// upload that got it there (nil: it came another way, a copy or the spec),
// and big that it carried a big batch: what it cleared counts towards
// what leaves (drainLocked).
func (s *diskServer) hubHas(seq uint64, sent *upload) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if seq <= s.hubSeq {
		return
	}
	s.hubSeq = seq
	before := s.acked
	for len(s.marks) > 0 && s.marks[0].seq <= seq {
		s.acked = s.marks[0].cum
		s.marks = s.marks[1:]
	}
	if sent != nil && s.acked > before {
		u := *sent
		u.bytes = s.acked - before
		s.uploads = append(s.uploads, u)
		if len(s.uploads) > keepUploads {
			s.uploads = s.uploads[len(s.uploads)-keepUploads:]
		}
	}
}

// drainLocked is how many bytes of the backlog leave a second: what the
// uploads answered in the last drainWindow cleared, over the wall clock
// from the start of the first of them. The wall clock counts the waits
// between uploads and a link shared with a copy, which one upload's own
// speed doesn't (F-2 in the VPS move test of 2026-12-25: that was 2 to 10
// times what really left). It is known (> 0) only once a big upload is
// among them: small ones go at the pace the VPS writes, not the link's.
func (s *diskServer) drainLocked(now time.Time) float64 {
	window := max(drainWindow, s.budget/4)
	first, big := -1, false
	for i := len(s.uploads) - 1; i >= 0 && now.Sub(s.uploads[i].end) <= window; i-- {
		first, big = i, big || s.uploads[i].big
	}
	if first < 0 || !big {
		return 0
	}
	var bytes int64
	for _, u := range s.uploads[first:] {
		bytes += u.bytes
	}
	secs := now.Sub(s.uploads[first].start).Seconds()
	if secs <= 0 {
		return 0
	}
	return float64(bytes) / secs
}

// lag is how long the oldest flushed write the hub doesn't have has waited,
// and the bytes waiting.
func (s *diskServer) lag() (time.Duration, int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lagLocked(time.Now())
}

func (s *diskServer) lagLocked(now time.Time) (time.Duration, int64) {
	backlog := max(0, s.appended-s.acked)
	if len(s.marks) == 0 {
		return 0, backlog
	}
	return now.Sub(s.marks[0].at), backlog
}

// paceFor is how fast a VPS may write now, in bytes a second (0: as fast as
// it likes), given its lag budget, its lag, its backlog and what leaves a
// second (drain, 0 when not known). The pressure is how far into the budget
// it is: by its lag, or by how long its backlog takes to leave, whichever is
// more (the lag alone tells too late: by the time it is high, the backlog
// behind it holds more). Past throttleFrom of the budget, writes get
// throttleTo of what leaves, less the further over they are, and only
// throttleFloor at the budget: once slowed, the backlog always shrinks.
func paceFor(budget, lag time.Duration, backlog int64, drain float64) float64 {
	if budget <= 0 {
		return 0
	}
	p := lag.Seconds() / budget.Seconds()
	if drain > 0 {
		p = max(p, float64(backlog)/drain/budget.Seconds())
	}
	if p <= throttleFrom {
		return 0
	}
	share := throttleTo * (1 - p) / (1 - throttleFrom)
	return max(share*drain, throttleFloor)
}

// slow holds a write of n bytes back while the VPS is past throttleFrom of
// its lag budget (paceFor), so that it writes at the pace the hub can take.
// waited is how long the write has waited already: one that waited
// paceHold goes on at once. A budget of 0 never slows.
func (s *diskServer) slow(n int, waited time.Duration) {
	now := time.Now()
	s.mu.Lock()
	lag, backlog := s.lagLocked(now)
	bps := paceFor(s.budget, lag, backlog, s.drainLocked(now))
	s.throttled = bps > 0
	s.mu.Unlock()
	if bps <= 0 || waited >= paceHold {
		return
	}
	time.Sleep(min(time.Duration(float64(n)/bps*float64(time.Second)), paceHold-waited))
}

// drain is what leaves a second now (drainLocked), for the page.
func (s *diskServer) drain() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.drainLocked(time.Now())
}

// batchMax is the most data a batch takes now: with a lag budget, small
// enough that one upload takes at most a quarter of it, so the lag doesn't
// grow by a whole big upload before the hub has any of it; bundleMax
// without one, or while what leaves isn't known.
func (s *diskServer) batchMax() int64 { return s.batchMaxAt(time.Now()) }

func (s *diskServer) batchMaxAt(now time.Time) int64 {
	s.mu.Lock()
	budget, drain := s.budget, s.drainLocked(now)
	s.mu.Unlock()
	if budget <= 0 || drain <= 0 {
		return bundleMax
	}
	return min(max(int64(drain*budget.Seconds()/4), bundleSoon), bundleMax)
}

// photo clones the image between two writes, once everything before is
// durable, and returns the newest record the photo holds. When the log
// can't go on (needCopy), it starts over right after the photo, in the same
// pause: reset says so, and the copy must tell the hub to forget any
// record it has past seq.
func (s *diskServer) photo(out string) (seq uint64, reset bool, err error) {
	s.file.Flush() // most dirty pages out before the line stops
	s.line.Lock()
	defer s.line.Unlock()
	next := s.log.Next()
	if err := s.file.Flush(); err != nil {
		return 0, false, err
	}
	s.mu.Lock()
	reset = s.needCopy
	s.mu.Unlock()
	if reset {
		if err := s.log.Reset(next - 1); err != nil {
			return 0, false, err
		}
		s.mu.Lock()
		s.logBroken = false
		s.mu.Unlock()
	} else {
		s.log.MarkFlushed(next)
	}
	if err := vpsdisk.Clone(s.imgPath, out); err != nil {
		return 0, false, err
	}
	s.noteFlush(next - 1)
	return next - 1, reset, nil
}

// fallback drops the log's unsent records: a photo sends the disk instead.
func (s *diskServer) fallback(why string) {
	s.line.Lock()
	defer s.line.Unlock()
	st := s.log.State()
	if err := s.log.Reset(st.Next - 1); err != nil {
		log.Printf("vps %s: resetting its write log: %v", s.id, err)
	}
	s.mu.Lock()
	s.needCopy, s.logBroken = true, false
	s.mu.Unlock()
	log.Printf("vps %s: %s: its disk goes as a photo, then the log carries on", s.id, why)
}

// copied records that the hub has a photo holding every record up to seq.
func (s *diskServer) copied(seq uint64) {
	if err := s.log.Ack(seq); err != nil {
		log.Printf("vps %s: %v", s.id, err)
	}
	s.hubHas(seq, nil)
	s.mu.Lock()
	s.needCopy, s.sinceCopy, s.hasCopy = false, 0, true
	s.mu.Unlock()
}

// state is what a report says about the disk: drain is what leaves a
// second (0: not known yet).
func (s *diskServer) state() (needCopy bool, lag time.Duration, backlog int64, drain float64, throttled bool) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	lag, backlog = s.lagLocked(now)
	return s.needCopy, lag, backlog, s.drainLocked(now), s.throttled
}

// behind says whether the hub is far enough behind this disk that a copy
// would only compete with the log for the link: a copy that is merely due
// waits (copies.go).
func (s *diskServer) behind() bool {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.budget <= 0 {
		return false
	}
	lag, backlog := s.lagLocked(now)
	p := lag.Seconds() / s.budget.Seconds()
	if d := s.drainLocked(now); d > 0 {
		p = max(p, float64(backlog)/d/s.budget.Seconds())
	}
	return p > throttleFrom/2
}

// --- the disk's own state across restarts (disk.json)

// diskState is what the agent keeps about a VPS's disk server.
type diskState struct {
	Mode     string `json:"mode"`      // "nbd" or "loop"
	BootID   string `json:"boot_id"`   // the boot it was last attached in
	Clean    bool   `json:"clean"`     // stopped cleanly: the log was synced, it can be trusted
	LogAfter uint64 `json:"log_after"` // a fresh log goes on after this record
	// Mended: e2fsck changed the image itself, past the log (vpsrecover.go),
	// so the hub's copy lacks what it changed.
	Mended bool `json:"mended,omitempty"`
}

// bootID is this boot's id: it changes when the computer restarts.
func bootID() string {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

var errNotNBD = errors.New("this disk isn't served through NBD")

// nbdIdentifier names the device that serves the disk of VPS id kept in
// the folder dir. The folder's path is in it, so two agents on one computer
// (as in the lab, LA-1 and LA-2 in the VPS move test of 2026-12-25) never
// take each other's devices for their own, while a VPS's next disk in the
// same folder here still finds an older one's device to let it go.
func nbdIdentifier(id, dir string) string {
	h := sha256.Sum256([]byte(filepath.Clean(dir)))
	return "meshly-vps:" + id + "@" + hex.EncodeToString(h[:4])
}

// legacyIdentifier is what agents before 2026-12-27 named it: their devices
// are still taken over, and let go of.
func legacyIdentifier(id string) string { return "meshly-vps:" + id }

// findDiskDevice is the device that serves the disk of VPS id in the folder
// dir, named either way, and its name; -1 when there is none.
func findDiskDevice(id, dir string) (int, string) {
	for _, ident := range []string{nbdIdentifier(id, dir), legacyIdentifier(id)} {
		if idx, _ := nbd.FindDevice(ident); idx >= 0 {
			return idx, ident
		}
	}
	return -1, ""
}

func (s *diskServer) String() string { return fmt.Sprintf("vps %s disk server", s.id) }
