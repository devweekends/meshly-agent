//go:build darwin

package main

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	agentfiles "github.com/devweekends/meshly-agent/packaging/agent"

	"golang.org/x/sys/unix"
)

// This-Mac setup: the agent runs in a small Linux VM made with Lima, on Apple's
// Virtualization framework, as it runs in WSL on Windows. The first time, the
// app creates the VM "meshly", copies the agent's scripts into it (they are
// built into the app) and runs the installer there, which downloads the agent
// for the VM's CPU from Meshly's server. Lima keeps the VM running when the app
// closes; after the Mac restarts, Start sharing starts it again.
//
// The VM shares no folder of the Mac, and of what listens in it only the
// agent's local API reaches the Mac (127.0.0.1:7070, where the app's window
// asks it): apps from the community run in there, not on the Mac.

const (
	vmName     = "meshly"
	vmSetupDir = "/var/tmp/meshly-setup" // where the scripts go in the VM
	agentPort  = 7070                    // the agent's local API (start-agent.sh)
)

// limactl finds Lima's command: the app's own (lima.go), or one on the PATH or
// where Homebrew puts it (an app opened from Finder gets a PATH without
// Homebrew's folders).
func limactl() string {
	if p := ownLimactl(); p != "" {
		return p
	}
	if p, err := exec.LookPath("limactl"); err == nil {
		return p
	}
	for _, p := range []string{"/opt/homebrew/bin/limactl", "/usr/local/bin/limactl"} {
		if fileExists(p) {
			return p
		}
	}
	return ""
}

func lima(args ...string) *exec.Cmd { return exec.Command(limactl(), args...) }

// inVM runs a command in the VM, as its user (sudo for root).
func inVM(args ...string) *exec.Cmd {
	return lima(append([]string{"shell", "--workdir", "/", vmName}, args...)...)
}

// vmStatus is the VM's state as Lima tells it: Running, Stopped or Broken; ""
// when there is no VM (or no Lima).
func vmStatus() string { return vmInfo().status }

// vmState is what Lima says of the VM: its state (as vmStatus), and two
// settings a VM made by an older Meshly app may lack (see vmTemplate).
type vmState struct {
	status  string
	nested  bool // nested virtualization, for Edorax's labs
	noVsock bool // SSH over the forwarded local port, not over vsock
}

func vmInfo() vmState {
	if limactl() == "" {
		return vmState{}
	}
	out, err := lima("list", "--json", vmName).Output()
	if err != nil {
		return vmState{}
	}
	var v struct {
		Status string `json:"status"`
		Config struct {
			NestedVirtualization *bool `json:"nestedVirtualization"`
			SSH                  struct {
				OverVsock *bool `json:"overVsock"`
			} `json:"ssh"`
		} `json:"config"`
	}
	line, _, _ := bytes.Cut(out, []byte("\n"))
	if json.Unmarshal(line, &v) != nil {
		return vmState{}
	}
	c := v.Config
	return vmState{
		status:  v.Status,
		nested:  c.NestedVirtualization != nil && *c.NestedVirtualization,
		noVsock: c.SSH.OverVsock != nil && !*c.SSH.OverVsock,
	}
}

// installedMark says the installer finished in the VM: a stopped VM can't be
// asked whether the agent is there.
func installedMark() string { return filepath.Join(dataDir(), "vm-installed") }

// runLima runs a Lima command with everything it prints in the setup log as it
// comes (Lima reports its progress on stderr).
func runLima(cmd *exec.Cmd) error {
	f, err := os.OpenFile(setupLogPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	cmd.Stdout, cmd.Stderr = f, f
	return cmd.Run()
}

func logSetup(s string) {
	if f, err := os.OpenFile(setupLogPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
		f.WriteString(s)
		f.Close()
	}
}

// canNest says whether this Mac can give Meshly's VM nested virtualization,
// the /dev/kvm Edorax's labs need for their microVMs: Apple's Virtualization
// framework offers it on an Apple M3 chip or later with macOS 15 or later, and
// Lima asks for it since version 1.0. Without it the Mac shares apps, not labs.
func canNest() bool {
	brand, _ := unix.Sysctl("machdep.cpu.brand_string") // "Apple M3 Pro"
	var chip int
	if _, err := fmt.Sscanf(brand, "Apple M%d", &chip); err != nil || chip < 3 {
		return false
	}
	release, _ := unix.Sysctl("kern.osproductversion") // "15.1"
	var macOS int
	if _, err := fmt.Sscanf(release, "%d", &macOS); err != nil || macOS < 15 {
		return false
	}
	return !limaTooOld()
}

// limaTooOld says the Lima found is older than 1.0, which Meshly's VM needs
// (nested virtualization, its settings). "limactl version 2.3.0"; a version
// this can't read is a development build, so it counts as new enough.
func limaTooOld() bool {
	var major int
	if out, err := lima("--version").Output(); err == nil {
		if _, err := fmt.Sscanf(string(out), "limactl version %d.", &major); err == nil && major < 1 {
			return true
		}
	}
	return false
}

// ensureLima makes sure there is a Lima to use: the one found, if it is 1.0
// or later, or else the app's own, which it fetches now (lima.go) and shows
// in the setup log as it comes.
func ensureLima() error {
	if limactl() != "" && !limaTooOld() {
		return nil
	}
	logSetup(fmt.Sprintf("Getting Lima %s, which runs Meshly's Linux VM (%d MB, once)…\n", limaVersion, limaSizeMB))
	last := -1
	err := fetchLima(context.Background(), limaURL, limaSHA256, limaDir(), func(done, total int64) {
		if total <= 0 {
			return
		}
		if pct := int(done * 100 / total); pct/20 > last {
			last = pct / 20
			logSetup(fmt.Sprintf("  %d%%\n", last*20))
		}
	})
	if err != nil {
		return err
	}
	logSetup("Lima " + limaVersion + " is ready.\n")
	return nil
}

// vmTemplate is the VM Meshly asks Lima for: Ubuntu 26.04 for the Mac's CPU,
// all its cores (the agent keeps Meshly to what the owner shares), and half
// its memory, at least 2 GB: the most the owner can share; the VM takes it
// from the Mac only as it uses it. No folder of the Mac goes in, no Lima
// containerd, no SSH keys of the owner's; only the agent's local API comes out.
// With nest, nested virtualization, for Edorax's labs.
func vmTemplate(nest bool) string {
	mem, _ := unix.SysctlUint64("hw.memsize")
	nested := ""
	if nest {
		nested = "# Edorax's labs run in microVMs in here: they need /dev/kvm.\nnestedVirtualization: true\n"
	}
	return fmt.Sprintf(`# Meshly's VM: the Meshly app made it, and the agent shares this Mac from it.
minimumLimaVersion: "1.0.0"
vmType: vz
cpus: %d
memory: "%dMiB"
%simages:
- location: "https://cloud-images.ubuntu.com/releases/resolute/release-20261016/ubuntu-26.04-server-cloudimg-arm64.img"
  arch: "aarch64"
  digest: "sha256:8eb876c2ccc4b6ff89e4a65d511815923b285e04503ba465809bf587f763da24"
- location: "https://cloud-images.ubuntu.com/releases/resolute/release-20261016/ubuntu-26.04-server-cloudimg-amd64.img"
  arch: "x86_64"
  digest: "sha256:5645d0318ad21f643ebb1ac4567514620e9893380b07b0201fda163baa5b7eb5"
# Ubuntu removes dated images after some months: then its current ones.
- location: "https://cloud-images.ubuntu.com/releases/resolute/release/ubuntu-26.04-server-cloudimg-arm64.img"
  arch: "aarch64"
- location: "https://cloud-images.ubuntu.com/releases/resolute/release/ubuntu-26.04-server-cloudimg-amd64.img"
  arch: "x86_64"
mounts: []
containerd:
  system: false
  user: false
ssh:
  loadDotSSHPubKeys: false
  forwardAgent: false
  # Over the forwarded local port, not over vsock (Lima's default with vz): on
  # macOS 27 with Lima 2.3, Lima's vsock forwarder failed at a new VM's first
  # start and logged the same error in a tight loop, gigabytes in minutes,
  # until the start timed out.
  overVsock: false
portForwards:
- guestIP: "127.0.0.1"
  guestPort: %d
  hostIP: "127.0.0.1"
  hostPort: %d
# Nothing else, on any address: without guestIPMustBeZero: false a 0.0.0.0 rule
# matches only what listens on 0.0.0.0, and Lima forwards the VM's loopback ports.
- guestIP: "0.0.0.0"
  guestIPMustBeZero: false
  proto: any
  ignore: true
`, runtime.NumCPU(), max(2048, int(mem>>20)/2), nested, agentPort, agentPort)
}

// scriptsTar is the agent's scripts as a tar stream, for the VM.
func scriptsTar() ([]byte, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	names, err := fs.Glob(agentfiles.Scripts, "*.sh")
	if err != nil {
		return nil, err
	}
	for _, n := range names {
		b, err := agentfiles.Scripts.ReadFile(n)
		if err != nil {
			return nil, err
		}
		b = bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n")) // a checkout with Windows line endings
		if err := tw.WriteHeader(&tar.Header{Name: n, Mode: 0o755, Size: int64(len(b))}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(b); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil { // the archive's end, before its bytes are taken
		return nil, err
	}
	return buf.Bytes(), nil
}

// vmURL is address u as the VM reaches it: the Mac's own loopback (a control
// plane run on this Mac, for testing) is host.lima.internal in there.
func vmURL(u string) string {
	p, err := url.Parse(u)
	if err != nil {
		return u
	}
	switch p.Hostname() {
	case "localhost", "127.0.0.1", "::1":
		host := "host.lima.internal"
		if port := p.Port(); port != "" {
			host = net.JoinHostPort(host, port)
		}
		p.Host = host
		return p.String()
	}
	return u
}

// macName is the name the machine gets in the dashboard: the Mac's (the VM's
// own is lima-meshly).
func macName() string {
	h, _ := os.Hostname()
	return strings.TrimSuffix(h, ".local")
}

// vmAnswers says whether a command runs in the VM.
func vmAnswers() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, limactl(), "shell", "--workdir", "/", vmName, "true").Run() == nil
}

// startVM starts the VM, creating it the first time. A VM that runs but can't
// be reached is stopped and started again: once, in testing, Lima's start hung
// at a new VM's first SSH check and left it so; its next start was fine.
//
// A VM made by an older Meshly app gets the template's newer settings at its
// next start: SSH not over vsock, and, on a Mac that can nest (canNest),
// nested virtualization. For nesting, with restart (as when the owner shares
// this Mac again), a running VM is stopped.
func startVM(restart bool) error {
	vm := vmInfo()
	nest := canNest()
	switch vm.status {
	case "Running":
		answers := vmAnswers()
		upgrade := restart && nest && !vm.nested
		if answers && !upgrade {
			return nil
		}
		stop := lima("stop", vmName) // shut down cleanly when it answers
		if answers {
			logSetup("Restarting Meshly's Linux VM to turn on nested virtualization, for Edorax's labs…\n")
		} else {
			logSetup("Meshly's Linux VM is running but does not answer: restarting it…\n")
			stop = lima("stop", "--force", vmName)
		}
		if err := runLima(stop); err != nil {
			return fmt.Errorf("Lima could not stop the VM: %w", err)
		}
	case "":
		if err := createVM(nest); err != nil {
			return err
		}
		vm = vmState{nested: nest, noVsock: true}
	}
	var set []string
	if !vm.noVsock {
		set = append(set, ".ssh.overVsock = false")
	}
	if nest && !vm.nested {
		set = append(set, ".nestedVirtualization = true")
		logSetup("Turning on nested virtualization in Meshly's Linux VM, for Edorax's labs…\n")
	}
	if len(set) > 0 {
		// When Lima refuses, the VM starts as it was: it shares apps, not labs.
		if err := runLima(lima("edit", "--tty=false", "--set", strings.Join(set, " | "), vmName)); err != nil {
			logSetup("Lima could not change the VM's settings (" + err.Error() + "); starting it as it is.\n")
		}
	}
	logSetup("Starting Meshly's Linux VM…\n")
	if err := runLima(lima("start", "--tty=false", vmName)); err != nil {
		return fmt.Errorf("Lima could not start the VM: %w", err)
	}
	return nil
}

// createVM makes the VM from the app's template and leaves it stopped. Lima's
// create downloads Ubuntu the first time (about 900 MB) and makes the VM's
// disk (checked with Lima 2.3), so the slow part of a first setup is done.
func createVM(nest bool) error {
	tmpl := filepath.Join(dataDir(), "lima-meshly.yaml")
	if err := os.WriteFile(tmpl, []byte(vmTemplate(nest)), 0o644); err != nil {
		return err
	}
	logSetup("Creating Meshly's Linux VM with Lima (the first time, Lima downloads Ubuntu: about 900 MB)…\n")
	if !nest {
		logSetup("This Mac shares apps. Edorax's labs need an Apple M3 chip or later, macOS 15 or later and Lima 1.0 or later.\n")
	}
	if err := runLima(lima("create", "--name="+vmName, "--tty=false", tmpl)); err != nil {
		return fmt.Errorf("Lima could not create the VM: %w", err)
	}
	return nil
}

// Getting this Mac ready needs no account: Lima, and the VM made but not
// started. On a first run the app does it while the person signs up
// (prepareAhead), so after they sign in only the agent's install is left.
var (
	prepMu    sync.Mutex
	preparing atomic.Bool
)

// prepareVM gets Lima (lima.go) and creates the VM when there is none. A call
// while another runs waits for it, then finds both there.
func prepareVM() error {
	prepMu.Lock()
	defer prepMu.Unlock()
	preparing.Store(true)
	defer preparing.Store(false)
	if err := ensureLima(); err != nil {
		return err
	}
	if vmStatus() == "" {
		return createVM(canNest())
	}
	return nil
}

// prepareAhead starts prepareVM in the background on a first run: no setup has
// run on this Mac (no setup log) and there is no VM. A Mac whose owner removed
// the VM later is not set up again unasked.
func prepareAhead() {
	if fileExists(setupLogPath()) || vmStatus() != "" {
		return
	}
	os.MkdirAll(filepath.Dir(setupLogPath()), 0o755)
	os.WriteFile(setupLogPath(), []byte("Getting this Mac ready while you sign in…\n"), 0o644)
	go func() {
		if err := prepareVM(); err != nil {
			logSetup("\nGetting this Mac ready failed: " + err.Error() + ". Share this laptop tries again.\n")
		}
	}()
}

// labsNotes is what the last setup said about Edorax's labs (its log holds
// only the last one): why this Mac still can't run them, if it said why. The
// labs card shows it next to Set up this Mac again.
func labsNotes() []string {
	b, err := os.ReadFile(setupLogPath())
	if err != nil {
		return nil
	}
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "Setup failed:") || strings.HasPrefix(l, "Lima could not change the VM's settings") ||
			((strings.HasPrefix(l, "Note:") || strings.HasPrefix(l, "warning:")) && strings.Contains(l, "Edorax's labs")) {
			out = append(out, l)
		}
	}
	return out
}

// installInVM makes the VM ready and runs the agent's installer in it.
func installInVM(c Config, key string) error {
	if err := startVM(true); err != nil {
		return err
	}
	scripts, err := scriptsTar()
	if err != nil {
		return err
	}
	cp := inVM("sudo", "sh", "-c", "rm -rf "+vmSetupDir+" && mkdir -p "+vmSetupDir+" && tar -xf - -C "+vmSetupDir)
	cp.Stdin = bytes.NewReader(scripts)
	if err := runLima(cp); err != nil {
		return fmt.Errorf("could not copy the installer into the VM: %w", err)
	}
	return runLima(inVM("sudo", "env", "NAME="+macName(), "HOST_OS=mac",
		"bash", vmSetupDir+"/install-agent.sh", vmURL(c.Coordinator), vmURL(c.PikoUpstream), key))
}

func setupRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/setup/status", func(w http.ResponseWriter, r *http.Request) {
		vm := vmInfo()
		setup.mu.Lock()
		busy := setup.busy
		setup.mu.Unlock()
		writeJSON(w, 200, map[string]any{
			"supported": true, "platform": "darwin", "lima": limactl() != "" && !limaTooOld(), "lima_size_mb": limaSizeMB, "vm": vm.status,
			// preparing: getting Lima and the VM ready, before the account (prepareAhead)
			"preparing": preparing.Load(), "nest": canNest(), "nested": vm.nested, "labs_notes": labsNotes(),
			"installed": vm.status != "" && fileExists(installedMark()), "running": agentRunning(), "busy": busy,
			"bundle": true, // the scripts are in the app; the agent comes from the server
			"log":    tail(setupLogPath(), 4000),
		})
	})
	mux.HandleFunc("POST /api/setup/install", func(w http.ResponseWriter, r *http.Request) {
		c := currentConfig()
		if c.PikoUpstream == "" {
			writeJSON(w, 400, map[string]string{"error": "this Meshly has no tunnel address built in: download it again from meshlycloud.com"})
			return
		}
		if !startSetup() {
			writeJSON(w, 409, map[string]string{"error": "setup is already running"})
			return
		}
		// A one-time key from the server makes this Mac the signed-in provider's.
		key, err := providerKey()
		if err != nil {
			endSetup()
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		os.MkdirAll(filepath.Dir(setupLogPath()), 0o755)
		if preparing.Load() { // the log tells how getting Lima and the VM goes: keep it
			logSetup("\nSetting up this Mac: the agent's install follows once the VM is ready…\n")
		} else {
			os.WriteFile(setupLogPath(), []byte("Setting up this Mac…\n"), 0o644)
		}
		os.Remove(installedMark())
		go func() {
			defer endSetup()
			// Lima and the VM: done already when the app got them ahead, or
			// waits for that to finish.
			if err := prepareVM(); err != nil {
				logSetup("\nSetup failed: " + err.Error() + "\n")
				return
			}
			if err := installInVM(c, key); err != nil {
				logSetup("\nSetup failed: " + err.Error() + "\n")
				return
			}
			os.WriteFile(installedMark(), nil, 0o644)
			logSetup("\nDone. This Mac is sharing.\n")
		}()
		writeJSON(w, 200, map[string]string{"started": "install"})
	})
	mux.HandleFunc("POST /api/setup/start", func(w http.ResponseWriter, r *http.Request) {
		if vmStatus() == "" || !fileExists(installedMark()) {
			writeJSON(w, 400, map[string]string{"error": "Meshly's VM is not set up: share this Mac first"})
			return
		}
		if !startSetup() {
			writeJSON(w, 409, map[string]string{"error": "setup is already running"})
			return
		}
		defer endSetup()
		if err := startVM(false); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error() + "; see the setup log"})
			return
		}
		// With this Meshly's addresses: a newer Meshly may have new ones since the VM stopped.
		c := currentConfig()
		if err := runLima(inVM("sudo", "bash", "/opt/meshly/update-agent.sh", vmURL(c.Coordinator), vmURL(c.PikoUpstream))); err != nil {
			writeJSON(w, 500, map[string]string{"error": "the agent did not start; see the setup log"})
			return
		}
		writeJSON(w, 200, map[string]string{"started": "agent"})
	})
}

// afterAddressChange points the installed agent at the new coordinator and Piko
// addresses and restarts it (followMovedServer). A stopped VM gets them when sharing starts again.
func afterAddressChange(c Config) string {
	if vmStatus() != "Running" || !fileExists(installedMark()) {
		return ""
	}
	if err := runLima(inVM("sudo", "bash", "/opt/meshly/update-agent.sh", vmURL(c.Coordinator), vmURL(c.PikoUpstream))); err != nil {
		return "Saved, but the agent could not be restarted with the new addresses; see This laptop."
	}
	return "Saved. The agent on this Mac now uses the new addresses."
}
