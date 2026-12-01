package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fyp/internal/proto"
)

func TestLabLocalImagesStayInTheirFolder(t *testing.T) {
	root := t.TempDir()
	allowed := filepath.Join(root, "images")
	os.MkdirAll(allowed, 0o755)
	outside := filepath.Join(root, "vps-disk.ext4") // say, another customer's VPS disk
	os.WriteFile(outside, []byte("secret"), 0o600)
	os.Symlink(outside, filepath.Join(allowed, "sneaky:1")) // a link out of the folder
	for _, local := range []string{"", allowed} {
		m := &labManager{local: local}
		for _, image := range []string{"file://" + outside, "file://" + filepath.Join(allowed, "sneaky:1"), "file://" + filepath.Join(allowed, "missing:1")} {
			err := m.rootfs(proto.LabMachineSpec{Name: "main", Image: image}, filepath.Join(root, "disk"), filepath.Join(root, "mnt"), "k")
			if err == nil || !strings.Contains(err.Error(), "local images") {
				t.Fatalf("local %q, image %s: got %v", local, image, err)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(root, "disk")); err == nil {
		t.Fatal("a disk was made from a refused image")
	}
}

func TestLabInstallScript(t *testing.T) {
	if installScript(nil) != "" {
		t.Fatal("no packages, no script")
	}
	s := installScript([]string{"openssh-server", "dnsutils"})
	for _, want := range []string{"apt-get install -y --no-install-recommends openssh-server dnsutils", "dnf install -y openssh-server dnsutils", "set -e"} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %q in:\n%s", want, s)
		}
	}
}

func TestLabTemplateKey(t *testing.T) {
	m := &labManager{key: "tools-v1"}
	a := proto.LabMachineSpec{Name: "main", Image: "ubuntu:24.04", Setup: "useradd deploy", MemMB: 512, CPUs: 1}
	b := a
	b.Setup = "useradd other"
	c := a
	c.CPUs = 0.5 // one vCPU either way: the same machine
	if m.templateKey("snap", a) != m.templateKey("snap", a) || m.templateKey("snap", a) == m.templateKey("snap", b) || m.templateKey("snap", a) != m.templateKey("snap", c) {
		t.Fatal("a snapshot template's key must follow what it holds, and only that")
	}
	// A disk template is the image alone: machines that differ only in setup, name or size share it.
	d := b
	d.Name, d.MemMB = "web1", 1024
	if m.templateKey("disk", a) != m.templateKey("disk", d) || m.templateKey("disk", a) == m.templateKey("snap", a) {
		t.Fatal("disk templates are shared by machines with the same image, packages and build")
	}
	if len(m.templateKey("snap", a)) != 24 {
		t.Fatalf("key %q", m.templateKey("snap", a))
	}
}

func TestLabNetNames(t *testing.T) {
	names := labNetNames("lab_abcdefgh12345678abcdefgh", 3)
	want := []string{"cclbabcdefgh", "ccltabcdefgh0", "ccltabcdefgh1", "ccltabcdefgh2"}
	if strings.Join(names, " ") != strings.Join(want, " ") {
		t.Fatalf("got %v", names)
	}
	for _, n := range names {
		if len(n) > 15 { // IFNAMSIZ less its NUL
			t.Fatalf("%s is too long for a network device", n)
		}
	}
	if vcpus(0.5) != 1 || vcpus(1.5) != 2 || vcpus(2) != 2 {
		t.Fatal("vCPUs round up, one to two")
	}
}

func TestLabQualifiedImages(t *testing.T) {
	for in, want := range map[string]string{
		"ubuntu:24.04":                     "docker.io/library/ubuntu:24.04",
		"rockylinux/rockylinux:9":          "docker.io/rockylinux/rockylinux:9",
		"docker.io/library/debian:12":      "docker.io/library/debian:12",
		"ghcr.io/devweekends/lab:1":        "ghcr.io/devweekends/lab:1",
		"localhost/edorax-labvm:1":         "localhost/edorax-labvm:1",
		"registry.example:5000/team/img:2": "registry.example:5000/team/img:2",
	} {
		if got := qualified(in); got != want {
			t.Fatalf("%s: got %s, want %s", in, got, want)
		}
	}
}

func TestLabVMMachines(t *testing.T) {
	m := &labManager{vm: LabsVM{Image: "docker.io/library/ubuntu:24.04", Packages: []string{"docker.io", "iptables"}}}
	vm := m.prepared(proto.LabMachineSpec{Name: "demovm", Image: "edorax-labvm:1", VM: true, Packages: []string{"tree"}})
	if vm.Image != "docker.io/library/ubuntu:24.04" || strings.Join(vm.Packages, " ") != "docker.io iptables tree" {
		t.Fatalf("edorax-labvm: %+v", vm)
	}
	own := m.prepared(proto.LabMachineSpec{Name: "x", Image: "debian:12", VM: true})
	if own.Image != "debian:12" || len(own.Packages) != 2 {
		t.Fatalf("a vm lab with its own image keeps it, with Docker added: %+v", own)
	}
	plain := m.prepared(proto.LabMachineSpec{Name: "x", Image: "ubuntu:24.04", Packages: []string{"tree"}})
	if plain.Image != "ubuntu:24.04" || len(plain.Packages) != 1 {
		t.Fatalf("a plain machine is left alone: %+v", plain)
	}
	if !strings.Contains(installScript([]string{"docker.io"}), "iptables-legacy") {
		t.Fatal("Docker's iptables must use the legacy backend: the guest kernel has no nftables")
	}
}
