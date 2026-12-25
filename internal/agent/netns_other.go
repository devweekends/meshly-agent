//go:build !linux

package agent

import (
	"errors"
	"net"
	"time"
)

// VPSs run only on Linux machines (netns_linux.go).
func dialInNetns(nsPath, addr string, timeout time.Duration) (net.Conn, error) {
	return nil, errors.New("VPSs need Linux")
}

// Lab machines, sandboxes among them, run only on Linux (netns_linux.go).
func inNetns(nsPath string, fn func() error) error {
	return errors.New("sandboxes need Linux")
}
