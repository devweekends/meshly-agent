//go:build !linux

package microvm

import (
	"syscall"
	"time"
)

// waitExit returns once the process pid has exited (jailed machines run on
// Linux only: this is for the package to build elsewhere).
func waitExit(pid int) {
	for syscall.Kill(pid, 0) == nil {
		time.Sleep(250 * time.Millisecond)
	}
}
