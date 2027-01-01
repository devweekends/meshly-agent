package agent

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// Builds (builder machines only): an app's source turned into the image its
// machines run. Each build has a folder of its own, deleted afterwards, and a
// registry login that dies with it:
//
//  1. download the repository at the build's commit (a .tar.gz);
//  2. build it with its Dockerfile if it has one, otherwise with Railpack,
//     which works out the language and framework by itself (on BuildKit,
//     reached at -buildkit-host);
//  3. push the image to the control plane's registry with the build's token,
//     and report its digest: the control plane rolls it out.
//
// Every line a build prints goes to the control plane with the next sync.
//
// Builds for ARM: every app is built for x86, which every machine runs, and
// also for ARM when this machine can run ARM programs through QEMU (meshly join
// --builder registers it with the kernel). The two builds are pushed under
// tags of their own (b-1-amd64, b-1-arm64), then an index of both under the
// build's tag, and the index's digest is what the control plane rolls out:
// each machine pulls the build for its CPU, so Macs and ARM servers can run the
// app too. An ARM build that fails, or would run past armBuildTimeout, is left
// out, and the app runs on x86 machines only, as every build did before.

const (
	buildTimeout    = 15 * time.Minute // the x86 build: download, build, push
	armBuildTimeout = 20 * time.Minute // the ARM build too, which QEMU makes slower
	sourceMaxBytes  = 512 << 20
	buildLogKeep    = 2000 // unsent lines kept at most; older ones give way
)

// armEmulator is where Linux says whether it runs ARM programs through QEMU;
// hostArch is this machine's CPU type. Tests change both.
var (
	armEmulator = "/proc/sys/fs/binfmt_misc/qemu-aarch64"
	hostArch    = runtime.GOARCH
)

// buildPlatforms is what this machine builds every app for: x86, and ARM when
// it can run ARM programs.
func buildPlatforms() []string {
	out := []string{"linux/amd64"}
	if hostArch == "arm64" {
		return append(out, "linux/arm64")
	}
	if b, err := os.ReadFile(armEmulator); err == nil && strings.HasPrefix(string(b), "enabled") {
		out = append(out, "linux/arm64")
	}
	return out
}

// platformRef is image (host/repo:tag) with a tag of its own for one
// platform's build: host/repo:tag-arm64.
func platformRef(image, platform string) string {
	arch := platform[strings.LastIndex(platform, "/")+1:]
	if i := strings.LastIndex(image, ":"); i > strings.LastIndex(image, "/") {
		return image + "-" + arch
	}
	return image + ":" + arch
}

// builtFor is one platform's build, pushed.
type builtFor struct {
	platform, ref, digest string
}

// buildRun is one build this machine was given, and how it is going.
type buildRun struct {
	spec   proto.BuildSpec
	state  string
	digest string
	sizeMB int
	err    string
	lines  []proto.LogLine // not yet delivered
	lastAt int64
	cancel context.CancelFunc
}

var ansi = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)

// say adds a line to the build's log. Each line gets a later time than the
// one before, because the control plane drops lines no newer than its last.
func (a *Agent) say(b *buildRun, format string, args ...any) {
	text := strings.TrimRight(ansi.ReplaceAllString(fmt.Sprintf(format, args...), ""), "\r ")
	if len(text) > logLineBytes {
		text = strings.ToValidUTF8(text[:logLineBytes], "") + " …"
	}
	a.mu.Lock()
	at := max(time.Now().UnixNano(), b.lastAt+1)
	b.lastAt = at
	b.lines = append(b.lines, proto.LogLine{At: at, Text: text})
	if n := len(b.lines) - buildLogKeep; n > 0 {
		b.lines = b.lines[n:]
	}
	kick := time.Since(a.lastBuildKick) > 2*time.Second
	if kick {
		a.lastBuildKick = time.Now()
	}
	a.mu.Unlock()
	if kick {
		signal(a.kick) // the build log reaches the dashboard every couple of seconds
	}
}

// applyBuilds starts the builds the control plane gave that are new here, and
// stops the ones it took back (moved, or the app was deleted). Called with a.mu held.
func (a *Agent) applyBuilds(specs []proto.BuildSpec) {
	wanted := map[string]bool{}
	for _, sp := range specs {
		wanted[sp.ID] = true
		if a.builds[sp.ID] != nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), armBuildTimeout)
		b := &buildRun{spec: sp, state: proto.BuildBuilding, cancel: cancel}
		a.builds[sp.ID] = b
		go a.runBuild(ctx, b)
	}
	for id, b := range a.builds {
		if !wanted[id] {
			b.cancel()
			delete(a.builds, id)
		}
	}
}

// buildReports is how every build is going, with the lines not yet delivered;
// sent says how many lines of each the report holds.
func (a *Agent) buildReports() ([]proto.BuildReport, map[string]int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []proto.BuildReport
	sent := map[string]int{}
	for id, b := range a.builds {
		out = append(out, proto.BuildReport{ID: id, State: b.state, Digest: b.digest, SizeMB: b.sizeMB, Error: b.err,
			Lines: slices.Clone(b.lines)})
		sent[id] = len(b.lines)
	}
	slices.SortFunc(out, func(x, y proto.BuildReport) int { return strings.Compare(x.ID, y.ID) })
	return out, sent
}

// buildLinesDelivered drops the lines an answered sync carried.
func (a *Agent) buildLinesDelivered(sent map[string]int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, n := range sent {
		if b := a.builds[id]; b != nil {
			b.lines = b.lines[min(n, len(b.lines)):]
		}
	}
}

func (a *Agent) runBuild(ctx context.Context, b *buildRun) {
	defer b.cancel()
	t0 := time.Now()
	digest, size, err := a.build(ctx, b)
	if err != nil {
		a.say(b, "build failed after %s: %v", time.Since(t0).Round(time.Second), err)
	} else {
		a.say(b, "done in %s: %s, %d MB", time.Since(t0).Round(time.Second), digest, size)
	}
	a.mu.Lock()
	if err != nil {
		b.state, b.err = proto.BuildFailed, err.Error()
	} else {
		b.state, b.digest, b.sizeMB = proto.BuildDone, digest, size
	}
	a.mu.Unlock()
	log.Printf("build %s: %s", b.spec.ID, b.state)
	signal(a.kick)
}

func (a *Agent) build(ctx context.Context, b *buildRun) (string, int, error) {
	sp := b.spec
	x86, cancel := context.WithTimeout(ctx, buildTimeout)
	defer cancel()
	late := func(err error) error {
		if x86.Err() == context.DeadlineExceeded {
			return fmt.Errorf("the build took longer than %s", buildTimeout)
		}
		return err
	}
	dir := filepath.Join(a.cfg.StateDir, "builds", sp.ID)
	os.RemoveAll(dir)
	defer os.RemoveAll(dir)
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(src, 0o700); err != nil {
		return "", 0, err
	}
	a.say(b, "downloading the source at %s", short(sp.Commit))
	if err := a.fetchSource(x86, sp.Source, src); err != nil {
		return "", 0, late(fmt.Errorf("download the source: %v", err))
	}
	app := src
	if sp.Folder != "" {
		app = filepath.Join(src, filepath.Clean("/"+sp.Folder)) // stays inside the repository
		if st, err := os.Stat(app); err != nil || !st.IsDir() {
			return "", 0, fmt.Errorf("the repository has no folder %q", sp.Folder)
		}
	}
	host, _, _ := strings.Cut(sp.Image, "/")
	auth, err := writeRegistryAuth(filepath.Join(dir, "auth"), host, "build", sp.Token)
	if err != nil {
		return "", 0, err
	}
	platforms := buildPlatforms()
	var built []builtFor
	for _, platform := range platforms {
		ref, bctx := sp.Image, x86
		if len(platforms) > 1 {
			ref = platformRef(sp.Image, platform)
		}
		if platform != "linux/amd64" {
			// What is left of armBuildTimeout, less a minute for the index.
			deadline, ok := ctx.Deadline()
			if !ok {
				deadline = time.Now().Add(armBuildTimeout)
			}
			var stop context.CancelFunc
			bctx, stop = context.WithDeadline(ctx, deadline.Add(-time.Minute))
			defer stop()
			a.say(b, "building for ARM (%s) too, so the app can run on Macs and ARM servers: slower, as QEMU runs it", platform)
		} else if len(platforms) > 1 {
			a.say(b, "building for x86 (%s)", platform)
		}
		digest, err := a.buildOne(bctx, b, app, auth, dir, platform, ref, len(platforms) > 1)
		if err != nil {
			if platform == "linux/amd64" {
				return "", 0, late(err)
			}
			if bctx.Err() == context.DeadlineExceeded {
				err = fmt.Errorf("it would take longer than %s", armBuildTimeout)
			}
			a.say(b, "the ARM build did not work, so this app runs on x86 machines only: %v", err)
			continue
		}
		built = append(built, builtFor{platform, ref, digest})
	}
	out, _ := exec.Command(a.cfg.RuntimeBin, "image", "inspect", "-f", "{{.Size}}", built[0].ref).Output()
	size, _ := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	for _, p := range built {
		defer exec.Command(a.cfg.RuntimeBin, "rmi", "-f", p.ref).Run() // the registry keeps it; this disk need not
	}
	if len(built) == 1 {
		return built[0].digest, int(size / 1000000), nil
	}
	a.say(b, "pushing one image that holds the x86 and ARM builds")
	digest, err := pushIndex(ctx, sp, built)
	if err != nil {
		a.say(b, "could not join the two builds, so this app runs on x86 machines only: %v", err)
		return built[0].digest, int(size / 1000000), nil
	}
	return digest, int(size / 1000000), nil
}

// buildOne builds app for platform as ref, pushes it, and returns its digest.
// pin says to name the platform (when building for more than one).
func (a *Agent) buildOne(ctx context.Context, b *buildRun, app, auth, dir, platform, ref string, pin bool) (string, error) {
	sp := b.spec
	keys := slices.Sorted(maps.Keys(sp.Env))
	var err error
	if _, noDockerfile := os.Stat(filepath.Join(app, "Dockerfile")); noDockerfile == nil {
		a.say(b, "building with the repository's Dockerfile")
		args := []string{"build", "--pull", "-t", ref}
		if pin {
			args = append(args, "--platform", platform)
		}
		for _, k := range keys {
			args = append(args, "--build-arg", k+"="+sp.Env[k])
		}
		err = a.runLogged(ctx, b, nil, a.cfg.RuntimeBin, append(args, app)...)
	} else {
		a.say(b, "no Dockerfile: building with Railpack")
		args := []string{"build", app, "--name", ref, "--progress", "plain"}
		if pin {
			args = append(args, "--platform", platform)
		}
		for _, k := range keys {
			args = append(args, "--env", k+"="+sp.Env[k])
		}
		if sp.BuildCmd != "" {
			args = append(args, "--build-cmd", sp.BuildCmd)
		}
		if sp.StartCmd != "" {
			args = append(args, "--start-cmd", sp.StartCmd)
		}
		err = a.runLogged(ctx, b, []string{"BUILDKIT_HOST=" + a.cfg.BuildKitHost}, a.cfg.RailpackBin, args...)
	}
	if err != nil {
		return "", err
	}
	a.say(b, "pushing the image")
	digest, err := a.push(ctx, b, auth, ref, dir)
	if err != nil {
		exec.Command(a.cfg.RuntimeBin, "rmi", "-f", ref).Run()
		return "", fmt.Errorf("push the image: %v", err)
	}
	return digest, nil
}

// fetchSource unpacks a .tar.gz of the repository into dir, without its top folder.
func (a *Agent) fetchSource(ctx context.Context, url, dir string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered %d", url, resp.StatusCode)
	}
	body := &countingReader{r: io.LimitReader(resp.Body, sourceMaxBytes+1)}
	tar := exec.CommandContext(ctx, "tar", "-xz", "--strip-components=1", "--no-same-owner", "-C", dir)
	tar.Stdin = body
	out, err := tar.CombinedOutput()
	if body.n > sourceMaxBytes {
		return fmt.Errorf("the repository is larger than %d MB", sourceMaxBytes>>20)
	}
	if err != nil {
		return fmt.Errorf("unpack: %v %s", err, lastLines(string(out), 2))
	}
	return nil
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// push sends image to the registry with the login in auth, and returns the
// digest the registry now has it under.
func (a *Agent) push(ctx context.Context, b *buildRun, auth, image, dir string) (string, error) {
	bin := a.cfg.RuntimeBin
	host, _, _ := strings.Cut(image, "/")
	if isDocker(bin) {
		if err := a.runLogged(ctx, b, nil, bin, "--config", auth, "push", image); err != nil {
			return "", err
		}
		out, err := exec.Command(bin, "image", "inspect", "-f", "{{range .RepoDigests}}{{println .}}{{end}}", image).Output()
		if err != nil {
			return "", err
		}
		repo, _, _ := strings.Cut(image[strings.LastIndex(image, "/"):], ":")
		for _, l := range strings.Fields(string(out)) {
			if name, d, ok := strings.Cut(l, "@"); ok && strings.HasSuffix(name, repo) {
				return d, nil
			}
		}
		return "", errors.New("the registry gave no digest")
	}
	digestFile := filepath.Join(dir, "digest")
	args := []string{"push", "--authfile", filepath.Join(auth, "auth.json"), "--digestfile", digestFile}
	if insecureRegistry(host) {
		args = append(args, "--tls-verify=false")
	}
	if err := a.runLogged(ctx, b, nil, bin, append(args, image)...); err != nil {
		return "", err
	}
	d, err := os.ReadFile(digestFile)
	return strings.TrimSpace(string(d)), err
}

// runLogged runs a command, its output going line by line to the build's log.
// A failure says what its last lines said.
func (a *Agent) runLogged(ctx context.Context, b *buildRun, env []string, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), env...)
	cmd.WaitDelay = 10 * time.Second
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	done := make(chan struct{})
	var last []string
	go func() {
		defer close(done)
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			line := sc.Text()
			a.say(b, "%s", line)
			if t := strings.TrimSpace(ansi.ReplaceAllString(line, "")); t != "" {
				last = append(last[max(0, len(last)-2):], t)
			}
		}
		io.Copy(io.Discard, pr)
	}()
	err := cmd.Run()
	pw.Close()
	<-done
	if err != nil {
		if len(last) > 0 {
			return fmt.Errorf("%v: %s", err, strings.Join(last, " / "))
		}
		return err
	}
	return nil
}

// writeRegistryAuth writes a login for host into dir, as Docker (config.json)
// and Podman (auth.json) read it, readable by this user only.
func writeRegistryAuth(dir, host, user, pass string) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	b, _ := json.Marshal(map[string]any{"auths": map[string]any{host: map[string]string{
		"auth": base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))}}})
	for _, f := range []string{"config.json", "auth.json"} {
		if err := os.WriteFile(filepath.Join(dir, f), b, 0o600); err != nil {
			return "", err
		}
	}
	return dir, nil
}

// loginRegistry gives the container runtime this machine's login for the
// control plane's registry, where apps built from source are pulled from.
func (a *Agent) loginRegistry(host string) {
	p, ok := a.rt.(*Podman)
	if !ok {
		return
	}
	if host == "" {
		p.setRegistry("", false)
		return
	}
	dir, err := writeRegistryAuth(filepath.Join(a.cfg.StateDir, "registry"), host, "machine", a.id.Token)
	if err != nil {
		log.Printf("registry login: %v", err)
		return
	}
	p.setRegistry(dir, insecureRegistry(host))
}

func isDocker(bin string) bool { return filepath.Base(bin) == "docker" }

// insecureRegistry: a registry on this computer speaks plain HTTP (development).
func insecureRegistry(host string) bool {
	h := host
	if i := strings.LastIndex(h, ":"); i > 0 {
		h = h[:i]
	}
	return h == "localhost" || h == "127.0.0.1"
}

func short(commit string) string { return commit[:min(7, len(commit))] }
