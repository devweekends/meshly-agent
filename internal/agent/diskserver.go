package agent

import (
	"errors"
	"fmt"
	"log"
	"os"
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
	rate       float64     // bytes of backlog the uploads clear per second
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
	copyAfterBytes = 1 << 30 // or once this much went in batches since the last
	throttleFrom   = 0.7     // of the budget: writes are slowed beyond this...
	throttleTo     = 0.8     // ...to this share of the upload rate
)

// --- nbd.Backend: the ordered line calls these one at a time

func (s *diskServer) ReadAt(p []byte, off int64) error { return s.file.ReadAt(p, off) }

func (s *diskServer) WriteAt(p []byte, off int64) error {
	s.slow(len(p))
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

// hubHas records that the hub has every record up to seq; uploadTime is how
// long the upload that got it there took (0: it came another way).
func (s *diskServer) hubHas(seq uint64, uploadTime time.Duration) {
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
	if uploadTime > 0 && s.acked > before {
		r := float64(s.acked-before) / uploadTime.Seconds()
		if s.rate == 0 {
			s.rate = r
		} else {
			s.rate = 0.7*s.rate + 0.3*r
		}
	}
}

// lag is how long the oldest flushed write the hub doesn't have has waited,
// and the bytes waiting.
func (s *diskServer) lag() (time.Duration, int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	backlog := s.appended - s.acked
	if len(s.marks) == 0 {
		return 0, max(0, backlog)
	}
	return time.Since(s.marks[0].at), max(0, backlog)
}

// slow holds a write back while the backlog would take longer than 70% of
// the budget to send, so that the VPS writes at 80% of what the upload
// carries. A budget of 0 never slows.
func (s *diskServer) slow(n int) {
	s.mu.Lock()
	budget, rate, backlog := s.budget, s.rate, s.appended-s.acked
	on := budget > 0 && rate > 0 && float64(backlog)/rate > throttleFrom*budget.Seconds()
	s.throttled = on
	s.mu.Unlock()
	if on {
		time.Sleep(time.Duration(float64(n) / (throttleTo * rate) * float64(time.Second)))
	}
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
	s.hubHas(seq, 0)
	s.mu.Lock()
	s.needCopy, s.sinceCopy, s.hasCopy = false, 0, true
	s.mu.Unlock()
}

// state is what a report says about the disk.
func (s *diskServer) state() (needCopy bool, lag time.Duration, backlog int64, rate float64, throttled bool) {
	lag, backlog = s.lag()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.needCopy, lag, backlog, s.rate, s.throttled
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

func nbdIdentifier(id string) string { return "meshly-vps:" + id }

func (s *diskServer) String() string { return fmt.Sprintf("vps %s disk server", s.id) }
