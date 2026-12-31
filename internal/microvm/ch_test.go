package microvm

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A machine for Cloud Hypervisor: its files by the names Firecracker's
// have, relative to its root, its console on hvc0, and a network card only
// with a TAP.
func TestCHConfig(t *testing.T) {
	cfg := Config{VMM: CloudHypervisor, VCPUs: 2, MemMiB: 768, GuestCID: 3,
		BootArgs: "console=ttyS0 reboot=k panic=1 quiet init=/labguest"}
	b, _ := json.Marshal(chConfig(cfg, "/vm/vmlinux"))
	for _, want := range []string{
		`"cpus":{"boot_vcpus":2,"max_vcpus":2}`,
		`"memory":{"size":805306368}`,
		`"payload":{"cmdline":"console=hvc0 reboot=k panic=1 quiet init=/labguest root=/dev/vda rw","kernel":"/vm/vmlinux"}`,
		`"disks":[{"id":"rootfs","image_type":"Raw","path":"disk.ext4"}]`,
		`"vsock":{"cid":3,"id":"vsock","socket":"v.sock"}`,
		`"console":{"file":"guest.log","mode":"File"}`,
		`"serial":{"mode":"Null"}`,
	} {
		if !strings.Contains(string(b), want) {
			t.Errorf("missing %s in %s", want, b)
		}
	}
	if strings.Contains(string(b), `"net"`) {
		t.Errorf("a network card without a TAP: %s", b)
	}
	cfg.TAP, cfg.MAC = "ccltap0", "06:00:ac:10:00:02"
	if b, _ := json.Marshal(chConfig(cfg, "vmlinux")); !strings.Contains(string(b), `"net":[{"id":"eth0","mac":"06:00:ac:10:00:02","tap":"ccltap0"}]`) {
		t.Errorf("the network card: %s", b)
	}
}

// Jailed, Cloud Hypervisor runs in the same container Firecracker does, as
// the machine's user, with no jailer and no capabilities but NET_ADMIN for a
// TAP; its root is mounted at /vm.
func TestJailRunArgsCH(t *testing.T) {
	j := &Jail{Podman: "podman", VMMRoot: "/var/lib/a/labs/vmm", UID: 1900000007, GID: 1899999999, Labels: []string{"cc.labs=1"}}
	dir := "/var/lib/a/labs/vps-store/jails/cclab-abc-0"
	args, err := j.runArgsCH(dir, 512, false)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.Join(args, " ")
	for _, want := range []string{
		"run -d --replace --name cclab-abc-0 ",
		"--rootfs --read-only --network none --device /dev/kvm ",
		"--cap-drop all --security-opt no-new-privileges ",
		"--pids-limit 64 --memory 1280m ",
		"--log-opt path=" + dir + "/console.log ",
		"--user 1900000007:1899999999 --group-add ",
		"-v " + dir + "/root:/vm --workdir /vm ",
		" /var/lib/a/labs/vmm /cloud-hypervisor --api-socket path=/vm/fc.sock",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("missing %q in:\n%s", want, line)
		}
	}
	for _, not := range []string{"/jailer", "--cap-add", "--tmpfs", "/srv/jailer", "/dev/net/tun"} {
		if strings.Contains(line, not) {
			t.Errorf("%q in:\n%s", not, line)
		}
	}
	if slices.Index(args, j.VMMRoot) < slices.Index(args, "--workdir") {
		t.Errorf("the root must come after every option:\n%s", line)
	}
	args, _ = j.runArgsCH(dir, 512, true)
	if line := strings.Join(args, " "); !strings.Contains(line, "--device /dev/net/tun ") || !strings.Contains(line, "--cap-add NET_ADMIN ") {
		t.Errorf("a machine with a TAP:\n%s", line)
	}
	if _, err := j.runArgsCH("/x/cclab_a.b", 512, false); err == nil {
		t.Error("a bad jail id was accepted")
	}
}

func TestInsideCHJail(t *testing.T) {
	m := &Machine{Dir: "/s/jails/j1/root", vmm: CloudHypervisor, jail: &Jail{}}
	if p, err := m.inside("/s/jails/j1/root/restore"); err != nil || p != "/vm/restore" {
		t.Errorf("got %q, %v", p, err)
	}
	if _, err := m.inside("/s/jails/j2/root/vm.mem"); err == nil {
		t.Error("a path in another jail")
	}
}

// A snapshot goes from Cloud Hypervisor's folder to the two files labs keep,
// and back into a folder to restore from; the memory is moved, then linked.
func TestCHSnapshotRoundTrip(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "snapshot")
	os.Mkdir(out, 0o700)
	os.WriteFile(filepath.Join(out, "config.json"), []byte(`{"cpus":{"boot_vcpus":1}}`), 0o600)
	os.WriteFile(filepath.Join(out, "state.json"), []byte(`{"snapshot_data":{}}`), 0o600)
	os.WriteFile(filepath.Join(out, "memory-ranges"), []byte("guest memory"), 0o600)
	snap, mem := filepath.Join(dir, "vm.snap"), filepath.Join(dir, "vm.mem")
	if err := packCHSnapshot(out, snap, mem); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(mem); string(b) != "guest memory" {
		t.Fatalf("the memory: %q", b)
	}
	restore := filepath.Join(dir, "restore")
	if err := unpackCHSnapshot(snap, mem, restore, -1); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"config.json": `{"cpus":{"boot_vcpus":1}}`, "state.json": `{"snapshot_data":{}}`, "memory-ranges": "guest memory"} {
		if b, err := os.ReadFile(filepath.Join(restore, name)); err != nil || string(b) != want {
			t.Errorf("%s: %q, %v", name, b, err)
		}
	}
	// A machine's links aren't followed, and its files must be its own.
	os.WriteFile(filepath.Join(out, "state.json"), []byte(`{}`), 0o600)
	os.Remove(filepath.Join(out, "config.json"))
	os.Symlink("/etc/passwd", filepath.Join(out, "config.json"))
	os.WriteFile(filepath.Join(out, "memory-ranges"), nil, 0o600)
	if err := packCHSnapshot(out, snap, mem); err == nil {
		t.Error("a link to another file was packed")
	}
	os.Remove(filepath.Join(out, "config.json"))
	os.WriteFile(filepath.Join(dir, "other"), []byte(`{}`), 0o600)
	os.Link(filepath.Join(dir, "other"), filepath.Join(out, "config.json"))
	if err := packCHSnapshot(out, snap, mem); err == nil {
		t.Error("a file with another name was packed")
	}
	os.WriteFile(filepath.Join(dir, "bad.snap"), []byte(`{"config":{}}`), 0o600)
	if err := unpackCHSnapshot(filepath.Join(dir, "bad.snap"), mem, restore, -1); err == nil {
		t.Error("a snapshot without state was unpacked")
	}
}

func TestMakeCHRoot(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "vmm-ch")
	ch := filepath.Join(t.TempDir(), "cloud-hypervisor")
	os.WriteFile(ch, []byte("binary"), 0o755)
	if err := MakeCHRoot(dir, ch); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"vm", "dev", "proc", "etc/hosts", "cloud-hypervisor"} {
		if _, err := os.Stat(filepath.Join(dir, p)); err != nil {
			t.Error(err)
		}
	}
	if st, _ := os.Stat(filepath.Join(dir, "cloud-hypervisor")); st.Mode().Perm() != 0o755 {
		t.Errorf("mode %v", st.Mode())
	}
}
