//go:build linux

package agent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// RunVPSFence runs the fence keeper (agent -vps-fence) of the agent whose
// state folder is stateDir (vpsfence.go), until it is stopped, a newer one
// takes over, the machine leaves, or nothing is left to fence.
func RunVPSFence(ctx context.Context, stateDir, runtimeBin string) error {
	machine, err := machineOf(stateDir)
	if err != nil {
		return fmt.Errorf("vps-fence: %w", err)
	}
	lock, err := takeFenceLock(stateDir)
	if err != nil {
		return fmt.Errorf("vps-fence: %w", err)
	}
	defer lock.Close()
	pid := strconv.Itoa(os.Getpid())
	if err := writeDurably(fencePIDPath(stateDir), []byte(pid+"\n")); err != nil {
		return fmt.Errorf("vps-fence: %w", err)
	}
	defer func() {
		if b, _ := os.ReadFile(fencePIDPath(stateDir)); strings.TrimSpace(string(b)) == pid {
			os.Remove(fencePIDPath(stateDir))
		}
	}()
	log.Printf("vps-fence: watching machine %s's VPSs: they pause once the agent hasn't heard from the control plane for %s", machine, vpsFence)
	k := &fenceKeeper{stateDir: stateDir, bin: runtimeBin, machine: machine}
	t := time.NewTicker(fenceEvery)
	defer t.Stop()
	for {
		if k.once(ctx, time.Now()) {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// takeFenceLock takes the fence keeper's lock for stateDir: one keeper per
// agent. An older keeper that has it is asked to stop, and given 10 s: an
// agent starts a new keeper when it starts, and it may be a newer program.
func takeFenceLock(stateDir string) (*os.File, error) {
	f, err := os.OpenFile(fenceLockPath(stateDir), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) == nil {
		return f, nil
	}
	if pid := readFencePID(stateDir); pid > 0 && pid != os.Getpid() && isFenceKeeper(pid, stateDir) {
		syscall.Kill(pid, syscall.SIGTERM)
	}
	for i := 0; i < 100; i++ {
		time.Sleep(100 * time.Millisecond)
		if unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) == nil {
			return f, nil
		}
	}
	f.Close()
	return nil, errors.New("another fence keeper runs for this agent and didn't stop")
}

func readFencePID(stateDir string) int {
	b, err := os.ReadFile(fencePIDPath(stateDir))
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return pid
}

// isFenceKeeper says whether process pid is a fence keeper for stateDir, and
// not some other program that has its number now.
func isFenceKeeper(pid int, stateDir string) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return false
	}
	args := strings.Split(strings.TrimRight(string(b), "\x00"), "\x00")
	return slices.Contains(args, "-vps-fence") && slices.Contains(args, stateDir)
}

// fenceKeeperRunning says whether a fence keeper for stateDir runs.
func fenceKeeperRunning(stateDir string) bool {
	pid := readFencePID(stateDir)
	return pid > 0 && isFenceKeeper(pid, stateDir)
}

// ensureFenceKeeper makes sure the fence keeper runs. The first time after
// this agent starts it starts a new one, which takes over from an older one;
// later, a new one only when none runs. Called from the VPS loop alone, while
// this machine has VPSs and hears from the control plane.
func (a *Agent) ensureFenceKeeper() {
	if time.Since(a.fenceAt) < fenceEnsureEvery {
		return
	}
	a.fenceAt = time.Now()
	if a.fenceStarted && fenceKeeperRunning(a.cfg.StateDir) {
		return
	}
	a.fenceStarted = true
	a.startFenceKeeper()
}

// startFenceKeeper starts the fence keeper: this program with -vps-fence. It
// runs in a session of its own, so a stop that kills the agent's process
// group (the desktop app's) leaves it, and under systemd in a scope of its
// own, so stopping the agent's unit leaves it too, whatever the unit's
// KillMode. Its log goes where the agent's does.
func (a *Agent) startFenceKeeper() {
	exe, err := os.Executable()
	if err != nil {
		log.Printf("vps-fence: starting the fence keeper: %v", err)
		return
	}
	args := []string{exe, "-vps-fence", "-state-dir", a.cfg.StateDir, "-runtime", a.cfg.RuntimeBin, "-name", a.cfg.Name}
	scope := !a.fenceNoScope.Load() && systemdScopes()
	if scope {
		args = append([]string{"systemd-run", "--scope", "--quiet", "--collect", "--description=Meshly VPS fence keeper", "--"}, args...)
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		log.Printf("vps-fence: starting the fence keeper: %v", err)
		if scope {
			a.fenceNoScope.Store(true)
		}
		return
	}
	started := time.Now()
	go func() {
		err := cmd.Wait() // reaps it, should it stop while this agent runs
		if scope && err != nil && time.Since(started) < 5*time.Second {
			log.Printf("vps-fence: the fence keeper didn't start in a systemd scope (%v): starting it on its own", err)
			a.fenceNoScope.Store(true)
			a.startFenceKeeper()
		}
	}()
}

// systemdScopes says whether this machine runs systemd, and systemd-run can
// put a process in a scope of its own.
func systemdScopes() bool {
	if os.Geteuid() != 0 {
		return false
	}
	if fi, err := os.Stat("/run/systemd/system"); err != nil || !fi.IsDir() {
		return false
	}
	_, err := exec.LookPath("systemd-run")
	return err == nil
}
