package agent

import (
	"context"
	"fmt"
	"log"
	"os/exec"
	"strings"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/vpsdisk"
)

// The VPS store gives its free room back (O-8 in the VPS move test of
// 2026-12-25). When the store is an XFS filesystem in a sparse file (on a
// machine whose own disk can't clone files, such as WSL's), the room its
// disks free stays taken in that file: nothing tells the file. Deleted and
// moved-away disks, restores and set-aside disks made it climb towards its
// full size and stay there, and on WSL the machine's own disk file never
// shrinks either. So the agent trims the store (fstrim punches the free room
// out of the file): a minute after a disk is deleted, and once a day. Only
// free runs of 1 MB or more: fewer, larger holes, and most of the room.

const (
	trimEvery       = 24 * time.Hour
	trimAfterDelete = time.Minute      // after a deletion: several in a row make one trim
	trimFirst       = 15 * time.Minute // after the agent starts: once its VPSs are up
)

// trimStore gives the free room of the store at dir back to the disk under it.
func trimStore(dir string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "fstrim", "--minimum", "1M", dir).CombinedOutput()
	if err != nil {
		return fmt.Errorf("fstrim: %v %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// noteDeleted says a disk, or a set-aside one, left the store: the store is
// trimmed soon.
func (m *vpsManager) noteDeleted() {
	m.mu.Lock()
	m.trimWanted, m.deletedAt = true, time.Now()
	m.mu.Unlock()
}

// trimIfDue trims the store when that is due: in the background, one trim at
// a time. Only a store in an XFS image: one on the machine's own disk is the
// system's to trim.
func (m *vpsManager) trimIfDue() {
	now := time.Now()
	m.mu.Lock()
	st := m.store
	due := st != nil && st.Image != "" && !m.trimming &&
		((m.trimWanted && now.Sub(m.deletedAt) >= trimAfterDelete) || now.Sub(m.trimAt) >= trimEvery)
	if due {
		m.trimming, m.trimWanted, m.trimAt = true, false, now
	}
	m.mu.Unlock()
	if !due {
		return
	}
	go func() {
		before := vpsdisk.UsedMB(st.Image)
		err := m.trim(st.Dir)
		m.mu.Lock()
		m.trimming = false
		m.mu.Unlock()
		if err != nil {
			log.Printf("vps: giving the VPS store's free room back to the machine's disk: %v", err)
			return
		}
		if freed := before - vpsdisk.UsedMB(st.Image); freed > 0 {
			log.Printf("vps: the VPS store gave %d MB back to the machine's disk (fstrim, %s)", freed, time.Since(now).Round(time.Second))
		}
	}()
}
