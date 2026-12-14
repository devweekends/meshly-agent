//go:build linux

package agent

import (
	"os"
	"path/filepath"
	"testing"
)

// A path in a VPS's disk is looked up as the VPS sees it: its symlinks lead
// inside its disk, never to the machine's files.
func TestDiskFileStaysInTheDisk(t *testing.T) {
	mnt := t.TempDir()
	os.MkdirAll(filepath.Join(mnt, "usr/lib/systemd"), 0o755)
	os.WriteFile(filepath.Join(mnt, "usr/lib/systemd/systemd"), []byte("x"), 0o755)
	os.Symlink("/usr/lib", filepath.Join(mnt, "lib")) // absolute, as merged-/usr disks have it
	os.Symlink("/etc", filepath.Join(mnt, "hostetc"))
	if !diskFile(mnt, "/usr/lib/systemd/systemd") || !diskFile(mnt, "/lib/systemd/systemd") {
		t.Fatal("systemd not found through the disk's own paths")
	}
	if diskSystemd(mnt) != "/usr/lib/systemd/systemd" {
		t.Fatalf("diskSystemd = %q", diskSystemd(mnt))
	}
	if _, err := os.Stat("/etc/passwd"); err == nil && diskFile(mnt, "/hostetc/passwd") {
		t.Fatal("a symlink in the disk led to the machine's /etc")
	}
	if diskFile(mnt, "/usr/lib/systemd") {
		t.Fatal("a folder counted as a file")
	}
}

// The journal's folder is made in the disk, and a symlink on the way is
// refused: a bind mount would follow it on the machine.
func TestDiskDirRefusesSymlinks(t *testing.T) {
	mnt := t.TempDir()
	p, err := diskDir(mnt, "/var/log/journal")
	if err != nil || p != filepath.Join(mnt, "var/log/journal") {
		t.Fatalf("diskDir = %q, %v", p, err)
	}
	if fi, err := os.Stat(p); err != nil || !fi.IsDir() {
		t.Fatalf("not made: %v", err)
	}
	if _, err := diskDir(mnt, "/var/log/journal"); err != nil {
		t.Fatalf("again: %v", err)
	}

	mnt2 := t.TempDir()
	outside := t.TempDir()
	os.MkdirAll(filepath.Join(mnt2, "var"), 0o755)
	os.Symlink(outside, filepath.Join(mnt2, "var/log"))
	if _, err := diskDir(mnt2, "/var/log/journal"); err == nil {
		t.Fatal("followed a symlink out of the disk")
	}
	if _, err := os.Stat(filepath.Join(outside, "journal")); err == nil {
		t.Fatal("made a folder outside the disk")
	}
	os.Remove(filepath.Join(mnt2, "var/log"))
	os.MkdirAll(filepath.Join(mnt2, "var/log"), 0o755)
	os.Symlink(outside, filepath.Join(mnt2, "var/log/journal"))
	if _, err := diskDir(mnt2, "/var/log/journal"); err == nil {
		t.Fatal("the journal's folder may be a symlink out of the disk")
	}
}

// /etc/mtab is made in a disk that has none (incident 2026-12-11), an
// existing one is kept, and nothing is made through a symlinked /etc.
func TestDiskMtab(t *testing.T) {
	mnt := t.TempDir()
	if err := diskMtab(mnt); err != nil { // no /etc: nothing to do
		t.Fatal(err)
	}
	os.Mkdir(filepath.Join(mnt, "etc"), 0o755)
	for i := 0; i < 2; i++ { // made once, then kept
		if err := diskMtab(mnt); err != nil {
			t.Fatal(err)
		}
		if l, err := os.Readlink(filepath.Join(mnt, "etc/mtab")); err != nil || l != "../proc/self/mounts" {
			t.Fatalf("/etc/mtab: %q, %v", l, err)
		}
	}

	own := t.TempDir()
	os.Mkdir(filepath.Join(own, "etc"), 0o755)
	os.WriteFile(filepath.Join(own, "etc/mtab"), []byte("its own\n"), 0o644)
	if err := diskMtab(own); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(own, "etc/mtab")); string(b) != "its own\n" {
		t.Fatalf("its own /etc/mtab was replaced: %q", b)
	}

	linked, outside := t.TempDir(), t.TempDir()
	os.Symlink(outside, filepath.Join(linked, "etc"))
	if err := diskMtab(linked); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(outside, "mtab")); err == nil {
		t.Fatal("made /etc/mtab outside the disk, through its symlinked /etc")
	}
}
