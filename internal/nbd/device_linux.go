package nbd

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Devices are set up with the kernel's generic netlink family "nbd"
// (include/uapi/linux/nbd-netlink.h), not the old ioctls: netlink needs no
// thread parked in NBD_DO_IT, lets a new process take over a device whose
// server went away (NBD_CMD_RECONFIGURE) while the kernel holds the device's
// I/O for DeadConnTimeout, and names each device (its backend identifier,
// /sys/block/nbdX/backend) so it can be found again after a restart.

const (
	genlIDCtrl          = 0x10
	ctrlCmdGetFamily    = 3
	ctrlAttrFamilyID    = 1
	ctrlAttrFamilyName  = 2
	nlaFNested          = 0x8000
	nlmFRequest         = 0x1
	nlmFAck             = 0x4
	nlmsgError          = 0x2
	nbdGenlVersion      = 1
	nbdCmdConnect       = 1
	nbdCmdDisconnect    = 2
	nbdCmdReconfigure   = 3
	nbdAttrIndex        = 1
	nbdAttrSizeBytes    = 2
	nbdAttrBlockSize    = 3
	nbdAttrTimeout      = 4
	nbdAttrServerFlags  = 5
	nbdAttrClientFlags  = 6
	nbdAttrSockets      = 7
	nbdAttrDeadConnTO   = 8
	nbdAttrBackendIdent = 10
	nbdSockItem         = 1
	nbdSockFD           = 1
	// nbdCFlagDestroyOnDisconnect removes the device once it is disconnected.
	nbdCFlagDestroyOnDisconnect = 1 << 0

	prSetIOFlusher = 57
)

// Options says how a device is set up.
type Options struct {
	// Identifier names the device's backend (/sys/block/nbdX/backend), so
	// FindDevice can find it after a restart. Required.
	Identifier string
	// BlockSize is the device's logical block size (default 4096).
	BlockSize int64
	// DeadConnTimeout is how long the kernel holds the device's I/O after
	// its server goes away, waiting for Reattach (default 10 minutes).
	// After that, I/O fails.
	DeadConnTimeout time.Duration
	// Timeout is how long the kernel waits for an answer to a request
	// (default 60 s). Then it treats the connection as dead: it holds the
	// device's I/O for DeadConnTimeout and resends the unanswered requests
	// once a new server is attached. Requests a crashed server never
	// answered come back only this way, so it must not be 0 (the kernel
	// would wait for them forever); whoever runs the device reattaches as
	// soon as its server stops (Device.Done).
	Timeout time.Duration
}

func (o *Options) fill() error {
	if o.Identifier == "" || len(o.Identifier) > 200 || strings.ContainsAny(o.Identifier, "\x00\n") {
		return errors.New("nbd: an identifier of 1-200 characters is required")
	}
	if o.BlockSize == 0 {
		o.BlockSize = 4096
	}
	if o.DeadConnTimeout == 0 {
		o.DeadConnTimeout = 10 * time.Minute
	}
	if o.Timeout == 0 {
		o.Timeout = time.Minute
	}
	return nil
}

// Device is a /dev/nbdX that this process serves.
type Device struct {
	Index int
	Path  string
	Stats *Stats

	stop     chan struct{}
	stopOnce sync.Once
	done     chan struct{}
	err      error
	family   uint16
	size     *atomic.Int64 // what its server serves (Resize)
}

// Done is closed when the device's server has stopped; Err says why.
func (d *Device) Done() <-chan struct{} { return d.done }

// Err is why the server stopped (nil after a clean disconnect).
func (d *Device) Err() error {
	<-d.done
	return d.err
}

// Stop ends this process's server without telling the kernel: the device
// and whatever is mounted on it stay, and the kernel holds their I/O for
// DeadConnTimeout, until Reattach. An agent shutting down calls this so
// that its VPSs keep their disks.
func (d *Device) Stop() {
	d.stopOnce.Do(func() { close(d.stop) })
	<-d.done
}

// Disconnect lets the device go: the kernel tells the server to stop (it
// flushes first) and removes the device. Whatever was mounted on it must
// be unmounted first.
func (d *Device) Disconnect() error {
	err := disconnect(d.family, d.Index)
	select {
	case <-d.done:
	case <-time.After(30 * time.Second):
		d.Stop()
		if err == nil {
			err = errors.New("nbd: the server didn't stop after the disconnect")
		}
	}
	if err != nil {
		return err
	}
	// The kernel removes the device shortly after: wait, so that a caller
	// that checks (or reuses the number) sees it gone.
	id, _ := backendOf(d.Index)
	for i := 0; i < 100 && id != ""; i++ {
		time.Sleep(50 * time.Millisecond)
		id, _ = backendOf(d.Index)
	}
	if id != "" {
		return fmt.Errorf("nbd%d is still set up 5 s after the disconnect", d.Index)
	}
	return d.Err()
}

// Attach makes a new device served by b, of size bytes.
func Attach(b Backend, size int64, opts Options) (*Device, error) {
	return connect(-1, b, size, opts, false)
}

// Reattach serves the existing device index again, after its server went
// away (an agent restart). The kernel resends what was in flight. index
// must be a device whose backend identifier is opts.Identifier.
func Reattach(index int, b Backend, size int64, opts Options) (*Device, error) {
	if id, _ := backendOf(index); id != opts.Identifier {
		return nil, fmt.Errorf("nbd%d belongs to %q, not %q", index, id, opts.Identifier)
	}
	return connect(index, b, size, opts, true)
}

func connect(index int, b Backend, size int64, opts Options, reconfigure bool) (*Device, error) {
	if err := opts.fill(); err != nil {
		return nil, err
	}
	if size <= 0 || size%opts.BlockSize != 0 {
		return nil, fmt.Errorf("nbd: size %d is not a multiple of the block size %d", size, opts.BlockSize)
	}
	fam, err := family()
	if err != nil {
		return nil, err
	}
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("nbd: socketpair: %w", err)
	}
	kernelEnd := fds[0]
	f := os.NewFile(uintptr(fds[1]), "nbd-server")
	conn, err := net.FileConn(f) // pollable, so Stop can interrupt a read
	f.Close()
	if err != nil {
		unix.Close(kernelEnd)
		return nil, fmt.Errorf("nbd: %w", err)
	}
	d := &Device{Index: index, Stats: &Stats{}, stop: make(chan struct{}), done: make(chan struct{}), family: fam, size: &atomic.Int64{}}
	d.size.Store(size)
	// Serve before the kernel sends anything (it reads the partition table
	// as soon as the device exists).
	go func() {
		d.err = serveSized(conn, b, d.size, d.Stats, d.stop)
		close(d.done)
	}()
	var attrs []byte
	if index >= 0 {
		attrs = append(attrs, attrU32(nbdAttrIndex, uint32(index))...)
	}
	attrs = append(attrs, nested(nbdAttrSockets, nested(nbdSockItem, attrU32(nbdSockFD, uint32(kernelEnd))))...)
	attrs = append(attrs, attrU64(nbdAttrDeadConnTO, uint64(opts.DeadConnTimeout/time.Second))...)
	// The kernel checks the name on a reconfigure too ("must specify backend").
	attrs = append(attrs, attrString(nbdAttrBackendIdent, opts.Identifier)...)
	cmd := nbdCmdReconfigure
	if !reconfigure {
		cmd = nbdCmdConnect
		attrs = append(attrs, attrU64(nbdAttrSizeBytes, uint64(size))...)
		attrs = append(attrs, attrU64(nbdAttrBlockSize, uint64(opts.BlockSize))...)
		attrs = append(attrs, attrU64(nbdAttrTimeout, uint64(opts.Timeout/time.Second))...)
		attrs = append(attrs, attrU64(nbdAttrServerFlags, Flags)...)
		attrs = append(attrs, attrU64(nbdAttrClientFlags, nbdCFlagDestroyOnDisconnect)...)
	}
	replies, err := genlRequest(fam, uint8(cmd), attrs)
	unix.Close(kernelEnd) // the kernel holds its own reference
	if err != nil {
		d.Stop()
		if reconfigure && errors.Is(err, syscall.ENOSPC) {
			err = fmt.Errorf("nbd%d still has a live server: %w", index, err)
		}
		return nil, fmt.Errorf("nbd: %s: %w", map[bool]string{true: "reconfigure", false: "connect"}[reconfigure], err)
	}
	if !reconfigure {
		d.Index = -1
		for _, r := range replies {
			if v, ok := attrs32(r, nbdAttrIndex); ok {
				d.Index = int(v)
			}
		}
		if d.Index < 0 {
			d.Stop()
			return nil, errors.New("nbd: the kernel didn't say which device it made")
		}
	}
	d.Path = fmt.Sprintf("/dev/nbd%d", d.Index)
	if err := waitForNode(d.Path); err != nil {
		disconnect(fam, d.Index)
		d.Stop()
		return nil, err
	}
	return d, nil
}

// Resize changes the size of a device this process serves (a disk that
// grew): its server takes requests up to the new size first, then the
// kernel is told (a reconfigure with the size), and the device's capacity
// changes while it is in use, so a filesystem on it can grow online.
func (d *Device) Resize(size int64, opts Options) error {
	if err := opts.fill(); err != nil {
		return err
	}
	if size <= 0 || size%opts.BlockSize != 0 {
		return fmt.Errorf("nbd: size %d is not a multiple of the block size %d", size, opts.BlockSize)
	}
	old := d.size.Load()
	if size > old {
		d.size.Store(size) // the new range is served before the kernel can ask for it
	}
	attrs := attrU32(nbdAttrIndex, uint32(d.Index))
	attrs = append(attrs, attrString(nbdAttrBackendIdent, opts.Identifier)...)
	attrs = append(attrs, attrU64(nbdAttrSizeBytes, uint64(size))...)
	if _, err := genlRequest(d.family, uint8(nbdCmdReconfigure), attrs); err != nil {
		d.size.Store(old)
		return fmt.Errorf("nbd: resizing nbd%d: %w", d.Index, err)
	}
	d.size.Store(size)
	return nil
}

// Size is what the device's server serves, in bytes.
func (d *Device) Size() int64 { return d.size.Load() }

// Release lets a device go that no server of this process serves (an
// operator's last resort for a VPS disk whose agent is gone for good): the
// kernel fails its pending I/O and removes it. Whatever is mounted on it
// gets I/O errors.
func Release(index int) error {
	fam, err := family()
	if err != nil {
		return err
	}
	return disconnect(fam, index)
}

// Available says whether this machine can make devices (root, the nbd
// module, loaded if need be), or why not.
func Available() error {
	if os.Geteuid() != 0 {
		return errors.New("nbd: needs root")
	}
	_, err := family()
	return err
}

// FindDevice returns the set-up device whose backend identifier is id, or
// -1. Its server may be alive or gone (the kernel holding its I/O for a
// Reattach): the backend file exists as long as the device is set up.
func FindDevice(id string) (int, error) {
	matches, err := filepath.Glob("/sys/block/nbd*/backend")
	if err != nil {
		return -1, err
	}
	for _, m := range matches {
		b, err := os.ReadFile(m)
		if err != nil || strings.TrimSpace(string(b)) != id {
			continue
		}
		if n, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(filepath.Dir(m)), "nbd")); err == nil {
			return n, nil
		}
	}
	return -1, nil
}

func backendOf(index int) (string, error) {
	b, err := os.ReadFile(fmt.Sprintf("/sys/block/nbd%d/backend", index))
	return strings.TrimSpace(string(b)), err
}

// BackendID is device index's backend identifier, "" when it isn't set up.
func BackendID(index int) string {
	id, _ := backendOf(index)
	return id
}

// Mount is where a process's mount namespace mounts a device.
type Mount struct {
	PID     int
	Target  string // the mount point, in that namespace
	Command string // the process, for a log
}

// MountedElsewhere lists the mount namespaces other than this process's
// that still mount device index, one process for each. A program that
// started with a private copy of the machine's mounts while the device was
// mounted (a service sandboxed by systemd, such as polkitd) keeps that copy
// when the machine unmounts it, and the kernel keeps a disconnected device
// set up for as long as any copy is mounted.
func MountedElsewhere(index int) ([]Mount, error) {
	dev, err := os.ReadFile(fmt.Sprintf("/sys/block/nbd%d/dev", index))
	if err != nil {
		return nil, err
	}
	majmin := strings.TrimSpace(string(dev))
	own, _ := os.Readlink("/proc/self/ns/mnt")
	seen := map[string]bool{own: true}
	var out []Mount
	infos, _ := filepath.Glob("/proc/[0-9]*/mountinfo")
	for _, mi := range infos {
		dir := filepath.Dir(mi)
		ns, err := os.Readlink(filepath.Join(dir, "ns/mnt"))
		if err != nil || seen[ns] {
			continue
		}
		b, err := os.ReadFile(mi)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line) // id parent major:minor root mountpoint ...
			if len(f) < 5 || f[2] != majmin {
				continue
			}
			seen[ns] = true
			pid, _ := strconv.Atoi(filepath.Base(dir))
			cmd, _ := os.ReadFile(filepath.Join(dir, "comm"))
			out = append(out, Mount{PID: pid, Target: unescapeMount(f[4]), Command: strings.TrimSpace(string(cmd))})
		}
	}
	return out, nil
}

// unescapeMount undoes mountinfo's octal escapes (\040 for a space, and so on).
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// SetIOFlusher marks every thread of this process as part of the I/O path
// (PR_SET_IO_FLUSHER, Linux 5.6+): its memory allocations don't wait on
// writeback, which could need this very process to finish (the classic
// deadlock of a block device served from the same machine). Threads made
// later inherit it from the thread that makes them.
func SetIOFlusher() error {
	_, _, e := syscall.AllThreadsSyscall(unix.SYS_PRCTL, prSetIOFlusher, 1, 0)
	if e == syscall.ENOTSUP { // built with cgo: this thread only
		return unix.Prctl(prSetIOFlusher, 1, 0, 0, 0)
	}
	if e != 0 {
		return e
	}
	return nil
}

func waitForNode(path string) error {
	for i := 0; i < 100; i++ {
		if _, err := os.Stat(path); err == nil {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return fmt.Errorf("nbd: %s didn't appear", path)
}

func disconnect(fam uint16, index int) error {
	_, err := genlRequest(fam, nbdCmdDisconnect, attrU32(nbdAttrIndex, uint32(index)))
	if err != nil {
		return fmt.Errorf("nbd: disconnect nbd%d: %w", index, err)
	}
	return nil
}

// --- generic netlink, by hand: a handful of messages, no dependency

var (
	famMu sync.Mutex
	famID uint16
	nlSeq atomic.Uint32
)

// family is the nbd netlink family's id, loading the module if needed.
func family() (uint16, error) {
	famMu.Lock()
	defer famMu.Unlock()
	if famID != 0 {
		return famID, nil
	}
	id, err := resolveFamily("nbd")
	if errors.Is(err, syscall.ENOENT) {
		if out, merr := exec.Command("modprobe", "nbd").CombinedOutput(); merr != nil {
			return 0, fmt.Errorf("nbd: the nbd module isn't loaded and modprobe failed: %v %s", merr, bytes.TrimSpace(out))
		}
		id, err = resolveFamily("nbd")
	}
	if err != nil {
		return 0, fmt.Errorf("nbd: netlink family: %w", err)
	}
	famID = id
	return id, nil
}

func resolveFamily(name string) (uint16, error) {
	replies, err := requestTo(genlIDCtrl, ctrlCmdGetFamily, 2, attrString(ctrlAttrFamilyName, name))
	if err != nil {
		return 0, err
	}
	for _, r := range replies {
		for _, a := range parseAttrs(r) {
			if a.typ == ctrlAttrFamilyID && len(a.val) >= 2 {
				return binary.LittleEndian.Uint16(a.val), nil
			}
		}
	}
	return 0, errors.New("no family id in the reply")
}

func genlRequest(fam uint16, cmd uint8, attrs []byte) ([][]byte, error) {
	return requestTo(fam, cmd, nbdGenlVersion, attrs)
}

// requestTo sends one generic netlink request and returns the attribute
// bytes of each reply message, once the kernel has acknowledged it.
func requestTo(fam uint16, cmd, version uint8, attrs []byte) ([][]byte, error) {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_GENERIC)
	if err != nil {
		return nil, err
	}
	defer unix.Close(fd)
	if err := unix.Bind(fd, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return nil, err
	}
	tv := unix.NsecToTimeval(int64(30 * time.Second))
	unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv)
	seq := nlSeq.Add(1)
	msg := make([]byte, 16+4, 16+4+len(attrs))
	msg = append(msg, attrs...)
	binary.LittleEndian.PutUint32(msg[0:], uint32(len(msg)))
	binary.LittleEndian.PutUint16(msg[4:], fam)
	binary.LittleEndian.PutUint16(msg[6:], nlmFRequest|nlmFAck)
	binary.LittleEndian.PutUint32(msg[8:], seq)
	msg[16], msg[17] = cmd, version
	if err := unix.Sendto(fd, msg, 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return nil, err
	}
	var replies [][]byte
	buf := make([]byte, 64<<10)
	for {
		n, _, err := unix.Recvfrom(fd, buf, 0)
		if err != nil {
			return nil, err
		}
		msgs, err := syscall.ParseNetlinkMessage(buf[:n])
		if err != nil {
			return nil, err
		}
		for _, m := range msgs {
			if m.Header.Seq != seq {
				continue
			}
			if m.Header.Type == nlmsgError {
				if len(m.Data) < 4 {
					return nil, errors.New("short netlink error")
				}
				if code := int32(binary.LittleEndian.Uint32(m.Data)); code != 0 {
					return nil, syscall.Errno(-code)
				}
				return replies, nil // the acknowledgement
			}
			if len(m.Data) >= 4 {
				// Past the genl header, and copied: the next receive
				// reuses buf.
				replies = append(replies, append([]byte(nil), m.Data[4:]...))
			}
		}
	}
}

type nlAttr struct {
	typ uint16
	val []byte
}

func parseAttrs(b []byte) []nlAttr {
	var out []nlAttr
	for len(b) >= 4 {
		l := int(binary.LittleEndian.Uint16(b))
		if l < 4 || l > len(b) {
			break
		}
		out = append(out, nlAttr{typ: binary.LittleEndian.Uint16(b[2:]) &^ nlaFNested, val: b[4:l]})
		l = (l + 3) &^ 3
		if l > len(b) {
			break
		}
		b = b[l:]
	}
	return out
}

func attrs32(b []byte, typ uint16) (uint32, bool) {
	for _, a := range parseAttrs(b) {
		if a.typ == typ && len(a.val) >= 4 {
			return binary.LittleEndian.Uint32(a.val), true
		}
	}
	return 0, false
}

func attr(typ uint16, val []byte) []byte {
	l := 4 + len(val)
	b := make([]byte, (l+3)&^3)
	binary.LittleEndian.PutUint16(b, uint16(l))
	binary.LittleEndian.PutUint16(b[2:], typ)
	copy(b[4:], val)
	return b
}

func attrU32(typ uint16, v uint32) []byte {
	return attr(typ, binary.LittleEndian.AppendUint32(nil, v))
}

func attrU64(typ uint16, v uint64) []byte {
	return attr(typ, binary.LittleEndian.AppendUint64(nil, v))
}

func attrString(typ uint16, s string) []byte { return attr(typ, append([]byte(s), 0)) }

func nested(typ uint16, inner []byte) []byte { return attr(typ|nlaFNested, inner) }
