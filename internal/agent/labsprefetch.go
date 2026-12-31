package agent

// The labs' downloads, made ahead (the control plane's pkg/proto
// labprefetch.go). A machine shared with labs builds every listed lab
// machine's image (its packages and build script: all a lab downloads, since
// its setup has no network) before it takes lab sessions, one at a time, the
// most used labs first. A session's first start then makes its disk and
// snapshot from images already here, in seconds, instead of downloading for
// minutes.
//
// The bakes share caches, so what several labs need comes down once:
//
//   - apt's package lists and packages (dnf's on a Rocky image): one
//     apt-get update serves every bake for six hours, and a package one lab
//     installed is there for the next. The lists and packages are kept
//     outside the bake's files, so the image comes out as before (the
//     image's own lists are left empty, as its install script left them).
//   - release files a build script fetches with curl, such as kubectl or
//     kwok: a URL with a version in it names one release's file, so curl
//     (bakeCurl) fetches it once and copies it for the next build.
//
//   - kwokctl's own downloads (the cluster's etcd and Kubernetes binaries) go
//     to a cache shared by the bakes whose build runs kwokctl (bakeKwok).
//
// Of Edorax's labs on 2026-12-14 (37 downloads for 183 machines), that is
// about 0.8 GB instead of 6 GB on one machine: ten Kubernetes builds fetched
// the same 220 MB of tools and made a kwok cluster from the same 260 MB of
// binaries, and 35 bakes fetched the same 22 MB of lists.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

const (
	// labPrefetchRetry is how soon a download that failed is tried again.
	labPrefetchRetry = 30 * time.Minute
	// labPrefetchName is the container a download is made in.
	labPrefetchName = "cc-labs-prefetch"
)

// labPrefetchReserveMB is the room downloads leave free on the disk where the
// container runtime keeps images (a variable for tests).
var labPrefetchReserveMB = 5120

// labPrefetchRoomCheck is how soon downloads that stopped short of disk room
// look again (a variable for tests). Without it the agent looked on each
// pass of the labs loop, and each look woke the loop and sent a report: on
// 2027-01-01 an idle agent short of room used a whole CPU that way.
var labPrefetchRoomCheck = time.Minute

// bakeMountPoints are where the caches are in a bake's container: empty
// folders in its files afterwards, removed from a lab's disk (bake).
var bakeMountPoints = []string{"cc-cache", "cc-dl", "cc-bake"}

// cacheDir is where the bakes' caches are (stateDir/labs/cache), "" without.
func (m *labManager) cacheDir() string {
	if m.dir == "" {
		return ""
	}
	return filepath.Join(m.dir, "cache")
}

// bakeMounts are a bake's caches: its image's package lists and packages
// (/cc-cache), the release files (/cc-dl), and bakeCurl (/cc-bake).
func (m *labManager) bakeMounts(image string) []string {
	dir := m.cacheDir()
	if dir == "" {
		return nil
	}
	sum := sha256.Sum256([]byte(image))
	img, dl, bin := filepath.Join(dir, "img-"+hex.EncodeToString(sum[:6])), filepath.Join(dir, "dl"), filepath.Join(dir, "bin")
	for _, d := range []string{img, dl, bin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			log.Printf("labs: the bakes' cache: %v", err)
			return nil
		}
	}
	curl := filepath.Join(bin, "curl")
	if b, err := os.ReadFile(curl); err != nil || string(b) != bakeCurl {
		if err := os.WriteFile(curl+".new", []byte(bakeCurl), 0o755); err != nil || os.Rename(curl+".new", curl) != nil {
			log.Printf("labs: the bakes' curl: %v", err)
			return nil
		}
	}
	return []string{"-v", img + ":/cc-cache:z", "-v", dl + ":/cc-dl:z", "-v", bin + ":/cc-bake:ro,z"}
}

// bakeScript is the install script a bake runs: installScript (whose text
// names the bake, bakedImage), fetching through this machine's caches when it
// has them.
func (m *labManager) bakeScript(packages []string) string {
	if m.cacheDir() == "" {
		return installScript(packages)
	}
	s := "export PATH=/cc-bake:$PATH\n" // bakeCurl
	if len(packages) == 0 {
		return s
	}
	p := strings.Join(packages, " ")
	return s + `set -e
if command -v apt-get >/dev/null 2>&1; then
  export DEBIAN_FRONTEND=noninteractive
  c=/cc-cache/apt
  mkdir -p $c/lists/partial $c/archives/partial
  apt() { apt-get -o Dir::State::Lists=$c/lists/ -o Dir::Cache::Archives=$c/archives/ -o APT::Sandbox::User=root "$@"; }
  if [ -z "$(find $c/updated -mmin -360 2>/dev/null)" ]; then apt update && touch $c/updated; fi
  apt install -y --no-install-recommends ` + p + ` || { apt update && touch $c/updated && apt install -y --no-install-recommends ` + p + `; }
  apt autoclean >/dev/null 2>&1 || true
  unset -f apt
elif command -v dnf >/dev/null 2>&1; then
  dnf install -y --setopt=cachedir=/cc-cache/dnf --setopt=keepcache=True ` + p + `
else
  echo "this image has neither apt-get nor dnf" >&2; exit 1
fi
if [ -x /usr/sbin/iptables-legacy ] && command -v update-alternatives >/dev/null 2>&1; then
  update-alternatives --set iptables /usr/sbin/iptables-legacy >/dev/null 2>&1 || true
  update-alternatives --set ip6tables /usr/sbin/ip6tables-legacy >/dev/null 2>&1 || true
fi
set +e
`
}

// bakeKwok goes between a bake's install script and its build when the build
// runs kwokctl: kwokctl's cache (~/.kwok/cache, where a cluster's binaries
// stay, linked from the cluster) starts with what other bakes fetched
// (/cc-dl/kwok). When the build ends, what it fetched is shared. The image
// keeps all it was given: a lab's setup makes its cluster with no network, from
// this cache, and Edorax's builds delete their warm-up cluster before they end,
// so no cluster is left to tell which files it used. A build that sets its own
// EXIT trap keeps all it was given and shares nothing.
func (m *labManager) bakeKwok(build string) string {
	if m.cacheDir() == "" || !strings.Contains(build, "kwokctl") {
		return ""
	}
	return bakeKwok
}

// bakeKwokKey goes into the keys of a build that runs kwokctl (its bake and
// its templates): images baked from 2026-12-31 kept only what a cluster of
// theirs still linked to when the build ended, none since the builds delete
// their cluster, so their labs' setups could not make a cluster offline. A new
// key bakes them again.
const bakeKwokKey = "\n# meshly: kwokctl's cache kept (2)\n"

func kwokBuild(build string) bool { return strings.Contains(build, "kwokctl") }

const bakeKwok = `cc_kwok=$HOME/.kwok/cache
mkdir -p /cc-dl/kwok "$cc_kwok"
cp -a /cc-dl/kwok/. "$cc_kwok/" && find "$cc_kwok" -name '*.part.*' -delete
cc_kwok_done() {
  set +e
  local c=$cc_kwok f
  (cd "$c" && find . -type f ! -name '*.tmp' ! -name '*.part.*') | while IFS= read -r f; do
    case "$f" in *[0-9].[0-9]*) ;; *) continue ;; esac
    [ -e "/cc-dl/kwok/$f" ] && continue
    mkdir -p "/cc-dl/kwok/${f%/*}" && cp -a "$c/$f" "/cc-dl/kwok/$f.part.$$" && mv -f "/cc-dl/kwok/$f.part.$$" "/cc-dl/kwok/$f"
  done
}
trap cc_kwok_done EXIT
`

// bakeCurl is curl in a bake: a plain download of a release file (a URL with
// a version number in its path and no query, fetched with the usual -f -s -S
// -L, -o FILE or -O) comes from the machine's cache, fetched into it the
// first time; anything else goes to curl as it is.
const bakeCurl = `#!/bin/bash
# Meshly lab bakes: release files fetched once for every lab on this machine.
real=
IFS=: read -ra dirs <<< "$PATH"
for d in "${dirs[@]}"; do
  [ "$d" != /cc-bake ] && [ -x "$d/curl" ] && { real=$d/curl; break; }
done
[ -n "$real" ] || { echo "curl: command not found" >&2; exit 127; }
args=("$@") url= out= remote=0 plain=1
while [ $# -gt 0 ]; do
  case "$1" in
    -o|--output) out=$2; shift ;;
    -O|--remote-name) remote=1 ;;
    --fail|--silent|--show-error|--location) ;;
    http://*|https://*) if [ -z "$url" ]; then url=$1; else plain=0; fi ;;
    -*) f=${1#-}
        if [[ $f =~ ^[fsSLO]+$ ]]; then [[ $f == *O* ]] && remote=1
        elif [[ $f =~ ^[fsSL]*o$ ]]; then out=$2; shift
        else plain=0; fi ;;
    *) plain=0 ;;
  esac
  shift
done
path=${url#*://}; path=/${path#*/}
if [ $plain = 0 ] || [ -z "$url" ] || [[ $url == *'?'* ]] || [ $remote = 1 -a -n "$out" ] ||
   ! [[ $path =~ /v?[0-9]+\.[0-9]+[^/]*/ || $path =~ [-_]v?[0-9]+\.[0-9]+\.[0-9]+ ]]; then
  exec "$real" "${args[@]}"
fi
f=/cc-dl/$(printf %s "$url" | sha256sum | cut -c1-40)
if [ ! -s "$f" ]; then
  "$real" -fsSL --retry 3 -o "$f.part.$$" "$url" || { rm -f "$f.part.$$"; exec "$real" "${args[@]}"; }
  mv -f "$f.part.$$" "$f"
fi
if [ $remote = 1 ]; then n=${url##*/}; cp "$f" "$n"
elif [ -n "$out" ] && [ "$out" != - ]; then cp "$f" "$out"
else cat "$f"; fi
`

// labPrefetchState is how far this machine is with the listed downloads.
type labPrefetchState struct {
	seen    bool                            // a list came from the control plane since the agent started
	list    map[string]proto.LabMachineSpec // by proto.LabDownloadKey
	order   []string                        // the list's keys, in its order
	have    map[string]bool                 // held: the bake (and a VM's images) are here
	failed  map[string]string               // why its last try failed
	tried   map[string]time.Time
	passed  bool      // each listed download has been tried once, or the disk is short: the machine takes sessions
	running bool      // a goroutine works through the list
	doing   string    // what it downloads now
	waiting string    // why it stopped short (the disk)
	shortAt time.Time // when it stopped short: it looks again labPrefetchRoomCheck later
	root    string    // where the container runtime keeps images (podmanRoom), once known
}

// prefetch keeps this machine's downloads in step with the control plane's
// list: missing ones are made in the background, one at a time, while on()
// (the owner shares the machine with labs and hasn't paused sharing).
func (m *labManager) prefetch(ctx context.Context, list []proto.LabMachineSpec, on func() bool) {
	if m == nil || m.problem() != "" {
		return
	}
	m.mu.Lock()
	p := &m.pre
	if p.have == nil {
		p.have, p.failed, p.tried = map[string]bool{}, map[string]string{}, map[string]time.Time{}
	}
	p.seen = true
	p.list, p.order = map[string]proto.LabMachineSpec{}, nil
	for _, s := range list {
		s = proto.LabDownloadSpec(s)
		k := proto.LabDownloadKey(s)
		if _, dup := p.list[k]; dup || s.Image == "" || strings.HasPrefix(s.Image, "file://") {
			continue
		}
		p.list[k], p.order = s, append(p.order, k)
	}
	var todo []string
	for _, k := range p.order {
		if !p.have[k] && time.Since(p.tried[k]) >= labPrefetchRetry {
			todo = append(todo, k)
		}
	}
	if len(todo) == 0 {
		p.passed = p.passed || p.allTried()
	}
	short := p.waiting != "" && time.Since(p.shortAt) < labPrefetchRoomCheck
	if p.running || len(todo) == 0 || !m.opened || short {
		m.mu.Unlock()
		return
	}
	p.running = true
	m.mu.Unlock()
	go m.prefetchRun(ctx, todo, on)
}

// summary is what the owner and the control plane see of the downloads
// (under mu): a run that changes it reports.
func (p *labPrefetchState) summary() string {
	have := 0
	for _, ok := range p.have {
		if ok {
			have++
		}
	}
	return fmt.Sprintf("%v %d %d %q", p.passed, have, len(p.failed), p.waiting)
}

// allTried: each listed download is held or has been tried (under mu).
func (p *labPrefetchState) allTried() bool {
	for _, k := range p.order {
		if !p.have[k] && p.tried[k].IsZero() {
			return false
		}
	}
	return true
}

func (m *labManager) prefetchRun(ctx context.Context, todo []string, on func() bool) {
	p := &m.pre
	start, made := time.Now(), 0
	m.mu.Lock()
	before := p.summary()
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		p.running, p.doing = false, ""
		p.passed = p.passed || p.allTried()
		after, n, have := p.summary(), len(p.order), 0
		for _, k := range p.order {
			if p.have[k] {
				have++
			}
		}
		m.mu.Unlock()
		if made > 0 {
			log.Printf("labs: %d of %d labs' downloads are here (%d made in %s)", have, n, made, time.Since(start).Round(time.Second))
		}
		// Only a change is reported: a report wakes the labs loop, which
		// would start another run at once.
		if after != before && m.notify != nil {
			m.notify()
		}
	}()
	for _, k := range todo {
		if ctx.Err() != nil || (on != nil && !on()) {
			return
		}
		why := m.diskWait()
		if why == "" {
			why = m.podmanRoom()
		}
		m.mu.Lock()
		s, listed := p.list[k]
		p.waiting = why
		if listed && why == "" {
			p.doing = describeDownload(s)
		}
		if why != "" {
			// Short of room: the machine takes sessions with what it holds,
			// and the rest download at their first start, as without this.
			p.passed, p.shortAt = true, time.Now()
		}
		m.mu.Unlock()
		if why != "" {
			return
		}
		if !listed {
			continue // no longer listed
		}
		if m.notify != nil {
			m.notify()
		}
		t0 := time.Now()
		err := m.prefetchOne(s)
		m.mu.Lock()
		p.tried[k] = time.Now()
		if err == nil {
			p.have[k] = true
			delete(p.failed, k)
		} else {
			p.failed[k] = err.Error()
		}
		m.mu.Unlock()
		switch {
		case err != nil:
			log.Printf("labs: downloading %s: %v (it tries again in %s)", describeDownload(s), err, labPrefetchRetry)
		case time.Since(t0) > 5*time.Second:
			made++
			log.Printf("labs: downloaded %s in %s", describeDownload(s), time.Since(t0).Round(time.Second))
		}
	}
}

// prefetchOne makes one listed lab machine's image here, as its first
// session would (bakeSource), with a VM's container images.
func (m *labManager) prefetchOne(spec proto.LabMachineSpec) error {
	machine := m.prepared(spec) // a VM's image and packages, as its disk is made
	m.bakeMu.Lock()
	defer m.bakeMu.Unlock()
	p := &bakePodman{m: m, name: labPrefetchName} // on the bake's network, as a session's bake (buildnet.go)
	defer p.close()
	p.run("rm", "-f", labPrefetchName)
	defer p.run("rm", "-f", labPrefetchName)
	src, _, err := m.bakeSource(p, machine)
	if err != nil {
		return err
	}
	if src == "" {
		return errors.New("its image could not be kept here")
	}
	if machine.VM {
		for _, image := range m.vm.Images { // Docker gets them before the lab's setup (preload)
			image = qualified(image)
			if _, err := m.podmanOut("image", "exists", image); err == nil {
				continue
			}
			if out, err := m.podmanOut("pull", "-q", image); err != nil {
				return fmt.Errorf("pulling %s: %s", image, lastLines(out, 2))
			}
		}
	}
	return nil
}

// describeDownload says what a download is, for the owner and the logs.
func describeDownload(s proto.LabMachineSpec) string {
	what := s.Image
	if s.VM {
		what = "the VM image for Docker and systemd labs"
	}
	switch n := len(s.Packages); {
	case n == 1 && s.Build != "":
		what += " with 1 package and a build"
	case n == 1:
		what += " with 1 package"
	case n > 1 && s.Build != "":
		what += fmt.Sprintf(" with %d packages and a build", n)
	case n > 1:
		what += fmt.Sprintf(" with %d packages", n)
	case s.Build != "":
		what += " with a build"
	}
	return what
}

// podmanRoom says why no more is downloaded when the disk under the
// container runtime's images is short of room ("" when there is room or it
// can't tell). It asks the runtime where its images are once: podman info
// runs a package lookup for each of its helpers.
func (m *labManager) podmanRoom() string {
	m.mu.Lock()
	root := m.pre.root
	m.mu.Unlock()
	if root == "" {
		out, err := m.podmanOut("info", "--format", "{{.Store.GraphRoot}}")
		if err != nil {
			return ""
		}
		if root = out[strings.LastIndex(out, "\n")+1:]; root == "" {
			return ""
		}
		m.mu.Lock()
		m.pre.root = root
		m.mu.Unlock()
	}
	var st syscall.Statfs_t
	if syscall.Statfs(root, &st) != nil {
		return ""
	}
	if free := int(st.Bavail * uint64(st.Bsize) >> 20); free < labPrefetchReserveMB {
		return fmt.Sprintf("the disk with the labs' images has %.1f GB free, and downloads leave %d GB free", float64(free)/1024, labPrefetchReserveMB>>10)
	}
	return ""
}

// prefetchReport is how far this machine is with the downloads, for the
// control plane (nil when this machine can't run labs).
func (m *labManager) prefetchReport() *proto.LabsPrefetchReport {
	if m == nil || m.problem() != "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	p := &m.pre
	r := &proto.LabsPrefetchReport{Ready: p.seen && p.passed, Total: len(p.order), Doing: p.doing}
	if p.waiting != "" {
		r.Doing = "stopped: " + p.waiting
	}
	for _, k := range p.order {
		switch {
		case p.have[k]:
			r.Have = append(r.Have, k)
		case p.failed[k] != "":
			r.Failed = append(r.Failed, proto.LabPrefetchFailure{Key: k, Image: describeDownload(p.list[k]), Error: p.failed[k]})
		}
	}
	return r
}

// labsDownloads is how far the labs' downloads are, as the owner sees it.
type labsDownloads struct {
	Ready   bool   `json:"ready"`
	Have    int    `json:"have"`
	Total   int    `json:"total"`
	Doing   string `json:"doing,omitempty"`
	Failed  int    `json:"failed,omitempty"`
	Waiting string `json:"waiting,omitempty"` // why it stopped short
}

func (m *labManager) downloads() *labsDownloads {
	r := m.prefetchReport()
	if r == nil {
		return nil
	}
	d := &labsDownloads{Ready: r.Ready, Have: len(r.Have), Total: r.Total, Doing: r.Doing, Failed: len(r.Failed)}
	if w, ok := strings.CutPrefix(r.Doing, "stopped: "); ok {
		d.Doing, d.Waiting = "", w
	}
	return d
}
