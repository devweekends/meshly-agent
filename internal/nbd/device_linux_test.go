package nbd

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// needKernel skips unless this test can make nbd devices (root, the module).
func needKernel(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	if _, err := family(); err != nil {
		t.Skipf("no nbd here: %v", err)
	}
	for _, tool := range []string{"mkfs.ext4", "e2fsck", "mount"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("needs %s", tool)
		}
	}
}

func run(t *testing.T, name string, args ...string) {
	t.Helper()
	if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
}

// A real ext4 on a device served from a file: files written through it are
// in the image; the server can go away while it is mounted, and a new one
// takes over without the filesystem noticing; a disconnect lets it go.
func TestDeviceExt4(t *testing.T) {
	needKernel(t)
	dir := t.TempDir()
	img := filepath.Join(dir, "disk.img")
	f, err := os.OpenFile(img, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	const size = 256 << 20
	f.Truncate(size)
	id := fmt.Sprintf("meshly-test:%d", time.Now().UnixNano())
	opts := Options{Identifier: id, DeadConnTimeout: time.Minute}
	d, err := Attach(NewFile(f), size, opts)
	if err != nil {
		t.Fatal(err)
	}
	cleanup := func() { d.Disconnect() }
	defer func() { cleanup() }()
	if n, _ := FindDevice(id); n != d.Index {
		t.Fatalf("FindDevice: %d, want %d", n, d.Index)
	}
	run(t, "mkfs.ext4", "-q", "-F", d.Path)
	mnt := filepath.Join(dir, "mnt")
	os.MkdirAll(mnt, 0o700)
	run(t, "mount", d.Path, mnt)
	mounted := true
	defer func() {
		if mounted {
			exec.Command("umount", "-l", mnt).Run()
		}
	}()
	files := map[string][]byte{}
	for i := 0; i < 8; i++ {
		b := make([]byte, 100<<10+i*4096)
		rand.Read(b)
		name := fmt.Sprintf("f%d", i)
		files[name] = b
		if err := os.WriteFile(filepath.Join(mnt, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run(t, "sync", "-f", mnt)

	// The server goes away (an agent restart): a write now waits...
	d.Stop()
	late := make([]byte, 64<<10)
	rand.Read(late)
	wrote := make(chan error, 1)
	go func() {
		p := filepath.Join(mnt, "late")
		if err := os.WriteFile(p, late, 0o644); err != nil {
			wrote <- err
			return
		}
		fh, err := os.Open(p)
		if err != nil {
			wrote <- err
			return
		}
		wrote <- fh.Sync()
		fh.Close()
	}()
	select {
	case err := <-wrote:
		t.Fatalf("a synced write finished with no server: %v", err)
	case <-time.After(time.Second):
	}
	// ...until a new server takes over the same device.
	d2, err := Reattach(d.Index, NewFile(f), size, opts)
	if err != nil {
		t.Fatalf("reattach: %v", err)
	}
	d = d2
	select {
	case err := <-wrote:
		if err != nil {
			t.Fatalf("the waiting write after the reattach: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the waiting write never finished after the reattach")
	}
	files["late"] = late

	run(t, "umount", mnt)
	mounted = false
	if err := d.Disconnect(); err != nil {
		t.Fatalf("disconnect: %v", err)
	}
	cleanup = func() {}
	if n, _ := FindDevice(id); n != -1 {
		t.Fatalf("the device is still there after the disconnect (nbd%d)", n)
	}
	// The image alone holds a clean filesystem with every file.
	run(t, "e2fsck", "-fn", img)
	run(t, "mount", "-o", "loop,ro", img, mnt)
	defer exec.Command("umount", mnt).Run()
	for name, want := range files {
		got, err := os.ReadFile(filepath.Join(mnt, name))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s in the image: %v (%d bytes)", name, err, len(got))
		}
	}
}

// Attaching and detaching many times in a row leaves nothing behind.
func TestDeviceAttachDetachLoop(t *testing.T) {
	needKernel(t)
	f, err := os.CreateTemp(t.TempDir(), "img")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	f.Truncate(16 << 20)
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("meshly-loop:%d:%d", time.Now().UnixNano(), i)
		d, err := Attach(NewFile(f), 16<<20, Options{Identifier: id})
		if err != nil {
			t.Fatalf("attach %d: %v", i, err)
		}
		if err := d.Disconnect(); err != nil {
			t.Fatalf("disconnect %d: %v", i, err)
		}
		if n, _ := FindDevice(id); n != -1 {
			t.Fatalf("round %d: nbd%d is still set up", i, n)
		}
	}
}

// A device grows while a filesystem on it is mounted (a VPS's disk that
// grows): its file first, then the device (Resize), then the filesystem,
// online, through the device; the new room takes data, and the filesystem
// checks clean afterwards.
func TestDeviceResize(t *testing.T) {
	needKernel(t)
	if _, err := exec.LookPath("resize2fs"); err != nil {
		t.Skip("needs resize2fs")
	}
	dir := t.TempDir()
	img := filepath.Join(dir, "disk.img")
	f, err := os.OpenFile(img, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	const small, big = 64 << 20, 160 << 20
	f.Truncate(small)
	id := fmt.Sprintf("meshly-test:%d", time.Now().UnixNano())
	opts := Options{Identifier: id, DeadConnTimeout: time.Minute}
	d, err := Attach(NewFile(f), small, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Disconnect()
	run(t, "mkfs.ext4", "-q", "-F", d.Path)
	mnt := filepath.Join(dir, "mnt")
	os.MkdirAll(mnt, 0o700)
	run(t, "mount", d.Path, mnt)
	defer exec.Command("umount", "-l", mnt).Run()
	sectors := func() string {
		b, _ := os.ReadFile(fmt.Sprintf("/sys/block/nbd%d/size", d.Index))
		return strings.TrimSpace(string(b))
	}
	if got := sectors(); got != fmt.Sprint(small/512) {
		t.Fatalf("size before: %s sectors", got)
	}

	if err := f.Truncate(big); err != nil {
		t.Fatal(err)
	}
	if err := d.Resize(big, opts); err != nil {
		t.Fatalf("resize: %v", err)
	}
	if got := sectors(); got != fmt.Sprint(big/512) || d.Size() != big {
		t.Fatalf("size after: %s sectors, served %d", got, d.Size())
	}
	run(t, "resize2fs", d.Path) // online: the filesystem is mounted
	// The new room takes data: more than the small disk could hold.
	b := make([]byte, 100<<20)
	rand.Read(b)
	if err := os.WriteFile(filepath.Join(mnt, "big"), b, 0o644); err != nil {
		t.Fatalf("writing into the new room: %v", err)
	}
	run(t, "sync")
	run(t, "umount", mnt)
	run(t, "e2fsck", "-f", "-n", d.Path)
	run(t, "mount", d.Path, mnt)
	if got, err := os.ReadFile(filepath.Join(mnt, "big")); err != nil || !bytes.Equal(got, b) {
		t.Fatalf("read back: %v (%d bytes)", err, len(got))
	}
}

func TestUnescapeMount(t *testing.T) {
	for in, want := range map[string]string{
		`/var/lib/vps-root/v-1`: `/var/lib/vps-root/v-1`,
		`/mnt/my\040disk`:       `/mnt/my disk`,
		`/a\011b\012c\134d`:     "/a\tb\nc\\d",
		`/trailing\04`:          `/trailing\04`,
		`/not\999octal`:         `/not\999octal`,
	} {
		if got := unescapeMount(in); got != want {
			t.Errorf("unescapeMount(%q) = %q, want %q", in, got, want)
		}
	}
}
