//go:build darwin

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// A Mac update is a new meshly-desktop-macos: the program inside Meshly.app
// (internal/cp/install.sh puts it in Contents/MacOS/Meshly). The running one
// moves aside (Meshly.old, removed at the next start), the new one takes its
// name and is signed for this Mac as install.sh does (ad hoc), and the new
// Meshly starts in the background, waits for this one to end, and opens its
// page in the browser (openWindow), where the old tab stops answering.

func selfExe() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	return exe, nil
}

func canReplaceSelf() error {
	exe, err := selfExe()
	if err != nil {
		return err
	}
	dir := filepath.Dir(exe)
	f, err := os.CreateTemp(dir, ".meshly-write-test-*")
	if err != nil {
		return fmt.Errorf("Meshly runs from %s, where it can't write: install it again with the command on meshlycloud.com/download", dir)
	}
	f.Close()
	os.Remove(f.Name())
	return nil
}

func applyUpdate(s *stagedUpdate) error {
	exe, err := selfExe()
	if err != nil {
		return err
	}
	tmp := exe + ".new"
	if err := copyFile(s.Path, tmp, 0o755); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("writing the new Meshly: %w", err)
	}
	old := exe + ".old"
	os.Remove(old)
	if err := os.Rename(exe, old); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("moving the running Meshly aside: %w", err)
	}
	if err := os.Rename(tmp, exe); err != nil {
		os.Rename(old, exe)
		return fmt.Errorf("putting the new Meshly in place: %w", err)
	}
	if i := strings.Index(exe, ".app/Contents/MacOS/"); i > 0 {
		exec.Command("codesign", "--force", "--sign", "-", exe[:i+4]).Run()
	}
	logf, _ := os.OpenFile(filepath.Join(dataDir(), "meshly.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), "MESHLY_SERVE=1", "MESHLY_AFTER_UPDATE="+strconv.Itoa(os.Getpid()))
	if logf != nil {
		cmd.Stdout, cmd.Stderr = logf, logf
		defer logf.Close()
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		os.Remove(exe)
		os.Rename(old, exe)
		return fmt.Errorf("starting the new Meshly: %w", err)
	}
	cmd.Process.Release()
	return nil
}

func copyFile(from, to string, mode os.FileMode) error {
	r, err := os.Open(from)
	if err != nil {
		return err
	}
	defer r.Close()
	w, err := os.OpenFile(to, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(w, r); err != nil {
		w.Close()
		return err
	}
	return w.Close()
}

func waitForOldMeshly() {
	v := os.Getenv("MESHLY_AFTER_UPDATE")
	if v == "" {
		return
	}
	os.Unsetenv("MESHLY_AFTER_UPDATE")
	pid, err := strconv.Atoi(v)
	if err != nil {
		return
	}
	for i := 0; i < 200; i++ {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func cleanAfterUpdate() {
	if exe, err := selfExe(); err == nil {
		os.Remove(exe + ".old")
	}
}

// agentOutdated: Meshly's server has an agent newer than the one installed in
// the VM (curl -z answers 200 for newer, 304 for not).
func agentOutdated() bool {
	if vmStatus() != "Running" {
		return false
	}
	c := currentConfig()
	out, err := inVM("curl", "-fsI", "-o", "/dev/null", "-w", "%{http_code}", "-z", "/opt/meshly/agent",
		vmURL(c.Coordinator)+"/download/agent-linux-arm64").Output()
	return err == nil && strings.TrimSpace(string(out)) == "200"
}

func stopAgentForUpdate() error {
	return runLima(inVM("sudo", "bash", "/opt/meshly/stop-agent.sh"))
}
