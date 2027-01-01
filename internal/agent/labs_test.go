package agent

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/devweekends/meshly-agent/internal/microvm"
	"github.com/devweekends/meshly-control-plane/pkg/labguest"
	"github.com/devweekends/meshly-control-plane/pkg/proto"
	"github.com/devweekends/meshly-control-plane/pkg/vpsdisk"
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

func TestLabBootArgs(t *testing.T) {
	plain := proto.LabMachineSpec{Name: "box"}
	vm := proto.LabMachineSpec{Name: "vm1", VM: true}
	if got := bootArgs(plain, ""); got != labBootArgs {
		t.Fatalf("a machine without vm: true boots the guest agent as its init: %q", got)
	}
	if got := bootArgs(plain, "box"); !strings.HasSuffix(got, " labs.hostname=box") || !strings.Contains(got, "init="+labguest.InitPath) {
		t.Fatalf("named: %q", got)
	}
	got := bootArgs(vm, "vm1")
	if !strings.Contains(got, "init=/lib/systemd/systemd") || strings.Contains(got, labguest.InitPath) ||
		!strings.Contains(got, "systemd.hostname=vm1") || !strings.Contains(got, "labs.hostname=vm1") {
		t.Fatalf("a vm: true machine boots systemd, named on its first boot: %q", got)
	}
	if bootArgs(vm, "") != labSystemdBootArgs {
		t.Fatal("unnamed, a machine keeps the name in its /etc/hostname")
	}
}

func TestLabTemplateKeyVM(t *testing.T) {
	m := &labManager{key: "tools-v1"}
	a := proto.LabMachineSpec{Name: "main", Image: "ubuntu:24.04"}
	b := a
	b.VM = true
	if m.templateKey("disk", a) == m.templateKey("disk", b) || m.templateKey("snap", a) == m.templateKey("snap", b) {
		t.Fatal("a vm: true machine's disk holds the guest agent's service and boots systemd: its templates are its own")
	}
	if m.templateKey("vmdisk", b) == m.templateKey("disk", b) {
		t.Fatal("the disk booted once to load Docker's images is a template of its own")
	}
	for _, c := range []struct{ kind, base, baseVM string }{{"snap", "disk", "vmdisk"}, {"vmdisk", "disk", "disk"}, {"disk", "", ""}} {
		if baseKind(c.kind, a) != c.base || baseKind(c.kind, b) != c.baseVM {
			t.Fatalf("%s starts from %q and %q", c.kind, baseKind(c.kind, a), baseKind(c.kind, b))
		}
	}
	if diskKind(a) != "disk" || diskKind(b) != "vmdisk" {
		t.Fatal("in a lab with more machines, a vm: true machine boots from its prepared disk")
	}
}

func TestLabInstallSystemd(t *testing.T) {
	root := t.TempDir()
	guest := filepath.Join(t.TempDir(), "labguest")
	if err := os.WriteFile(guest, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := installGuest(root, guest, "vm1", true); err == nil || !strings.Contains(err.Error(), "systemd") {
		t.Fatalf("an image without systemd can't make a vm: true machine: %v", err)
	}
	os.MkdirAll(filepath.Join(root, "usr/lib/systemd"), 0o755)
	os.WriteFile(filepath.Join(root, "usr/lib/systemd/systemd"), []byte("elf"), 0o755)
	os.Symlink("usr/lib", filepath.Join(root, "lib"))
	os.MkdirAll(filepath.Join(root, "etc/docker"), 0o755)
	os.WriteFile(filepath.Join(root, "etc/fstab"), []byte("# UNCONFIGURED FSTAB"), 0o644)
	for i := 0; i < 2; i++ { // made once, but a second time must not trip over the first
		if err := installGuest(root, guest, "vm1", true); err != nil {
			t.Fatal(err)
		}
	}
	etc := filepath.Join(root, "etc/systemd/system")
	if b, _ := os.ReadFile(filepath.Join(etc, labguest.UnitName)); string(b) != labguest.SystemdUnit {
		t.Fatal("the guest agent's service")
	}
	for link, want := range labSystemdLinks {
		if got, err := os.Readlink(filepath.Join(etc, link)); err != nil || got != want {
			t.Fatalf("%s -> %q (%v), want %q", link, got, err, want)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(root, "etc/fstab")); string(b) != "# UNCONFIGURED FSTAB\n/dev/vda / ext4 defaults 0 1\n" {
		t.Fatalf("fstab %q", b)
	}
	if _, err := os.Stat(filepath.Join(root, "etc/docker/daemon.json")); err != nil {
		t.Fatal("Docker's logs are kept small, as in Edorax's lab VM")
	}
	if b, _ := os.ReadFile(filepath.Join(root, "etc/hosts")); !strings.Contains(string(b), "127.0.1.1 vm1\n") {
		t.Fatalf("hosts %q", b)
	}
	// Without systemd (vm: false), none of it.
	plain := t.TempDir()
	if err := installGuest(plain, guest, "box", false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(plain, "etc/systemd/system", labguest.UnitName)); err == nil {
		t.Fatal("a machine without vm: true runs the guest agent as its init")
	}
}

func TestLabFileInStaysInside(t *testing.T) {
	root := t.TempDir()
	os.Symlink("/usr/lib", filepath.Join(root, "lib")) // absolute: it would be the host's
	if fileIn(root, "lib/systemd/systemd") {
		t.Fatal("a link out of the image doesn't count")
	}
}

func TestLabEnsureRootFstab(t *testing.T) {
	p := filepath.Join(t.TempDir(), "fstab")
	if err := ensureRootFstab(p); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != "/dev/vda / ext4 defaults 0 1\n" {
		t.Fatalf("no fstab: %q", b)
	}
	keep := "# /dev/vda / ext4 defaults 0 1\nLABEL=cloudimg-rootfs\t/\text4\tdefaults\t0 1\n"
	os.WriteFile(p, []byte(keep), 0o644)
	ensureRootFstab(p)
	if b, _ := os.ReadFile(p); string(b) != keep {
		t.Fatalf("an fstab with a root line stays as it is: %q", b)
	}
}

func TestLabMakeRoom(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs Linux: it measures the blocks files take")
	}
	dir := t.TempDir()
	reserve := labStoreReserveMB
	labStoreReserveMB = 0 // only the budget counts here, whatever the test machine's free space
	defer func() { labStoreReserveMB = reserve }()
	m := &labManager{store: &vpsdisk.Store{Dir: dir}, templates: map[string]*labTemplate{}, storeMB: 5}
	make2MB := func(key string, age time.Duration, ready bool) {
		d := filepath.Join(dir, "templates", key)
		os.MkdirAll(d, 0o700)
		f, err := os.Create(filepath.Join(d, "vm.mem"))
		if err != nil {
			t.Fatal(err)
		}
		f.Write(bytes.Repeat([]byte{1}, 2<<20))
		f.Sync()
		f.Close()
		if ready {
			at := time.Now().Add(-age)
			os.WriteFile(filepath.Join(d, "ready"), []byte("ubuntu:24.04\n"), 0o600)
			os.Chtimes(filepath.Join(d, "ready"), at, at)
		}
	}
	make2MB("older", 2*time.Hour, true)
	make2MB("oldest", 3*time.Hour, true)
	make2MB("kept", 4*time.Hour, true)        // named by the caller
	make2MB("recent", time.Minute, true)      // in use
	make2MB("unfinished", 5*time.Hour, false) // left without ready
	make2MB("inflight", 6*time.Hour, true)    // being made again
	m.templates["inflight"] = &labTemplate{done: make(chan struct{})}
	if used := m.storeUsedMB(); used < 12 {
		t.Fatalf("the store holds 12 MB, measured %d", used)
	}
	m.makeRoom("kept")
	left := map[string]bool{}
	entries, _ := os.ReadDir(filepath.Join(dir, "templates"))
	for _, e := range entries {
		left[e.Name()] = true
	}
	if left["oldest"] || left["older"] || !left["kept"] || !left["recent"] || !left["unfinished"] || !left["inflight"] {
		t.Fatalf("the least recently used free templates go, oldest first, and only they: left %v", left)
	}
	// A build that failed long ago goes first, even before older finished ones.
	make2MB("failed", 0, false)
	long := time.Now().Add(-2 * time.Hour)
	os.Chtimes(filepath.Join(dir, "templates", "failed"), long, long)
	make2MB("old-finished", 7*time.Hour, true)
	m.storeMB = 10 // 12 MB now: one 2 MB template too many, and two would be removable
	m.makeRoom("kept")
	if _, err := os.Stat(filepath.Join(dir, "templates", "failed")); err == nil {
		t.Fatal("an old unfinished template goes first")
	}
	if _, err := os.Stat(filepath.Join(dir, "templates", "old-finished")); err != nil {
		t.Fatal("once within budget, nothing more goes")
	}
	m.storeMB = 0
	make2MB("another", 9*time.Hour, true)
	m.makeRoom()
	if _, err := os.Stat(filepath.Join(dir, "templates", "another")); err != nil {
		t.Fatal("no budget, nothing goes")
	}

	// The owner's disk (a Mac's, under its VM): within the store's budget,
	// templates still go while it has less than labHostReserveMB free, and
	// what they held counts as freed at once.
	hostReserve := labHostReserveMB
	labHostReserveMB = 5
	defer func() { labHostReserveMB = hostReserve }()
	os.RemoveAll(filepath.Join(dir, "templates"))
	m.storeMB = 1000
	make2MB("a", 3*time.Hour, true)
	make2MB("b", 2*time.Hour, true)
	make2MB("c", time.Hour, true)
	m.hostFreeMB = func() int { return 1 }
	if free := m.makeRoom(); free < 5 || free > 6 {
		t.Fatalf("two 2 MB templates bring 1 MB free past 5 MB: reckoned %d", free)
	}
	if _, err := os.Stat(filepath.Join(dir, "templates", "a")); err == nil {
		t.Fatal("the least recently used template goes for the owner's disk")
	}
	if _, err := os.Stat(filepath.Join(dir, "templates", "c")); err != nil {
		t.Fatal("once the owner's disk has room, nothing more goes")
	}
	m.hostFreeMB = func() int { return -1 }
	if free := m.makeRoom(); free != -1 {
		t.Fatalf("an owner's disk nothing measures stays unmeasured: %d", free)
	}
	if _, err := os.Stat(filepath.Join(dir, "templates", "c")); err != nil {
		t.Fatal("an unmeasured owner's disk removes nothing")
	}
}

// A template is not made while the owner's disk has less free than labs
// leave it, and the error says so.
func TestLabBuildLeavesTheOwnersDisk(t *testing.T) {
	m := &labManager{templates: map[string]*labTemplate{}, hostFreeMB: func() int { return 4096 }}
	tpl := &labTemplate{dir: filepath.Join(t.TempDir(), "templates", "k")}
	err := m.build(tpl, "disk", proto.LabMachineSpec{Name: "m", Image: "docker.io/library/ubuntu:24.04"}, func(string, int, string) {})
	if err == nil || !strings.Contains(err.Error(), "has 4.0 GB free, and labs leave 10 GB free for its owner") {
		t.Fatalf("a full owner's disk stops the build: %v", err)
	}
	if _, err := os.Stat(tpl.dir); err == nil {
		t.Fatal("nothing is made for it")
	}
}

// Short of room on the owner's disk, the machine tells the control plane it
// takes no new session (hostInfo), until there is room again. Not measured:
// nothing to say.
func TestLabDiskWait(t *testing.T) {
	var none *labManager
	if w := none.diskWait(); w != "" {
		t.Fatalf("no lab manager: %q", w)
	}
	m := &labManager{}
	if w := m.diskWait(); w != "" {
		t.Fatalf("no app to measure: %q", w)
	}
	free := 4096
	m.hostFreeMB = func() int { return free }
	if w := m.diskWait(); !strings.Contains(w, "has 4.0 GB free, and labs leave 10 GB free for its owner: no new lab session comes here") {
		t.Fatalf("4 GB free: %q", w)
	}
	for _, free = range []int{-1, 10240, 40960} {
		if w := m.diskWait(); w != "" {
			t.Fatalf("%d MB free: %q", free, w)
		}
	}
}

// fakeLabPodman stands in for podman in a bake: it records every call in
// calls, has the images listed in images (one a line), pulls by adding to
// them (or fails with the text in pullFail), says every image is built for
// the platform in platform, and exports the folder root as a tar.
const fakeLabPodman = `#!/bin/sh
D=$(dirname "$0")
echo "$*" >> "$D/calls"
if [ -n "$HTTPS_PROXY" ]; then echo "proxied $1 $HTTPS_PROXY" >> "$D/calls"; fi
case "$1" in
  image)
    case "$2" in
      exists) grep -qxF "$3" "$D/images" 2>/dev/null ;;
      inspect) cat "$D/platform" ;;
    esac ;;
  pull)
    if [ -f "$D/pullFail" ]; then cat "$D/pullFail"; exit 125; fi
    echo "$3" >> "$D/images" ;;
  commit) echo "$4" >> "$D/images" ;;
  export) tar -c -f - -C "$D/root" . ;;
esac
`

// A Dockerfile's build (decision 0065) runs on the build's network (0068):
// its RUN lines in the build's namespace, its pulls through the build's
// proxy; what the filter turned away goes in its output.
func TestDockerfileBuildOnTheBuildNetwork(t *testing.T) {
	dir, mnt := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(dir, "podman"), []byte(fakeLabPodman), 0o755)
	os.WriteFile(filepath.Join(dir, "platform"), []byte("[\"PATH=/usr/bin\"]\n"), 0o644)
	os.MkdirAll(filepath.Join(dir, "root", "etc"), 0o755)
	os.WriteFile(filepath.Join(dir, "root", "etc", "os-release"), []byte("ID=debian\n"), 0o644)
	m := &labManager{podman: filepath.Join(dir, "podman"), dir: t.TempDir(), openBuildNet: func(name string) (*buildNet, error) {
		return &buildNet{ns: "cclab-btest", proxy: "http://127.0.0.1:9"}, nil
	}}
	machine := proto.LabMachineSpec{Name: "main", Dockerfile: "FROM python:3.12-slim\nRUN pip install flask\n"}
	if err := m.bake(machine, mnt, "bake"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "calls"))
	calls := "\n" + string(b)
	for _, w := range []string{"build --network ns:/run/netns/cclab-btest --dns 10.66.0.1 --http-proxy=false --platform linux/" + runtime.GOARCH + " -t " + dockerfileImage(machine),
		"proxied build http://127.0.0.1:9", "create --name bake " + dockerfileImage(machine)} {
		if !strings.Contains(calls, "\n"+w) {
			t.Fatalf("no %q in the calls:%s", w, calls)
		}
	}
	if strings.Contains(calls, "--network host") || strings.Contains(calls, "proxied create") {
		t.Fatalf("calls:%s", calls)
	}
}

// A lab's disk is baked only from an image built for this machine's CPU: a
// missing image is pulled first, and nothing is made or run from an image for
// another CPU, nor from a kept bake of one.
func TestLabBakeChecksTheCPU(t *testing.T) {
	want, other := "linux/"+runtime.GOARCH, "linux/amd64"
	if runtime.GOARCH == "amd64" {
		other = "linux/arm64"
	}
	spelled := map[string]string{"amd64": "linux/x86_64", "arm64": "linux/aarch64"}[runtime.GOARCH]
	const image = "docker.io/library/ubuntu:24.04"
	baked := bakedImage(image, installScript([]string{"cron"}))
	for _, c := range []struct {
		name, platform, pullFail, err string
		images, packages, calls, not  []string
		netFail                       bool
	}{
		{name: "here, for this CPU", platform: want, images: []string{image},
			calls: []string{"image inspect", "create --name bake " + image, "export bake"}, not: []string{"pull"}},
		{name: "missing, so pulled first", platform: want,
			calls: []string{"pull -q " + image, "image inspect", "create --name bake " + image}},
		{name: "for another CPU", platform: other, images: []string{image},
			err: image + " is built for " + other + ", not for this machine's CPU (" + want + ")", not: []string{"create", "run", "export"}},
		{name: "for another CPU, with packages", platform: other, images: []string{image}, packages: []string{"cron"},
			err: image + " is built for " + other, not: []string{"run", "export"}},
		{name: "a kept bake, for this CPU", platform: want, images: []string{baked}, packages: []string{"cron"},
			calls: []string{"create --name bake " + baked + " /bin/true", "export bake"}, not: []string{"pull", "run"}},
		{name: "a kept bake, for another CPU", platform: other, images: []string{baked}, packages: []string{"cron"},
			err: image + " is built for " + other, not: []string{"pull", "create", "run"}},
		{name: "packages, run on the build's network", platform: want, images: []string{image}, packages: []string{"cron"},
			calls: []string{"run --network ns:/run/netns/cclab-btest --dns 10.66.0.1 --http-proxy=false --name bake --entrypoint bash " + image,
				"proxied run http://127.0.0.1:9", "commit -q bake " + baked, "export bake"}, not: []string{"pull", "proxied image", "proxied create"}},
		{name: "pulled through the build's proxy", platform: want,
			calls: []string{"pull -q " + image, "proxied pull http://127.0.0.1:9", "image inspect"}, not: []string{"proxied image"}},
		{name: "no build network, nothing pulled or run", platform: want, packages: []string{"cron"}, netFail: true,
			err: "the build's network: no ip", not: []string{"pull", "run"}},
		{name: "no build for this CPU", pullFail: `Error: choosing an image from manifest list docker://` + image + `: no image found in image index for architecture "arm64", variant "v8", OS "linux"`,
			err: image + " has no build for this machine's CPU (" + want + ")", not: []string{"create", "run"}},
		{name: "after a warning, spelled another way", platform: "WARN[0000] a warning\n" + spelled, images: []string{image},
			calls: []string{"create --name bake " + image}},
		{name: "not said: let through", platform: "/", images: []string{image},
			calls: []string{"create --name bake " + image}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir, mnt := t.TempDir(), t.TempDir()
			os.WriteFile(filepath.Join(dir, "podman"), []byte(fakeLabPodman), 0o755)
			os.WriteFile(filepath.Join(dir, "platform"), []byte(c.platform+"\n"), 0o644)
			if len(c.images) > 0 {
				os.WriteFile(filepath.Join(dir, "images"), []byte(strings.Join(c.images, "\n")+"\n"), 0o644)
			}
			if c.pullFail != "" {
				os.WriteFile(filepath.Join(dir, "pullFail"), []byte(c.pullFail+"\n"), 0o644)
			}
			os.MkdirAll(filepath.Join(dir, "root", "etc"), 0o755)
			os.WriteFile(filepath.Join(dir, "root", "etc", "os-release"), []byte("ID=ubuntu\n"), 0o644)
			opened := 0
			m := &labManager{podman: filepath.Join(dir, "podman"), openBuildNet: func(name string) (*buildNet, error) {
				opened++
				if c.netFail {
					return nil, errors.New("no ip")
				}
				return &buildNet{ns: "cclab-btest", proxy: "http://127.0.0.1:9"}, nil
			}}
			err := m.bake(proto.LabMachineSpec{Name: "main", Image: "ubuntu:24.04", Packages: c.packages}, mnt, "bake")
			if opened > 1 {
				t.Fatalf("the build's network was made %d times", opened)
			}
			if c.err == "" {
				if err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(filepath.Join(mnt, "etc", "os-release")); err != nil {
					t.Fatalf("the image's files are not in the disk: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Fatalf("got %v, want %q", err, c.err)
			}
			b, _ := os.ReadFile(filepath.Join(dir, "calls"))
			calls, at := "\n"+string(b), 0
			for _, w := range c.calls {
				i := strings.Index(calls[at:], "\n"+w)
				if i < 0 {
					t.Fatalf("no %q (in this order) in the calls:%s", w, calls)
				}
				at += i + 1
			}
			for _, w := range c.not {
				if strings.Contains(calls, "\n"+w) {
					t.Fatalf("%q in the calls:%s", w, calls)
				}
			}
			if strings.Contains(calls, "--network host") {
				t.Fatalf("a build on the machine's own network:%s", calls)
			}
		})
	}
}

// A setup that could not start says why (the guest's error, as an image for
// another CPU gives), not the empty output it left.
func TestLabExecDetail(t *testing.T) {
	if got := execDetail(labguest.ExecResult{ExitCode: -1, Error: "fork/exec /usr/bin/bash: exec format error"}, 3); got != "fork/exec /usr/bin/bash: exec format error" {
		t.Fatalf("could not start: %q", got)
	}
	if got := execDetail(labguest.ExecResult{ExitCode: 2, Output: "one\ntwo\nthree\nfour\n"}, 3); got != "two | three | four" {
		t.Fatalf("failed: %q", got)
	}
}

func TestLabBakedImage(t *testing.T) {
	a := bakedImage("docker.io/library/ubuntu:24.04", "apt-get install -y cron")
	if a != bakedImage("docker.io/library/ubuntu:24.04", "apt-get install -y cron") || !strings.HasPrefix(a, "localhost/cc-labs-bake:") {
		t.Fatalf("the same image and script keep the same bake: %s", a)
	}
	if a == bakedImage("docker.io/library/ubuntu:24.04", "apt-get install -y nginx") || a == bakedImage("docker.io/library/debian:12", "apt-get install -y cron") {
		t.Fatal("another script or image is another bake")
	}
}

// Jailed machines each run as their own user: no two running machines share
// one, and one given back is the last to be given again.
func TestLabJailUsers(t *testing.T) {
	var p labIDs
	seen := map[int]bool{}
	for i := 0; i < 100; i++ {
		u := p.take()
		if seen[u] || u < labJailUID || u >= labJailUID+labJailUIDs || u == labJailGID {
			t.Fatalf("user %d given twice or out of the range", u)
		}
		seen[u] = true
	}
	p.give(labJailUID + 5)
	if u := p.take(); u == labJailUID+5 {
		t.Fatal("a user given back came straight back")
	}
	q := labIDs{next: labJailUIDs - 1}
	a, b := q.take(), q.take()
	if a != labJailUID+labJailUIDs-1 || b != labJailUID {
		t.Fatalf("round the range: %d %d", a, b)
	}
}

// A jail's id, and its container's name, is what the jailer takes.
func TestLabJailIDs(t *testing.T) {
	for _, c := range []struct {
		session string
		i       int
		want    string
	}{
		{"lab_3f9a8c2e1b7d4a6f0011aabb", 0, "cclab-3f9a8c2e1b7d4a6f0011aabb-0"},
		{"lab_a.b/c_d", 2, "cclab-a-b-c-d-2"},
		{"lab_" + strings.Repeat("x", 80), 4, "cclab-" + strings.Repeat("x", 40) + "-4"},
	} {
		got := labJailID(c.session, c.i)
		if got != c.want || !microvm.ValidJailID(got) {
			t.Errorf("%s: %q", c.session, got)
		}
	}
	if ns := labNetNS("lab_abc"); ns != "cclab-abc" {
		t.Errorf("namespace: %q", ns)
	}
}

// ownFile never follows a link: it only changes a file of the store's own.
func TestLabOwnFileRefusesLinks(t *testing.T) {
	dir := t.TempDir()
	file, link := filepath.Join(dir, "vm.snap"), filepath.Join(dir, "sneaky")
	os.WriteFile(file, []byte("x"), 0o600)
	os.Symlink(file, link)
	if err := ownFile(link, os.Getuid(), os.Getgid(), 0o644); err == nil {
		t.Fatal("changed a file through a link")
	}
	if err := ownFile(dir, os.Getuid(), os.Getgid(), 0o700); err == nil {
		t.Fatal("changed a folder")
	}
	if err := ownFile(file, os.Getuid(), os.Getgid(), 0o640); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(file); st.Mode().Perm() != 0o640 {
		t.Fatalf("mode %v", st.Mode())
	}
}

// What a jailed machine made (its snapshot) is taken only if it is a file of
// its own: not a link, and not a second name for its disk or its kernel.
func TestLabAdoptTakesOnlyItsOwnFiles(t *testing.T) {
	dir := t.TempDir()
	m := &labManager{jail: true, jailer: "jailer"}
	disk := filepath.Join(dir, "disk.ext4")
	os.WriteFile(disk, []byte("disk"), 0o600)
	os.Link(disk, filepath.Join(dir, "vm.mem"))              // a second name for the disk
	os.Symlink("/etc/shadow", filepath.Join(dir, "vm.snap")) // a link out
	for _, f := range []string{"vm.mem", "vm.snap"} {
		if err := m.adopt(filepath.Join(dir, f), filepath.Join(dir, "taken-"+f)); err == nil {
			t.Errorf("%s: taken", f)
		}
	}
	if os.Getuid() != 0 {
		t.Skip("giving a file to root needs root")
	}
	own := filepath.Join(dir, "own.snap")
	os.WriteFile(own, []byte("state"), 0o600)
	if err := m.adopt(own, filepath.Join(dir, "template.snap")); err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(filepath.Join(dir, "template.snap"))
	if sys := st.Sys().(*syscall.Stat_t); sys.Uid != 0 || int(sys.Gid) != labJailGID || st.Mode().Perm() != 0o640 {
		t.Fatalf("owner %d:%d mode %v", sys.Uid, sys.Gid, st.Mode())
	}
}

// A jailed machine's folder: a fresh chroot with its disk (its own user's
// alone), the kernel and the snapshot it restores (root's, the jails' group's
// to read), all hard links into the store.
func TestLabMachineConfigJailed(t *testing.T) {
	if os.Getuid() != 0 || runtime.GOOS != "linux" {
		t.Skip("giving files to the jails' users needs root, on Linux")
	}
	store := t.TempDir()
	m := &labManager{jail: true, jailer: "jailer", podman: "podman", vmmRoot: "/vmm", fc: "/fc", store: &vpsdisk.Store{Dir: store}}
	m.jailKernel = filepath.Join(store, "vmlinux")
	disk, snap := filepath.Join(store, "s.ext4"), filepath.Join(store, "vm.snap")
	for _, f := range []string{m.jailKernel, disk, snap} {
		os.WriteFile(f, []byte(f), 0o600)
	}
	ownFile(m.jailKernel, 0, labJailGID, 0o640)
	dir := filepath.Join(store, "jails", "cclab-x-0")
	os.MkdirAll(filepath.Join(dir, "root", "dev"), 0o700) // the jailer's, from the last start
	uid := m.ids.take()
	cfg, err := m.machineConfig(dir, uid, disk, snap)
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "root")
	if cfg.Jail == nil || cfg.Jail.UID != uid || cfg.Jail.GID != labJailGID || cfg.Root() != root || cfg.Kernel != filepath.Join(root, "vmlinux") {
		t.Fatalf("config: %+v %+v", cfg, cfg.Jail)
	}
	if _, err := os.Stat(filepath.Join(root, "dev")); err == nil {
		t.Fatal("the last start's jail was kept")
	}
	for name, want := range map[string]struct {
		from     string
		uid, gid int
		mode     os.FileMode
	}{
		"disk.ext4": {disk, uid, labJailGID, 0o600},
		"vmlinux":   {m.jailKernel, 0, labJailGID, 0o640},
		"vm.snap":   {snap, 0, labJailGID, 0o640},
	} {
		st, err := os.Stat(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		from, _ := os.Stat(want.from)
		sys := st.Sys().(*syscall.Stat_t)
		if !os.SameFile(st, from) || int(sys.Uid) != want.uid || int(sys.Gid) != want.gid || st.Mode().Perm() != want.mode {
			t.Errorf("%s: same file %v, %d:%d %v", name, os.SameFile(st, from), sys.Uid, sys.Gid, st.Mode())
		}
	}
	if got := inRoot(cfg, snap); got != filepath.Join(root, "vm.snap") {
		t.Errorf("the snapshot for the machine: %s", got)
	}
	m.releaseBuild(cfg, disk)
	if _, err := os.Stat(dir); err == nil {
		t.Error("the jail stayed")
	}
	if st, _ := os.Stat(disk); st.Sys().(*syscall.Stat_t).Uid != 0 {
		t.Error("the disk stayed the machine's user's")
	}
}

// A template is marked ready only once its files are on disk, with a mark
// written whole. An empty mark (what a crash left of one written without a
// sync) doesn't count, so the template is made again.
func TestLabReadyMark(t *testing.T) {
	dir := t.TempDir()
	if _, ok := readyMark(dir); ok {
		t.Fatal("a template without a mark is ready")
	}
	os.WriteFile(filepath.Join(dir, microvm.DiskName), []byte("disk"), 0o600)
	os.WriteFile(filepath.Join(dir, "vm.mem"), []byte("memory"), 0o600)
	os.WriteFile(filepath.Join(dir, "ready"), nil, 0o600)
	if _, ok := readyMark(dir); ok {
		t.Fatal("an empty mark counts as ready")
	}
	if err := markReady(dir, "docker.io/library/ubuntu:24.04"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "ready")); string(b) != "docker.io/library/ubuntu:24.04\n" {
		t.Fatalf("the mark: %q", b)
	}
	if _, err := os.Stat(filepath.Join(dir, ".ready")); err == nil {
		t.Fatal("the mark's own file is left")
	}
	if _, ok := readyMark(dir); !ok {
		t.Fatal("a marked template is not ready")
	}
	if err := markReady(filepath.Join(dir, "gone"), "ubuntu:24.04"); err == nil {
		t.Fatal("a template folder that isn't there was marked")
	}
}

// The templates' key takes the guest agent's code line from the bundle's
// VERSIONS, so a new build of the same code keeps the prepared labs; without
// one, the guest's bytes.
func TestGuestKey(t *testing.T) {
	dir := t.TempDir()
	guest := filepath.Join(dir, "labguest")
	os.WriteFile(guest, []byte("build one"), 0o755)
	key := func() string {
		t.Helper()
		b, err := guestKey(guest)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if got := key(); got != "build one" {
		t.Fatalf("no VERSIONS: %q, want the guest's bytes", got)
	}
	code := strings.Repeat("ab", 32)
	os.WriteFile(filepath.Join(dir, "VERSIONS"), []byte("kernel vmlinux\nlabguest 10f92b6abcde\nlabguest code "+code+"\n"), 0o644)
	first := key()
	if first != "labguest code "+code {
		t.Fatalf("with a code line: %q", first)
	}
	os.WriteFile(guest, []byte("build two, the same code"), 0o755)
	os.WriteFile(filepath.Join(dir, "VERSIONS"), []byte("kernel vmlinux\nlabguest 9ee4384cd288\nlabguest code "+code+"\n"), 0o644)
	if key() != first {
		t.Fatal("a new build of the same code changed the key")
	}
	os.WriteFile(filepath.Join(dir, "VERSIONS"), []byte("labguest code "+strings.Repeat("cd", 32)+"\n"), 0o644)
	if key() == first {
		t.Fatal("new code kept the key")
	}
	for _, bad := range []string{"labguest code short", "labguest code " + strings.Repeat("Z", 64)} {
		os.WriteFile(filepath.Join(dir, "VERSIONS"), []byte(bad+"\n"), 0o644)
		if got := key(); got != "build two, the same code" {
			t.Fatalf("%q: %q, want the guest's bytes", bad, got)
		}
	}
	os.Remove(guest)
	os.WriteFile(filepath.Join(dir, "VERSIONS"), []byte("nothing useful\n"), 0o644)
	if _, err := guestKey(guest); err == nil {
		t.Fatal("no guest and no code line: no error")
	}
}
