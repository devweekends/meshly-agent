package microvm

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A jailed machine's container: the jailer's capabilities only, no network
// (or its lab's namespace), its folder alone mounted, limits set, and the
// root given after the options, as --rootfs wants.
func TestJailRunArgs(t *testing.T) {
	j := &Jail{Podman: "podman", VMMRoot: "/var/lib/a/labs/vmm", UID: 1900000007, GID: 1899999999, Labels: []string{"cc.labs=1", "cc.lab=lab_x"}}
	dir := "/var/lib/a/labs/vps-store/jails/cclab-abc-0"
	args, err := j.runArgs(dir, 512, false)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.Join(args, " ")
	for _, want := range []string{
		"run -d --replace --name cclab-abc-0 ",
		"--rootfs --read-only --network none --device /dev/kvm ",
		"--cap-drop all --cap-add SYS_ADMIN,MKNOD,SYS_CHROOT,SETUID,SETGID,CHOWN,DAC_OVERRIDE,FOWNER ",
		"--security-opt no-new-privileges ",
		"--pids-limit 64 --memory 1280m --cpu-shares 2 --oom-score-adj 1000 --stop-signal KILL ",
		"--log-opt path=" + dir + "/console.log --log-opt max-size=1mb ",
		"--tmpfs /srv/jailer:size=64k,mode=0755 -v " + dir + ":/srv/jailer/firecracker/cclab-abc-0 ",
		"--label cc.labs=1 --label cc.lab=lab_x ",
		" /var/lib/a/labs/vmm /jailer --id cclab-abc-0 --exec-file /firecracker --uid 1900000007 --gid 1899999999 --chroot-base-dir /srv/jailer -- --api-sock /fc.sock",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("missing %q in:\n%s", want, line)
		}
	}
	if strings.Contains(line, "/dev/net/tun") || strings.Contains(line, "--privileged") {
		t.Errorf("a machine without a network card gets no TAP device, and nothing is privileged:\n%s", line)
	}
	if !strings.HasSuffix(line, "--api-sock /fc.sock") || slices.Index(args, j.VMMRoot) < slices.Index(args, "--label") {
		t.Errorf("the root must come after every option:\n%s", line)
	}

	j.NetNS = "/run/netns/cclab-abc"
	args, _ = j.runArgs(dir, 2048, true)
	line = strings.Join(args, " ")
	if !strings.Contains(line, "--network ns:/run/netns/cclab-abc ") || !strings.Contains(line, "--device /dev/net/tun ") || !strings.Contains(line, "--memory 4352m ") {
		t.Errorf("a machine on its lab's network:\n%s", line)
	}

	// A template saves a snapshot of its memory: room for that file in the
	// page cache too. 1536 MiB, the kubernetes labs' size, was killed at 3328.
	s := *j
	s.Snapshots = true
	if args, _ := s.runArgs(dir, 1536, false); !strings.Contains(strings.Join(args, " "), "--memory 5120m ") {
		t.Errorf("a template's limit:\n%s", strings.Join(args, " "))
	}

	for name, bad := range map[string]func() (*Jail, string, int){
		"an id with a slash": func() (*Jail, string, int) { return j, "/x/cclab_a.b", 512 },
		"a relative folder":  func() (*Jail, string, int) { return j, "jails/cclab-a", 512 },
		"a colon in it":      func() (*Jail, string, int) { return j, "/x:y/cclab-a", 512 },
		"root":               func() (*Jail, string, int) { r := *j; r.UID = 0; return &r, dir, 512 },
		"no memory size":     func() (*Jail, string, int) { return j, dir, 0 },
		"a long id":          func() (*Jail, string, int) { return j, "/x/" + strings.Repeat("a", 65), 512 },
	} {
		jj, d, mem := bad()
		if _, err := jj.runArgs(d, mem, false); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Paths in a jailed machine's chroot are given to Firecracker as it sees
// them; a path outside it is refused.
func TestInsideJail(t *testing.T) {
	m := &Machine{Dir: "/s/jails/j/root", jail: &Jail{}}
	if p, err := m.inside("/s/jails/j/root/vm.snap"); err != nil || p != "/vm.snap" {
		t.Fatalf("got %q, %v", p, err)
	}
	for _, out := range []string{"/s/jails/j/console.log", "/s/templates/k/vm.mem", "/s/jails/j/root/../x"} {
		if p, err := m.inside(out); err == nil {
			t.Errorf("%s: given as %q", out, p)
		}
	}
	if p, _ := (&Machine{Dir: "/r"}).inside("/t/vm.snap"); p != "/t/vm.snap" {
		t.Fatalf("not jailed, paths stay: %q", p)
	}
}

// A jailed machine's console is Podman's k8s-file log: only its text shows.
func TestTailOfPodmanLog(t *testing.T) {
	log := filepath.Join(t.TempDir(), "console.log")
	os.WriteFile(log, []byte("2026-12-06T12:06:06.743399202+05:00 stdout F Running Firecracker v1.18.0\n"+
		"2026-12-06T12:06:06.8+05:00 stderr F Error: the jail's id is not valid\nplain line\n"), 0o600)
	if got := tailOf(log); got != "Running Firecracker v1.18.0 | Error: the jail's id is not valid | plain line" {
		t.Fatalf("got %q", got)
	}
	// The guest's console comes a byte at a time: one P entry per character,
	// \r\n at the end of each line, and an F entry for the newline.
	var b strings.Builder
	for _, line := range []string{"Booting the kernel", "Kernel panic - not syncing: VFS",
		"[\x1b[0;32m  OK  \x1b[0m] Started \x1b[0;1;39mdbus.service\x1b[0m",
		"[ *  ] Job containerd.service/start running (5s / 1min 55s)\r[ ** ] Job containerd.service/start running (6s / 1min 55s)"} {
		for _, c := range line + "\r" {
			fmt.Fprintf(&b, "2026-12-06T12:56:34.95+05:00 stdout P %c\n", c)
		}
		b.WriteString("2026-12-06T12:56:34.96+05:00 stdout F \n")
	}
	b.WriteString("2026-12-06T12:56:35+05:00 stdout P lo\n2026-12-06T12:56:35+05:00 stdout P gin: \n")
	os.WriteFile(log, []byte(b.String()), 0o600)
	if got := tailOf(log); got != "Booting the kernel | Kernel panic - not syncing: VFS | [  OK  ] Started dbus.service | "+
		"[ ** ] Job containerd.service/start running (6s / 1min 55s) | login:" {
		t.Fatalf("got %q", got)
	}
}

func TestMakeVMMRoot(t *testing.T) {
	dir := t.TempDir()
	jailer, fc := filepath.Join(dir, "j"), filepath.Join(dir, "f")
	os.WriteFile(jailer, []byte("jailer"), 0o600)
	os.WriteFile(fc, []byte("firecracker"), 0o600)
	root := filepath.Join(dir, "vmm")
	os.MkdirAll(filepath.Join(root, "old"), 0o755)
	if err := MakeVMMRoot(root, jailer, fc); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"jailer": "jailer", "firecracker": "firecracker"} {
		b, _ := os.ReadFile(filepath.Join(root, name))
		st, _ := os.Stat(filepath.Join(root, name))
		if string(b) != want || st.Mode().Perm() != 0o755 {
			t.Errorf("%s: %q %v", name, b, st.Mode())
		}
	}
	for _, d := range []string{"dev", "proc", "sys", "run", "tmp", "var/tmp", "srv/jailer", "etc/hosts", "etc/resolv.conf"} {
		if _, err := os.Stat(filepath.Join(root, d)); err != nil {
			t.Error(err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "old")); err == nil {
		t.Error("what was there before stayed")
	}
}
