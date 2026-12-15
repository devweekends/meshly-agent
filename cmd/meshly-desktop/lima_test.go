package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type tarEntry struct {
	name, body string
	mode       int64
	kind       byte
	link       string
}

func makeTarGz(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		kind := e.kind
		if kind == 0 {
			kind = tar.TypeReg
		}
		h := &tar.Header{Name: e.name, Mode: e.mode, Typeflag: kind, Linkname: e.link, Size: int64(len(e.body))}
		if kind != tar.TypeReg {
			h.Size = 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if kind == tar.TypeReg {
			tw.Write([]byte(e.body))
		}
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

// A release laid out as Lima's: the app keeps limactl, share/lima and the
// license, and nothing else.
var limaLike = []tarEntry{
	{name: "./bin/", kind: tar.TypeDir, mode: 0o755},
	{name: "./bin/limactl", body: "#!/bin/sh\necho limactl version 9.9.9\n", mode: 0o755},
	{name: "./bin/lima", body: "lima", mode: 0o755},
	{name: "./libexec/lima/lima-driver-krunkit", body: "driver", mode: 0o755},
	{name: "./share/lima/lima-guestagent.Linux-aarch64.gz", body: "agent", mode: 0o644},
	{name: "./share/lima/templates/default.yaml", body: "t", mode: 0o644},
	{name: "./share/doc/lima/LICENSE", body: "Apache", mode: 0o644},
	{name: "./share/doc/lima/README.md", body: "readme", mode: 0o644},
	{name: "./share/doc/lima/templates", kind: tar.TypeSymlink, link: "../../lima/templates"},
	{name: "./share/man/man1/limactl.1", body: "man", mode: 0o644},
}

func TestUnpackLimaKeepsOnlyWhatTheAppUses(t *testing.T) {
	dest := t.TempDir()
	if err := unpackLima(bytes.NewReader(makeTarGz(t, limaLike)), dest); err != nil {
		t.Fatal(err)
	}
	var got []string
	filepath.Walk(dest, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			rel, _ := filepath.Rel(dest, p)
			got = append(got, filepath.ToSlash(rel))
		}
		return nil
	})
	want := "bin/limactl share/doc/lima/LICENSE share/lima/lima-guestagent.Linux-aarch64.gz share/lima/templates/default.yaml"
	if strings.Join(got, " ") != want {
		t.Fatalf("kept %v, want %s", got, want)
	}
	if runtime.GOOS != "windows" {
		info, _ := os.Stat(filepath.Join(dest, "bin", "limactl"))
		if info.Mode().Perm() != 0o755 {
			t.Fatalf("limactl's mode is %v, want 0755", info.Mode().Perm())
		}
		info, _ = os.Stat(filepath.Join(dest, "share", "lima", "templates", "default.yaml"))
		if info.Mode().Perm() != 0o644 {
			t.Fatalf("a template's mode is %v, want 0644", info.Mode().Perm())
		}
	}
}

func TestUnpackLimaWritesNothingOutsideItsFolder(t *testing.T) {
	root := t.TempDir()
	dest := filepath.Join(root, "lima")
	evil := append([]tarEntry{
		{name: "../share/lima/escaped", body: "x", mode: 0o644},
		{name: "/share/lima/absolute", body: "x", mode: 0o644},
		{name: "share/lima/../../../escaped2", body: "x", mode: 0o644},
		{name: "share/lima/link", kind: tar.TypeSymlink, link: "/etc/passwd"},
	}, limaLike...)
	if err := unpackLima(bytes.NewReader(makeTarGz(t, evil)), dest); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(root, "share"), filepath.Join(root, "escaped2"), filepath.Join(dest, "share", "lima", "link")} {
		if _, err := os.Lstat(p); err == nil {
			t.Fatalf("%s was written", p)
		}
	}
}

func TestUnpackLimaNeedsLimactl(t *testing.T) {
	err := unpackLima(bytes.NewReader(makeTarGz(t, limaLike[4:])), t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "bin/limactl") {
		t.Fatalf("got %v, want an error about bin/limactl", err)
	}
}

func TestFetchLimaChecksTheSHA256(t *testing.T) {
	archive := makeTarGz(t, limaLike)
	sum := sha256.Sum256(archive)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(archive) }))
	defer srv.Close()
	dir := filepath.Join(t.TempDir(), "lima", "9.9.9")

	// A wrong checksum installs nothing and leaves an earlier copy as it was.
	os.MkdirAll(filepath.Join(dir, "bin"), 0o755)
	os.WriteFile(filepath.Join(dir, "bin", "limactl"), []byte("old"), 0o755)
	err := fetchLima(context.Background(), srv.URL, strings.Repeat("0", 64), dir, nil)
	if err == nil || !strings.Contains(err.Error(), "nothing was installed") {
		t.Fatalf("got %v, want a checksum error", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "bin", "limactl")); string(b) != "old" {
		t.Fatalf("the earlier limactl changed to %q", b)
	}

	var last, total int64
	if err := fetchLima(context.Background(), srv.URL, hex.EncodeToString(sum[:]), dir, func(d, t int64) { last, total = d, t }); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "bin", "limactl")); !strings.Contains(string(b), "9.9.9") {
		t.Fatalf("limactl is %q, want the new one", b)
	}
	if last != int64(len(archive)) || total != int64(len(archive)) {
		t.Fatalf("progress ended at %d of %d, want %d of %d", last, total, len(archive), len(archive))
	}
	// Nothing is left beside it: the download went to a folder of its own.
	entries, _ := os.ReadDir(filepath.Dir(dir))
	if len(entries) != 1 {
		t.Fatalf("beside the Lima folder: %v", entries)
	}
}

func TestFetchLimaReportsAServerError(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	err := fetchLima(context.Background(), srv.URL, limaSHA256, filepath.Join(t.TempDir(), "lima"), nil)
	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("got %v, want the server's 404", err)
	}
}

// With LIMA_TARBALL set to Lima's real release (lima-2.3.1-Darwin-arm64.tar.gz),
// on a Mac: the pinned checksum is that file's, and the limactl it unpacks runs.
func TestRealLimaRelease(t *testing.T) {
	file := os.Getenv("LIMA_TARBALL")
	if file == "" || runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		t.Skip("set LIMA_TARBALL to Lima's release for Macs to run this on one")
	}
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != limaSHA256 {
		t.Fatalf("%s is not the release limaSHA256 names", file)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(b) }))
	defer srv.Close()
	dir := filepath.Join(t.TempDir(), "Application Support", "lima", limaVersion) // a space, as on a Mac
	if err := fetchLima(context.Background(), srv.URL, limaSHA256, dir, nil); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(filepath.Join(dir, "bin", "limactl"), "--version").Output()
	if err != nil || !strings.Contains(string(out), "limactl version "+limaVersion) {
		t.Fatalf("limactl --version: %q, %v", out, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "share", "lima", "lima-guestagent.Linux-aarch64.gz")); err != nil {
		t.Fatal("the Linux guest agent is missing:", err)
	}
}
