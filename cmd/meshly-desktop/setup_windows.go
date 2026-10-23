//go:build windows

package main

import (
	"bytes"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"
)

// This-laptop setup on Windows: the agent runs inside WSL (Ubuntu). The app finds
// the distro, runs the bundled installer there (once, or again to rejoin after
// the laptop was removed), and starts the agent when it is not running. The
// installer and binaries ship in the "agent" folder next to Meshly.exe.

const createNoWindow = 0x08000000

var setup struct {
	mu   sync.Mutex
	busy bool
}

func setupLogPath() string { return filepath.Join(filepath.Dir(userConfigPath()), "setup.log") }

func wsl(args ...string) *exec.Cmd {
	cmd := exec.Command("wsl.exe", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	return cmd
}

// findDistro returns the first installed Ubuntu (or any non-Docker) WSL distro.
func findDistro() string {
	out, err := wsl("-l", "-q").Output()
	if err != nil {
		return ""
	}
	var names []string
	for _, line := range strings.Split(decodeUTF16(out), "\n") {
		n := strings.TrimSpace(strings.Trim(line, "\x00\r"))
		if n != "" && !strings.HasPrefix(strings.ToLower(n), "docker-desktop") {
			names = append(names, n)
		}
	}
	for _, n := range names {
		if strings.Contains(strings.ToLower(n), "ubuntu") {
			return n
		}
	}
	if len(names) > 0 {
		return names[0]
	}
	return ""
}

func decodeUTF16(b []byte) string {
	if len(b) >= 2 && b[1] == 0 { // wsl.exe prints UTF-16LE
		u := make([]uint16, len(b)/2)
		for i := range u {
			u[i] = uint16(b[2*i]) | uint16(b[2*i+1])<<8
		}
		return string(utf16.Decode(u))
	}
	return string(b)
}

// toWSLPath turns C:\Users\a\Meshly into /mnt/c/Users/a/Meshly.
func toWSLPath(p string) string {
	if len(p) >= 2 && p[1] == ':' {
		return "/mnt/" + strings.ToLower(p[:1]) + strings.ReplaceAll(p[2:], `\`, "/")
	}
	return strings.ReplaceAll(p, `\`, "/")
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

func tail(path string, n int) string {
	b, _ := os.ReadFile(path)
	if len(b) > n {
		b = b[len(b)-n:]
	}
	return string(b)
}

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

func setupRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/setup/status", func(w http.ResponseWriter, r *http.Request) {
		distro := findDistro()
		installed := false
		if distro != "" {
			installed = wsl("-d", distro, "-u", "root", "--", "test", "-x", "/opt/meshly/agent").Run() == nil
		}
		_, bundleErr := os.Stat(filepath.Join(exeDir(), "agent", "install-agent.sh"))
		setup.mu.Lock()
		busy := setup.busy
		setup.mu.Unlock()
		writeJSON(w, 200, map[string]any{
			"supported": true, "wsl": distro != "", "distro": distro, "installed": installed,
			"running": agentRunning(), "busy": busy, "bundle": bundleErr == nil,
			"log": tail(setupLogPath(), 4000),
		})
	})
	mux.HandleFunc("POST /api/setup/install", func(w http.ResponseWriter, r *http.Request) {
		c := currentConfig()
		distro := findDistro()
		script := filepath.Join(exeDir(), "agent", "install-agent.sh")
		switch {
		case distro == "":
			writeJSON(w, 400, map[string]string{"error": "WSL with Ubuntu is not installed"})
			return
		case c.PikoUpstream == "":
			writeJSON(w, 400, map[string]string{"error": "enter the tunnel address in Settings first"})
			return
		}
		if _, err := os.Stat(script); err != nil {
			writeJSON(w, 400, map[string]string{"error": "the agent folder is missing next to Meshly.exe"})
			return
		}
		if !startSetup() {
			writeJSON(w, 409, map[string]string{"error": "setup is already running"})
			return
		}
		// A one-time key from the server makes this laptop the signed-in provider's.
		key, err := providerKey()
		if err != nil {
			endSetup()
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		os.MkdirAll(filepath.Dir(setupLogPath()), 0o755)
		os.WriteFile(setupLogPath(), []byte("Setting up this laptop in WSL ("+distro+")…\n"), 0o644)
		go func() {
			defer endSetup()
			err := runLogged(wsl("-d", distro, "-u", "root", "--", "bash", toWSLPath(script), c.Coordinator, c.PikoUpstream, key))
			msg := "\nDone. This laptop is sharing.\n"
			if err != nil {
				msg = "\nSetup failed: " + err.Error() + "\n"
			}
			f, _ := os.OpenFile(setupLogPath(), os.O_APPEND|os.O_WRONLY, 0o644)
			f.WriteString(msg)
			f.Close()
		}()
		writeJSON(w, 200, map[string]string{"started": "install"})
	})
	mux.HandleFunc("POST /api/setup/start", func(w http.ResponseWriter, r *http.Request) {
		distro := findDistro()
		if distro == "" {
			writeJSON(w, 400, map[string]string{"error": "WSL with Ubuntu is not installed"})
			return
		}
		if err := runLogged(wsl("-d", distro, "-u", "root", "--", "bash", "/opt/meshly/start-agent.sh")); err != nil {
			writeJSON(w, 500, map[string]string{"error": "the agent did not start; see the setup log"})
			return
		}
		writeJSON(w, 200, map[string]string{"started": "agent"})
	})
}

// afterAddressChange points the installed agent at the new coordinator and Piko
// addresses (quick-tunnel addresses change on every restart) and restarts it.
func afterAddressChange(c Config) string {
	distro := findDistro()
	if distro == "" || wsl("-d", distro, "-u", "root", "--", "test", "-x", "/opt/meshly/update-agent.sh").Run() != nil {
		return ""
	}
	if err := runLogged(wsl("-d", distro, "-u", "root", "--", "bash", "/opt/meshly/update-agent.sh", c.Coordinator, c.PikoUpstream)); err != nil {
		return "Saved, but the agent could not be restarted with the new addresses; see This laptop."
	}
	return "Saved. The agent on this laptop now uses the new addresses."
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
