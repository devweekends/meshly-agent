package agent

import (
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
	"github.com/devweekends/meshly-control-plane/pkg/vpsdisk"
)

// Growing a VPS's disk (decision 0038): its owner picks a bigger disk, and
// its machine grows it while it runs, through the device it is mounted
// from. Every write the grow makes goes through that device: with the write
// log (decision 0022) into the log, and into the copies, so a restore on
// another machine has the grown filesystem whole. Growing the image file
// itself adds only zeros, which a restore gets from the copy map's size.

// growDisk grows VPS s's disk, which is open, to s.DiskMB: its image file,
// then the device its filesystem is mounted from (the NBD device its disk
// server serves, or a loop device), then the filesystem, online. Each step
// does nothing when it is done already, so a grow cut short finishes at
// the next try.
func (m *vpsManager) growDisk(s proto.VPSSpec) error {
	d, ok := m.disk(s.ID)
	if !ok || !vpsdisk.Mounted(d.mnt) {
		return errors.New("its disk isn't open")
	}
	size := int64(s.DiskMB) << 20
	fi, err := os.Stat(d.img)
	if err != nil {
		return err
	}
	if fi.Size() > size {
		return fmt.Errorf("its disk is %d MB, more than %d: disks never shrink", fi.Size()>>20, s.DiskMB)
	}
	if fi.Size() < size {
		if err := os.Truncate(d.img, size); err != nil {
			return err
		}
	}
	var dev string
	if srv := m.server(s.ID); srv != nil {
		if srv.dev.Size() < size {
			if err := srv.dev.Resize(size, nbdOptions(srv.ident)); err != nil {
				return err
			}
		}
		dev = srv.dev.Path
	} else {
		src, err := vpsdisk.MountSource(d.mnt)
		if err != nil {
			return err
		}
		if strings.HasPrefix(src, "/dev/loop") {
			if out, err := exec.Command("losetup", "-c", src).CombinedOutput(); err != nil {
				return fmt.Errorf("losetup -c %s: %v %s", src, err, lastLines(strings.TrimSpace(string(out)), 1))
			}
		}
		dev = src
	}
	if out, err := exec.Command("resize2fs", dev).CombinedOutput(); err != nil {
		return fmt.Errorf("resize2fs: %v %s", err, lastLines(strings.TrimSpace(string(out)), 2))
	}
	m.mu.Lock()
	m.grown[s.ID] = s.DiskMB
	m.mu.Unlock()
	if fi.Size() < size {
		log.Printf("vps: %s's disk grew from %d MB to %d MB", s.Name, fi.Size()>>20, s.DiskMB)
	}
	return nil
}
