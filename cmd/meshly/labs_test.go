package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

// A re-join's share wins over the offer saved later with meshly limits or the
// app: join drops it from owner.json and keeps the owner's other choices.
func TestForgetOffer(t *testing.T) {
	dir := t.TempDir()
	if forgot, err := forgetOffer(dir); forgot || err != nil {
		t.Fatalf("no owner.json: %v %v", forgot, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "owner.json")); !os.IsNotExist(err) {
		t.Fatalf("made an owner.json: %v", err)
	}
	p := filepath.Join(dir, "owner.json")
	os.WriteFile(p, []byte(`{"labs_share": true, "cpu_milli": 3000, "mem_mb": 3072}`), 0o600)
	if forgot, err := forgetOffer(dir); !forgot || err != nil {
		t.Fatalf("an offer to drop: %v %v", forgot, err)
	}
	var c map[string]any
	b, _ := os.ReadFile(p)
	if json.Unmarshal(b, &c) != nil || c["labs_share"] != true || c["cpu_milli"] != nil || c["mem_mb"] != nil {
		t.Fatalf("owner.json is now %s", b)
	}
	if forgot, err := forgetOffer(dir); forgot || err != nil {
		t.Fatalf("no offer left: %v %v", forgot, err)
	}
	// meshly leave pauses first: a machine that joins again must share, not
	// start paused. There is no offer to speak of, so join says nothing.
	os.WriteFile(p, []byte(`{"labs_share": true, "paused": true}`), 0o600)
	if forgot, err := forgetOffer(dir); forgot || err != nil {
		t.Fatalf("only a pause to drop: %v %v", forgot, err)
	}
	c = nil
	b, _ = os.ReadFile(p)
	if json.Unmarshal(b, &c) != nil || c["labs_share"] != true || c["paused"] != nil {
		t.Fatalf("after a pause owner.json is now %s", b)
	}
}

// The limit for the labs' disk, as people write it, and what status says.
func TestLabsDisk(t *testing.T) {
	for _, args := range [][]string{{"10"}, {"10gb"}, {"10GB"}, {"10", "GB"}} {
		if gb, err := labsDiskGB(args); err != nil || gb != 10 {
			t.Errorf("%v: %d %v", args, gb, err)
		}
	}
	for _, args := range [][]string{nil, {"ten"}, {"1.5"}, {"10", "20"}} {
		if _, err := labsDiskGB(args); err == nil {
			t.Errorf("%v was taken", args)
		}
	}
	if line := labsDiskLine(map[string]any{}); line != "" {
		t.Errorf("an agent that says nothing of the disk: %q", line)
	}
	disk := map[string]any{"limit_gb": 10.0, "used_mb": 3584.0}
	if line := labsDiskLine(map[string]any{"disk": disk}); !strings.HasPrefix(line, "3.5 GB of prepared labs, at most 10 GB") {
		t.Errorf("status: %q", line)
	}
	disk["limit_gb"] = 0.0
	if line := labsDiskLine(map[string]any{"disk": disk}); !strings.Contains(line, "no limit") {
		t.Errorf("status without a limit: %q", line)
	}
}

// meshly status says how far the labs' downloads are.
func TestLabsDownloadsLine(t *testing.T) {
	for _, c := range []struct {
		labs map[string]any
		want string
	}{
		{map[string]any{}, ""},
		{map[string]any{"downloads": map[string]any{"have": 3.0, "total": 37.0, "doing": "ubuntu:24.04 with 2 packages"}},
			"3 of 37 labs' images here; now ubuntu:24.04 with 2 packages; learners' labs come here once this is done"},
		{map[string]any{"downloads": map[string]any{"have": 36.0, "total": 37.0, "failed": 1.0, "ready": true}},
			"36 of 37 labs' images here, 1 failed (tried again later)"},
		{map[string]any{"downloads": map[string]any{"have": 3.0, "total": 37.0, "waiting": "the disk is full"}},
			"3 of 37 labs' images here; stopped: the disk is full (the rest download when a lab starts)"},
	} {
		if got := labsDownloadsLine(c.labs); got != c.want {
			t.Errorf("%v: %q, want %q", c.labs, got, c.want)
		}
	}
}
