package main

// Lab tools: with them a server can run Edorax's lab machines
// once its owner says so (meshly labs on). join installs them when the server
// has /dev/kvm and the platform has them for its CPU; the agent finds them in
// its state folder. Where /dev/kvm is PVM's (internal/labsvm, labspvm.go),
// they are the PVM ones: Cloud Hypervisor and the PVM lab kernel.

import (
	"archive/tar"
	"bytes"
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

	"github.com/devweekends/meshly-agent/internal/labsvm"
)

// labBundle is the files of a lab tools bundle (scripts/labs-tools.sh), each
// with the mode it gets; pvmBundle the PVM one's (scripts/labs-pvm-tools.sh).
var (
	labBundle = map[string]os.FileMode{"firecracker": 0o755, "jailer": 0o755, "vmlinux": 0o644, "labguest": 0o755, "SHA256SUMS": 0o644, "VERSIONS": 0o644}
	pvmBundle = map[string]os.FileMode{"cloud-hypervisor": 0o755, "vmlinux": 0o644, "labguest": 0o755, "SHA256SUMS": 0o644, "VERSIONS": 0o644}
)

// labTools downloads the lab tools for how this server runs lab machines
// (internal/labsvm) from the platform and unpacks them into the agent's state
// folder (labs-tools/, or labs-pvm/ where /dev/kvm is PVM's;
// internal/agent/labs.go). Without /dev/kvm, or when the platform has none
// for this CPU, the server shares apps as before: running labs is something
// its owner may add later. It says whether they were installed.
func labTools(server string) bool {
	c := labsvm.Current()
	if c.Kind == labsvm.None {
		fmt.Println("this server can't run Edorax's labs yet, so it shares apps as before: " + c.Problem)
		return false
	}
	if !has("ip") {
		fmt.Fprintln(os.Stderr, "warning: the ip command (iproute2) is missing: labs with more than one machine need it")
	}
	name, dir, files := "labs-linux-"+runtime.GOARCH+".tar.gz", "labs-tools", labBundle
	if c.Kind == labsvm.PVM {
		name, dir, files = "labs-pvm-linux-amd64.tar.gz", "labs-pvm", pvmBundle
	}
	tmp, err := os.MkdirTemp("", "meshly-labs-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: %v: no lab tools\n", err)
		return false
	}
	defer os.RemoveAll(tmp)
	fmt.Println("downloading the lab tools (for Edorax's labs)…")
	bundle := filepath.Join(tmp, name)
	if err := download(server+"/download/"+name, bundle); err != nil {
		fmt.Fprintf(os.Stderr, "warning: the platform has no lab tools for this server yet (%s: %v): it can't run Edorax's labs\n", name, err)
		return false
	}
	os.MkdirAll(stateDir, 0o700)
	if err := unpackBundle(bundle, filepath.Join(stateDir, dir), files); err != nil {
		fmt.Fprintf(os.Stderr, "warning: the lab tools: %v: this server can't run Edorax's labs\n", err)
		return false
	}
	if c.Kind == labsvm.PVM {
		fmt.Println("lab tools installed, for Edorax's labs: Cloud Hypervisor and the PVM lab kernel, as /dev/kvm here is PVM's")
	} else {
		fmt.Println("lab tools installed, for Edorax's labs")
	}
	return true
}

// labToolsHere says whether this server has lab tools (meshly labs on put
// them in its state folder).
func labToolsHere() bool {
	return exists(filepath.Join(stateDir, "labs-tools")) || exists(filepath.Join(stateDir, "labs-pvm"))
}

// labToolsChanged says whether the platform's lab tools for this server
// differ from the ones here: an automatic update takes them only then, as new
// ones make the server prepare each lab again.
func labToolsChanged(server string) bool {
	name, dir := "labs-linux-"+runtime.GOARCH+".tar.gz", "labs-tools"
	if labsvm.Current().Kind == labsvm.PVM {
		name, dir = "labs-pvm-linux-amd64.tar.gz", "labs-pvm"
	}
	have, err := os.ReadFile(filepath.Join(stateDir, dir, "SHA256SUMS"))
	if err != nil {
		return false // none of that kind here: meshly labs on installs them
	}
	tmp, err := os.MkdirTemp("", "meshly-labs-")
	if err != nil {
		return false
	}
	defer os.RemoveAll(tmp)
	bundle := filepath.Join(tmp, name)
	if err := download(server+"/download/"+name, bundle); err != nil {
		return false
	}
	theirs, err := bundleFile(bundle, "SHA256SUMS")
	return err == nil && !bytes.Equal(bytes.TrimSpace(have), bytes.TrimSpace(theirs))
}

// bundleFile reads one file out of a .tar.gz bundle.
func bundleFile(bundle, name string) ([]byte, error) {
	f, err := os.Open(bundle)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err != nil {
			return nil, err
		}
		if h.Name == name && h.Typeflag == tar.TypeReg && h.Size < 1<<20 {
			return io.ReadAll(io.LimitReader(tr, h.Size))
		}
	}
}

// unpackLabTools checks a lab tools bundle against its SHA256SUMS and puts
// it in dir whole, in place of what was there. It takes nothing but the
// bundle's six files.
func unpackLabTools(bundle, dir string) error { return unpackBundle(bundle, dir, labBundle) }

// unpackBundle is unpackLabTools for a bundle of files.
func unpackBundle(bundle, dir string, files map[string]os.FileMode) error {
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
		if _, ok := files[h.Name]; !ok || h.Typeflag != tar.TypeReg || got[h.Name] != nil {
			return fmt.Errorf("the bundle holds %q, which it shouldn't", h.Name)
		}
		if h.Size > 512<<20 {
			return fmt.Errorf("%s is too large (%d bytes)", h.Name, h.Size)
		}
		if got[h.Name], err = io.ReadAll(io.LimitReader(tr, h.Size)); err != nil {
			return err
		}
	}
	for name := range files {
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
	for name := range files {
		if name == "SHA256SUMS" || name == "VERSIONS" {
			continue
		}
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
		if err := os.WriteFile(filepath.Join(tmp, name), b, files[name]); err != nil {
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
