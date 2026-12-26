package agent

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/devweekends/meshly-agent/internal/nbd"
)

// The filesystem check before a disk opens. Disks made while the agent
// didn't wait for their first mount to go (diskfree.go) may be damaged:
// wrong link counts and block bitmaps, a folder of the wrong type, files cut
// to 0 bytes (F-1 in the VPS move test of 2026-12-25). And a disk whose
// filesystem met an error says so in its superblock. So before a disk opens,
// while nothing has it, e2fsck looks at it: once for a disk not yet checked
// on this machine (made before this check, or restored from a copy, which
// carries whatever its old disk had), and whenever its superblock records an
// error. What e2fsck mends changes the image past the write log, so a photo
// goes first then (Mended, as in vpsrecover.go). A disk made here is checked
// at birth: its first mount was let go of properly.

// checkedMark is the file that says a disk's filesystem was checked on this
// machine.
func (d vpsDisk) checkedMark() string { return filepath.Join(d.dir, "checked") }

// The ext4 superblock, 1024 bytes into the image.
const (
	sbOffset     = 1024
	sbMagicAt    = 0x38
	sbStateAt    = 0x3A
	sbIncompatAt = 0x60
	ext4Magic    = 0xEF53
	ext4ErrorFS  = 0x0002 // s_state: the filesystem met an error
	ext4Recover  = 0x0004 // s_feature_incompat: its journal needs replaying
)

// superInfo is what a disk's superblock says about its filesystem.
type superInfo struct {
	errors  bool // it met an error since its last check
	recover bool // it wasn't unmounted cleanly: its journal needs replaying
}

func readSuper(img string) (superInfo, error) {
	f, err := os.Open(img)
	if err != nil {
		return superInfo{}, err
	}
	defer f.Close()
	sb := make([]byte, 1024)
	if _, err := f.ReadAt(sb, sbOffset); err != nil {
		return superInfo{}, err
	}
	if binary.LittleEndian.Uint16(sb[sbMagicAt:]) != ext4Magic {
		return superInfo{}, errors.New("no ext4 filesystem in it")
	}
	return superInfo{
		errors:  binary.LittleEndian.Uint16(sb[sbStateAt:])&ext4ErrorFS != 0,
		recover: binary.LittleEndian.Uint32(sb[sbIncompatAt:])&ext4Recover != 0,
	}, nil
}

// errFsckLeft: e2fsck left errors it couldn't mend.
var errFsckLeft = errors.New("e2fsck left errors it couldn't mend")

// fsckImage checks a disk image's filesystem, unmounted, and mends what it
// finds (e2fsck -f -y). changed says it mended something.
func fsckImage(img string) (changed bool, out string, err error) {
	b, err := exec.Command("e2fsck", "-f", "-y", img).CombinedOutput()
	out = strings.TrimSpace(string(b))
	var ee *exec.ExitError
	switch {
	case err == nil:
		return false, out, nil
	case errors.As(err, &ee) && ee.ExitCode() >= 1 && ee.ExitCode() <= 3:
		return true, out, nil // 1: errors mended; 2: mended, and the system on it should restart (it is about to start)
	case errors.As(err, &ee) && ee.ExitCode() == 4:
		return true, out, fmt.Errorf("%w (%s)", errFsckLeft, lastLines(out, 1))
	}
	return false, out, fmt.Errorf("e2fsck: %v: %s", err, lastLines(out, 1))
}

// checkFS checks VPS id's disk before it opens, while nothing has it (see
// above). A disk e2fsck can't mend doesn't open: starting on it would make it
// worse. One e2fsck can't look at (not installed, say) opens as before.
func (m *vpsManager) checkFS(id string, d vpsDisk) error {
	if !m.checkDisks || m.server(id) != nil || m.mounted(d.mnt) || len(imageLoops(d.img)) > 0 {
		return nil // open, or being opened
	}
	if idx, _ := nbd.FindDevice(nbdIdentifier(id)); idx >= 0 {
		return nil // its device waits for this agent to take it over (attach)
	}
	sb, err := readSuper(d.img)
	if err != nil {
		return nil // attach or the mount says what is wrong, as before
	}
	why := "it hasn't been checked on this machine yet"
	switch {
	case sb.errors:
		why = "its filesystem recorded errors"
	case exists(d.checkedMark()):
		return nil
	}
	start := time.Now()
	changed, out, err := m.fsck(d.img)
	if err != nil && !errors.Is(err, errFsckLeft) {
		log.Printf("vps: %s: its filesystem couldn't be checked (%s): %v", id, why, err)
		return nil
	}
	if changed || sb.recover {
		// The image changed past the write log (a journal replayed counts).
		st := loadDiskState(d)
		st.Mended = true
		if serr := saveDiskState(d, st); serr != nil {
			return serr
		}
	}
	if err != nil {
		return fmt.Errorf("checking its filesystem (%s): %v: restore a copy of it", why, err)
	}
	took := time.Since(start).Round(100 * time.Millisecond)
	if changed {
		log.Printf("vps: %s: %s: e2fsck mended it in %s (%s): a photo goes first", id, why, took, lastLines(out, 1))
	} else {
		log.Printf("vps: %s: %s: e2fsck found nothing to mend (%s)", id, why, took)
	}
	markChecked(id, d)
	return nil
}

// markChecked notes that a disk's filesystem was checked (or made) here. A
// note that can't be written only costs one more check, when the disk next
// opens: it fails nothing.
func markChecked(id string, d vpsDisk) {
	if err := writeDurably(d.checkedMark(), []byte(time.Now().UTC().Format(time.RFC3339)+"\n")); err != nil {
		log.Printf("vps: %s: noting that its disk was checked: %v", id, err)
	}
}
