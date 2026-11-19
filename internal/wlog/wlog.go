// Package wlog is a VPS disk's write log (decision 0022): every write,
// trim and zeroing the VPS makes, in the order its disk got them, kept in
// segment files until the hub has them. The disk's NBD server appends each
// one before it changes the image, and marks the log flushed once a flush
// has made the image durable; the shipper sends only what a flush covered,
// so the hub never holds a write the laptop could still lose.
//
// The log is not fsynced on its own. The image's fsync is what makes an
// acknowledged write safe on the laptop, and after an unclean shutdown
// (another boot) the log is thrown away and the disk is sent again as a
// photo diff: the image may hold writes the log never got to disk.
//
// A record is 8-byte aligned, so its length field is never torn, and has a
// CRC32C over everything after it (etcd's WAL does both):
//
//	len u32 | crc u32 | seq u64 | kind u8, 7 bytes zero | off u64 | n u64 | data, zero-padded
//
// n is the data's length for a write, the range's for a trim or zeroing.
// On Open, a bad record at the very end of the last segment is a torn tail
// and is cut off; a bad record anywhere else is ErrCorrupt.
package wlog

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Kinds of record.
const (
	KindWrite  = 1
	KindTrim   = 2
	KindZeroes = 3
)

const (
	headerSize = 40
	// SegmentSize is where a new segment starts.
	SegmentSize = 64 << 20
	maxRecord   = 64 << 20
	suffix      = ".wlog"
)

var crcTable = crc32.MakeTable(crc32.Castagnoli)

// ErrCorrupt: a record that isn't the torn end of the log is damaged. The
// log can't be trusted: Reset it and send a photo diff instead.
var ErrCorrupt = errors.New("wlog: the log is damaged")

// Record is one write, trim or zeroing.
type Record struct {
	Seq  uint64
	Kind uint8
	Off  int64
	N    int64  // bytes the record covers
	Data []byte // a write's data (len N)
}

// Log is one disk's write log. Its methods are safe to call concurrently.
type Log struct {
	dir string

	mu       sync.Mutex
	segs     []segment // oldest first; the last is being written
	cur      *os.File
	curSize  int64
	next     uint64 // the next record's seq
	flushed  uint64 // every record up to this one is durable in the image
	acked    uint64 // the hub has every record up to this one
	bytes    int64  // in all segments
	scratch  []byte
	closeErr error
}

type segment struct {
	first uint64 // its first record's seq
	path  string
	size  int64
	last  uint64 // its last record's seq (first-1 if empty)
}

// Open opens the log in dir (made if missing), checks it, and cuts a torn
// tail. A log that is new starts at seq 1. after is the seq the log goes on
// from when it is empty: the hub's newest record (so a fresh log after a
// photo doesn't reuse sequence numbers).
func Open(dir string, after uint64) (*Log, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	l := &Log{dir: dir}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, suffix) {
			continue
		}
		first, err := strconv.ParseUint(strings.TrimSuffix(name, suffix), 10, 64)
		if err != nil {
			continue
		}
		l.segs = append(l.segs, segment{first: first, path: filepath.Join(dir, name)})
	}
	sort.Slice(l.segs, func(i, j int) bool { return l.segs[i].first < l.segs[j].first })
	expect := uint64(0)
	for i := range l.segs {
		s := &l.segs[i]
		if expect != 0 && s.first != expect {
			return nil, fmt.Errorf("%w: segment %s starts at %d, want %d", ErrCorrupt, filepath.Base(s.path), s.first, expect)
		}
		last := i == len(l.segs)-1
		size, lastSeq, err := scanSegment(s.path, s.first, last)
		if err != nil {
			return nil, err
		}
		s.size, s.last = size, lastSeq
		expect = lastSeq + 1
		l.bytes += size
	}
	switch {
	case len(l.segs) > 0:
		l.next = l.segs[len(l.segs)-1].last + 1
		l.acked = l.segs[0].first - 1
	default:
		l.next = after + 1
		l.acked = after
	}
	// Nothing in an existing log is known to be durable: it is flushed
	// again before it ships (the caller flushes the image after Open).
	l.flushed = l.acked
	if err := l.openCurrent(); err != nil {
		return nil, err
	}
	return l, nil
}

// scanSegment checks a segment's records and returns the size up to its
// last good one. A bad record ends the scan: at the end of the last
// segment it is a torn tail (cut off), anywhere else ErrCorrupt.
func scanSegment(path string, first uint64, last bool) (int64, uint64, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return 0, 0, err
	}
	var off int64
	seq := first
	hdr := make([]byte, headerSize)
	for off < fi.Size() {
		n, err := readRecordAt(f, off, hdr, seq, nil)
		if err != nil {
			// Only a record the file ends inside is a torn tail (an append
			// cut short): cut it. A whole record that doesn't check out is
			// damage, and the records after it can't be trusted either.
			if !last || !errors.Is(err, errShort) {
				return 0, 0, fmt.Errorf("%w: %s at %d: %v", ErrCorrupt, filepath.Base(path), off, err)
			}
			if err := f.Truncate(off); err != nil {
				return 0, 0, err
			}
			break
		}
		off += n
		seq++
	}
	return off, seq - 1, nil
}

// errShort: the file ends inside the record.
var errShort = errors.New("the file ends inside the record")

// readRecordAt reads and checks the record at off, which must have seq
// want. With rec set, it fills it (Data in a new slice). It returns the
// record's size on disk.
func readRecordAt(r io.ReaderAt, off int64, hdr []byte, want uint64, rec *Record) (int64, error) {
	if _, err := r.ReadAt(hdr, off); err != nil {
		if errors.Is(err, io.EOF) {
			return 0, errShort
		}
		return 0, err
	}
	size := int64(binary.LittleEndian.Uint32(hdr[0:]))
	if size < headerSize || size%8 != 0 || size > maxRecord+headerSize+8 {
		return 0, fmt.Errorf("bad record length %d", size)
	}
	body := make([]byte, size-8)
	if _, err := r.ReadAt(body, off+8); err != nil {
		if errors.Is(err, io.EOF) {
			return 0, errShort
		}
		return 0, err
	}
	if crc32.Checksum(body, crcTable) != binary.LittleEndian.Uint32(hdr[4:]) {
		return 0, errors.New("checksum mismatch")
	}
	seq := binary.LittleEndian.Uint64(body[0:])
	kind := body[8]
	roff := int64(binary.LittleEndian.Uint64(body[16:]))
	n := int64(binary.LittleEndian.Uint64(body[24:]))
	if seq != want {
		return 0, fmt.Errorf("seq %d, want %d", seq, want)
	}
	if kind < KindWrite || kind > KindZeroes || roff < 0 || n < 0 || (kind == KindWrite && headerSize+n > size) {
		return 0, fmt.Errorf("bad record %d: kind %d off %d n %d", seq, kind, roff, n)
	}
	if rec != nil {
		*rec = Record{Seq: seq, Kind: kind, Off: roff, N: n}
		if kind == KindWrite {
			rec.Data = append([]byte(nil), body[headerSize-8:headerSize-8+n]...)
		}
	}
	return size, nil
}

func (l *Log) openCurrent() error {
	if len(l.segs) == 0 || l.segs[len(l.segs)-1].size >= SegmentSize {
		return l.newSegment()
	}
	s := l.segs[len(l.segs)-1]
	f, err := os.OpenFile(s.path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	l.cur, l.curSize = f, s.size
	return nil
}

func (l *Log) newSegment() error {
	if l.cur != nil {
		l.cur.Close()
	}
	path := filepath.Join(l.dir, fmt.Sprintf("%020d%s", l.next, suffix))
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	l.segs = append(l.segs, segment{first: l.next, path: path, last: l.next - 1})
	l.cur, l.curSize = f, 0
	return nil
}

// Append adds a record and returns its seq. For a write, data is copied
// into the log before Append returns.
func (l *Log) Append(kind uint8, off, n int64, data []byte) (uint64, error) {
	if kind == KindWrite && int64(len(data)) != n {
		return 0, errors.New("wlog: a write's data must be n bytes")
	}
	if n > maxRecord {
		// A trim or zeroing larger than a record is split by the caller;
		// writes are never this large (the NBD server's limit is 32 MiB).
		if kind == KindWrite {
			return 0, errors.New("wlog: write too large")
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cur == nil {
		return 0, errors.New("wlog: closed")
	}
	if l.curSize >= SegmentSize {
		if err := l.newSegment(); err != nil {
			return 0, err
		}
	}
	dataLen := int64(0)
	if kind == KindWrite {
		dataLen = n
	}
	size := (headerSize + dataLen + 7) &^ 7
	if int64(cap(l.scratch)) < size {
		l.scratch = make([]byte, size)
	}
	b := l.scratch[:size]
	clear(b)
	seq := l.next
	binary.LittleEndian.PutUint32(b[0:], uint32(size))
	binary.LittleEndian.PutUint64(b[8:], seq)
	b[16] = kind
	binary.LittleEndian.PutUint64(b[24:], uint64(off))
	binary.LittleEndian.PutUint64(b[32:], uint64(n))
	copy(b[headerSize:], data)
	binary.LittleEndian.PutUint32(b[4:], crc32.Checksum(b[8:], crcTable))
	if _, err := l.cur.WriteAt(b, l.curSize); err != nil {
		return 0, err
	}
	l.curSize += size
	l.bytes += size
	s := &l.segs[len(l.segs)-1]
	s.size, s.last = l.curSize, seq
	l.next++
	return seq, nil
}

// Next is the seq the next record will get.
func (l *Log) Next() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.next
}

// MarkFlushed records that every record before seq is durable in the
// image (a flush that was received when the log's next seq was seq has
// finished).
func (l *Log) MarkFlushed(seq uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if seq-1 > l.flushed && seq-1 < l.next {
		l.flushed = seq - 1
	}
}

// State is where the log stands.
type State struct {
	Next    uint64 // the next record's seq
	Flushed uint64 // durable in the image up to here
	Acked   uint64 // the hub has up to here
	Bytes   int64  // kept on disk
}

func (l *Log) State() State {
	l.mu.Lock()
	defer l.mu.Unlock()
	return State{Next: l.next, Flushed: l.flushed, Acked: l.acked, Bytes: l.bytes}
}

// Read returns the records from seq from (after the hub's newest) up to
// the newest flushed one, stopping once maxBytes of data is gathered (at
// least one record).
func (l *Log) Read(from uint64, maxBytes int64) ([]Record, error) {
	l.mu.Lock()
	upTo := l.flushed
	segs := append([]segment(nil), l.segs...)
	l.mu.Unlock()
	if from > upTo {
		return nil, nil
	}
	var out []Record
	var total int64
	hdr := make([]byte, headerSize)
	for i, s := range segs {
		if s.last < from || s.first > upTo {
			continue
		}
		if i+1 < len(segs) && segs[i+1].first <= from {
			continue
		}
		f, err := os.Open(s.path)
		if err != nil {
			return nil, err
		}
		var off int64
		for seq := s.first; seq <= s.last && seq <= upTo; seq++ {
			var rec Record
			n, err := readRecordAt(f, off, hdr, seq, &rec)
			if err != nil {
				f.Close()
				return nil, fmt.Errorf("%w: %v", ErrCorrupt, err)
			}
			off += n
			if seq < from {
				continue
			}
			out = append(out, rec)
			total += int64(len(rec.Data))
			if total >= maxBytes {
				f.Close()
				return out, nil
			}
		}
		f.Close()
	}
	return out, nil
}

// Ack records that the hub has every record up to seq, and removes the
// segments it no longer needs.
func (l *Log) Ack(seq uint64) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if seq <= l.acked {
		return nil
	}
	if seq > l.flushed {
		return fmt.Errorf("wlog: ack of %d past the flushed %d", seq, l.flushed)
	}
	l.acked = seq
	for len(l.segs) > 1 && l.segs[0].last <= seq {
		if err := os.Remove(l.segs[0].path); err != nil && !os.IsNotExist(err) {
			return err
		}
		l.bytes -= l.segs[0].size
		l.segs = l.segs[1:]
	}
	return nil
}

// Reset drops every record (after a photo made them unneeded, or after an
// unclean shutdown made the log untrustworthy). The log goes on from seq
// after+1.
func (l *Log) Reset(after uint64) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cur != nil {
		l.cur.Close()
		l.cur = nil
	}
	for _, s := range l.segs {
		if err := os.Remove(s.path); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	l.segs = nil
	l.bytes = 0
	l.next, l.flushed, l.acked = after+1, after, after
	return l.newSegment()
}

// Sync makes the whole log durable (a clean stop: then it can be trusted
// after a restart of the computer too).
func (l *Log) Sync() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range l.segs {
		f, err := os.OpenFile(s.path, os.O_RDWR, 0)
		if err != nil {
			return err
		}
		err = f.Sync()
		f.Close()
		if err != nil {
			return err
		}
	}
	d, err := os.Open(l.dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// Close closes the log's file.
func (l *Log) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cur == nil {
		return l.closeErr
	}
	l.closeErr = l.cur.Close()
	l.cur = nil
	return l.closeErr
}
