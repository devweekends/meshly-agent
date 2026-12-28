package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// meshly update's pieces: the platform's address from the agent's env file,
// a program's version line, and the swap that keeps the old file.
func TestUpdatePieces(t *testing.T) {
	dir := t.TempDir()
	env := filepath.Join(dir, "agent.env")
	os.WriteFile(env, []byte("CP=https://meshlycloud.com\nPIKO_URL=https://tunnel.meshlycloud.com\nKEY=secret\n"), 0o600)
	if v := envValue(env, "CP"); v != "https://meshlycloud.com" {
		t.Fatalf("CP: %q", v)
	}
	if v := envValue(env, "NAME"); v != "" {
		t.Fatalf("a missing key: %q", v)
	}
	if v := envValue(filepath.Join(dir, "none"), "CP"); v != "" {
		t.Fatalf("no file: %q", v)
	}

	if runtime.GOOS != "windows" {
		prog := filepath.Join(dir, "prog")
		os.WriteFile(prog, []byte("#!/bin/sh\n[ \"$1\" = -version ] && { echo v0.1.1; echo more; exit 0; }\necho 'flag provided but not defined' >&2; exit 2\n"), 0o755)
		if v := binVersion(prog, "-version"); v != "v0.1.1" {
			t.Fatalf("a program that knows -version: %q", v)
		}
		if v := binVersion(prog, "-other"); v != "" {
			t.Fatalf("an older program, without -version: %q", v)
		}
	}
	if v := binVersion(filepath.Join(dir, "missing"), "-version"); v != "" {
		t.Fatalf("no program: %q", v)
	}

	to, from := filepath.Join(dir, "meshly-agent"), filepath.Join(dir, "meshly-agent.update")
	os.WriteFile(to, []byte("old"), 0o755)
	os.WriteFile(from, []byte("new"), 0o600)
	if err := swapIn(from, to); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(to); string(b) != "new" {
		t.Fatalf("in place: %q", b)
	}
	if b, _ := os.ReadFile(to + ".old"); string(b) != "old" {
		t.Fatalf("kept: %q", b)
	}
	if fi, _ := os.Stat(to); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o755 {
		t.Fatalf("mode: %v", fi.Mode())
	}
	if orOld("") != "older than v0.1.0" || orOld("v0.1.1") != "v0.1.1" {
		t.Fatal("orOld")
	}
}
