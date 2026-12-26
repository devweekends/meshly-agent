package agent

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/devweekends/meshly-agent/internal/nbd"
	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// Whose a VPS disk is (decision 0023). A VPS can come back to a machine that
// keeps an older disk of it: the one it left when it moved away, or one this
// machine kept under an identity it had before it joined again. Each disk
// belongs to one placement of its VPS (a generation, in owner.json), and
// that decides what may become of it:
//
//   - the placement's own disk: the VPS's disk, as always;
//   - the disk of the placement that sent the newest copy or log batch
//     (the spec's AdoptGen): it holds everything the copies hold, and maybe
//     more (what it hadn't sent), so the VPS continues from it and loses
//     nothing;
//   - any other: older than the copies. It is set aside (its folder renamed,
//     its container removed) and kept setAsideKeep, in case someone needs a
//     file from it; the VPS is restored from its newest copy.
//
// Copies and log batches go to the hub only from the placement's own disk,
// never from an older one: an older disk sent as the newest would undo what
// a newer placement saved.

// setAsideKeep is how long a set-aside disk is kept before it is deleted.
const setAsideKeep = 24 * time.Hour

// asideMark is in the folder name of a set-aside disk: <id>.old-g<gen>-<unix>.
const asideMark = ".old-g"

// diskOwner is the placement a disk belongs to (owner.json).
type diskOwner struct {
	Generation int64  `json:"generation"`
	Machine    string `json:"machine,omitempty"`
	At         int64  `json:"at,omitempty"`
}

func (d vpsDisk) ownerFile() string { return filepath.Join(d.dir, "owner.json") }

// diskGeneration is the placement a disk belongs to: owner.json, or for a
// disk made before it, the copy it last sent or was restored from.
func diskGeneration(d vpsDisk) (int64, bool) {
	var o diskOwner
	if b, err := os.ReadFile(d.ownerFile()); err == nil && json.Unmarshal(b, &o) == nil && o.Generation > 0 {
		return o.Generation, true
	}
	if st, ok := loadCopyState(d.state); ok && st.Generation > 0 {
		return st.Generation, true
	}
	return 0, false
}

func saveDiskOwner(d vpsDisk, gen int64, machine string) error {
	b, _ := json.Marshal(diskOwner{Generation: gen, Machine: machine, At: time.Now().UnixMilli()})
	return writeDurably(d.ownerFile(), b)
}

// diskFor says whether VPS s's disk here is its placement's own: the only
// disk copies and log batches may be sent from. One of unknown placement
// counts only while the hub has no copy at all.
func diskFor(s proto.VPSSpec, d vpsDisk) bool {
	if gen, known := diskGeneration(d); known {
		return gen == s.Generation
	}
	return s.CopySeq == 0
}

// What create does with a disk it finds for a VPS.
const (
	diskNone  = "none"  // no disk (or a half-made one): make or restore one
	diskOwn   = "own"   // this placement's disk
	diskAdopt = "adopt" // an older placement's, holding the newest data: the VPS continues from it
	diskOld   = "old"   // an older placement's, older than the copies: set aside, and restore
)

// diskVerdict says what a disk found for s is, and its placement.
func diskVerdict(s proto.VPSSpec, d vpsDisk) (string, int64) {
	if !exists(d.ready) {
		return diskNone, 0
	}
	gen, known := diskGeneration(d)
	switch {
	case known && gen == s.Generation:
		return diskOwn, gen
	case s.CopySeq == 0:
		// The hub has no copy of it: this disk is all there is.
		return diskOwn, gen
	case known && s.AdoptGen > 0 && gen == s.AdoptGen:
		return diskAdopt, gen
	}
	return diskOld, gen
}

// adoptDisk makes the disk of placement from, the one that sent the newest
// copy or batch, this placement's: the VPS continues from it. Its copies
// and log go on from where they were.
func (m *vpsManager) adoptDisk(s proto.VPSSpec, d vpsDisk, from int64) error {
	if st, ok := loadCopyState(d.state); ok && st.Generation != s.Generation {
		st.Generation = s.Generation // the next copy builds on the same photo
		if err := saveCopyState(d.state, st); err != nil {
			return err
		}
	}
	if err := saveDiskOwner(d, s.Generation, m.machine); err != nil {
		return err
	}
	log.Printf("vps: %s continues from its own disk here (placement %d sent its newest copy): nothing is lost", s.Name, from)
	return nil
}

// dropContainer removes a VPS's container if there is one: made for an
// older placement, or by this machine under an identity it had before it
// joined again. Its disk is not touched (podman leaves a --rootfs alone).
func (m *vpsManager) dropContainer(id string) {
	name := vpsContainer(id)
	if out, err := m.run("rm", "-f", "-i", "-t", "5", name); err != nil {
		log.Printf("vps: removing the older container %s: %v %s", name, err, lastLines(out, 1))
	}
}

// containerMachine is the machine a VPS container was made by ("" when
// there is no such container, or it says nothing).
func (m *vpsManager) containerMachine(name string) string {
	out, err := m.run("container", "inspect", "--format", `{{index .Config.Labels "`+vpsMachineLabel+`"}}`, name)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// setAside moves an older disk of VPS id out of the way: its container goes,
// its disk is let go of (unmounted; its device disconnected), and its folder
// is renamed <id>.old-g<gen>-<unix>, kept setAsideKeep.
func (m *vpsManager) setAside(id string, d vpsDisk, gen int64, why string) error {
	m.dropContainer(id)
	if m.server(id) != nil {
		if err := m.unmountDisk(d.mnt); err != nil {
			return err
		}
		if err := m.detach(id, d, true); err != nil {
			log.Printf("vps: %s: letting its older disk's device go: %v", id, err)
		}
	} else {
		if m.nbdOn() {
			// A device of the older disk that no agent serves any more (its
			// agent stopped): what the kernel still holds for it goes. That
			// disk is older than the copies anyway.
			if idx, _ := nbd.FindDevice(nbdIdentifier(id)); idx >= 0 {
				log.Printf("vps: %s: letting go of nbd%d, the device of its older disk", id, idx)
				if !releaseDevice(id, idx) {
					log.Printf("vps: %s: nbd%d is still held: its next disk gets a device once it is free", id, idx)
				}
			}
		}
		if err := m.unmountDisk(d.mnt); err != nil {
			return err
		}
	}
	to := fmt.Sprintf("%s%s%d-%d", d.dir, asideMark, gen, time.Now().Unix())
	if err := os.Rename(d.dir, to); err != nil {
		return err
	}
	syncDir(filepath.Dir(d.dir))
	os.WriteFile(filepath.Join(to, "aside.txt"), []byte(why+"\n"), 0o600)
	log.Printf("vps: %s: its older disk (placement %d) is set aside as %s and kept %s: %s", id, gen, filepath.Base(to), setAsideKeep, why)
	return nil
}

// asideDirs lists the set-aside disks in the store: of VPS id, or of every
// VPS when id is "".
func (m *vpsManager) asideDirs(id string) []string {
	m.mu.Lock()
	st := m.store
	m.mu.Unlock()
	if st == nil {
		return nil
	}
	pattern := "*" + asideMark + "*"
	if id != "" {
		pattern = id + asideMark + "*"
	}
	out, _ := filepath.Glob(filepath.Join(st.Dir, pattern))
	return out
}

// asideSince is when a set-aside disk was set aside (from its name).
func asideSince(dir string) (time.Time, bool) {
	i := strings.LastIndexByte(dir, '-')
	if i < 0 || !strings.Contains(filepath.Base(dir), asideMark) {
		return time.Time{}, false
	}
	sec, err := strconv.ParseInt(dir[i+1:], 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(sec, 0), true
}

// reclaimBelowMB: with less room than this free in the store, set-aside
// disks are deleted before their day is up, oldest first.
const reclaimBelowMB = 5 << 10

// reclaim deletes set-aside disks, oldest first, while the store has less
// than needMB free. A leftover (the disk of a VPS that moved away) is never
// touched here: it may be the newest disk its VPS has, and the control plane
// says when it goes.
func (m *vpsManager) reclaim(needMB int) {
	m.mu.Lock()
	st := m.store
	m.mu.Unlock()
	if st == nil || needMB <= 0 || st.FreeMB() >= needMB {
		return
	}
	dirs := m.asideDirs("")
	sort.Slice(dirs, func(i, j int) bool {
		a, _ := asideSince(dirs[i])
		b, _ := asideSince(dirs[j])
		return a.Before(b)
	})
	for _, dir := range dirs {
		free := st.FreeMB()
		if free >= needMB {
			return
		}
		if err := os.RemoveAll(dir); err != nil {
			log.Printf("vps: deleting the set-aside disk %s: %v", filepath.Base(dir), err)
			continue
		}
		m.noteDeleted()
		log.Printf("vps: the store is short of room (%d MB free): the set-aside disk %s is deleted before its time", free, filepath.Base(dir))
	}
}

// sweepAside deletes set-aside disks older than setAsideKeep.
func (m *vpsManager) sweepAside(now time.Time) {
	for _, dir := range m.asideDirs("") {
		if at, ok := asideSince(dir); ok && now.Sub(at) >= setAsideKeep {
			if err := os.RemoveAll(dir); err != nil {
				log.Printf("vps: deleting the set-aside disk %s: %v", filepath.Base(dir), err)
				continue
			}
			m.noteDeleted()
			log.Printf("vps: the set-aside disk %s is deleted (kept %s)", filepath.Base(dir), setAsideKeep)
		}
	}
}
