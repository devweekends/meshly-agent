//go:build windows || darwin

package main

import (
	"bytes"
	"net/http"
	"os"
	"os/exec"
	"sync"
	"time"
)

// What this-laptop setup does the same on Windows (setup_windows.go: the
// agent in WSL) and on a Mac (setup_darwin.go: the agent in a Lima VM).

var setup struct {
	mu   sync.Mutex
	busy bool
}

func agentRunning() bool {
	c := http.Client{Timeout: 1500 * time.Millisecond}
	resp, err := c.Get(currentConfig().AgentAPI + "/local/status")
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == 200
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func tail(path string, n int) string {
	b, _ := os.ReadFile(path)
	if len(b) > n {
		b = b[len(b)-n:]
	}
	return string(b)
}

// runLogged runs cmd with its output in the setup log, its errors last.
func runLogged(cmd *exec.Cmd) error {
	f, err := os.OpenFile(setupLogPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = f, &buf
	err = cmd.Run()
	if buf.Len() > 0 {
		f.Write(buf.Bytes())
	}
	return err
}

func startSetup() bool {
	setup.mu.Lock()
	defer setup.mu.Unlock()
	if setup.busy {
		return false
	}
	setup.busy = true
	return true
}

func endSetup() {
	setup.mu.Lock()
	setup.busy = false
	setup.mu.Unlock()
}

func setupBusy() bool {
	setup.mu.Lock()
	defer setup.mu.Unlock()
	return setup.busy
}

// autoStartLoop starts sharing again by itself when the agent has stopped on a
// computer that shares (decision 0059): Windows stopped Ubuntu, the Mac
// restarted and its VM with it, or the laptop woke up. It looks every 20
// seconds while someone is signed in, and after a failed start waits longer
// each time (1, 2, 5, then 15 minutes), so a computer that can't start the
// agent isn't kept busy. The window shows each start's steps, as for a start
// by hand.
func autoStartLoop() {
	waits := []time.Duration{time.Minute, 2 * time.Minute, 5 * time.Minute, 15 * time.Minute}
	failed := 0
	var next time.Time
	time.Sleep(3 * time.Second)
	for {
		if currentConfig().Session != "" && time.Now().After(next) && !setupBusy() && !agentRunning() && autoStartReady() && startSetup() {
			err := autoStart()
			endSetup()
			if err != nil {
				next = time.Now().Add(waits[min(failed, len(waits)-1)])
				failed++
			} else {
				failed, next = 0, time.Time{}
			}
		}
		time.Sleep(20 * time.Second)
	}
}
