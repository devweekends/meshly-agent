//go:build !linux

package agent

import (
	"errors"
	"os"
	"os/exec"
)

// The agent runs on Linux (on Windows, inside WSL); elsewhere a VPS session
// can't be given a terminal.

var errNoPTY = errors.New("terminals need Linux")

func openPTY() (master, tty *os.File, err error)       { return nil, nil, errNoPTY }
func setPTYSize(master *os.File, cols, rows int) error { return errNoPTY }
func onTTY(cmd *exec.Cmd, tty *os.File)                {}
