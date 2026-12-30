//go:build windows

package main

import (
	"fmt"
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
// the laptop was removed), starts the agent when it is not running, and keeps
// Ubuntu running while the agent runs (keepAwake). The installer and binaries
// ship in the "agent" folder next to Meshly.exe.

const createNoWindow = 0x08000000

// Keeping Ubuntu awake (docs/decisions/0027-keep-wsl-awake.md). Windows stops a
// WSL distro a few seconds after the last wsl.exe command ends. With systemd on,
// which new Ubuntu installs have, that happens even while programs run inside
// it, and the agent stops with it. An open wsl.exe counts as someone using the
// distro, so while the agent answers, Meshly holds one that only sleeps.
//
// The holder is not tied to the window: closing Meshly does not stop sharing
// (Pause sharing does). flock keeps it to one per distro however often Meshly
// is opened: another one ends at once, and the first keeps holding. It ends
// when Ubuntu stops (wsl --shutdown, or Windows restarting).
const (
	awakeLock  = "/run/meshly-awake.lock"
	awakeCheck = 10 * time.Second // also how soon a holder that went away is replaced
)

var awake = make(chan struct{}, 1)

// wake has keepAwake look now: the agent has just started, and Ubuntu stops
// within seconds of the command that started it unless something holds it.
func wake() {
	select {
	case awake <- struct{}{}:
	default:
	}
}

func keepAwake() {
	distro := ""
	for {
		// Asking the agent never starts Ubuntu: when it is stopped, nothing answers.
		if agentRunning() {
			if distro == "" {
				distro = findDistro()
			}
			if distro != "" {
				// Returns when Ubuntu stops, or at once while another holder runs.
				wsl("-d", distro, "-u", "root", "--exec", "flock", "-n", awakeLock, "sleep", "infinity").Run()
			}
		}
		select {
		case <-awake:
		case <-time.After(awakeCheck):
		}
	}
}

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
		names = append(names, strings.TrimSpace(strings.Trim(line, "\x00\r")))
	}
	return pickDistro(names)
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

func setupRoutes(mux *http.ServeMux) {
	go keepAwake()
	mux.HandleFunc("GET /api/setup/status", func(w http.ResponseWriter, r *http.Request) {
		distro := findDistro()
		// Installed: the app's mark. Only without it is Ubuntu asked, since
		// asking starts Ubuntu: a stopped one would be started at every
		// refresh, and the window would wait for it to boot.
		installed := distro != "" && fileExists(installedMark())
		if distro != "" && !installed && wsl("-d", distro, "-u", "root", "--", "test", "-x", "/opt/meshly/agent").Run() == nil {
			installed = true // set up by a Meshly before the mark
			os.WriteFile(installedMark(), nil, 0o644)
		}
		_, bundleErr := os.Stat(filepath.Join(exeDir(), "agent", "install-agent.sh"))
		setup.mu.Lock()
		busy := setup.busy
		setup.mu.Unlock()
		log := tail(setupLogPath(), 16000)
		p := parseProgress(log, nowMS())
		if p != nil && !p.Done && !p.Failed && !busy {
			checkLive(p)
			log = tail(setupLogPath(), 16000)
			p = parseProgress(log, nowMS())
		}
		// What Ubuntu has, for the choice before setup: not needed once installed.
		var machine *machineView
		if distro != "" && !installed {
			machine = wslMachine(distro)
		}
		writeJSON(w, 200, map[string]any{
			"supported": true, "wsl": distro != "", "distro": distro, "installed": installed,
			"running": agentRunning(), "busy": busy, "bundle": bundleErr == nil,
			"machine": machine, "progress": p, "log": tailString(withoutMarkers(log), 4000),
		})
	})
	mux.HandleFunc("POST /api/setup/install", func(w http.ResponseWriter, r *http.Request) {
		choice := readChoice(w, r)
		c := currentConfig()
		distro := findDistro()
		script := filepath.Join(exeDir(), "agent", "install-agent.sh")
		switch {
		case distro == "":
			writeJSON(w, 400, map[string]string{"error": "WSL with Ubuntu is not installed"})
			return
		case c.PikoUpstream == "":
			writeJSON(w, 400, map[string]string{"error": "this Meshly has no tunnel address built in: download it again from meshlycloud.com"})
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
		os.MkdirAll(filepath.Dir(setupLogPath()), 0o755)
		beginPlan("install-windows", "Setting up this laptop in WSL ("+distro+")…\n")
		logMarker("step", "ubuntu", "start")
		logMarker("step", "ubuntu", "done")
		// A one-time key from the server makes this laptop the signed-in provider's.
		logMarker("step", "key", "start")
		key, err := providerKey()
		if err != nil {
			logMarker("step", "key", "fail "+err.Error())
			endSetup()
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		logMarker("step", "key", "done")
		go func() {
			defer endSetup()
			args := []string{"-d", distro, "-u", "root", "--", "env"}
			if choice.CPUMilli > 0 && choice.MemMB > 0 {
				args = append(args, fmt.Sprintf("CPU=%d", choice.CPUMilli), fmt.Sprintf("MEM=%d", choice.MemMB))
			}
			args = append(args, "bash", toWSLPath(script), c.Coordinator, c.PikoUpstream, key)
			if err := runLogged(wsl(args...)); err != nil {
				appendLog("\nSetup failed: " + err.Error() + "\n")
				return
			}
			os.WriteFile(installedMark(), nil, 0o644)
			wake()
			// The running agent keeps the choice (owner.json), over an older one.
			for i := 0; i < 5; i++ {
				if setLimits(choice.CPUMilli, choice.MemMB) == nil {
					break
				}
				time.Sleep(2 * time.Second)
			}
			appendLog("\nThe agent is running. Meshly's server is checking this laptop…\n")
		}()
		writeJSON(w, 200, map[string]string{"started": "install"})
	})
	mux.HandleFunc("POST /api/setup/start", func(w http.ResponseWriter, r *http.Request) {
		if findDistro() == "" {
			writeJSON(w, 400, map[string]string{"error": "WSL with Ubuntu is not installed"})
			return
		}
		if !startSetup() {
			writeJSON(w, 409, map[string]string{"error": "setup is already running"})
			return
		}
		go func() {
			defer endSetup()
			startSharing(false)
		}()
		writeJSON(w, 200, map[string]string{"started": "agent"})
	})
}

// installedMark: the agent was installed here, so Meshly starts it whenever it
// has stopped (autoStartLoop). Without it Meshly doesn't start Ubuntu unasked.
func installedMark() string { return filepath.Join(dataDir(), "agent-installed") }

// startSharing starts Ubuntu and the agent, with its steps in the setup log.
// The caller holds the setup (startSetup).
func startSharing(auto bool) error {
	distro := findDistro()
	first := "Starting sharing…\n"
	if auto {
		first = "Ubuntu or the agent had stopped, so Meshly is starting sharing again…\n"
	}
	os.MkdirAll(filepath.Dir(setupLogPath()), 0o755)
	beginPlan("start-windows", first)
	logMarker("step", "ubuntu", "start")
	if distro == "" || wsl("-d", distro, "-u", "root", "--", "true").Run() != nil {
		appendLog("Ubuntu (WSL) did not start.\n")
		logMarker("step", "ubuntu", "fail Ubuntu (WSL) did not start")
		return fmt.Errorf("Ubuntu did not start")
	}
	logMarker("step", "ubuntu", "done")
	// With this Meshly's addresses, as a Mac's start does: a laptop set up
	// before Meshly moved to a new address follows it here.
	c := currentConfig()
	wsl("-d", distro, "-u", "root", "--", "sed", "-i", "s|^CP=.*|CP="+c.Coordinator+"|; s|^PIKO=.*|PIKO="+c.PikoUpstream+"|", "/opt/meshly/agent.env").Run()
	// The agent that came with this Meshly, when it differs from the one
	// installed: opening a newer Meshly updates it (refresh-agent.sh keeps the
	// laptop's identity and the owner's choice).
	bundle := filepath.Join(exeDir(), "agent")
	logMarker("step", "update", "start")
	if fileExists(filepath.Join(bundle, "refresh-agent.sh")) && fileExists(filepath.Join(bundle, "meshly-agent")) {
		out, err := wsl("-d", distro, "-u", "root", "--exec", "bash", toWSLPath(filepath.Join(bundle, "refresh-agent.sh"))).CombinedOutput()
		appendLog(withoutMarkers(string(out)))
		switch {
		case err != nil:
			// The installed agent still starts: an update that failed is no
			// reason not to share.
			appendLog("Could not update the agent (" + err.Error() + "): starting the one installed.\n")
			logMarker("step", "update", "skip")
		case strings.Contains(string(out), "::refresh updated"):
			logMarker("step", "update", "done")
		default:
			logMarker("step", "update", "skip")
		}
	} else {
		logMarker("step", "update", "skip")
	}
	// The start script that came with this Meshly when it is there: the one an
	// older Meshly installed may trust a stale PID file and never start.
	script := "/opt/meshly/start-agent.sh"
	if p := filepath.Join(bundle, "start-agent.sh"); fileExists(p) {
		script = toWSLPath(p)
	}
	logMarker("step", "start", "start")
	if err := runLogged(wsl("-d", distro, "-u", "root", "--exec", "bash", script)); err != nil {
		logMarker("step", "start", "fail the agent did not start")
		return err
	}
	logMarker("step", "start", "done")
	wake()
	return nil
}

// autoStartReady and autoStart are autoStartLoop's (setup_shared.go): this
// laptop shares, and the agent is to be started again.
func autoStartReady() bool {
	if fileExists(installedMark()) {
		return findDistro() != ""
	}
	// Set up by a Meshly from before the mark: asked once a run, since asking
	// starts Ubuntu.
	legacyOnce.Do(func() {
		if d := findDistro(); d != "" && wsl("-d", d, "-u", "root", "--", "test", "-x", "/opt/meshly/agent").Run() == nil {
			os.WriteFile(installedMark(), nil, 0o644)
		}
	})
	return fileExists(installedMark())
}

var legacyOnce sync.Once

func autoStart() error { return startSharing(true) }

// wslMachine is what Ubuntu has, which is what the agent can share (WSL gives
// it part of the laptop's memory). Asked once every few minutes.
var machineCache struct {
	sync.Mutex
	at time.Time
	v  *machineView
}

func wslMachine(distro string) *machineView {
	machineCache.Lock()
	defer machineCache.Unlock()
	if machineCache.v != nil && time.Since(machineCache.at) < 5*time.Minute {
		return machineCache.v
	}
	out, err := wsl("-d", distro, "-u", "root", "--", "sh", "-c", "nproc; grep MemTotal /proc/meminfo").Output()
	if err != nil {
		return machineCache.v
	}
	if v := parseMachine(string(out)); v != nil {
		machineCache.v, machineCache.at = v, time.Now()
	}
	return machineCache.v
}

// afterAddressChange points the installed agent at the new coordinator and Piko
// addresses and restarts it: when Meshly moved to a new address (followMovedServer).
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

// prepareAhead: on Windows, setting up needs the account's key from the start
// (the installer in WSL joins as it installs), so nothing is fetched ahead.
func prepareAhead() {}
