// Package nbd serves a Linux network block device (/dev/nbdX) from this
// process: the kernel sends every read, write, flush and trim of the device
// over a socket, and Serve answers them from a Backend. A VPS's disk goes
// through it so that every write can be logged on its way to the disk image
// (decision 0022).
//
// The kernel speaks only the transmission phase of the NBD protocol
// (github.com/NetworkBlockDevice/nbd, doc/proto.md): fixed 28-byte requests
// and 16-byte simple replies. The rules Serve keeps:
//
//   - Writes, trims, zeroes and flushes reach the Backend one at a time, in
//     the order the kernel sent them, so a log of them is in the disk's own
//     order. Reads run alongside, up to maxReads at once.
//   - A flush covers every write the kernel was told was done before the
//     flush was sent: those went through the ordered line before it.
//     Flushes queued back to back are answered by one Backend.Flush.
//   - A write with FUA is answered only after a Flush.
//   - On NBD_CMD_DISC, Serve finishes what is in flight, flushes, and closes
//     the connection: closing it is what lets the kernel let go of the device.
package nbd

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Backend is the disk behind a device.
type Backend interface {
	// ReadAt fills p from offset off. It may be called concurrently with
	// itself and with the ordered calls below.
	ReadAt(p []byte, off int64) error
	// WriteAt, Trim, WriteZeroes and Flush are called one at a time, in the
	// order the kernel sent them.
	WriteAt(p []byte, off int64) error
	Trim(off, n int64) error
	WriteZeroes(off, n int64) error
	// Flush makes every write, trim and zeroing that returned before it
	// durable.
	Flush() error
}

// Paced is a Backend that may hold writes back: a VPS's disk whose write log
// falls behind (decision 0022). Pace is called before each write with its
// size and how long it has waited since the kernel sent it, and returns when
// the write may go on. The kernel gives up on a request after its timeout,
// counted from when it sent it, and the requests in the ordered line behind
// a held write wait too: Pace holds a write only while it is young.
type Paced interface {
	Pace(n int, waited time.Duration)
}

// Protocol constants (doc/proto.md, include/uapi/linux/nbd.h).
const (
	requestMagic = 0x25609513
	replyMagic   = 0x67446698

	CmdRead        = 0
	CmdWrite       = 1
	CmdDisc        = 2
	CmdFlush       = 3
	CmdTrim        = 4
	CmdWriteZeroes = 6

	cmdFlagFUA = 1 << 0

	FlagHasFlags        = 1 << 0
	FlagReadOnly        = 1 << 1
	FlagSendFlush       = 1 << 2
	FlagSendFUA         = 1 << 3
	FlagSendTrim        = 1 << 5
	FlagSendWriteZeroes = 1 << 6

	// Flags is what a VPS disk advertises: flush, FUA, trim and zeroing.
	Flags = FlagHasFlags | FlagSendFlush | FlagSendFUA | FlagSendTrim | FlagSendWriteZeroes

	errPerm  = 1
	errIO    = 5
	errNoMem = 12
	errInval = 22
	errNoSpc = 28

	// MaxRequest is the largest request Serve takes: the kernel's default
	// for nbd (max_hw_sectors_kb is 32768). Anything larger is a protocol
	// error and ends the connection.
	MaxRequest = 32 << 20

	maxReads   = 64  // reads served at once
	queueDepth = 512 // ordered requests waiting for the Backend
)

// ErrProtocol is a request Serve can't make sense of: the connection is
// ended, since the stream can't be trusted after it.
var ErrProtocol = errors.New("nbd: protocol error")

// Stats are counters a server keeps, for metrics and tests.
type Stats struct {
	Reads, Writes, Flushes, Trims, Zeroes atomic.Int64
	ReadBytes, WriteBytes                 atomic.Int64
	Errors                                atomic.Int64
}

type request struct {
	typ    uint16
	flags  uint16
	cookie uint64
	off    int64
	length uint32
	data   []byte    // writes: the payload
	at     time.Time // when it was read: a Paced backend holds young writes only
}

// Serve answers the kernel's requests on conn from b, for a device of size
// bytes, until the kernel disconnects (nil), conn fails, or stop is closed.
// It closes conn before returning. stats may be nil.
//
// When stop is closed, Serve reads no more requests but finishes and
// answers those it has (conn must support read deadlines for that; a
// net.Conn does), so the kernel has nothing outstanding and holds the
// rest for the next server. When the connection is lost instead, requests
// not yet applied are dropped: the kernel will send them again to the next
// server, and applying them late could undo a newer write.
func Serve(conn io.ReadWriteCloser, b Backend, size int64, stats *Stats, stop <-chan struct{}) error {
	var sz atomic.Int64
	sz.Store(size)
	return serveSized(conn, b, &sz, stats, stop)
}

// serveSized is Serve with a size that can change while it serves (a disk
// that grows, Device.Resize).
func serveSized(conn io.ReadWriteCloser, b Backend, size *atomic.Int64, stats *Stats, stop <-chan struct{}) error {
	if stats == nil {
		stats = &Stats{}
	}
	s := &server{conn: conn, b: b, size: size, stats: stats, ordered: make(chan *request, queueDepth),
		reads: make(chan struct{}, maxReads)}
	return s.run(stop)
}

type server struct {
	conn    io.ReadWriteCloser
	b       Backend
	size    *atomic.Int64
	stats   *Stats
	wmu     sync.Mutex // one reply at a time on conn
	werr    error      // the first failed reply write
	ordered chan *request
	reads   chan struct{} // semaphore
	wg      sync.WaitGroup
	lost    atomic.Bool // the connection is gone: drop what isn't applied
	stopped atomic.Bool // stop was asked for
}

// errStopped: the reader stopped because stop was closed.
var errStopped = errors.New("nbd: server stopped")

func (s *server) run(stop <-chan struct{}) error {
	done := make(chan struct{})
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		s.writer()
	}()
	if stop != nil {
		go func() {
			select {
			case <-stop:
				s.stopped.Store(true)
				if d, ok := s.conn.(interface{ SetReadDeadline(time.Time) error }); ok && d.SetReadDeadline(time.Now()) == nil {
					return // the reader wakes up; what it has is finished
				}
				s.conn.Close()
			case <-done:
			}
		}()
	}
	err := s.reader()
	if s.stopped.Load() && !errors.Is(err, errDisconnect) && !errors.Is(err, ErrProtocol) {
		err = errStopped
	}
	if !errors.Is(err, errDisconnect) && !errors.Is(err, errStopped) {
		s.lost.Store(true)
	}
	close(s.ordered)
	<-writerDone
	s.wg.Wait() // reads in flight
	if errors.Is(err, errDisconnect) {
		// A clean goodbye: everything answered (a reply the kernel no
		// longer read is no matter: it was leaving); make it durable too.
		if ferr := s.b.Flush(); ferr != nil {
			err = fmt.Errorf("nbd: flush on disconnect: %w", ferr)
		} else {
			err = nil
		}
		close(done)
		s.conn.Close()
		return err
	}
	close(done)
	s.conn.Close()
	return err
}

var errDisconnect = errors.New("nbd: disconnect")

// reader reads requests and hands them out: reads to their own goroutines,
// everything else to the ordered line.
func (s *server) reader() error {
	var hdr [28]byte
	for {
		if _, err := io.ReadFull(s.conn, hdr[:]); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return fmt.Errorf("nbd: connection closed: %w", err)
			}
			return err
		}
		if binary.BigEndian.Uint32(hdr[0:]) != requestMagic {
			return fmt.Errorf("%w: bad request magic %#x", ErrProtocol, binary.BigEndian.Uint32(hdr[0:]))
		}
		r := &request{
			flags:  binary.BigEndian.Uint16(hdr[4:]),
			typ:    binary.BigEndian.Uint16(hdr[6:]),
			cookie: binary.BigEndian.Uint64(hdr[8:]),
			off:    int64(binary.BigEndian.Uint64(hdr[16:])),
			length: binary.BigEndian.Uint32(hdr[24:]),
			at:     time.Now(),
		}
		// Only reads and writes carry data; a trim or zeroing can cover the
		// whole disk (mkfs discards it all at once).
		if (r.typ == CmdRead || r.typ == CmdWrite) && r.length > MaxRequest {
			return fmt.Errorf("%w: request of %d bytes", ErrProtocol, r.length)
		}
		switch r.typ {
		case CmdRead:
			if !s.inRange(r) {
				s.reply(r.cookie, errInval)
				continue
			}
			s.reads <- struct{}{}
			s.wg.Add(1)
			go func() {
				defer func() { <-s.reads; s.wg.Done() }()
				s.read(r)
			}()
		case CmdWrite:
			r.data = make([]byte, r.length)
			if _, err := io.ReadFull(s.conn, r.data); err != nil {
				return fmt.Errorf("nbd: reading a write's data: %w", err)
			}
			s.ordered <- r
		case CmdFlush, CmdTrim, CmdWriteZeroes:
			s.ordered <- r
		case CmdDisc:
			return errDisconnect
		default:
			s.reply(r.cookie, errInval)
		}
	}
}

func (s *server) inRange(r *request) bool {
	return r.off >= 0 && r.off+int64(r.length) <= s.size.Load()
}

func (s *server) read(r *request) {
	// Header and data in one buffer, sent with one write.
	buf := make([]byte, 16+int(r.length))
	if err := s.b.ReadAt(buf[16:], r.off); err != nil {
		s.stats.Errors.Add(1)
		s.reply(r.cookie, errno(err))
		return
	}
	s.stats.Reads.Add(1)
	s.stats.ReadBytes.Add(int64(r.length))
	s.replyBuf(r.cookie, 0, buf)
}

// writer is the ordered line: one request at a time, in arrival order.
// Flushes waiting back to back share one Backend.Flush.
func (s *server) writer() {
	var pending *request // read ahead while gathering flushes
	for {
		r := pending
		pending = nil
		if r == nil {
			var ok bool
			if r, ok = <-s.ordered; !ok {
				return
			}
		}
		if s.lost.Load() {
			continue // the kernel sends it again to the next server
		}
		if r.typ == CmdFlush {
			batch := []*request{r}
		gather:
			for {
				select {
				case next, ok := <-s.ordered:
					if !ok {
						break gather
					}
					if next.typ != CmdFlush {
						pending = next
						break gather
					}
					batch = append(batch, next)
				default:
					break gather
				}
			}
			code := uint32(0)
			if err := s.b.Flush(); err != nil {
				s.stats.Errors.Add(1)
				code = errno(err)
			}
			s.stats.Flushes.Add(int64(len(batch)))
			for _, f := range batch {
				s.reply(f.cookie, code)
			}
			continue
		}
		s.reply(r.cookie, s.apply(r))
	}
}

// apply runs one write, trim or zeroing, and the flush its FUA asks for.
func (s *server) apply(r *request) uint32 {
	if !s.inRange(r) {
		return errInval
	}
	var err error
	switch r.typ {
	case CmdWrite:
		if p, ok := s.b.(Paced); ok {
			p.Pace(len(r.data), time.Since(r.at))
		}
		err = s.b.WriteAt(r.data, r.off)
		if err == nil {
			s.stats.Writes.Add(1)
			s.stats.WriteBytes.Add(int64(len(r.data)))
		}
	case CmdTrim:
		err = s.b.Trim(r.off, int64(r.length))
		if err == nil {
			s.stats.Trims.Add(1)
		}
	case CmdWriteZeroes:
		err = s.b.WriteZeroes(r.off, int64(r.length))
		if err == nil {
			s.stats.Zeroes.Add(1)
		}
	}
	if err == nil && r.flags&cmdFlagFUA != 0 {
		err = s.b.Flush()
		if err == nil {
			s.stats.Flushes.Add(1)
		}
	}
	if err != nil {
		s.stats.Errors.Add(1)
		return errno(err)
	}
	return 0
}

func (s *server) reply(cookie uint64, code uint32) {
	s.replyBuf(cookie, code, make([]byte, 16))
}

// replyBuf sends buf, whose first 16 bytes are the reply header.
func (s *server) replyBuf(cookie uint64, code uint32, buf []byte) {
	if code != 0 {
		buf = buf[:16] // an error carries no data
	}
	binary.BigEndian.PutUint32(buf[0:], replyMagic)
	binary.BigEndian.PutUint32(buf[4:], code)
	binary.BigEndian.PutUint64(buf[8:], cookie)
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if s.werr != nil {
		return
	}
	if _, err := writeFull(s.conn, buf); err != nil {
		s.werr = fmt.Errorf("nbd: writing a reply: %w", err)
		s.conn.Close() // the stream is broken: end the reader too
	}
}

// writeFull writes all of b: a socket write can be cut short.
func writeFull(w io.Writer, b []byte) (int, error) {
	n := 0
	for n < len(b) {
		m, err := w.Write(b[n:])
		n += m
		if err != nil {
			return n, err
		}
		if m == 0 {
			return n, io.ErrShortWrite
		}
	}
	return n, nil
}

// errno maps a Backend error to an NBD error number.
func errno(err error) uint32 {
	var e syscall.Errno
	if errors.As(err, &e) {
		switch e {
		case syscall.EPERM, syscall.EROFS:
			return errPerm
		case syscall.ENOMEM:
			return errNoMem
		case syscall.EINVAL:
			return errInval
		case syscall.ENOSPC, syscall.EDQUOT:
			return errNoSpc
		}
	}
	return errIO
}
