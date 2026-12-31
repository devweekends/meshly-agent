package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// A Dockerfile's build context: the Dockerfile and its files, in their
// folders; a path that leaves the context is refused.
func TestBuildContextHoldsTheDockerfileAndItsFiles(t *testing.T) {
	dir := t.TempDir()
	m := proto.LabMachineSpec{Dockerfile: "FROM python:3.12-slim\nCOPY app /app\n", Files: map[string]string{"app/main.py": "print('hi')\n", "requirements.txt": "flask\n"}}
	if err := writeBuildContext(dir, m); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"Dockerfile": m.Dockerfile, "app/main.py": "print('hi')\n", "requirements.txt": "flask\n"} {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(b) != want {
			t.Errorf("%s: %q %v", name, b, err)
		}
	}
	for _, bad := range []string{"../out", "/etc/passwd", "a/../../out", "Dockerfile", "", "."} {
		if err := writeBuildContext(t.TempDir(), proto.LabMachineSpec{Dockerfile: "FROM x:1\n", Files: map[string]string{bad: "x"}}); err == nil {
			t.Errorf("%q: let in", bad)
		}
	}
}

// The image a Dockerfile is kept as is named by it and its files alone.
func TestDockerfileImageIsNamedByItsContent(t *testing.T) {
	a := proto.LabMachineSpec{Dockerfile: "FROM node:22-slim\n", Files: map[string]string{"a": "1", "b": "2"}, MemMB: 512}
	b := a
	b.MemMB, b.Files = 2048, map[string]string{"b": "2", "a": "1"}
	if dockerfileImage(a) != dockerfileImage(b) {
		t.Error("another size, or the files in another order, named another image")
	}
	c := a
	c.Files = map[string]string{"a": "1", "b": "3"}
	if dockerfileImage(a) == dockerfileImage(c) || !strings.HasPrefix(dockerfileImage(a), "localhost/cc-labs-dockerfile:") {
		t.Errorf("%s, %s", dockerfileImage(a), dockerfileImage(c))
	}
}

// A template's key changes with its Dockerfile and files; one without a
// Dockerfile keeps the key it had (no "dockerfile" part).
func TestTemplateKeyCountsTheDockerfile(t *testing.T) {
	m := &labManager{key: "tools"}
	plain := proto.LabMachineSpec{Name: "sandbox", Image: "docker.io/library/python:3.12-slim", MemMB: 512, CPUs: 1}
	df := plain
	df.Dockerfile = "FROM python:3.12-slim\nRUN pip install flask\n"
	df2 := df
	df2.Files = map[string]string{"app.py": "x"}
	keys := map[string]bool{m.templateKey("snap", plain): true, m.templateKey("snap", df): true, m.templateKey("snap", df2): true}
	if len(keys) != 3 {
		t.Errorf("keys: %v", keys)
	}
	withFiles := plain
	withFiles.Files = map[string]string{"x": "y"} // never sent without a Dockerfile
	if m.templateKey("snap", plain) != m.templateKey("snap", withFiles) {
		t.Error("a template without a Dockerfile counted files")
	}
}

// An image's ENV goes into its disk, one a line, as the guest agent reads it.
func TestImageEnvIsWrittenDown(t *testing.T) {
	mnt := t.TempDir()
	if err := writeEnvLines(mnt, `["PATH=/opt/venv/bin:/usr/bin","LANG=C.UTF-8","EMPTY=","noequals","BAD=a\nb"]`); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(mnt, imageEnvFile))
	if err != nil || string(b) != "PATH=/opt/venv/bin:/usr/bin\nLANG=C.UTF-8\nEMPTY=\n" {
		t.Errorf("image.env: %q %v", b, err)
	}
	for _, none := range []string{`[]`, `null`, `not json`} {
		mnt := t.TempDir()
		if err := writeEnvLines(mnt, none); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(mnt, imageEnvFile)); err == nil {
			t.Errorf("%s: wrote a file", none)
		}
	}
}

// A build's output is kept to its end, from a whole line, for its report.
func TestBuildLogKeepsTheEnd(t *testing.T) {
	m := &labManager{}
	spec := proto.LabMachineSpec{Dockerfile: "FROM alpine:3.20\n"}
	var b strings.Builder
	for i := 0; b.Len() < 3*proto.LabBuildLogMax; i++ {
		b.WriteString("STEP line of the build output, number ")
		b.WriteString(strings.Repeat("x", i%7))
		b.WriteString("\n")
	}
	b.WriteString("the last line\n")
	m.keepBuildLog(dockerfileImage(spec), b.String())
	got := m.buildLog(spec)
	if len(got) > proto.LabBuildLogMax || !strings.HasSuffix(got, "the last line\n") || !strings.HasPrefix(got, "STEP") {
		t.Errorf("kept %d bytes: %q ... %q", len(got), got[:40], got[len(got)-20:])
	}
	if m.buildLog(proto.LabMachineSpec{Image: "x:1"}) != "" {
		t.Error("a template without a Dockerfile has a build log")
	}
}
