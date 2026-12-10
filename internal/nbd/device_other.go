//go:build !linux

package nbd

import (
	"errors"
	"time"
)

var errNotLinux = errors.New("nbd: block devices need Linux")

type Options struct {
	Identifier      string
	BlockSize       int64
	DeadConnTimeout time.Duration
	Timeout         time.Duration
}

type Device struct {
	Index int
	Path  string
	Stats *Stats
}

func (d *Device) Done() <-chan struct{} { return nil }
func (d *Device) Err() error            { return errNotLinux }
func (d *Device) Stop()                 {}
func (d *Device) Disconnect() error     { return errNotLinux }

func Attach(Backend, int64, Options) (*Device, error)        { return nil, errNotLinux }
func Reattach(int, Backend, int64, Options) (*Device, error) { return nil, errNotLinux }
func FindDevice(string) (int, error)                         { return -1, errNotLinux }
func SetIOFlusher() error                                    { return errNotLinux }
func Available() error                                       { return errNotLinux }
func Release(int) error                                      { return errNotLinux }
func BackendID(int) string                                   { return "" }
func MountedElsewhere(int) ([]Mount, error)                  { return nil, errNotLinux }

// Mount is where a process's mount namespace mounts a device (device_linux.go).
type Mount struct {
	PID     int
	Target  string
	Command string
}

func (d *Device) Resize(size int64, opts Options) error { return errNotLinux }
func (d *Device) Size() int64                           { return 0 }
