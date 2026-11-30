package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A server gets a range of ids for its VPSs' user namespaces: added once, on
// a line of its own, and never when "containers" has one already.
func TestAddSubIDs(t *testing.T) {
	dir := t.TempDir()
	none := filepath.Join(dir, "subuid")  // missing
	noEOL := filepath.Join(dir, "subgid") // no newline at its end
	theirs := filepath.Join(dir, "other") // a range of its own already
	os.WriteFile(noEOL, []byte("alice:100000:65536"), 0o644)
	os.WriteFile(theirs, []byte("containers:524288:65536\n"), 0o644)
	for i := 0; i < 2; i++ {
		if err := addSubIDs(none, noEOL, theirs); err != nil {
			t.Fatal(err)
		}
	}
	read := func(p string) string { b, _ := os.ReadFile(p); return string(b) }
	if got := read(none); got != subIDRange+"\n" {
		t.Fatalf("missing file: %q", got)
	}
	if got := read(noEOL); got != "alice:100000:65536\n"+subIDRange+"\n" {
		t.Fatalf("no newline at its end: %q", got)
	}
	if got := read(theirs); strings.Count(got, "containers:") != 1 || strings.Contains(got, subIDRange) {
		t.Fatalf("a range of its own: %q", got)
	}
}
