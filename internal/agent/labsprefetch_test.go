package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// A bake fetches through the caches, but its key is the install script's as
// before, so the bakes a machine kept still count and none downloads again.
func TestBakeScriptKeepsTheKey(t *testing.T) {
	pk := []string{"openssh-server", "curl"}
	if s := (&labManager{}).bakeScript(pk); s != installScript(pk) {
		t.Fatalf("without a cache folder a bake runs installScript:\n%s", s)
	}
	m := &labManager{dir: t.TempDir()}
	s := m.bakeScript(pk)
	for _, want := range []string{"export PATH=/cc-bake:$PATH", "Dir::State::Lists=$c/lists/", "Dir::Cache::Archives=$c/archives/",
		"install -y --no-install-recommends openssh-server curl", "--setopt=keepcache=True openssh-server curl", "iptables-legacy", "set +e"} {
		if !strings.Contains(s, want) {
			t.Fatalf("no %q in the bake's script:\n%s", want, s)
		}
	}
	if strings.Contains(s, "apt-get clean") || strings.Contains(s, "rm -rf /var/lib/apt/lists") {
		t.Fatal("the cache is kept, and the image's own lists were never written")
	}
	if got := m.bakeScript(nil); got != "export PATH=/cc-bake:$PATH\n" {
		t.Fatalf("a build without packages still fetches through the cache: %q", got)
	}
	mounts := strings.Join(m.bakeMounts("docker.io/library/ubuntu:24.04"), " ")
	for _, want := range []string{":/cc-cache:z", filepath.Join(m.dir, "cache", "dl") + ":/cc-dl:z", ":/cc-bake:ro,z"} {
		if !strings.Contains(mounts, want) {
			t.Fatalf("no %q in the mounts: %s", want, mounts)
		}
	}
	if b, err := os.ReadFile(filepath.Join(m.dir, "cache", "bin", "curl")); err != nil || string(b) != bakeCurl {
		t.Fatalf("the bakes' curl: %v", err)
	}
	if other := strings.Join(m.bakeMounts("docker.io/library/rockylinux:9.3"), " "); strings.Fields(other)[1] == strings.Fields(mounts)[1] {
		t.Fatal("each image has its own package cache")
	}
}

// bakeCurl fetches a release file once and copies it for every later build;
// anything else goes to curl each time.
func TestBakeCurl(t *testing.T) {
	for _, tool := range []string{"bash", "sha256sum"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s here", tool)
		}
	}
	dir := t.TempDir()
	dl, bin, real, work := filepath.Join(dir, "dl"), filepath.Join(dir, "bin"), filepath.Join(dir, "real"), filepath.Join(dir, "work")
	for _, d := range []string{dl, bin, real, work} {
		os.MkdirAll(d, 0o755)
	}
	// The shim as a bake mounts it, with the test's folders.
	shim := strings.NewReplacer("/cc-dl/", dl+"/", "/cc-bake", bin).Replace(bakeCurl)
	os.WriteFile(filepath.Join(bin, "curl"), []byte(shim), 0o755)
	// The real curl: logs each call, and writes the URL as the file's content.
	os.WriteFile(filepath.Join(real, "curl"), []byte(`#!/bin/bash
echo "$*" >> "`+dir+`/calls"
out=- url=
while [ $# -gt 0 ]; do case "$1" in -o) out=$2; shift;; http*) url=$1;; esac; shift; done
if [ "$out" = - ]; then echo "file at $url"; else echo "file at $url" > "$out"; fi
`), 0o755)
	curl := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(filepath.Join(bin, "curl"), args...)
		cmd.Dir, cmd.Env = work, append(os.Environ(), "PATH="+bin+":"+real+":/usr/bin:/bin")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("curl %v: %v %s", args, err, out)
		}
		return string(out)
	}
	calls := func() int {
		b, _ := os.ReadFile(filepath.Join(dir, "calls"))
		return strings.Count(string(b), "\n")
	}
	const kubectl = "https://dl.k8s.io/release/v1.31.0/bin/linux/amd64/kubectl"
	curl("-fsSL", "-o", filepath.Join(work, "a"), kubectl)
	curl("-fsSLo", filepath.Join(work, "b"), kubectl)
	if calls() != 1 {
		t.Fatalf("a release file is fetched once: %d calls", calls())
	}
	for _, f := range []string{"a", "b"} {
		if b, _ := os.ReadFile(filepath.Join(work, f)); string(b) != "file at "+kubectl+"\n" {
			t.Fatalf("%s: %q", f, b)
		}
	}
	if out := curl("-fsSL", kubectl); out != "file at "+kubectl+"\n" {
		t.Fatalf("to stdout: %q", out)
	}
	const helm = "https://get.helm.sh/helm-v4.3.2-linux-amd64.tar.gz"
	curl("-fsSLO", helm)
	curl("-fsSLO", helm)
	if b, _ := os.ReadFile(filepath.Join(work, "helm-v4.3.2-linux-amd64.tar.gz")); calls() != 2 || string(b) != "file at "+helm+"\n" {
		t.Fatalf("-O: %d calls, %q", calls(), b)
	}
	// Not a release file, or not a plain download: curl every time.
	for _, args := range [][]string{
		{"-fsSL", "https://dl.k8s.io/release/stable.txt"},
		{"-fsSL", "https://10.0.0.1/tool"},
		{"-fsSL", "https://example.com/v1.2/tool?token=x"},
		{"-fsSL", "-H", "Accept: x", "https://example.com/v1.2/tool"},
	} {
		before := calls()
		curl(args...)
		curl(args...)
		if calls() != before+2 {
			t.Fatalf("%v goes to curl each time", args)
		}
	}
}

// The listed downloads are made once each, in the background, one at a
// time; the machine is ready once it has tried each, and says which it holds
// and which failed.
func TestLabPrefetch(t *testing.T) {
	dir := t.TempDir()
	// fakeLabPodman, with pulls failing only for the images in pullFail.
	fake := strings.Replace(fakeLabPodman, `if [ -f "$D/pullFail" ]; then cat "$D/pullFail"; exit 125; fi`,
		`if grep -qxF "$3" "$D/pullFail" 2>/dev/null; then echo "Error: initializing source docker://$3: no network"; exit 125; fi`, 1)
	os.WriteFile(filepath.Join(dir, "podman"), []byte(fake), 0o755)
	os.WriteFile(filepath.Join(dir, "platform"), []byte("/\n"), 0o644)
	m := &labManager{podman: filepath.Join(dir, "podman"), dir: filepath.Join(dir, "labs"), opened: true, openBuildNet: testBuildNet,
		vm: LabsVM{Image: "docker.io/library/ubuntu:24.04", Packages: []string{"systemd"}, Images: []string{"alpine:3.20"}}}
	if r := m.prefetchReport(); r.Ready {
		t.Fatal("ready before any list came")
	}
	ssh := proto.LabMachineSpec{Name: "web", Image: "ubuntu:24.04", Packages: []string{"openssh-server"}, Setup: "x", MemMB: 256}
	ssh2 := ssh
	ssh2.Name, ssh2.Setup = "web2", "y"
	list := []proto.LabMachineSpec{proto.LabDownloadSpec(ssh), proto.LabDownloadSpec(ssh2),
		{Name: "prefetch", Image: "edorax-labvm", VM: true}, {Name: "prefetch", Image: "rockylinux:9.3"}}
	os.WriteFile(filepath.Join(dir, "pullFail"), []byte("docker.io/library/rockylinux:9.3\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "images"), []byte("docker.io/library/ubuntu:24.04\n"), 0o644)
	wait := func() {
		t.Helper()
		for i := 0; ; i++ {
			m.mu.Lock()
			running := m.pre.running
			m.mu.Unlock()
			if !running {
				return
			}
			if i > 500 {
				t.Fatal("the downloads never finished")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	m.prefetch(context.Background(), list, nil)
	wait()
	r := m.prefetchReport()
	if !r.Ready || r.Total != 3 || len(r.Have) != 2 || len(r.Failed) != 1 || !strings.Contains(r.Failed[0].Error, "no network") {
		t.Fatalf("report: %+v", r)
	}
	if r.Have[0] != proto.LabDownloadKey(proto.LabDownloadSpec(ssh)) {
		t.Fatalf("held: %v", r.Have)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "calls"))
	calls := string(b)
	for _, want := range []string{"run --network ns:/run/netns/cclab-btest --dns 10.66.0.1 --http-proxy=false --name cc-labs-prefetch -v ", "commit -q cc-labs-prefetch localhost/cc-labs-bake:", "pull -q docker.io/library/alpine:3.20"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("no %q in the calls:\n%s", want, calls)
		}
	}
	if n := strings.Count(calls, "--http-proxy=false --name"); n != 2 {
		t.Fatalf("two bakes (the two web machines are one download, and the VM one): %d\n%s", n, calls)
	}
	// Listed again: nothing is made again, and the failed one waits.
	m.prefetch(context.Background(), list, nil)
	wait()
	if b, _ := os.ReadFile(filepath.Join(dir, "calls")); string(b) != calls {
		t.Fatalf("made again:\n%s", string(b)[len(calls):])
	}
	// The owner's local status says the same.
	if d := m.downloads(); !d.Ready || d.Have != 2 || d.Total != 3 || d.Failed != 1 {
		t.Fatalf("downloads: %+v", d)
	}
	// Stopped (the owner paused): nothing new starts.
	m2 := &labManager{podman: m.podman, dir: m.dir, opened: true, openBuildNet: testBuildNet}
	m2.prefetch(context.Background(), []proto.LabMachineSpec{{Name: "prefetch", Image: "debian:12"}}, func() bool { return false })
	m2.mu.Lock()
	for m2.pre.running {
		m2.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
		m2.mu.Lock()
	}
	m2.mu.Unlock()
	if r := m2.prefetchReport(); r.Ready || len(r.Have) != 0 {
		t.Fatalf("paused: %+v", r)
	}
}

// Short of disk room, the downloads stop, but the machine still takes
// sessions: the labs it lacks download at their first start, as before.
func TestLabPrefetchShortOfRoom(t *testing.T) {
	dir := t.TempDir()
	fake := strings.Replace(fakeLabPodman, "  commit)", "  info) echo \"$D\" ;;\n  commit)", 1)
	os.WriteFile(filepath.Join(dir, "podman"), []byte(fake), 0o755)
	defer func(mb int) { labPrefetchReserveMB = mb }(labPrefetchReserveMB)
	labPrefetchReserveMB = 1 << 40
	m := &labManager{podman: filepath.Join(dir, "podman"), dir: filepath.Join(dir, "labs"), opened: true, openBuildNet: testBuildNet}
	m.prefetch(context.Background(), []proto.LabMachineSpec{{Name: "prefetch", Image: "debian:12", Packages: []string{"curl"}}}, nil)
	for i := 0; ; i++ {
		m.mu.Lock()
		running := m.pre.running
		m.mu.Unlock()
		if !running {
			break
		}
		if i > 500 {
			t.Fatal("never stopped")
		}
		time.Sleep(10 * time.Millisecond)
	}
	r := m.prefetchReport()
	if !r.Ready || len(r.Have) != 0 || !strings.HasPrefix(r.Doing, "stopped: the disk with the labs' images has") {
		t.Fatalf("report: %+v", r)
	}
	if d := m.downloads(); d.Waiting == "" || d.Doing != "" {
		t.Fatalf("downloads: %+v", d)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "calls")); strings.Contains(string(b), "run ") || strings.Contains(string(b), "pull") {
		t.Fatalf("downloaded anyway:\n%s", b)
	}
}

// Short of room, the downloads look again only labPrefetchRoomCheck later,
// ask podman where its images are once, and report only a change: a report
// wakes the labs loop, so a report after each look kept an idle agent busy
// (2027-01-01: a whole CPU per agent, podman info back to back).
func TestLabPrefetchShortOfRoomLooksRarely(t *testing.T) {
	dir := t.TempDir()
	fake := strings.Replace(fakeLabPodman, "  commit)", "  info) echo \"$D\" ;;\n  commit)", 1)
	os.WriteFile(filepath.Join(dir, "podman"), []byte(fake), 0o755)
	os.WriteFile(filepath.Join(dir, "platform"), []byte("/\n"), 0o644)
	defer func(mb int) { labPrefetchReserveMB = mb }(labPrefetchReserveMB)
	labPrefetchReserveMB = 1 << 40
	var reports atomic.Int32
	m := &labManager{podman: filepath.Join(dir, "podman"), dir: filepath.Join(dir, "labs"), opened: true, openBuildNet: testBuildNet,
		notify: func() { reports.Add(1) }}
	list := []proto.LabMachineSpec{{Name: "prefetch", Image: "debian:12", Packages: []string{"curl"}}}
	pass := func() { // one pass of the labs loop, and the run it starts
		t.Helper()
		m.prefetch(context.Background(), list, nil)
		for i := 0; ; i++ {
			m.mu.Lock()
			running := m.pre.running
			m.mu.Unlock()
			if !running {
				return
			}
			if i > 500 {
				t.Fatal("never stopped")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	calls := func(what string) int {
		b, _ := os.ReadFile(filepath.Join(dir, "calls"))
		return strings.Count(string(b), what)
	}
	later := func() { // labPrefetchRoomCheck has passed
		m.mu.Lock()
		m.pre.shortAt = m.pre.shortAt.Add(-labPrefetchRoomCheck)
		m.mu.Unlock()
	}
	for range 10 {
		pass()
	}
	if n := calls("info --format"); n != 1 {
		t.Fatalf("podman info ran %d times in 10 passes, want 1", n)
	}
	if n := reports.Load(); n != 1 {
		t.Fatalf("%d reports, want 1 (the machine takes sessions)", n)
	}
	if r := m.prefetchReport(); !r.Ready || !strings.HasPrefix(r.Doing, "stopped: the disk with the labs' images has") {
		t.Fatalf("report: %+v", r)
	}

	// A minute later it looks again, without podman info, and has nothing new to say.
	later()
	m.mu.Lock()
	looked := m.pre.shortAt
	m.mu.Unlock()
	pass()
	m.mu.Lock()
	again := m.pre.shortAt
	m.mu.Unlock()
	if !again.After(looked) || calls("info --format") != 1 || reports.Load() != 1 {
		t.Fatalf("the look a minute later: looked again %v, podman info %d times, %d reports", again.After(looked), calls("info --format"), reports.Load())
	}

	// With room again, the next look downloads, and that is reported.
	labPrefetchReserveMB = 0
	later()
	pass()
	if r := m.prefetchReport(); strings.HasPrefix(r.Doing, "stopped:") || calls("pull") == 0 && calls("run ") == 0 {
		t.Fatalf("room again, but no download: %+v", r)
	}
	if reports.Load() < 2 {
		t.Fatalf("the download wasn't reported: %d reports", reports.Load())
	}
}

// An empty list (no lab run lately, or a control plane that sends none)
// leaves nothing to wait for.
func TestLabPrefetchNothingListed(t *testing.T) {
	m := &labManager{opened: true}
	m.prefetch(context.Background(), nil, nil)
	if r := m.prefetchReport(); !r.Ready || r.Total != 0 {
		t.Fatalf("report: %+v", r)
	}
}

// kwokctl's cluster binaries come down once for every build that makes a
// kwok cluster, and each image keeps them, also when its build deleted the
// cluster it warmed up with (as Edorax's builds do): its lab's setup makes a
// cluster from them with no network.
func TestBakeKwok(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash here")
	}
	m := &labManager{dir: t.TempDir()}
	if m.bakeKwok("apt-get install -y curl") != "" || (&labManager{}).bakeKwok("kwokctl create cluster") != "" {
		t.Fatal("only a build that runs kwokctl, with caches, gets the kwok cache")
	}
	dir := t.TempDir()
	dl := filepath.Join(dir, "dl")
	os.MkdirAll(dl, 0o755)
	script := strings.NewReplacer("/cc-dl/", dl+"/").Replace(m.bakeKwok("kwokctl create cluster --name warm"))
	// A fake kwokctl: fetches a binary into its cache unless it is there, and
	// links the cluster to it, as kwokctl does.
	const build = `kwokctl() {
  c=$HOME/.kwok/cache/https/dl.k8s.io/release/v1.33.0/bin/linux/arm64
  mkdir -p "$c" "$HOME/.kwok/clusters/warm/bin"
  [ -f "$c/kube-apiserver" ] || { echo apiserver > "$c/kube-apiserver"; echo fetched >> "$CALLS"; }
  ln -sf "$c/kube-apiserver" "$HOME/.kwok/clusters/warm/bin/kube-apiserver"
}
kwokctl create cluster --name warm
rm -rf "$HOME/.kwok/clusters/warm" # kwokctl delete cluster --name warm
`
	run := func(home string) {
		t.Helper()
		cmd := exec.Command("bash", "-c", script+build)
		cmd.Env = append(os.Environ(), "HOME="+home, "CALLS="+filepath.Join(dir, "calls"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	const bin = ".kwok/cache/https/dl.k8s.io/release/v1.33.0/bin/linux/arm64/kube-apiserver"
	run(filepath.Join(dir, "a"))
	if b, _ := os.ReadFile(filepath.Join(dl, "kwok", "https/dl.k8s.io/release/v1.33.0/bin/linux/arm64/kube-apiserver")); string(b) != "apiserver\n" {
		t.Fatalf("not shared: %q", b)
	}
	// Another version another build fetched: given to the next, and kept.
	other := filepath.Join(dl, "kwok", "https/dl.k8s.io/release/v1.30.0/bin/linux/arm64/kube-apiserver")
	os.MkdirAll(filepath.Dir(other), 0o755)
	os.WriteFile(other, []byte("old\n"), 0o755)
	run(filepath.Join(dir, "b"))
	if b, _ := os.ReadFile(filepath.Join(dir, "calls")); strings.Count(string(b), "fetched") != 1 {
		t.Fatalf("fetched again: %q", b)
	}
	if _, err := os.Stat(filepath.Join(dir, "b", bin)); err != nil {
		t.Fatal("the image has its cluster's binary")
	}
	if _, err := os.Stat(filepath.Join(dir, "b", ".kwok/cache/https/dl.k8s.io/release/v1.30.0/bin/linux/arm64/kube-apiserver")); err != nil {
		t.Fatal("the image keeps all it was given")
	}
	if !kwokBuild("kwokctl create cluster --name warm") || kwokBuild("curl -fsSLO https://example.com/v1.0/tool") {
		t.Fatal("only a build that runs kwokctl gets the new key")
	}
}

// testBuildNet is a bake's network for the tests: the bake's runs get its
// arguments, and it has nothing of its own to close (buildNet.close).
func testBuildNet(string) (*buildNet, error) {
	return &buildNet{ns: "cclab-btest", proxy: "http://127.0.0.1:9"}, nil
}
