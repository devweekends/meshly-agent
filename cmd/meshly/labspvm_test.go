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

// A grub.cfg as update-grub writes it on Ubuntu, trimmed: the newest kernel
// at the top level, the others in "Advanced options".
const grubCfgUbuntu = `### BEGIN /etc/grub.d/10_linux ###
function gfxmode {
	set gfxpayload="${1}"
}
menuentry 'Ubuntu' --class ubuntu --class gnu-linux $menuentry_id_option 'gnulinux-simple-1234' {
	linux	/boot/vmlinuz-6.8.0-90-generic root=UUID=1234 ro
}
submenu 'Advanced options for Ubuntu' $menuentry_id_option 'gnulinux-advanced-1234' {
	menuentry 'Ubuntu, with Linux 6.8.0-90-generic' --class ubuntu $menuentry_id_option 'gnulinux-6.8.0-90-generic-advanced-1234' {
		linux	/boot/vmlinuz-6.8.0-90-generic root=UUID=1234 ro
	}
	menuentry 'Ubuntu, with Linux 6.12.33-pvm (recovery mode)' --class ubuntu $menuentry_id_option 'gnulinux-6.12.33-pvm-recovery-1234' {
		linux	/boot/vmlinuz-6.12.33-pvm root=UUID=1234 ro single
	}
	menuentry 'Ubuntu, with Linux 6.12.33-pvm' --class ubuntu $menuentry_id_option 'gnulinux-6.12.33-pvm-advanced-1234' {
		linux	/boot/vmlinuz-6.12.33-pvm root=UUID=1234 ro
	}
}
### END /etc/grub.d/10_linux ###
`

func TestGrubEntry(t *testing.T) {
	got, err := grubEntry(strings.NewReader(grubCfgUbuntu), "6.12.33-pvm")
	if err != nil || got != "Advanced options for Ubuntu>Ubuntu, with Linux 6.12.33-pvm" {
		t.Fatalf("got %q, %v", got, err)
	}
	// Debian names them its own way; a top-level entry has no submenu.
	debian := `menuentry 'Debian GNU/Linux, with Linux 6.12.33-pvm' --class debian {
	linux	/boot/vmlinuz-6.12.33-pvm
}
submenu 'Advanced options for Debian GNU/Linux' {
	menuentry 'Debian GNU/Linux, with Linux 6.1.0-28-amd64' {
	}
}
`
	if got, err := grubEntry(strings.NewReader(debian), "6.12.33-pvm"); err != nil || got != "Debian GNU/Linux, with Linux 6.12.33-pvm" {
		t.Fatalf("Debian: got %q, %v", got, err)
	}
	// An entry after a submenu ends is at the top level again.
	after := grubCfgUbuntu + "menuentry 'Ubuntu, with Linux 6.12.34-pvm' {\n}\n"
	if got, err := grubEntry(strings.NewReader(after), "6.12.34-pvm"); err != nil || got != "Ubuntu, with Linux 6.12.34-pvm" {
		t.Fatalf("after the submenu: got %q, %v", got, err)
	}
	if got, err := grubEntry(strings.NewReader(grubCfgUbuntu), "6.12.99-pvm"); err == nil {
		t.Fatalf("a kernel GRUB doesn't list: got %q", got)
	}
}

// The PVM bundle unpacks with its own files, and only with them: a lab tools
// bundle (Firecracker's) isn't one.
func TestUnpackPVMBundle(t *testing.T) {
	dir := t.TempDir()
	pvm := filepath.Join(dir, "labs-pvm")
	files := map[string]string{"cloud-hypervisor": "ch binary", "vmlinux": "pvm kernel", "labguest": "guest agent", "VERSIONS": "cloud-hypervisor v55.0\n"}
	sums := ""
	for _, n := range []string{"cloud-hypervisor", "vmlinux", "labguest"} {
		h := sha256.Sum256([]byte(files[n]))
		sums += hex.EncodeToString(h[:]) + "  " + n + "\n"
	}
	files["SHA256SUMS"] = sums
	bundle := filepath.Join(dir, "labs-pvm-linux-amd64.tar.gz")
	f, err := os.Create(bundle)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})
		tw.Write([]byte(body))
	}
	tw.Close()
	gz.Close()
	f.Close()

	if err := unpackBundle(bundle, pvm, pvmBundle); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(filepath.Join(pvm, "cloud-hypervisor")); st == nil || st.Mode().Perm()&0o100 == 0 {
		t.Fatalf("cloud-hypervisor should be executable: %v", st)
	}
	if err := unpackLabTools(bundle, filepath.Join(dir, "labs-tools")); err == nil {
		t.Fatal("the PVM bundle unpacked as Firecracker's lab tools")
	}
	fc := filepath.Join(dir, "fc.tar.gz")
	writeBundle(t, fc, nil)
	if err := unpackBundle(fc, pvm, pvmBundle); err == nil {
		t.Fatal("Firecracker's lab tools unpacked as the PVM bundle")
	}
}

func TestCheckSHA256(t *testing.T) {
	p := filepath.Join(t.TempDir(), "deb")
	os.WriteFile(p, []byte("kernel package"), 0o644)
	h := sha256.Sum256([]byte("kernel package"))
	if err := checkSHA256(p, hex.EncodeToString(h[:])); err != nil {
		t.Fatal(err)
	}
	if err := checkSHA256(p, pvmDebSHA256); err == nil {
		t.Fatal("a file with another SHA-256 passed")
	}
}
