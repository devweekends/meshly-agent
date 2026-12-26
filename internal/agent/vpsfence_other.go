//go:build !linux

package agent

import (
	"context"
	"errors"
)

// RunVPSFence: the fence keeper runs where VPSs do, on Linux (vpsfence.go).
func RunVPSFence(ctx context.Context, stateDir, runtimeBin string) error {
	return errors.New("the VPS fence keeper needs Linux")
}

func (a *Agent) ensureFenceKeeper() {}
