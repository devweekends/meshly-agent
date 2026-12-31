package agent

// Copies of sandbox volumes (decision 0067), so that a volume outlives the
// machine that keeps it. Every volumeCopyEvery, for each volume the control
// plane lists (proto.SyncResponse.VolumeCopies) whose file changed since its
// last copy, the agent does what it does for a VPS's disk (copies.go):
//
//  1. photographs the file (a reflink clone, next.img): Firecracker's
//     writes before it are in it, those after it are not, as after a power
//     cut. No guest op is needed: ext4 recovers from that, as it would on
//     the machine itself;
//  2. finds the blocks that changed since base.img, the photo the newest
//     copy was made from (none: the whole volume, a "full" copy);
//  3. seals them with the volume's key and uploads them (sendBlocks), then
//     records the copy, built on the copy base.img is;
//  4. keeps next.img as the new base.img.
//
// Its folder, store/volume-copies/<id>, keeps base.img and copy.json: which
// copy base.img is, at which placement (generation), and the file's time
// and size at the photo. A volume that moved here from a machine that is
// gone (LabVolume.Restore) is made from its newest copy in the same folder
// (restoreInto, which goes on from what a try cut short left) and then
// moved in place of its file: its copies go on from that copy.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
	"github.com/devweekends/meshly-control-plane/pkg/vpsdisk"
)

const (
	// volumeCopyEvery: a volume whose file changed is copied this often.
	volumeCopyEvery = time.Minute
	// volumeCopyTick: how often the loop looks; it looks at once when a
	// sandbox with volumes stops (copyKick).
	volumeCopyTick = 15 * time.Second
)

// volumeCopyState is copy.json: which copy base.img is, at which placement,
// and the volume's file's time and size when its photo was taken.
type volumeCopyState struct {
	Generation int64 `json:"generation"`
	Seq        int64 `json:"seq"`
	Mod        int64 `json:"mod,omitempty"` // UnixNano
	Size       int64 `json:"size,omitempty"`
}

// volumeCopies is what the copy loop remembers of each volume: when it last
// tried, and how that went.
type volumeCopies struct {
	mu   sync.Mutex
	last map[string]time.Time
	errs map[string]string
}

func (m *labManager) volumeCopyDir(id string) string {
	return filepath.Join(m.store.Dir, "volume-copies", filepath.Base(id))
}

// canSandboxCopies reports whether this machine can copy volumes and make
// them from copies: it gives sandboxes volumes, has the control plane's copy
// endpoints, and its store clones files (checked once, when it is open). A
// machine that can stops its sandboxes that start again elsewhere when it
// loses the control plane (labsLoop): proto.HostInfo.SandboxCopies says both.
func (m *labManager) canSandboxCopies() bool {
	if m == nil || !m.canSandboxVolumes() || m.copier == nil || m.copier.hub == nil {
		return false
	}
	m.mu.Lock()
	open, store := m.opened, m.store
	m.mu.Unlock()
	if !open || store == nil {
		return false
	}
	m.reflinkOnce.Do(func() {
		if err := vpsdisk.CanReflink(store.Dir); err != nil {
			log.Printf("labs: volumes' copies need a store that clones files: %v", err)
			return
		}
		m.reflinkOK = true
	})
	return m.reflinkOK
}

func loadVolumeCopyState(dir string) (volumeCopyState, bool) {
	var st volumeCopyState
	b, err := os.ReadFile(filepath.Join(dir, "copy.json"))
	if err != nil || json.Unmarshal(b, &st) != nil {
		return st, false
	}
	return st, true
}

func saveVolumeCopyState(dir string, st volumeCopyState) error {
	b, _ := json.Marshal(st)
	return writeDurably(filepath.Join(dir, "copy.json"), b)
}

// forgetVolumeBase drops base.img: the next copy is a full one, built on seq.
func forgetVolumeBase(dir string, gen, seq int64) {
	os.Remove(filepath.Join(dir, "base.img"))
	saveVolumeCopyState(dir, volumeCopyState{Generation: gen, Seq: seq})
}

// copyVolume sends one copy of a volume, if its file changed since the last.
func (m *labManager) copyVolume(ctx context.Context, vc proto.VolumeCopy) error {
	if !volumeIDRe.MatchString(vc.ID) || !strings.HasPrefix(vc.ID, proto.VolumeIDPrefix) {
		return fmt.Errorf("%q isn't a volume's id", vc.ID)
	}
	key, err := decodeCopyKey(vc.CopyKey)
	if err != nil {
		return err
	}
	hub := m.copier.hub
	file := m.volumeFile(vc.ID)
	fi, err := os.Stat(file)
	if err != nil {
		return nil // not here (yet): nothing to copy
	}
	dir := m.volumeCopyDir(vc.ID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	baseImg, nextImg := filepath.Join(dir, "base.img"), filepath.Join(dir, "next.img")
	base := vc.CopySeq
	var prev []vpsdisk.Extent
	st, ok := loadVolumeCopyState(dir)
	switch {
	case ok && st.Generation == vc.Generation:
		base = st.Seq // the list's CopySeq may lag behind the copies this machine sent
		if exists(baseImg) {
			if st.Mod == fi.ModTime().UnixNano() && st.Size == fi.Size() {
				return nil // unchanged since its last photo
			}
			if prev, err = vpsdisk.Extents(baseImg); err != nil {
				prev = nil
			}
		}
	case ok:
		os.Remove(baseImg) // an older placement's: of no copy now
	}
	full := prev == nil
	started := time.Now()
	// Its time first: a write while the photo is taken shows as a change
	// next time, never as none.
	mod, size := fi.ModTime().UnixNano(), fi.Size()
	os.Remove(nextImg)
	if err := vpsdisk.Clone(file, nextImg); err != nil {
		return err
	}
	defer os.Remove(nextImg) // unless it became base.img
	next, err := vpsdisk.Extents(nextImg)
	if err != nil {
		return err
	}
	blocks := vpsdisk.Changed(prev, next, size)
	if !full && len(blocks) > 0 {
		if blocks, err = reallyChanged(baseImg, nextImg, blocks); err != nil {
			return err
		}
	}
	if !full && len(blocks) == 0 {
		a, err := hub.commit(ctx, vc.ID, proto.VPSCopy{Generation: vc.Generation, Seq: base, Base: base, Unchanged: true})
		if errors.Is(err, errBase) {
			forgetVolumeBase(dir, vc.Generation, a.CopySeq)
		}
		if err != nil {
			return err
		}
		return saveVolumeCopyState(dir, volumeCopyState{Generation: vc.Generation, Seq: base, Mod: mod, Size: size})
	}
	seq := base + 1
	packs, zeros, sent, err := sendBlocks(ctx, hub, vc.ID, vc.Generation, seq, key, nextImg, blocks)
	if err != nil {
		return err
	}
	// The photo on disk before the copy is recorded, as a VPS's (takeCopy).
	if pf, err := os.Open(nextImg); err == nil {
		pf.Sync()
		pf.Close()
	}
	a, err := hub.commit(ctx, vc.ID, proto.VPSCopy{Generation: vc.Generation, Seq: seq, Base: base, Full: full, Packs: packs, Zeros: zeros})
	if errors.Is(err, errBase) {
		forgetVolumeBase(dir, vc.Generation, a.CopySeq)
	}
	if err != nil {
		return err
	}
	if err := os.Rename(nextImg, baseImg); err != nil {
		forgetVolumeBase(dir, vc.Generation, seq)
		return err
	}
	syncDir(dir)
	if err := saveVolumeCopyState(dir, volumeCopyState{Generation: vc.Generation, Seq: seq, Mod: mod, Size: size}); err != nil {
		return err
	}
	if full || sent > 8<<20 {
		kind := "copy"
		if full {
			kind = "full copy"
		}
		log.Printf("labs: volume %s: %s %d sent: %d blocks, %d KB sealed, in %s", vc.ID, kind, seq, len(blocks), sent>>10,
			time.Since(started).Round(100*time.Millisecond))
	}
	return nil
}

// copyVolumes sends the copies that are due: every volumeCopyEvery, or at
// once when kicked (a sandbox with volumes stopped).
func (m *labManager) copyVolumes(ctx context.Context, list []proto.VolumeCopy, kicked bool) {
	if !m.canSandboxCopies() {
		return
	}
	c := &m.volCopies
	for _, vc := range list {
		if ctx.Err() != nil {
			return
		}
		c.mu.Lock()
		if c.last == nil {
			c.last, c.errs = map[string]time.Time{}, map[string]string{}
		}
		due := kicked || time.Since(c.last[vc.ID]) >= volumeCopyEvery
		if due {
			c.last[vc.ID] = time.Now()
		}
		c.mu.Unlock()
		if !due {
			continue
		}
		err := m.copyVolume(ctx, vc)
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		c.mu.Lock()
		changed := c.errs[vc.ID] != msg
		c.errs[vc.ID] = msg
		c.mu.Unlock()
		switch {
		case errors.Is(err, errFenced):
			if changed {
				log.Printf("labs: volume %s: another machine keeps it now: no more copies from here", vc.ID)
			}
		case err != nil && changed:
			log.Printf("labs: volume %s: copy failed (tried again in %s): %v", vc.ID, volumeCopyEvery, err)
		case err == nil && changed:
			log.Printf("labs: volume %s: copies work again", vc.ID)
		}
	}
}

// volumeCopyLoop sends volumes' copies while the control plane answers.
func (a *Agent) volumeCopyLoop(ctx context.Context) {
	if a.labs == nil {
		return
	}
	t := time.NewTicker(volumeCopyTick)
	defer t.Stop()
	for {
		kicked := false
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-a.labs.copyKick:
			kicked = true
		}
		a.mu.Lock()
		list := append([]proto.VolumeCopy(nil), a.desired.VolumeCopies...)
		fresh := a.vpsFresh && a.lastSyncOK > 0 && time.Since(time.UnixMilli(a.lastSyncOK)) < proto.SandboxRestartFence
		a.mu.Unlock()
		if fresh && len(list) > 0 {
			a.labs.copyVolumes(ctx, list, kicked)
		}
	}
}

// restoreVolume makes a volume that moved here from its newest copy
// (decision 0067): fetched into its copies' folder, kept as the base its
// next copies build on, then moved in place of its file. A try cut short
// goes on from what it left. progress hears how far it is.
func (m *labManager) restoreVolume(ctx context.Context, v proto.LabVolume, progress func(string)) error {
	if m.copier == nil || m.copier.hub == nil {
		return errors.New("this machine can't make volumes from their copies (its agent needs an update)")
	}
	if v.CopyKey == "" {
		return fmt.Errorf("its volume: %w", errCopiesSealed) // the control plane couldn't open its key (O-15)
	}
	key, err := decodeCopyKey(v.CopyKey)
	if err != nil {
		return fmt.Errorf("its volume's copies: %w", err)
	}
	file, dir := m.volumeFile(v.ID), m.volumeCopyDir(v.ID)
	disk := filepath.Join(dir, "disk.img")
	if st, ok := loadVolumeCopyState(dir); ok && st.Generation == v.Generation {
		if exists(disk) { // made, and cut short before it was moved in place
			if err := os.Rename(disk, file); err != nil {
				return err
			}
			syncDir(m.volumesDir())
		}
		if exists(file) {
			return nil // made here for this placement already
		}
		// Its file went: from the start.
		os.Remove(filepath.Join(dir, "base.img"))
		os.Remove(filepath.Join(dir, "copy.json"))
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(m.volumesDir(), 0o700); err != nil {
		return err
	}
	m.makeRoom()
	if free := m.store.FreeMB(); free < v.SizeMB+labStoreReserveMB {
		return fmt.Errorf("this machine's lab store has %.1f GB free, too little for a volume of %.0f GB", float64(free)/1024, float64(v.SizeMB)/1024)
	}
	mp, err := m.copier.copyMapOf(ctx, v.ID, v.Generation)
	if err != nil {
		return fmt.Errorf("its volume's newest copy: %w", err)
	}
	if mp.Seq == 0 || mp.DiskMB != v.SizeMB {
		return fmt.Errorf("its volume has no copy to be made from (copy %d of %d MB)", mp.Seq, mp.DiskMB)
	}
	start := time.Now()
	if _, err := m.copier.restoreInto(ctx, proto.VPSSpec{ID: v.ID, Name: v.ID}, v.Generation, key, dir, mp, func(p string, _ int64) {
		progress(p)
	}); err != nil {
		return fmt.Errorf("making its volume from its newest copy: %w", err)
	}
	// The base its next copies build on, the placement it is made for, then
	// in place: each step is on disk before the next (a power cut between
	// any two is healed by the next try).
	if err := vpsdisk.Clone(disk, filepath.Join(dir, "base.img")); err != nil {
		return err
	}
	fi, err := os.Stat(disk)
	if err != nil {
		return err
	}
	if err := saveVolumeCopyState(dir, volumeCopyState{Generation: v.Generation, Seq: mp.Seq, Mod: fi.ModTime().UnixNano(), Size: fi.Size()}); err != nil {
		return err
	}
	dropRestore(dir)
	os.Remove(file)
	if err := os.Rename(disk, file); err != nil {
		return err
	}
	syncDir(m.volumesDir())
	syncDir(dir)
	log.Printf("labs: volume %s made from its copy %d (%d packs) in %s", v.ID, mp.Seq, len(mp.Packs), time.Since(start).Round(time.Second))
	return nil
}

// restartFenced is want without the sandboxes that start again elsewhere
// (LabSpec.Restart) once the control plane last answered (lastOK, in ms; 0:
// not since this agent started) over proto.SandboxRestartFence ago: this
// machine may be taken for gone then, and such a sandbox stops here before
// the control plane starts it elsewhere, so it never runs in two places.
func restartFenced(want []proto.LabSpec, lastOK int64, now time.Time) []proto.LabSpec {
	if lastOK == 0 || now.Sub(time.UnixMilli(lastOK)) <= proto.SandboxRestartFence {
		return want
	}
	return slices.DeleteFunc(want, func(s proto.LabSpec) bool { return s.Restart })
}
