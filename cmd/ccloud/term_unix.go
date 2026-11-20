//go:build linux || darwin

package main

import (
	"os"

	"golang.org/x/sys/unix"
)

// noEcho stops the terminal showing what is typed on stdin (a password),
// and returns what turns it back on. Not a terminal: nothing to do.
func noEcho() (restore func()) {
	fd := int(os.Stdin.Fd())
	t, err := unix.IoctlGetTermios(fd, ioctlGetTermios)
	if err != nil {
		return func() {}
	}
	old := *t
	t.Lflag &^= unix.ECHO
	t.Lflag |= unix.ICANON | unix.ISIG
	if err := unix.IoctlSetTermios(fd, ioctlSetTermios, t); err != nil {
		return func() {}
	}
	return func() { unix.IoctlSetTermios(fd, ioctlSetTermios, &old) }
}
