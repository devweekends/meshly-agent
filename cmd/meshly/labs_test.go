package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeBundle makes a lab tools bundle as scripts/labs-tools.sh does, with
// edit changing the files before they are packed.
func writeBundle(t *testing.T, path string, edit func(map[string]string)) {
	t.Helper()
	files := map[string]string{"firecracker": "fc binary", "jailer": "jailer binary", "vmlinux": "kernel", "labguest": "guest agent", "VERSIONS": "firecracker v1.18.0\n"}
	sums := ""
	for _, n := range []string{"firecracker", "jailer", "vmlinux", "labguest"} {
		h := sha256.Sum256([]byte(files[n]))
		sums += hex.EncodeToString(h[:]) + "  " + n + "\n"
	}
	files["SHA256SUMS"] = sums
	if edit != nil {
		edit(files)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})
		tw.Write([]byte(body))
	}
	tw.Close()
	gz.Close()
}

// A good bundle replaces what was there; a bad one changes nothing.
func TestUnpackLabTools(t *testing.T) {
	dir := t.TempDir()
	tools := filepath.Join(dir, "labs-tools")
	good := filepath.Join(dir, "good.tar.gz")
	writeBundle(t, good, nil)
	if err := unpackLabTools(good, tools); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(tools, "vmlinux")); string(b) != "kernel" {
		t.Fatalf("vmlinux: %q", b)
	}
	if st, _ := os.Stat(filepath.Join(tools, "firecracker")); st == nil || st.Mode().Perm()&0o100 == 0 {
		t.Fatalf("firecracker should be executable: %v", st)
	}
	again := filepath.Join(dir, "again.tar.gz")
	writeBundle(t, again, func(f map[string]string) { f["VERSIONS"] = "newer\n" })
	if err := unpackLabTools(again, tools); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(tools, "VERSIONS")); string(b) != "newer\n" {
		t.Fatalf("a newer bundle should replace the old: %q", b)
	}

	for name, edit := range map[string]func(map[string]string){
		"a changed file":   func(f map[string]string) { f["vmlinux"] = "another kernel" },
		"a missing file":   func(f map[string]string) { delete(f, "labguest") },
		"no jailer":        func(f map[string]string) { delete(f, "jailer") },
		"an extra file":    func(f map[string]string) { f["../../etc/cron.d/x"] = "boo" },
		"no checksum line": func(f map[string]string) { f["SHA256SUMS"] = strings.Split(f["SHA256SUMS"], "\n")[0] + "\n" },
	} {
		bad := filepath.Join(dir, "bad.tar.gz")
		writeBundle(t, bad, edit)
		if err := unpackLabTools(bad, tools); err == nil {
			t.Fatalf("%s: unpacked", name)
		}
		if b, _ := os.ReadFile(filepath.Join(tools, "VERSIONS")); string(b) != "newer\n" {
			t.Fatalf("%s: the installed tools changed: %q", name, b)
		}
		if _, err := os.Stat(filepath.Join(dir, "etc")); err == nil {
			t.Fatalf("%s: wrote outside the folder", name)
		}
	}
}

// After joining, the owner is asked about Edorax's labs only when the agent
// says this computer can run them.
func TestLabsPossible(t *testing.T) {
	for _, c := range []struct {
		st   map[string]any
		want bool
	}{
		{map[string]any{"labs": map[string]any{"possible": true}}, true},
		{map[string]any{"labs": map[string]any{"possible": false, "problem": "no /dev/kvm"}}, false},
		{map[string]any{}, false}, // an older agent
	} {
		if got := labsPossible(c.st); got != c.want {
			t.Errorf("%v: %v, want %v", c.st, got, c.want)
		}
	}
}
