package main

// meshly labs pvm: Edorax's labs on an x86-64 server whose provider doesn't
// pass on hardware virtualization (meshly-control-plane docs/labs-pvm.md). PVM's kernel gives it
// /dev/kvm in software (internal/labsvm); lab machines then run in Cloud
// Hypervisor with a PVM lab kernel (labs-pvm-linux-amd64.tar.gz).
//
// It takes two runs, with a reboot between them:
//  1. It installs PVM's kernel (cocoonstack's Ubuntu package, checked
//     against its pinned SHA-256) and sets it for the next boot only, so a
//     kernel that doesn't come up costs one restart from the provider's
//     panel, which brings back the one that runs now.
//  2. On PVM's kernel, it makes that kernel the one the server boots, then
//     installs the PVM lab tools and restarts the agent.

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/devweekends/meshly-agent/internal/labsvm"
)

// PVM's host kernel: cocoonstack/pvm's release v0.1.0, built from the same
// tree as the PVM lab kernel (scripts/labs-kernel/pvm-source.sh).
const (
	pvmRelease   = "https://github.com/cocoonstack/pvm/releases/download/v0.1.0/"
	pvmDeb       = "linux-image-6.12.33-pvm_6.12.33+pvm.g91e9c9be4472_amd64.deb"
	pvmDebSHA256 = "a02e2555c0ae65c2007dc9db2a92b14b63a61c86b3eb796d5a25868f3701ffd1"
	pvmKernel    = "6.12.33-pvm" // its uname -r
	grubCfg      = "/boot/grub/grub.cfg"
	// pvmGrubDefault makes PVM's kernel the one the server boots (step 2).
	pvmGrubDefault = "/etc/default/grub.d/99-meshly-pvm.cfg"
)

func labsPVM(args []string) {
	if len(args) != 0 {
		die("usage: sudo meshly labs pvm")
	}
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		die("PVM is for x86-64 Linux servers")
	}
	if os.Geteuid() != 0 {
		die("run it with sudo: it installs a kernel")
	}
	c := labsvm.Current()
	if c.Kind == labsvm.None && labsvm.ReadFacts().PVMKernel {
		// PVM's kernel runs, but kvm_pvm isn't loaded yet.
		if out, err := exec.Command("modprobe", "kvm_pvm").CombinedOutput(); err != nil {
			die("PVM's kernel runs, but its module doesn't load: modprobe kvm_pvm: %v: %s", err, strings.TrimSpace(string(out)))
		}
		c = labsvm.Assess(labsvm.ReadFacts())
	}
	switch {
	case c.Kind == labsvm.KVM:
		fmt.Println("this server has the CPU's own virtualization (KVM): its labs run in Firecracker, and PVM isn't needed")
	case c.Kind == labsvm.PVM:
		pvmFinish()
	case !c.PVMSetup:
		die("%s", c.Problem)
	case c.PVMBlocked != "":
		die("PVM can't be set up here yet: %s", c.PVMBlocked)
	default:
		pvmInstall()
	}
}

// pvmInstall is step 1: PVM's kernel, for the next boot only.
func pvmInstall() {
	for _, bin := range []string{"dpkg", "update-grub", "grub-reboot"} {
		if !has(bin) {
			die("%s is missing: PVM's kernel is set up with Ubuntu's or Debian's packages and GRUB", bin)
		}
	}
	tmp, err := os.MkdirTemp("", "meshly-pvm-")
	if err != nil {
		die("%v", err)
	}
	defer os.RemoveAll(tmp)
	deb := filepath.Join(tmp, pvmDeb)
	fmt.Println("downloading PVM's kernel (about 100 MB)…")
	if err := download(pvmRelease+pvmDeb, deb); err != nil {
		die("download PVM's kernel: %v", err)
	}
	if err := checkSHA256(deb, pvmDebSHA256); err != nil {
		die("PVM's kernel: %v: nothing was installed", err)
	}
	fmt.Println("installing it…")
	run := func(name string, args ...string) {
		if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
			die("%s %s: %v: %s", name, strings.Join(args, " "), err, lastLines(string(out), 8))
		}
	}
	run("dpkg", "-i", deb)
	if err := os.WriteFile("/etc/modules-load.d/kvm-pvm.conf", []byte("kvm_pvm\n"), 0o644); err != nil {
		die("%v", err)
	}
	run("update-grub")
	entry, err := grubEntryFile(grubCfg, pvmKernel)
	if err != nil {
		die("PVM's kernel is installed, but GRUB has no entry for it: %v", err)
	}
	run("grub-reboot", entry)
	fmt.Println("PVM's kernel is installed and set for the next boot only.")
	fmt.Println("reboot now (sudo reboot), then run sudo meshly labs pvm again to finish.")
	fmt.Println("if the server doesn't come back, restart it from your provider's panel: it then boots the kernel it runs now.")
}

// pvmFinish is step 2, on PVM's kernel: boot it from now on, then the PVM lab
// tools and an agent that uses them.
func pvmFinish() {
	if b, _ := os.ReadFile(pvmGrubDefault); len(b) == 0 && has("update-grub") {
		entry, err := grubEntryFile(grubCfg, pvmKernel)
		if err != nil {
			die("PVM works here, but GRUB has no entry for its kernel: %v", err)
		}
		os.MkdirAll(filepath.Dir(pvmGrubDefault), 0o755)
		cfg := "# meshly labs pvm: boot PVM's kernel, for Edorax's labs (meshly-control-plane docs/labs-pvm.md)\nGRUB_DEFAULT=" + shellQuote(entry) + "\n"
		if err := os.WriteFile(pvmGrubDefault, []byte(cfg), 0o644); err != nil {
			die("%v", err)
		}
		if out, err := exec.Command("update-grub").CombinedOutput(); err != nil {
			os.Remove(pvmGrubDefault)
			die("update-grub: %v: %s", err, lastLines(string(out), 8))
		}
		fmt.Println("PVM works here: the server boots its kernel from now on (" + pvmGrubDefault + ")")
	}
	if _, err := os.Stat(unitFile); err != nil {
		fmt.Println("no agent is installed yet: sudo meshly join installs one, with the PVM lab tools")
		return
	}
	server := strings.TrimSuffix(envValue(agentEnv, "CP"), "/")
	if server == "" {
		die("%s doesn't say which platform this server joined", agentEnv)
	}
	if !labTools(server) {
		os.Exit(1)
	}
	fmt.Println("restarting the agent…")
	if out, err := exec.Command("systemctl", "restart", serviceName).CombinedOutput(); err != nil {
		die("systemctl restart %s: %v: %s", serviceName, err, strings.TrimSpace(string(out)))
	}
	fmt.Println("done: this server can run Edorax's labs (meshly labs on)")
}

// grubEntryFile is grubEntry of the GRUB config at path.
func grubEntryFile(path, kernel string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return grubEntry(f, kernel)
}

// grubEntry finds the menu entry that boots kernel normally (not its
// recovery mode), as grub-reboot and GRUB_DEFAULT take it: "SUBMENU>ENTRY"
// for an entry in a submenu, as update-grub puts all but the newest kernel.
func grubEntry(cfg io.Reader, kernel string) (string, error) {
	sc := bufio.NewScanner(cfg)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	submenu := ""
	for sc.Scan() {
		line := sc.Text()
		trimmed := strings.TrimSpace(line)
		switch {
		case line == "}":
			submenu = "" // the end of a top-level block
		case strings.HasPrefix(trimmed, "submenu "):
			submenu = grubQuoted(trimmed)
		case strings.HasPrefix(trimmed, "menuentry "):
			title := grubQuoted(trimmed)
			if !strings.HasSuffix(title, "with Linux "+kernel) {
				continue
			}
			if submenu != "" && line != trimmed {
				return submenu + ">" + title, nil
			}
			return title, nil
		}
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("no menu entry with Linux %s", kernel)
}

// grubQuoted is the first single-quoted string in a GRUB line.
func grubQuoted(line string) string {
	i := strings.IndexByte(line, '\'')
	if i < 0 {
		return ""
	}
	j := strings.IndexByte(line[i+1:], '\'')
	if j < 0 {
		return ""
	}
	return line[i+1 : i+1+j]
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func checkSHA256(path, want string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return errors.New("its SHA-256 is " + got + ", not the pinned " + want)
	}
	return nil
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
