//go:build darwin

package main

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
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
	for _, n := range []string{"install-agent.sh", "start-agent.sh", "stop-agent.sh", "update-agent.sh"} {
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

// Only the agent's local API comes out of the VM, and no folder of the Mac goes in.
func TestVMTemplate(t *testing.T) {
	y := vmTemplate()
	for _, want := range []string{
		"vmType: vz", "mounts: []", "loadDotSSHPubKeys: false",
		"guestPort: 7070\n  hostIP: \"127.0.0.1\"\n  hostPort: 7070",
		"guestIP: \"0.0.0.0\"\n  guestIPMustBeZero: false\n  proto: any\n  ignore: true",
	} {
		if !strings.Contains(y, want) {
			t.Errorf("the VM template lacks %q:\n%s", want, y)
		}
	}
}
