// Package labsvm finds out how a machine can run lab machines (microVMs),
// which all need /dev/kvm (meshly-control-plane docs/labs-pvm.md):
//
//   - KVM: the CPU's own virtualization (Intel VT-x, AMD-V, Arm's), on the
//     machine itself or passed on by its provider (nested virtualization).
//     Lab machines run in Firecracker, with the lab kernel (vmlinux).
//   - PVM: no hardware virtualization, as on most cheap cloud servers, but an
//     x86-64 kernel with PVM (kvm_pvm), which does KVM in software: the
//     guest kernel runs in the CPU's user mode behind shadow page tables.
//     Lab machines run in Cloud Hypervisor, with a kernel built for PVM
//     (vmlinux-pvm). Firecracker's snapshots leave out PVM's CPU registers
//     (Loophole Labs' Firecracker fork adds them), so a lab machine restored
//     from one would fail; Cloud Hypervisor saves every register the kernel
//     lists.
//   - Neither: the agent says why, and what would help. On an x86-64 server
//     without hardware virtualization that is PVM's kernel (meshly labs
//     pvm), which its owner installs: it takes a reboot.
//
// The agent (internal/agent) and the server CLI (cmd/meshly) both use it.
package labsvm

import (
	"bufio"
	"bytes"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
)

// Kind is how lab machines run here: "kvm", "pvm", or "" (they can't).
type Kind string

const (
	None Kind = ""
	KVM  Kind = "kvm"
	PVM  Kind = "pvm"
)

// Check is what Assess found.
type Check struct {
	Kind Kind
	// Problem: why lab machines can't run here, when they can't, with what
	// would help.
	Problem string
	// PVMSetup: they can't, but would with PVM's kernel (meshly labs pvm).
	// PVMBlocked: what must change first, when something must (Secure Boot).
	PVMSetup   bool
	PVMBlocked string
}

// Facts are what Assess decides from (ReadFacts reads them).
type Facts struct {
	Arch      string // runtime.GOARCH: amd64, arm64
	KVMOpens  bool   // /dev/kvm opens for reading and writing
	PVMModule bool   // kvm_pvm is loaded
	PVMKernel bool   // the kernel that runs is a PVM one (its release ends in -pvm)
	// CPU flags from /proc/cpuinfo, on x86-64: the CPU's virtualization (vmx
	// for Intel, svm for AMD), and hypervisor: this machine is itself a VM.
	VMX, SVM, Hypervisor bool
	Mac                  bool   // the Meshly app's Linux VM on a Mac
	WSL                  bool   // WSL 2 on Windows
	Container            string // the kind of container this runs in (lxc, openvz, docker...), "" for none
	SecureBoot           bool   // UEFI Secure Boot is on
	OS                   string // /etc/os-release's ID and ID_LIKE, space-separated
}

// Assess decides how lab machines run on a machine with facts f.
func Assess(f Facts) Check {
	if f.KVMOpens {
		// kvm_pvm stands in for kvm_intel and kvm_amd: only one of them can
		// be loaded, so with it loaded /dev/kvm is PVM's.
		if f.Arch == "amd64" && f.PVMModule {
			return Check{Kind: PVM}
		}
		return Check{Kind: KVM}
	}
	const why = "/dev/kvm doesn't open here"
	switch {
	case f.Mac:
		return Check{Problem: why + " (on a Mac, labs need an Apple M3 chip or later, macOS 15 or later and Lima 1.0 or later; on such a Mac, update the Meshly app and press Set up this Mac again in its Edorax labs card: its VM restarts with nested virtualization)"}
	case f.WSL:
		return Check{Problem: why + " (in WSL 2 it needs Windows 11, a CPU with virtualization switched on, and nestedVirtualization not turned off in .wslconfig)"}
	case f.Container != "":
		return Check{Problem: why + ": this server is a container (" + f.Container + "), whose kernel its provider runs, so neither KVM nor PVM can be set up on it; labs need a full virtual machine (KVM based) or a physical one"}
	case f.Arch != "amd64":
		return Check{Problem: why + ": on an ARM server, labs need virtualization from its provider (nested virtualization); PVM, which does without it, is for x86-64 only"}
	case f.PVMKernel:
		return Check{Problem: why + ": the PVM kernel runs, but its module isn't loaded (sudo modprobe kvm_pvm)"}
	case f.VMX || f.SVM:
		return Check{Problem: why + ", though the CPU has virtualization: load its module (sudo modprobe kvm_intel, or kvm_amd) and check that /dev/kvm exists"}
	case !f.Hypervisor:
		// A physical machine whose CPU shows no virtualization: it is
		// switched off in its firmware, which is the better fix than PVM.
		return Check{Problem: why + ": switch the CPU's virtualization on in this computer's firmware settings (Intel VT-x or AMD-V, in its BIOS or UEFI setup)"}
	}
	c := Check{PVMSetup: true, Problem: why + ": this server's provider doesn't pass on hardware virtualization. sudo meshly labs pvm sets up PVM, which does it in software: a kernel of its own, and a reboot"}
	switch {
	case f.SecureBoot:
		c.PVMBlocked = "Secure Boot is on, and PVM's kernel is unsigned: turn Secure Boot off in the provider's console first"
	case !debianLike(f.OS):
		c.PVMBlocked = "PVM's kernel comes as Ubuntu and Debian packages, and this server runs " + firstWord(f.OS, "another system")
	}
	if c.PVMBlocked != "" {
		c.Problem += " (" + c.PVMBlocked + ")"
	}
	return c
}

func debianLike(osIDs string) bool {
	for _, id := range strings.Fields(osIDs) {
		if id == "ubuntu" || id == "debian" {
			return true
		}
	}
	return false
}

func firstWord(s, none string) string {
	if f := strings.Fields(s); len(f) > 0 {
		return f[0]
	}
	return none
}

// Current is this machine's Check, read once: what the CPU and the kernel
// offer only changes with a reboot, which restarts the agent too.
var Current = sync.OnceValue(func() Check { return Assess(ReadFacts()) })

// ReadFacts reads this machine's facts.
func ReadFacts() Facts {
	f := Facts{Arch: runtime.GOARCH, Mac: os.Getenv("MESHLY_HOST_OS") == "mac"}
	if k, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0); err == nil {
		k.Close()
		f.KVMOpens = true
	}
	f.PVMModule = exists("/sys/module/kvm_pvm")
	if b, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
		f.PVMKernel = strings.HasSuffix(strings.TrimSpace(string(b)), "-pvm")
	}
	if b, err := os.ReadFile("/proc/version"); err == nil {
		f.WSL = strings.Contains(strings.ToLower(string(b)), "microsoft")
	}
	f.VMX, f.SVM, f.Hypervisor = cpuFlags("/proc/cpuinfo")
	f.Container = container()
	f.SecureBoot = secureBoot()
	f.OS = osRelease("/etc/os-release")
	return f
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// cpuFlags reads the first processor's flags.
func cpuFlags(path string) (vmx, svm, hypervisor bool) {
	file, err := os.Open(path)
	if err != nil {
		return
	}
	defer file.Close()
	sc := bufio.NewScanner(file)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		key, val, ok := strings.Cut(sc.Text(), ":")
		if !ok || strings.TrimSpace(key) != "flags" {
			continue
		}
		for _, flag := range strings.Fields(val) {
			switch flag {
			case "vmx":
				vmx = true
			case "svm":
				svm = true
			case "hypervisor":
				hypervisor = true
			}
		}
		return
	}
	return
}

// container names the container this runs in, if it is one: OpenVZ and LXC
// are how the cheapest "VPS" come, and no kernel can be installed in them.
func container() string {
	if exists("/proc/vz") && !exists("/proc/bc") {
		return "openvz"
	}
	if out, err := exec.Command("systemd-detect-virt", "--container").Output(); err == nil {
		if v := strings.TrimSpace(string(out)); v != "" && v != "none" {
			return v
		}
	}
	if b, err := os.ReadFile("/proc/1/environ"); err == nil {
		for _, kv := range bytes.Split(b, []byte{0}) {
			if v, ok := bytes.CutPrefix(kv, []byte("container=")); ok && len(v) > 0 {
				return string(v)
			}
		}
	}
	if exists("/.dockerenv") {
		return "docker"
	}
	if exists("/run/.containerenv") {
		return "podman"
	}
	return ""
}

// secureBoot reads UEFI's SecureBoot variable: four bytes of attributes,
// then 1 when it is on.
func secureBoot() bool {
	b, err := os.ReadFile("/sys/firmware/efi/efivars/SecureBoot-8be4df61-93ca-11d2-aa0d-00e098032b8c")
	return err == nil && len(b) >= 5 && b[4] == 1
}

// osRelease is an os-release file's ID and ID_LIKE, space-separated.
func osRelease(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var ids []string
	for _, line := range strings.Split(string(b), "\n") {
		key, val, ok := strings.Cut(line, "=")
		if ok && (key == "ID" || key == "ID_LIKE") {
			ids = append(ids, strings.Fields(strings.ToLower(strings.Trim(val, `"'`)))...)
		}
	}
	return strings.Join(ids, " ")
}
