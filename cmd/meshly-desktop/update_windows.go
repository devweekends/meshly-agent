//go:build windows

package main

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// A Windows update is a new Meshly.zip: Meshly.exe, its agent folder and its
// README, put over the folder this Meshly runs from. Windows lets a running
// program be renamed but not overwritten, so Meshly.exe moves aside
// (Meshly.exe.old, removed at the next start) and the new one takes its name.
// Then the new Meshly starts, waits for this one to end, and opens its window.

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

// canReplaceSelf says why Meshly can't update itself where it is, if it can't:
// a folder it may not write in, such as Program Files.
func canReplaceSelf() error {
	exe, err := selfExe()
	if err != nil {
		return err
	}
	dir := filepath.Dir(exe)
	f, err := os.CreateTemp(dir, ".meshly-write-test-*")
	if err != nil {
		return fmt.Errorf("Meshly runs from %s, where it can't write: download the new Meshly from meshlycloud.com/download", dir)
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
	dir := filepath.Dir(exe)
	z, err := zip.OpenReader(s.Path)
	if err != nil {
		return fmt.Errorf("the update can't be opened: %w", err)
	}
	defer z.Close()
	// Every file first goes next to its place as NAME.new; only when all are
	// written do they take their names, so a full disk changes nothing.
	type move struct{ tmp, dest string }
	var moves []move
	undo := func() {
		for _, m := range moves {
			os.Remove(m.tmp)
		}
	}
	sawExe := false
	for _, f := range z.File {
		rel, ok := strings.CutPrefix(f.Name, "Meshly/")
		if !ok || rel == "" || strings.HasSuffix(f.Name, "/") {
			continue
		}
		rel = filepath.FromSlash(rel)
		if !filepath.IsLocal(rel) {
			undo()
			return fmt.Errorf("the update holds an odd path: %q", f.Name)
		}
		dest := filepath.Join(dir, rel)
		if strings.EqualFold(rel, "Meshly.exe") {
			dest, sawExe = exe, true // the person may have renamed it
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			undo()
			return err
		}
		tmp := dest + ".new"
		if err := extractTo(f, tmp); err != nil {
			undo()
			return fmt.Errorf("writing %s: %w", rel, err)
		}
		moves = append(moves, move{tmp, dest})
	}
	if !sawExe {
		undo()
		return errors.New("the update has no Meshly.exe")
	}
	old := exe + ".old"
	os.Remove(old)
	if err := os.Rename(exe, old); err != nil {
		undo()
		return fmt.Errorf("moving the running Meshly aside: %w", err)
	}
	for i, m := range moves {
		if err := os.Rename(m.tmp, m.dest); err != nil {
			if m.dest == exe || !fileExists(exe) {
				os.Rename(old, exe) // keep a Meshly that starts
			}
			for _, r := range moves[i:] {
				os.Remove(r.tmp)
			}
			return fmt.Errorf("putting %s in place: %w", filepath.Base(m.dest), err)
		}
	}
	cmd := exec.Command(exe)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "MESHLY_AFTER_UPDATE="+strconv.Itoa(os.Getpid()))
	if err := cmd.Start(); err != nil {
		os.Remove(exe)
		os.Rename(old, exe)
		return fmt.Errorf("starting the new Meshly: %w", err)
	}
	cmd.Process.Release()
	return nil
}

func extractTo(f *zip.File, dest string) error {
	if f.UncompressedSize64 > updateMaxSize {
		return errors.New("too big")
	}
	r, err := f.Open()
	if err != nil {
		return err
	}
	defer r.Close()
	w, err := os.Create(dest)
	if err != nil {
		return err
	}
	if _, err := io.Copy(w, io.LimitReader(r, updateMaxSize)); err != nil {
		w.Close()
		os.Remove(dest)
		return err
	}
	return w.Close()
}

// waitForOldMeshly: a Meshly started by an update waits for the one that
// started it to end, so two windows never hold the window's data at once.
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
	p, err := os.FindProcess(pid)
	if err != nil {
		return // it has ended already
	}
	done := make(chan struct{})
	go func() { p.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
	}
}

// cleanAfterUpdate removes the Meshly an update moved aside. It may still be
// ending for a moment, so this tries for a little while.
func cleanAfterUpdate() {
	exe, err := selfExe()
	if err != nil {
		return
	}
	old := exe + ".old"
	if !fileExists(old) {
		return
	}
	go func() {
		for i := 0; i < 20 && fileExists(old); i++ {
			if os.Remove(old) == nil {
				return
			}
			time.Sleep(time.Second)
		}
	}()
}

// agentOutdated: the agent installed in Ubuntu differs from the one in this
// Meshly's agent folder.
func agentOutdated() bool {
	bundle := filepath.Join(exeDir(), "agent", "meshly-agent")
	distro := findDistro()
	if !fileExists(bundle) || distro == "" {
		return false
	}
	err := wsl("-d", distro, "-u", "root", "--", "cmp", "-s", toWSLPath(bundle), "/opt/meshly/agent").Run()
	var ee *exec.ExitError
	return errors.As(err, &ee) && ee.ExitCode() == 1 // 1: they differ; 2: trouble
}

func stopAgentForUpdate() error {
	distro := findDistro()
	if distro == "" {
		return errors.New("no Ubuntu")
	}
	script := "/opt/meshly/stop-agent.sh"
	if p := filepath.Join(exeDir(), "agent", "stop-agent.sh"); fileExists(p) {
		script = toWSLPath(p)
	}
	return wsl("-d", distro, "-u", "root", "--exec", "bash", script).Run()
}
