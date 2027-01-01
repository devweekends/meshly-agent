package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// armRig is a builder that runs ARM programs, with fake docker and railpack
// and a registry that serves the two pushed builds and takes the index.
type armRig struct {
	a          *Agent
	sp         proto.BuildSpec
	calls      string // file docker and railpack log to
	amd64, arm string // the pushed builds' manifests
	armImage   string // the ARM image's manifest digest inside its index
	mu         sync.Mutex
	put        []byte // the index the build put
	putType    string
}

func newARMRig(t *testing.T, files map[string]string) *armRig {
	t.Helper()
	r := &armRig{}
	// x86: a Docker manifest. ARM: an index BuildKit made, with an attestation.
	r.amd64 = `{"schemaVersion":2,"mediaType":"` + mediaDockerManifest + `","config":{"mediaType":"application/vnd.docker.container.image.v1+json","digest":"sha256:` + strings.Repeat("c", 64) + `","size":1}}`
	r.armImage = "sha256:" + strings.Repeat("d", 64)
	r.arm = `{"schemaVersion":2,"mediaType":"` + mediaOCIIndex + `","manifests":[` +
		`{"mediaType":"` + mediaOCIManifest + `","digest":"` + r.armImage + `","size":480,"platform":{"architecture":"arm64","os":"linux"}},` +
		`{"mediaType":"` + mediaOCIManifest + `","digest":"sha256:` + strings.Repeat("e", 64) + `","size":566,"platform":{"architecture":"unknown","os":"unknown"}}]}`
	manifests := map[string]string{sha256Digest([]byte(r.amd64)): r.amd64, sha256Digest([]byte(r.arm)): r.arm}
	tarball := repoTarball(t, files)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		switch {
		case strings.Contains(q.URL.Path, "/tar.gz/"):
			w.Write(tarball)
			return
		case q.URL.Path == "/v2/apps/w-1/manifests/b-1" && q.Method == http.MethodPut:
			if u, p, _ := q.BasicAuth(); u != "build" || p != "tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			body, _ := io.ReadAll(q.Body)
			r.mu.Lock()
			r.put, r.putType = body, q.Header.Get("Content-Type")
			r.mu.Unlock()
			w.Header().Set("Docker-Content-Digest", sha256Digest(body))
			w.WriteHeader(http.StatusCreated)
			return
		case strings.HasPrefix(q.URL.Path, "/v2/apps/w-1/manifests/sha256:") && q.Method == http.MethodGet:
			if u, p, _ := q.BasicAuth(); u != "build" || p != "tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if m, ok := manifests[strings.TrimPrefix(q.URL.Path, "/v2/apps/w-1/manifests/")]; ok {
				w.Write([]byte(m))
				return
			}
		}
		http.NotFound(w, q)
	}))
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")

	dir := t.TempDir()
	r.calls = filepath.Join(dir, "calls.log")
	t.Setenv("CALLS", r.calls)
	docker := filepath.Join(dir, "docker")
	os.WriteFile(docker, []byte(`#!/bin/sh
echo "docker $*" >> "$CALLS"
case "$*" in
  *"--platform linux/arm64"*) if [ -n "$ARM_FAILS" ]; then echo "exec format error"; exit 1; fi ;;
esac
case "$*" in
  *"{{.Size}}"*) echo 154000000 ;;
  *"image inspect"*b-1-amd64) echo "`+host+`/apps/w-1@`+sha256Digest([]byte(r.amd64))+`" ;;
  *"image inspect"*b-1-arm64) echo "`+host+`/apps/w-1@`+sha256Digest([]byte(r.arm))+`" ;;
  build*) echo "#2 DONE 0.1s" ;;
esac
`), 0o755)
	railpack := filepath.Join(dir, "railpack")
	os.WriteFile(railpack, []byte(`#!/bin/sh
echo "railpack $*" >> "$CALLS"
case "$*" in
  *"--platform linux/arm64"*) if [ -n "$ARM_FAILS" ]; then echo "exec format error"; exit 1; fi ;;
esac
echo "Successfully built image"
`), 0o755)

	emu := filepath.Join(dir, "qemu-aarch64")
	os.WriteFile(emu, []byte("enabled\ninterpreter /usr/bin/qemu-aarch64\nflags: POCF\n"), 0o644)
	arch, old := hostArch, armEmulator
	hostArch, armEmulator = "amd64", emu
	t.Cleanup(func() { hostArch, armEmulator = arch, old })

	r.a = New(Config{StateDir: t.TempDir(), RuntimeBin: docker, RailpackBin: railpack, BuildKitHost: "docker-container://buildkit"})
	r.sp = proto.BuildSpec{ID: "b-1", Source: srv.URL + "/alice/shop/tar.gz/1111", Image: host + "/apps/w-1:b-1", Token: "tok"}
	return r
}

func (r *armRig) build(t *testing.T) (*buildRun, string, string) {
	t.Helper()
	b := &buildRun{spec: r.sp}
	digest, size, err := r.a.build(context.Background(), b)
	if err != nil || size != 154 {
		t.Fatalf("the build: %v, %d MB", err, size)
	}
	calls, _ := os.ReadFile(r.calls)
	return b, digest, string(calls)
}

// A builder that runs ARM programs builds for x86 and ARM, pushes both, and
// reports one index of the two.
func TestBuildForARMToo(t *testing.T) {
	for _, files := range []map[string]string{{"Dockerfile": "FROM scratch\n"}, {"package.json": "{}"}} {
		r := newARMRig(t, files)
		_, digest, calls := r.build(t)
		for _, want := range []string{"-t " + r.sp.Image + "-amd64", "--platform linux/amd64", "--platform linux/arm64",
			" push " + r.sp.Image + "-amd64", " push " + r.sp.Image + "-arm64",
			"rmi -f " + r.sp.Image + "-amd64", "rmi -f " + r.sp.Image + "-arm64"} {
			if _, railpack := files["package.json"]; railpack && strings.HasPrefix(want, "-t ") {
				want = "--name " + r.sp.Image + "-amd64"
			}
			if !strings.Contains(calls, want) {
				t.Errorf("no %q in:\n%s", want, calls)
			}
		}
		if r.put == nil || digest != sha256Digest(r.put) {
			t.Fatalf("reported %s for the index %s", digest, r.put)
		}
		var idx indexDoc
		if err := json.Unmarshal(r.put, &idx); err != nil {
			t.Fatal(err)
		}
		// The ARM entry is an OCI manifest, so the index is an OCI one.
		if idx.MediaType != mediaOCIIndex || r.putType != mediaOCIIndex || len(idx.Manifests) != 2 {
			t.Fatalf("the index (%s): %s", r.putType, r.put)
		}
		x86, arm := idx.Manifests[0], idx.Manifests[1]
		if x86.Digest != sha256Digest([]byte(r.amd64)) || x86.MediaType != mediaDockerManifest || x86.Size != int64(len(r.amd64)) ||
			x86.Platform == nil || *x86.Platform != (platform{OS: "linux", Architecture: "amd64"}) {
			t.Errorf("the x86 entry: %+v", x86)
		}
		if arm.Digest != r.armImage || arm.Size != 480 || arm.Platform == nil ||
			*arm.Platform != (platform{OS: "linux", Architecture: "arm64", Variant: "v8"}) {
			t.Errorf("the ARM entry: %+v", arm)
		}
	}
}

// An ARM build that fails leaves the app with its x86 build, as before.
func TestARMBuildFailureKeepsTheX86Build(t *testing.T) {
	t.Setenv("ARM_FAILS", "1")
	r := newARMRig(t, map[string]string{"package.json": "{}"})
	b, digest, _ := r.build(t)
	if digest != sha256Digest([]byte(r.amd64)) || r.put != nil {
		t.Fatalf("reported %s, index %s: want the x86 build alone", digest, r.put)
	}
	var text []string
	for _, l := range b.lines {
		text = append(text, l.Text)
	}
	if log := strings.Join(text, "\n"); !strings.Contains(log, "x86 machines only") || !strings.Contains(log, "exec format error") {
		t.Errorf("the log does not say why: %s", log)
	}
}

func TestPlatformRef(t *testing.T) {
	for in, want := range map[string]string{
		"registry.test/apps/w-1:b-1":  "registry.test/apps/w-1:b-1-arm64",
		"127.0.0.1:5000/apps/w-1:b-1": "127.0.0.1:5000/apps/w-1:b-1-arm64",
		"127.0.0.1:5000/apps/w-1":     "127.0.0.1:5000/apps/w-1:arm64",
	} {
		if got := platformRef(in, "linux/arm64"); got != want {
			t.Errorf("platformRef(%s) = %s, want %s", in, got, want)
		}
	}
}
