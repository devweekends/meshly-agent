package main

// Lab tools: with them a server can run Edorax's lab machines
// once its owner says so (meshly labs on). join installs them when the server
// has KVM and the platform has them for its CPU; the agent finds them in its
// state folder.

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// labBundle is the files of a lab tools bundle (scripts/labs-tools.sh), each
// with the mode it gets.
var labBundle = map[string]os.FileMode{"firecracker": 0o755, "jailer": 0o755, "vmlinux": 0o644, "labguest": 0o755, "SHA256SUMS": 0o644, "VERSIONS": 0o644}

// labTools downloads this CPU's lab tools from the platform and unpacks them
// into the agent's state folder (labs-tools/, internal/agent/labs.go).
// Without KVM, or when the platform has none for this CPU, the server shares
// apps as before: running labs is something its owner may add later.
func labTools(server string) {
	f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		fmt.Println("no usable /dev/kvm here, so this server can't run Edorax's labs (it shares apps as before)")
		return
	}
	f.Close()
	if !has("ip") {
		fmt.Fprintln(os.Stderr, "warning: the ip command (iproute2) is missing: labs with more than one machine need it")
	}
	name := "labs-linux-" + runtime.GOARCH + ".tar.gz"
	tmp, err := os.MkdirTemp("", "meshly-labs-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: %v: no lab tools\n", err)
		return
	}
	defer os.RemoveAll(tmp)
	fmt.Println("downloading the lab tools (for Edorax's labs)…")
	bundle := filepath.Join(tmp, name)
	if err := download(server+"/download/"+name, bundle); err != nil {
		fmt.Fprintf(os.Stderr, "warning: the platform has no lab tools for this server yet (%v): it can't run Edorax's labs\n", err)
		return
	}
	os.MkdirAll(stateDir, 0o700)
	if err := unpackLabTools(bundle, filepath.Join(stateDir, "labs-tools")); err != nil {
		fmt.Fprintf(os.Stderr, "warning: the lab tools: %v: this server can't run Edorax's labs\n", err)
		return
	}
	fmt.Println("lab tools installed, for Edorax's labs")
}

// unpackLabTools checks a bundle against its SHA256SUMS and puts it in dir
// whole, in place of what was there. It takes nothing but the bundle's six
// files.
func unpackLabTools(bundle, dir string) error {
	f, err := os.Open(bundle)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	got := map[string][]byte{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if _, ok := labBundle[h.Name]; !ok || h.Typeflag != tar.TypeReg || got[h.Name] != nil {
			return fmt.Errorf("the bundle holds %q, which it shouldn't", h.Name)
		}
		if h.Size > 512<<20 {
			return fmt.Errorf("%s is too large (%d bytes)", h.Name, h.Size)
		}
		if got[h.Name], err = io.ReadAll(io.LimitReader(tr, h.Size)); err != nil {
			return err
		}
	}
	for name := range labBundle {
		if got[name] == nil {
			return fmt.Errorf("the bundle has no %s", name)
		}
	}
	sums := map[string]string{}
	for _, line := range strings.Split(string(got["SHA256SUMS"]), "\n") {
		if f := strings.Fields(line); len(f) == 2 {
			sums[f[1]] = f[0]
		}
	}
	for _, name := range []string{"firecracker", "jailer", "vmlinux", "labguest"} {
		sum := sha256.Sum256(got[name])
		if sums[name] != hex.EncodeToString(sum[:]) {
			return fmt.Errorf("%s doesn't match its SHA-256", name)
		}
	}
	tmp, old := dir+".new", dir+".old"
	os.RemoveAll(tmp)
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return err
	}
	for name, b := range got {
		if err := os.WriteFile(filepath.Join(tmp, name), b, labBundle[name]); err != nil {
			os.RemoveAll(tmp)
			return err
		}
	}
	os.RemoveAll(old)
	if _, err := os.Stat(dir); err == nil {
		if err := os.Rename(dir, old); err != nil {
			os.RemoveAll(tmp)
			return err
		}
	}
	if err := os.Rename(tmp, dir); err != nil {
		return err
	}
	os.RemoveAll(old)
	return nil
}

// labsDiskCmd: meshly labs disk GB. Every lab leaves a prepared copy, so its
// next start is quick; past this limit the ones used longest ago are removed.
func labsDiskCmd(args []string) {
	gb, err := labsDiskGB(args)
	if err != nil {
		die("%v", err)
	}
	if _, err := local("POST", "/local/labs/disk", map[string]int{"limit_gb": gb}); err != nil {
		die("%v", err)
	}
	fmt.Printf("prepared labs now take at most %d GB of disk here\n", gb)
}

// labsDiskGB reads the limit as people write it: 10, 10gb or "10 GB". The
// agent says which limits it takes.
func labsDiskGB(args []string) (int, error) {
	n := strings.TrimSpace(strings.TrimSuffix(strings.ToLower(strings.Join(args, " ")), "gb"))
	gb, err := strconv.Atoi(n)
	if err != nil {
		return 0, errors.New("usage: meshly labs disk GB, a whole number, for example meshly labs disk 10")
	}
	return gb, nil
}

// labsDiskLine is the labs' disk in meshly status; "" from an agent that
// doesn't say.
func labsDiskLine(labs map[string]any) string {
	d, _ := labs["disk"].(map[string]any)
	if d == nil {
		return ""
	}
	used, _ := d["used_mb"].(float64)
	most := "no limit"
	if gb, _ := d["limit_gb"].(float64); gb > 0 {
		most = fmt.Sprintf("at most %.0f GB", gb)
	}
	return fmt.Sprintf("%.1f GB of prepared labs, %s (meshly labs disk GB to change)", used/1024, most)
}
