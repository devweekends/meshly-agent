//go:build linux

package agent

import (
	"net"
	"os"
	"runtime"
	"time"

	"golang.org/x/sys/unix"
)

// dialInNetns connects to addr (TCP) from inside the network namespace at
// nsPath: a VPS's own, where a program that listens on localhost only answers
// too. A socket belongs to the namespace it was made in, so the thread that
// makes it switches namespace first. That thread stays locked, and Go ends a
// locked thread with its goroutine (the main thread it parks for good
// instead, see ownNetns): no other goroutine ever runs in the VPS's
// namespace.
func dialInNetns(nsPath, addr string, timeout time.Duration) (net.Conn, error) {
	ns, err := os.Open(nsPath)
	if err != nil {
		return nil, err
	}
	type result struct {
		c   net.Conn
		err error
	}
	ch := make(chan result, 1)
	go func() {
		defer ns.Close()
		runtime.LockOSThread() // never unlocked (see above)
		if err := unix.Setns(int(ns.Fd()), unix.CLONE_NEWNET); err != nil {
			ch <- result{nil, err}
			return
		}
		c, err := net.DialTimeout("tcp", addr, timeout)
		ch <- result{c, err}
	}()
	r := <-ch
	return r.c, r.err
}

// inNetns runs fn in the network namespace at nsPath, on a thread of its
// own: the sockets fn makes belong to that namespace for good, whichever
// thread uses them later. An agent sandbox's filter listens in the
// sandbox's namespace that way (sandboxnet.go), and dials out from the
// machine's. As in dialInNetns, the thread stays locked and ends with its
// goroutine: no other goroutine ever runs in the sandbox's namespace.
func inNetns(nsPath string, fn func() error) error {
	ns, err := os.Open(nsPath)
	if err != nil {
		return err
	}
	ch := make(chan error, 1)
	go func() {
		defer ns.Close()
		runtime.LockOSThread() // never unlocked (see above)
		if err := unix.Setns(int(ns.Fd()), unix.CLONE_NEWNET); err != nil {
			ch <- err
			return
		}
		ch <- fn()
	}()
	return <-ch
}
