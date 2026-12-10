package microvm

import (
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// waitExit returns once the process pid has exited. pid need not be a child:
// it is a jailed machine's conmon, which lasts as long as its container's
// process. A pidfd says so at once; without one (Linux before 5.3) it looks
// four times a second.
func waitExit(pid int) {
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		for syscall.Kill(pid, 0) == nil {
			time.Sleep(250 * time.Millisecond)
		}
		return
	}
	defer unix.Close(fd)
	for {
		if _, err := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, -1); err != unix.EINTR {
			return
		}
	}
}
