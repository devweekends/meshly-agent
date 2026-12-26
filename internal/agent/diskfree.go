package agent

import (
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// A filesystem lives on after its unmount while another mount namespace
// keeps a copy of the mount: the one-off container that installed systemd
// into a new disk, or a service systemd sandboxes (wsl-pro-service,
// polkitd). Its last writes then come after the agent has moved on. On a
// new disk they came after the same image was mounted again through NBD,
// which damaged every disk made with the write log on (F-1 in the VPS move
// test of 2026-12-25). On a stop they came after the disk's device was
// disconnected, and were lost (O-7). So after an unmount the agent waits
// until the kernel has let the device go, and unmounts the copies other
// namespaces kept.

// The kernel's views: tests move them (procRoot too, listening.go).
var (
	sysRoot = "/sys"
	devRoot = "/dev"
)

// releaseWait is the longest the agent waits for a disk's device to be let
// go after its unmount.
const releaseWait = time.Minute

// releasePoll is how often it looks.
var releasePoll = 100 * time.Millisecond

// devHeld says whether block device dev (loop3, nbd0) is still held by a
// filesystem, or by anything else that claimed it for itself: the kernel
// refuses to open such a device exclusively. A filesystem lets its device go
// only once it is unmounted in every namespace and its last writes are done.
var devHeld = func(dev string) bool {
	f, err := os.OpenFile(filepath.Join(devRoot, dev), os.O_RDONLY|os.O_EXCL, 0)
	if err != nil {
		return errors.Is(err, syscall.EBUSY)
	}
	f.Close()
	return false
}

// nsUnmount unmounts target in process pid's mount namespace (lazily: what is
// still open there closes in its own time).
var nsUnmount = func(pid int, target string) (string, error) {
	out, err := exec.Command("nsenter", "-t", strconv.Itoa(pid), "-m", "umount", "-l", target).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// loopDetach detaches loop device dev, which nothing holds.
var loopDetach = func(dev string) (string, error) {
	out, err := exec.Command("losetup", "-d", filepath.Join(devRoot, dev)).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// imageLoops lists the loop devices (loop3, ...) whose backing file is img.
func imageLoops(img string) []string {
	var out []string
	files, _ := filepath.Glob(filepath.Join(sysRoot, "block", "loop*", "loop", "backing_file"))
	for _, f := range files {
		dev := filepath.Base(filepath.Dir(filepath.Dir(f)))
		if loopBacks(dev, img) {
			out = append(out, dev)
		}
	}
	return out
}

// loopBacks says whether loop device dev's backing file is img. The kernel
// gives the file's real path (" (deleted)" after it, once it is deleted).
func loopBacks(dev, img string) bool {
	b, err := os.ReadFile(filepath.Join(sysRoot, "block", dev, "loop", "backing_file"))
	if err != nil {
		return false
	}
	back := strings.TrimSpace(string(b))
	if back == img {
		return true
	}
	real, err := filepath.EvalSymlinks(img)
	return err == nil && back == real
}

// fsHolder is a process whose mount namespace mounts a device.
type fsHolder struct {
	PID     int
	Target  string // the mount point, in that namespace
	Command string // the process, for a log
}

// mountedElsewhere lists the mount namespaces other than the agent's that
// still mount block device dev, one process for each.
func mountedElsewhere(dev string) []fsHolder {
	b, err := os.ReadFile(filepath.Join(sysRoot, "block", dev, "dev"))
	if err != nil {
		return nil
	}
	majmin := strings.TrimSpace(string(b))
	own, _ := os.Readlink(filepath.Join(procRoot, "self", "ns", "mnt"))
	seen := map[string]bool{own: true}
	var out []fsHolder
	infos, _ := filepath.Glob(filepath.Join(procRoot, "[0-9]*", "mountinfo"))
	for _, mi := range infos {
		dir := filepath.Dir(mi)
		ns, err := os.Readlink(filepath.Join(dir, "ns", "mnt"))
		if err != nil || seen[ns] {
			continue
		}
		b, err := os.ReadFile(mi)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line) // id parent major:minor root mountpoint ...
			if len(f) < 5 || f[2] != majmin {
				continue
			}
			seen[ns] = true
			pid, _ := strconv.Atoi(filepath.Base(dir))
			comm, _ := os.ReadFile(filepath.Join(dir, "comm"))
			out = append(out, fsHolder{PID: pid, Target: unescapeMountField(f[4]), Command: strings.TrimSpace(string(comm))})
			break
		}
	}
	return out
}

// unmountElsewhere unmounts dev in every other mount namespace that still
// mounts it. what names the VPS, for the log.
func unmountElsewhere(what, dev string) {
	for _, h := range mountedElsewhere(dev) {
		out, err := nsUnmount(h.PID, h.Target)
		if err != nil {
			log.Printf("vps: %s: %s is still mounted at %s by %s (process %d), and unmounting it there failed: %v %s",
				what, dev, h.Target, h.Command, h.PID, err, out)
			continue
		}
		log.Printf("vps: %s: %s was still mounted at %s by %s (process %d), which kept its filesystem going: unmounted there",
			what, dev, h.Target, h.Command, h.PID)
	}
}

// waitReleased waits, at most limit, until gone says block device dev is let
// go. After a second, and every 5 s after that, what still mounts it in
// another mount namespace is unmounted there. The error names what holds it.
func waitReleased(what, dev string, gone func() bool, limit time.Duration) error {
	start := time.Now()
	var swept time.Time
	for {
		if gone() {
			if d := time.Since(start); d >= time.Second {
				log.Printf("vps: %s: %s was let go %s after its unmount", what, dev, d.Round(100*time.Millisecond))
			}
			return nil
		}
		waited := time.Since(start)
		if waited >= limit {
			var held []string
			for _, h := range mountedElsewhere(dev) {
				held = append(held, fmt.Sprintf("%s (process %d) at %s", h.Command, h.PID, h.Target))
			}
			by := "nothing a mount table shows"
			if len(held) > 0 {
				by = strings.Join(held, ", ")
			}
			return fmt.Errorf("%s was still in use %s after its unmount (held by %s)", dev, limit, by)
		}
		if waited >= time.Second && time.Since(swept) >= 5*time.Second {
			swept = time.Now()
			unmountElsewhere(what, dev)
		}
		time.Sleep(releasePoll)
	}
}

// releaseImage waits, after a disk image was unmounted, until the kernel has
// let it go: loops are the loop devices that backed it. A loop device is let
// go once it no longer backs img (mount -o loop made it to go by itself with
// its filesystem), or nothing holds it any more; one left set up then is
// detached. Checked in that order: a device that backs another file now is
// never opened, so nobody's mount of it can be disturbed.
func releaseImage(what, img string, loops []string, limit time.Duration) error {
	for _, dev := range loops {
		gone := func() bool { return !loopBacks(dev, img) || !devHeld(dev) }
		if err := waitReleased(what, dev, gone, limit); err != nil {
			return fmt.Errorf("its disk %w", err)
		}
		if loopBacks(dev, img) {
			if out, err := loopDetach(dev); err != nil {
				log.Printf("vps: %s: detaching %s: %v %s", what, dev, err, out)
			}
		}
	}
	return nil
}

// unmountImage unmounts a disk mounted from its image on a loop device, and
// waits until the kernel has let go of it (releaseImage).
func (m *vpsManager) unmountImage(id string, d vpsDisk) error {
	loops := imageLoops(d.img) // before the unmount: then they still back it
	if err := m.unmountDisk(d.mnt); err != nil {
		return err
	}
	return releaseImage(id, d.img, loops, releaseWait)
}

// unescapeMountField undoes mountinfo's octal escapes (\040 for a space).
func unescapeMountField(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
