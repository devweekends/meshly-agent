package labsvm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAssess(t *testing.T) {
	vps := Facts{Arch: "amd64", Hypervisor: true, OS: "ubuntu debian"}
	cases := []struct {
		name    string
		f       Facts
		kind    Kind
		setup   bool
		problem string // a part of the problem, "" for none
	}{
		{"hardware KVM", Facts{Arch: "amd64", KVMOpens: true, VMX: true}, KVM, false, ""},
		{"nested KVM on ARM", Facts{Arch: "arm64", KVMOpens: true}, KVM, false, ""},
		{"PVM loaded", Facts{Arch: "amd64", KVMOpens: true, PVMModule: true, PVMKernel: true, Hypervisor: true}, PVM, false, ""},
		{"a VPS without virtualization", vps, None, true, "sudo meshly labs pvm"},
		{"Secure Boot on", with(vps, func(f *Facts) { f.SecureBoot = true }), None, true, "turn Secure Boot off"},
		{"not Debian or Ubuntu", with(vps, func(f *Facts) { f.OS = "rocky rhel centos fedora" }), None, true, "this server runs rocky"},
		{"PVM kernel without its module", with(vps, func(f *Facts) { f.PVMKernel = true }), None, false, "modprobe kvm_pvm"},
		{"an LXC container", with(vps, func(f *Facts) { f.Container = "lxc" }), None, false, "a container (lxc)"},
		{"ARM without KVM", Facts{Arch: "arm64", Hypervisor: true}, None, false, "x86-64 only"},
		{"virtualization off in the firmware", Facts{Arch: "amd64"}, None, false, "firmware settings"},
		{"the CPU has it, the module isn't loaded", Facts{Arch: "amd64", VMX: true}, None, false, "modprobe kvm_intel"},
		{"WSL", Facts{Arch: "amd64", WSL: true, Hypervisor: true}, None, false, "Windows 11"},
		{"Mac", Facts{Arch: "arm64", Mac: true, Hypervisor: true}, None, false, "Apple M3"},
	}
	for _, c := range cases {
		got := Assess(c.f)
		if got.Kind != c.kind || got.PVMSetup != c.setup {
			t.Errorf("%s: kind %q, PVM setup %v; want %q, %v", c.name, got.Kind, got.PVMSetup, c.kind, c.setup)
		}
		if (c.problem == "") != (got.Problem == "") || !strings.Contains(got.Problem, c.problem) {
			t.Errorf("%s: problem %q, want one with %q", c.name, got.Problem, c.problem)
		}
	}
}

func with(f Facts, change func(*Facts)) Facts {
	change(&f)
	return f
}

func TestCPUFlags(t *testing.T) {
	p := filepath.Join(t.TempDir(), "cpuinfo")
	os.WriteFile(p, []byte("processor\t: 0\nflags\t\t: fpu vme sse2 hypervisor lahf_lm\n\nprocessor\t: 1\nflags\t\t: vmx\n"), 0o644)
	if vmx, svm, hv := cpuFlags(p); vmx || svm || !hv {
		t.Errorf("got vmx %v svm %v hypervisor %v: only the first processor's flags count", vmx, svm, hv)
	}
}

func TestOSRelease(t *testing.T) {
	p := filepath.Join(t.TempDir(), "os-release")
	os.WriteFile(p, []byte("NAME=\"Ubuntu\"\nID=ubuntu\nID_LIKE=debian\nVERSION_ID=\"24.04\"\n"), 0o644)
	if got := osRelease(p); got != "ubuntu debian" {
		t.Errorf("got %q", got)
	}
}
