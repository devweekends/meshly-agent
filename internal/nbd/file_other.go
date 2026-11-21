//go:build !linux

package nbd

import "os"

// File is a Backend on a file; disk images need Linux.
type File struct{}

func NewFile(*os.File) *File                      { return &File{} }
func (b *File) ReadAt(p []byte, off int64) error  { return errNotLinux }
func (b *File) WriteAt(p []byte, off int64) error { return errNotLinux }
func (b *File) Trim(off, n int64) error           { return errNotLinux }
func (b *File) WriteZeroes(off, n int64) error    { return errNotLinux }
func (b *File) Flush() error                      { return errNotLinux }
