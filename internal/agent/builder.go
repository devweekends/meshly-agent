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
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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

const (
	buildTimeout   = 15 * time.Minute
	sourceMaxBytes = 512 << 20
	buildLogKeep   = 2000 // unsent lines kept at most; older ones give way
)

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
		ctx, cancel := context.WithTimeout(context.Background(), buildTimeout)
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
	if ctx.Err() == context.DeadlineExceeded {
		err = fmt.Errorf("the build took longer than %s", buildTimeout)
	}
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
	dir := filepath.Join(a.cfg.StateDir, "builds", sp.ID)
	os.RemoveAll(dir)
	defer os.RemoveAll(dir)
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(src, 0o700); err != nil {
		return "", 0, err
	}
	a.say(b, "downloading the source at %s", short(sp.Commit))
	if err := a.fetchSource(ctx, sp.Source, src); err != nil {
		return "", 0, fmt.Errorf("download the source: %v", err)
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
	bin := a.cfg.RuntimeBin
	keys := slices.Sorted(func(yield func(string) bool) {
		for k := range sp.Env {
			if !yield(k) {
				return
			}
		}
	})
	_, noDockerfile := os.Stat(filepath.Join(app, "Dockerfile"))
	if noDockerfile == nil {
		a.say(b, "building with the repository's Dockerfile")
		args := []string{"build", "--pull", "-t", sp.Image}
		for _, k := range keys {
			args = append(args, "--build-arg", k+"="+sp.Env[k])
		}
		err = a.runLogged(ctx, b, nil, bin, append(args, app)...)
	} else {
		a.say(b, "no Dockerfile: building with Railpack")
		args := []string{"build", app, "--name", sp.Image, "--progress", "plain"}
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
		return "", 0, err
	}
	defer exec.Command(bin, "rmi", "-f", sp.Image).Run() // the registry keeps it; this disk need not
	a.say(b, "pushing the image")
	digest, err := a.push(ctx, b, auth, sp.Image, dir)
	if err != nil {
		return "", 0, fmt.Errorf("push the image: %v", err)
	}
	out, _ := exec.Command(bin, "image", "inspect", "-f", "{{.Size}}", sp.Image).Output()
	size, _ := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	return digest, int(size / 1000000), nil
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
