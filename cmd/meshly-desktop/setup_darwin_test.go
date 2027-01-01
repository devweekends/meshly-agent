//go:build darwin

package main

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

// The agent's scripts reach the VM as a tar stream: a whole archive, every
// script executable and with Unix line endings.
func TestScriptsTar(t *testing.T) {
	b, err := scriptsTar()
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(bytes.NewReader(b))
	got := map[string]bool{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("the archive is cut short: %v", err)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("%s: %v", h.Name, err)
		}
		if h.Mode&0o111 == 0 || bytes.Contains(body, []byte("\r")) || len(body) == 0 {
			t.Errorf("%s: mode %o, %d bytes, CR %v", h.Name, h.Mode, len(body), bytes.Contains(body, []byte("\r")))
		}
		got[h.Name] = true
	}
	for _, n := range []string{"install-agent.sh", "start-agent.sh", "stop-agent.sh", "update-agent.sh", "refresh-agent.sh", "install-labs.sh"} {
		if !got[n] {
			t.Errorf("%s is missing from the archive", n)
		}
	}
}

// Addresses on the Mac's own loopback are host.lima.internal in the VM.
func TestVMURL(t *testing.T) {
	for in, want := range map[string]string{
		"http://127.0.0.1:9080":           "http://host.lima.internal:9080",
		"http://localhost:8001/":          "http://host.lima.internal:8001/",
		"http://[::1]:8080":               "http://host.lima.internal:8080",
		"https://meshlycloud.com":         "https://meshlycloud.com",
		"https://tunnel.meshlycloud.com/": "https://tunnel.meshlycloud.com/",
	} {
		if got := vmURL(in); got != want {
			t.Errorf("vmURL(%q) = %q, want %q", in, got, want)
		}
	}
}

// Only the agent's local API comes out of the VM, and no folder of the Mac goes
// in; nested virtualization only when asked for.
func TestVMTemplate(t *testing.T) {
	if strings.Contains(vmTemplate(false), "nestedVirtualization") || !strings.Contains(vmTemplate(true), "\nnestedVirtualization: true\n") {
		t.Errorf("nested virtualization is not as asked:\n%s", vmTemplate(true))
	}
	y := vmTemplate(true)
	for _, want := range []string{
		"vmType: vz", "mounts: []", "loadDotSSHPubKeys: false", "overVsock: false",
		"guestPort: 7070\n  hostIP: \"127.0.0.1\"\n  hostPort: 7070",
		"guestIP: \"0.0.0.0\"\n  guestIPMustBeZero: false\n  proto: any\n  ignore: true",
	} {
		if !strings.Contains(y, want) {
			t.Errorf("the VM template lacks %q:\n%s", want, y)
		}
	}
}

// The labs card shows what the last setup said about Edorax's labs, from its
// log: the installer's notes on labs, Lima refusing the VM's settings, a
// failed setup. Nothing else from the log.
func TestLabsNotes(t *testing.T) {
	t.Setenv("MESHLY_DATA", t.TempDir())
	if got := labsNotes(); got != nil {
		t.Fatalf("no log: %q", got)
	}
	log := `Setting up this Mac…
Lima could not change the VM's settings (exit status 1); starting it as it is.
Starting Meshly's Linux VM…
Downloading the agent (arm64) from http://host.lima.internal:9080...
    Note: Meshly's server has no lab tools for arm64 yet: this machine can't run Edorax's labs (sharing apps is fine).
warning: nftables could not be installed: apps and VPSs here aren't kept off the home network
[1/4] Installing Podman, the container runtime (first time only, takes a minute)...

Setup failed: exit status 1
`
	if err := os.WriteFile(setupLogPath(), []byte(log), 0o644); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"Lima could not change the VM's settings (exit status 1); starting it as it is.",
		"Note: Meshly's server has no lab tools for arm64 yet: this machine can't run Edorax's labs (sharing apps is fine).",
		"Setup failed: exit status 1",
	}
	if got := labsNotes(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got %q\nwant %q", got, want)
	}
}

// A Mac whose app has run a setup before (it has a setup log) is not set up
// again unasked when its VM is gone: its owner may have removed the VM.
func TestPrepareAheadOnlyOnAFirstRun(t *testing.T) {
	t.Setenv("MESHLY_DATA", t.TempDir())
	if err := os.WriteFile(setupLogPath(), []byte("Setting up this Mac…\nDone. This Mac is sharing.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	prepareAhead()
	time.Sleep(50 * time.Millisecond)
	if preparing.Load() {
		t.Fatal("it started getting the Mac ready again")
	}
	if b, _ := os.ReadFile(setupLogPath()); !strings.HasSuffix(string(b), "Done. This Mac is sharing.\n") {
		t.Fatalf("the setup log changed: %q", b)
	}
}
