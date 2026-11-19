package nbd

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"sync"
	"syscall"
	"testing"
	"time"
)

// memBackend is a disk in memory that records the order of the ordered calls.
type memBackend struct {
	mu        sync.Mutex
	data      []byte
	ops       []string
	flushes   int
	holdFlush chan struct{} // when set, Flush waits for it
	flushIn   chan struct{} // signalled when a Flush starts
	holdWrite chan struct{} // when set, WriteAt waits for it
	writeIn   chan struct{} // signalled when a WriteAt starts
	writeErr  error
	flushErr  error
}

func newMem(size int) *memBackend { return &memBackend{data: make([]byte, size)} }

func (m *memBackend) ReadAt(p []byte, off int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	copy(p, m.data[off:])
	return nil
}

func (m *memBackend) WriteAt(p []byte, off int64) error {
	if m.writeIn != nil {
		m.writeIn <- struct{}{}
	}
	if m.holdWrite != nil {
		<-m.holdWrite
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.writeErr != nil {
		return m.writeErr
	}
	copy(m.data[off:], p)
	m.ops = append(m.ops, fmt.Sprintf("w%d+%d", off, len(p)))
	return nil
}

func (m *memBackend) Trim(off, n int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	clear(m.data[off : off+n])
	m.ops = append(m.ops, fmt.Sprintf("t%d+%d", off, n))
	return nil
}

func (m *memBackend) WriteZeroes(off, n int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	clear(m.data[off : off+n])
	m.ops = append(m.ops, fmt.Sprintf("z%d+%d", off, n))
	return nil
}

func (m *memBackend) Flush() error {
	if m.flushIn != nil {
		m.flushIn <- struct{}{}
	}
	if m.holdFlush != nil {
		<-m.holdFlush
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.flushes++
	m.ops = append(m.ops, "f")
	return m.flushErr
}

func (m *memBackend) opsNow() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.ops...)
}

// client is the kernel's side of the protocol, for tests.
type client struct {
	t       *testing.T
	conn    net.Conn
	mu      sync.Mutex // the maps
	wmu     sync.Mutex // one request at a time on conn
	next    uint64
	waiting map[uint64]chan reply
	lengths map[uint64]int
	readErr chan error
}

type reply struct {
	code uint32
	data []byte
}

func newClient(t *testing.T, conn net.Conn) *client {
	c := &client{t: t, conn: conn, waiting: map[uint64]chan reply{}, lengths: map[uint64]int{}, readErr: make(chan error, 1)}
	go c.readLoop()
	return c
}

func (c *client) readLoop() {
	var h [16]byte
	for {
		if _, err := io.ReadFull(c.conn, h[:]); err != nil {
			c.readErr <- err
			return
		}
		if binary.BigEndian.Uint32(h[0:]) != replyMagic {
			c.readErr <- fmt.Errorf("bad reply magic %#x", binary.BigEndian.Uint32(h[0:]))
			return
		}
		code := binary.BigEndian.Uint32(h[4:])
		cookie := binary.BigEndian.Uint64(h[8:])
		c.mu.Lock()
		ch, n := c.waiting[cookie], c.lengths[cookie]
		delete(c.waiting, cookie)
		delete(c.lengths, cookie)
		c.mu.Unlock()
		if ch == nil {
			c.readErr <- fmt.Errorf("reply for unknown cookie %d", cookie)
			return
		}
		var data []byte
		if code == 0 && n > 0 {
			data = make([]byte, n)
			if _, err := io.ReadFull(c.conn, data); err != nil {
				c.readErr <- err
				return
			}
		}
		ch <- reply{code, data}
	}
}

// send sends a request and returns where its reply will arrive.
func (c *client) send(typ, flags uint16, off int64, length int, data []byte) chan reply {
	c.mu.Lock()
	c.next++
	cookie := c.next
	ch := make(chan reply, 1)
	c.waiting[cookie] = ch
	if typ == CmdRead {
		c.lengths[cookie] = length
	}
	c.mu.Unlock()
	var h [28]byte
	binary.BigEndian.PutUint32(h[0:], requestMagic)
	binary.BigEndian.PutUint16(h[4:], flags)
	binary.BigEndian.PutUint16(h[6:], typ)
	binary.BigEndian.PutUint64(h[8:], cookie)
	binary.BigEndian.PutUint64(h[16:], uint64(off))
	binary.BigEndian.PutUint32(h[24:], uint32(length))
	msg := append(h[:], data...)
	c.wmu.Lock()
	_, err := c.conn.Write(msg)
	c.wmu.Unlock()
	if err != nil {
		c.t.Fatalf("send: %v", err)
	}
	return ch
}

func (c *client) wait(ch chan reply) reply {
	select {
	case r := <-ch:
		return r
	case err := <-c.readErr:
		// The reply may have come just before the connection closed.
		select {
		case r := <-ch:
			c.readErr <- err
			return r
		default:
		}
		c.t.Fatalf("connection: %v", err)
	case <-time.After(10 * time.Second):
		c.t.Fatal("no reply in 10 s")
	}
	return reply{}
}

func (c *client) write(off int64, b []byte) uint32 {
	return c.wait(c.send(CmdWrite, 0, off, len(b), b)).code
}

func (c *client) read(off int64, n int) ([]byte, uint32) {
	r := c.wait(c.send(CmdRead, 0, off, n, nil))
	return r.data, r.code
}

func (c *client) flush() uint32 { return c.wait(c.send(CmdFlush, 0, 0, 0, nil)).code }

// serve starts a server on one end of a pipe and returns a client on the other.
func serve(t *testing.T, b Backend, size int64) (*client, chan error, chan struct{}) {
	t.Helper()
	a, z := net.Pipe()
	stop := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- Serve(a, b, size, nil, stop) }()
	t.Cleanup(func() {
		select {
		case <-stop:
		default:
			close(stop)
		}
		z.Close()
	})
	return newClient(t, z), done, stop
}

func TestReadWriteRoundTrip(t *testing.T) {
	m := newMem(1 << 20)
	c, _, _ := serve(t, m, 1<<20)
	want := bytes.Repeat([]byte("meshly!!"), 512) // 4 KiB
	if code := c.write(8192, want); code != 0 {
		t.Fatalf("write: %d", code)
	}
	got, code := c.read(8192, len(want))
	if code != 0 || !bytes.Equal(got, want) {
		t.Fatalf("read back: code %d, equal %v", code, bytes.Equal(got, want))
	}
	zero, _ := c.read(0, 4096)
	if !bytes.Equal(zero, make([]byte, 4096)) {
		t.Fatal("an untouched block isn't zero")
	}
}

// Writes, trims, zeroes and flushes reach the backend in the order sent,
// even when they are sent all at once.
func TestOrderedLine(t *testing.T) {
	m := newMem(1 << 20)
	c, _, _ := serve(t, m, 1<<20)
	block := make([]byte, 4096)
	var chans []chan reply
	chans = append(chans, c.send(CmdWrite, 0, 0, 4096, block))
	chans = append(chans, c.send(CmdWrite, 0, 4096, 4096, block))
	chans = append(chans, c.send(CmdFlush, 0, 0, 0, nil))
	chans = append(chans, c.send(CmdTrim, 0, 8192, 4096, nil))
	chans = append(chans, c.send(CmdWriteZeroes, 0, 12288, 4096, nil))
	chans = append(chans, c.send(CmdWrite, cmdFlagFUA, 16384, 4096, block))
	for i, ch := range chans {
		if r := c.wait(ch); r.code != 0 {
			t.Fatalf("request %d: code %d", i, r.code)
		}
	}
	want := []string{"w0+4096", "w4096+4096", "f", "t8192+4096", "z12288+4096", "w16384+4096", "f"}
	if got := m.opsNow(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("backend saw %v, want %v", got, want)
	}
}

// Flushes queued behind a slow flush share one backend flush; a flush is
// answered only after the backend's flush returns.
func TestFlushesShareOneBackendFlush(t *testing.T) {
	m := newMem(1 << 20)
	m.holdFlush = make(chan struct{})
	m.flushIn = make(chan struct{}, 8)
	c, _, _ := serve(t, m, 1<<20)
	first := c.send(CmdFlush, 0, 0, 0, nil)
	<-m.flushIn // the first flush is in the backend
	more := []chan reply{c.send(CmdFlush, 0, 0, 0, nil), c.send(CmdFlush, 0, 0, 0, nil), c.send(CmdFlush, 0, 0, 0, nil)}
	select {
	case <-first:
		t.Fatal("a flush was answered before the backend's flush returned")
	case <-time.After(50 * time.Millisecond):
	}
	time.Sleep(50 * time.Millisecond) // let the three queue up
	m.holdFlush <- struct{}{}         // the first flush
	<-m.flushIn                       // the shared one starts
	m.holdFlush <- struct{}{}
	for _, ch := range append([]chan reply{first}, more...) {
		if r := c.wait(ch); r.code != 0 {
			t.Fatalf("flush: %d", r.code)
		}
	}
	if m.flushes != 2 {
		t.Fatalf("4 flushes made %d backend flushes, want 2", m.flushes)
	}
}

// A flush never jumps ahead of a write sent before it, even while that
// write is stuck behind a slow flush.
func TestFlushAfterWriteCoversIt(t *testing.T) {
	m := newMem(1 << 20)
	m.holdFlush = make(chan struct{})
	m.flushIn = make(chan struct{}, 8)
	c, _, _ := serve(t, m, 1<<20)
	f1 := c.send(CmdFlush, 0, 0, 0, nil)
	<-m.flushIn
	w := c.send(CmdWrite, 0, 0, 4096, make([]byte, 4096))
	f2 := c.send(CmdFlush, 0, 0, 0, nil)
	time.Sleep(50 * time.Millisecond)
	close(m.holdFlush)
	go func() {
		for range m.flushIn {
		}
	}()
	for _, ch := range []chan reply{f1, w, f2} {
		if r := c.wait(ch); r.code != 0 {
			t.Fatalf("code %d", r.code)
		}
	}
	if got := fmt.Sprint(m.opsNow()); got != "[f w0+4096 f]" {
		t.Fatalf("backend saw %s, want the write between the two flushes", got)
	}
}

func TestErrors(t *testing.T) {
	m := newMem(1 << 20)
	c, _, _ := serve(t, m, 1<<20)
	if _, code := c.read(1<<20-4096, 8192); code != errInval {
		t.Fatalf("a read past the end: code %d, want EINVAL", code)
	}
	if code := c.write(1<<20, make([]byte, 4096)); code != errInval {
		t.Fatalf("a write past the end: code %d, want EINVAL", code)
	}
	m.mu.Lock()
	m.writeErr = syscall.ENOSPC
	m.mu.Unlock()
	if code := c.write(0, make([]byte, 4096)); code != errNoSpc {
		t.Fatalf("a full disk: code %d, want ENOSPC", code)
	}
	m.mu.Lock()
	m.writeErr = errors.New("broken")
	m.mu.Unlock()
	if code := c.write(0, make([]byte, 4096)); code != errIO {
		t.Fatalf("a failing disk: code %d, want EIO", code)
	}
	m.mu.Lock()
	m.writeErr, m.flushErr = nil, syscall.EIO
	m.mu.Unlock()
	if code := c.flush(); code != errIO {
		t.Fatalf("a failing flush: code %d, want EIO", code)
	}
	if r := c.wait(c.send(99, 0, 0, 0, nil)); r.code != errInval {
		t.Fatalf("an unknown command: code %d, want EINVAL", r.code)
	}
}

// A goodbye answers what was in flight, flushes, and closes the connection.
func TestDisconnect(t *testing.T) {
	m := newMem(1 << 20)
	c, done, _ := serve(t, m, 1<<20)
	w := c.send(CmdWrite, 0, 0, 4096, make([]byte, 4096))
	c.send(CmdDisc, 0, 0, 0, nil)
	if r := c.wait(w); r.code != 0 {
		t.Fatalf("the write before the goodbye: %d", r.code)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve after a goodbye: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve didn't return after a goodbye")
	}
	if got := m.opsNow(); len(got) == 0 || got[len(got)-1] != "f" {
		t.Fatalf("no flush after the goodbye: %v", got)
	}
	select {
	case err := <-c.readErr:
		if !errors.Is(err, io.EOF) {
			t.Fatalf("connection after the goodbye: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the connection stayed open after the goodbye")
	}
}

// A stop (an agent restart) reads nothing more, but finishes and answers
// every request it already has, so the kernel has nothing left waiting.
func TestStopFinishesWhatItHas(t *testing.T) {
	m := newMem(1 << 20)
	m.holdWrite = make(chan struct{})
	m.writeIn = make(chan struct{}, 16)
	c, done, stop := serve(t, m, 1<<20)
	var chans []chan reply
	for i := 0; i < 5; i++ {
		chans = append(chans, c.send(CmdWrite, 0, int64(i)*4096, 4096, make([]byte, 4096)))
	}
	<-m.writeIn // the first write is in the backend; the rest were read (a pipe write returns once read)
	close(stop)
	close(m.holdWrite)
	for i, ch := range chans {
		if r := c.wait(ch); r.code != 0 {
			t.Fatalf("write %d after the stop: code %d", i, r.code)
		}
	}
	select {
	case err := <-done:
		if !errors.Is(err, errStopped) {
			t.Fatalf("Serve after a stop: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve didn't stop")
	}
	if n := len(m.opsNow()); n != 5 {
		t.Fatalf("%d writes applied, want 5", n)
	}
}

// When the connection is lost, writes waiting in the ordered line are not
// applied: the kernel sends them again to the next server, and applying
// them late could overwrite something newer.
func TestLostConnectionDropsUnapplied(t *testing.T) {
	m := newMem(1 << 20)
	m.holdWrite = make(chan struct{})
	m.writeIn = make(chan struct{}, 16)
	a, z := net.Pipe()
	done := make(chan error, 1)
	go func() { done <- Serve(a, m, 1<<20, nil, nil) }()
	c := newClient(t, z)
	for i := 0; i < 4; i++ {
		c.send(CmdWrite, 0, int64(i)*4096, 4096, make([]byte, 4096))
	}
	<-m.writeIn // the first is being applied, three wait
	z.Close()   // the connection dies
	time.Sleep(50 * time.Millisecond)
	close(m.holdWrite)
	select {
	case err := <-done:
		if err == nil || errors.Is(err, errStopped) {
			t.Fatalf("Serve after a lost connection: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve didn't return after the connection died")
	}
	if got := m.opsNow(); len(got) != 1 {
		t.Fatalf("applied %v after the connection died, want only the one already in progress", got)
	}
}

func TestProtocolErrors(t *testing.T) {
	for name, hdr := range map[string]func(h []byte){
		"bad magic": func(h []byte) { binary.BigEndian.PutUint32(h[0:], 0xdeadbeef) },
		"too big":   func(h []byte) { binary.BigEndian.PutUint32(h[24:], MaxRequest+1) },
	} {
		t.Run(name, func(t *testing.T) {
			a, z := net.Pipe()
			done := make(chan error, 1)
			go func() { done <- Serve(a, newMem(1<<20), 1<<20, nil, nil) }()
			var h [28]byte
			binary.BigEndian.PutUint32(h[0:], requestMagic)
			binary.BigEndian.PutUint16(h[6:], CmdWrite)
			hdr(h[:])
			go z.Write(h[:])
			go io.Copy(io.Discard, z)
			select {
			case err := <-done:
				if !errors.Is(err, ErrProtocol) {
					t.Fatalf("Serve: %v, want a protocol error", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Serve didn't end on a protocol error")
			}
			z.Close()
		})
	}
}

// Many readers and writers at once: what is read back at the end is what
// the model says, and the race detector sees no races.
func TestConcurrentTraffic(t *testing.T) {
	const size = 4 << 20
	m := newMem(size)
	c, _, _ := serve(t, m, size)
	model := make([]byte, size)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			r := rand.New(rand.NewPCG(uint64(g), 7))
			region := int64(g) * (size / 8) // each writer has its own region
			for i := 0; i < 200; i++ {
				off := region + int64(r.IntN(size/8/4096-4))*4096
				n := 4096 * (1 + r.IntN(3))
				if r.IntN(3) == 0 {
					if _, code := c.read(off, n); code != 0 {
						t.Errorf("read: %d", code)
					}
					continue
				}
				b := make([]byte, n)
				for j := range b {
					b[j] = byte(r.Uint32())
				}
				if code := c.write(off, b); code != 0 {
					t.Errorf("write: %d", code)
				}
				mu.Lock()
				copy(model[off:], b)
				mu.Unlock()
			}
		}(g)
	}
	wg.Wait()
	got, code := c.read(0, size)
	if code != 0 || !bytes.Equal(got, model) {
		t.Fatalf("final contents differ from the model (code %d)", code)
	}
}
