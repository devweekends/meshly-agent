package agent

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// repoTarball is a repository as GitHub's codeload sends it: a .tar.gz with
// one top folder.
func repoTarball(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	tw.WriteHeader(&tar.Header{Name: "shop-1111/", Typeflag: tar.TypeDir, Mode: 0o755})
	for name, body := range files {
		tw.WriteHeader(&tar.Header{Name: "shop-1111/" + name, Mode: 0o644, Size: int64(len(body))})
		tw.Write([]byte(body))
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

// fakeTools are stand-ins for docker and railpack that log how they were run.
func fakeTools(t *testing.T) (docker, railpack, logFile string) {
	t.Helper()
	dir := t.TempDir()
	logFile = filepath.Join(dir, "calls.log")
	t.Setenv("CALLS", logFile)
	docker = filepath.Join(dir, "docker")
	os.WriteFile(docker, []byte(`#!/bin/sh
echo "docker $*" >> "$CALLS"
case "$*" in
  *"{{.Size}}"*) echo 154000000 ;;
  *"image inspect"*) echo "registry.test/apps/w-1@sha256:`+strings.Repeat("a", 64)+`" ;;
  build*) echo "#1 [internal] load build definition"; echo "#2 DONE 0.1s" ;;
esac
`), 0o755)
	railpack = filepath.Join(dir, "railpack")
	os.WriteFile(railpack, []byte(`#!/bin/sh
echo "railpack $* BUILDKIT_HOST=$BUILDKIT_HOST" >> "$CALLS"
echo "  ↳ Detected Node"
if [ -n "$FAIL" ]; then echo "No start command was found"; exit 1; fi
echo "Successfully built image"
`), 0o755)
	return docker, railpack, logFile
}

// x86Only makes this machine an x86 one that can't run ARM programs.
func x86Only(t *testing.T) {
	t.Helper()
	arch, emu := hostArch, armEmulator
	hostArch, armEmulator = "amd64", filepath.Join(t.TempDir(), "qemu-aarch64")
	t.Cleanup(func() { hostArch, armEmulator = arch, emu })
}

func runFakeBuild(t *testing.T, files map[string]string, sp proto.BuildSpec) (*buildRun, string, error) {
	t.Helper()
	tarball := repoTarball(t, files)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(tarball) }))
	defer srv.Close()
	docker, railpack, logFile := fakeTools(t)
	x86Only(t)
	a := New(Config{StateDir: t.TempDir(), RuntimeBin: docker, RailpackBin: railpack, BuildKitHost: "docker-container://buildkit"})
	sp.Source, sp.Image, sp.Token = srv.URL+"/alice/shop/tar.gz/1111", "registry.test/apps/w-1:b-1", "tok"
	if sp.ID == "" {
		sp.ID = "b-1"
	}
	b := &buildRun{spec: sp}
	digest, size, err := a.build(context.Background(), b)
	if err == nil && (digest != "sha256:"+strings.Repeat("a", 64) || size != 154) {
		t.Fatalf("digest %s, size %d", digest, size)
	}
	calls, _ := os.ReadFile(logFile)
	if _, err := os.Stat(filepath.Join(a.cfg.StateDir, "builds", sp.ID)); !os.IsNotExist(err) {
		t.Fatal("the build's folder was left behind")
	}
	return b, string(calls), err
}

func TestBuildWithDockerfile(t *testing.T) {
	b, calls, err := runFakeBuild(t, map[string]string{"Dockerfile": "FROM scratch\n"}, proto.BuildSpec{Env: map[string]string{"NEXT_PUBLIC_API": "x"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"docker build --pull -t registry.test/apps/w-1:b-1 --build-arg NEXT_PUBLIC_API=x ",
		"push registry.test/apps/w-1:b-1", "docker rmi -f registry.test/apps/w-1:b-1"} {
		if !strings.Contains(calls, want) {
			t.Errorf("no %q in:\n%s", want, calls)
		}
	}
	if strings.Contains(calls, "railpack") {
		t.Error("Railpack ran for a repository with a Dockerfile")
	}
	var text []string
	for _, l := range b.lines {
		text = append(text, l.Text)
	}
	if log := strings.Join(text, "\n"); !strings.Contains(log, "load build definition") || !strings.Contains(log, "Dockerfile") {
		t.Errorf("the build log: %s", log)
	}
	for i := 1; i < len(b.lines); i++ {
		if b.lines[i].At <= b.lines[i-1].At {
			t.Fatal("log lines must have rising times, or the control plane drops some")
		}
	}
}

func TestBuildWithRailpack(t *testing.T) {
	_, calls, err := runFakeBuild(t, map[string]string{"package.json": "{}", "src/index.js": ""}, proto.BuildSpec{StartCmd: "node src/index.js"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(calls, "railpack build ") || !strings.Contains(calls, "--name registry.test/apps/w-1:b-1 --progress plain --start-cmd node src/index.js BUILDKIT_HOST=docker-container://buildkit") {
		t.Fatalf("railpack was not run as expected:\n%s", calls)
	}
	if !strings.Contains(calls, "docker --config ") || !strings.Contains(calls, " push registry.test/apps/w-1:b-1") {
		t.Fatalf("the push did not use the build's login:\n%s", calls)
	}
}

func TestBuildFails(t *testing.T) {
	t.Setenv("FAIL", "1")
	_, calls, err := runFakeBuild(t, map[string]string{"package.json": "{}"}, proto.BuildSpec{})
	if err == nil || !strings.Contains(err.Error(), "No start command was found") {
		t.Fatalf("a failing build says why: %v", err)
	}
	if strings.Contains(calls, "push") {
		t.Fatal("a failed build was pushed")
	}
	if _, _, err := runFakeBuild(t, map[string]string{"package.json": "{}"}, proto.BuildSpec{ID: "b-2", Folder: "apps/web"}); err == nil ||
		!strings.Contains(err.Error(), "no folder") {
		t.Fatalf("a missing folder: %v", err)
	}
}

func TestRegistryAuthFile(t *testing.T) {
	dir, err := writeRegistryAuth(filepath.Join(t.TempDir(), "auth"), "registry.test", "machine", "secret")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"config.json", "auth.json"} {
		b, _ := os.ReadFile(filepath.Join(dir, f))
		if !strings.Contains(string(b), base64.StdEncoding.EncodeToString([]byte("machine:secret"))) || !strings.Contains(string(b), `"registry.test"`) {
			t.Errorf("%s: %s", f, b)
		}
		if st, _ := os.Stat(filepath.Join(dir, f)); st.Mode().Perm() != 0o600 {
			t.Errorf("%s is readable by others: %v", f, st.Mode())
		}
	}
	if !insecureRegistry("127.0.0.1:9080") || !insecureRegistry("localhost") || insecureRegistry("registry.meshlycloud.com") {
		t.Error("only a registry on this computer speaks plain HTTP")
	}
}

// Lines leave a build's log only once a sync that carried them was answered.
func TestBuildReportsDeliverLines(t *testing.T) {
	a := New(Config{StateDir: t.TempDir()})
	b := &buildRun{spec: proto.BuildSpec{ID: "b-1"}, state: proto.BuildBuilding}
	a.builds["b-1"] = b
	a.say(b, "one")
	a.say(b, "two")
	reps, sent := a.buildReports()
	a.say(b, "three") // while the sync is out
	if len(reps) != 1 || len(reps[0].Lines) != 2 {
		t.Fatalf("report: %+v", reps)
	}
	a.buildLinesDelivered(sent)
	if len(b.lines) != 1 || b.lines[0].Text != "three" {
		t.Fatalf("after delivery: %+v", b.lines)
	}
}
