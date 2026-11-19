package nbd

import (
	"errors"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// File is a Backend on a file, such as a disk image. Trim punches a hole,
// so a trimmed range reads back as zeros, as it will on any replica.
type File struct {
	f  *os.File
	fd int
}

// NewFile serves f, which the caller keeps open for as long as the device.
func NewFile(f *os.File) *File { return &File{f: f, fd: int(f.Fd())} }

func (b *File) ReadAt(p []byte, off int64) error {
	n, err := b.f.ReadAt(p, off)
	if errors.Is(err, io.EOF) { // past the file's end: zeros
		clear(p[n:])
		return nil
	}
	return err
}

func (b *File) WriteAt(p []byte, off int64) error {
	_, err := b.f.WriteAt(p, off)
	return err
}

func (b *File) Trim(off, n int64) error {
	if unix.Fallocate(b.fd, unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, off, n) == nil {
		return nil
	}
	return b.zeroes(off, n)
}

func (b *File) WriteZeroes(off, n int64) error {
	if unix.Fallocate(b.fd, unix.FALLOC_FL_ZERO_RANGE|unix.FALLOC_FL_KEEP_SIZE, off, n) == nil {
		return nil
	}
	return b.zeroes(off, n)
}

func (b *File) zeroes(off, n int64) error {
	zero := make([]byte, min(n, 1<<20))
	for n > 0 {
		k := min(n, int64(len(zero)))
		if _, err := b.f.WriteAt(zero[:k], off); err != nil {
			return err
		}
		off += k
		n -= k
	}
	return nil
}

func (b *File) Flush() error { return unix.Fdatasync(b.fd) }
