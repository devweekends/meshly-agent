package agent

import (
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// After an agent restart (incident 2026-12-24). When the agent stops, the
// disks it serves through NBD wait in the kernel: it holds their VPSs' I/O
// for nbdDeadConn, for the next agent to take the devices over. The agent
// that started next got stuck asking the runtime about its VPSs (behind a
// container whose disk nobody served), so it never took the disks over. Ten
// minutes later the kernel failed their I/O, their filesystems went
// read-only, and every start failed after that. So: the takeover comes
// before anything that asks the runtime, the listing has a time limit
// (listWait), and a disk that went read-only all the same is mended.

// mendEvery is how often a disk that keeps going read-only is mended.
const mendEvery = 10 * time.Minute

// takeOverOrphans takes over every disk here that is served through NBD,
// mounted, and has no server: its agent stopped while its VPS ran. Listed or
// not: an agent forgets its desired state when it stops (leave, agent.go),
// and the control plane may not answer in time. For a VPS not listed yet,
// what attach needs is on its disk. Taking a disk over starts nothing: it
// answers the I/O its VPS waits on.
func (m *vpsManager) takeOverOrphans(specs []proto.VPSSpec) {
	if m.stopping.Load() || !m.nbdOn() {
		return
	}
	m.mu.Lock()
	st := m.store
	m.mu.Unlock()
	if st == nil {
		return
	}
	entries, err := os.ReadDir(st.Dir)
	if err != nil {
		return
	}
	listed := map[string]proto.VPSSpec{}
	for _, s := range specs {
		listed[s.ID] = s
	}
	for _, e := range entries {
		id := e.Name()
		if !e.IsDir() || strings.Contains(id, asideMark) || m.server(id) != nil {
			continue
		}
		d, ok := m.disk(id)
		if !ok || loadDiskState(d).Mode != "nbd" || !m.mounted(d.mnt) {
			continue
		}
		s, ok := listed[id]
		if !ok {
			gen, _ := diskGeneration(d)
			s = proto.VPSSpec{ID: id, Generation: gen}
		}
		m.mu.Lock()
		if ok {
			delete(m.orphanFails, id)
		}
		// A disk not listed here whose takeover failed is tried again only
		// after vpsRetry, and orphanTries times at most: once a takeover
		// failed, its device is dead, and nothing can be lost by leaving it.
		// It was tried every pass, with no end (O-16 in the VPS move test of
		// 2026-12-28).
		n := m.orphanFails[id]
		wait := !ok && (n >= orphanTries || (n > 0 && time.Since(m.failedAt[id]) < vpsRetry))
		if m.busy[id] == "" && !wait {
			m.do(id, "attaching", func() error {
				err := m.takeOver(s, d)
				if !ok {
					m.noteOrphanTry(id, err)
				}
				return err
			})
		}
		m.mu.Unlock()
	}
}

// orphanTries is how often the disk of a VPS not listed here is taken over
// before the agent leaves it (takeOverOrphans).
const orphanTries = 3

// noteOrphanTry counts a failed takeover of the disk of a VPS not listed
// here, and says once when the agent leaves it.
func (m *vpsManager) noteOrphanTry(id string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err == nil {
		delete(m.orphanFails, id)
		return
	}
	m.orphanFails[id]++
	if m.orphanFails[id] == orphanTries {
		log.Printf("vps: %s isn't listed here, and its old disk's device can't be let go after %d tries (%v): "+
			"it is left as it is until this computer restarts, and its disk's files stay", id, orphanTries, err)
	}
}

// repairDisk mends VPS id's disk, whose filesystem went read-only: the
// kernel failed its I/O, or found an error in it. The VPS is stopped, its
// disk unmounted and let go, and e2fsck mends the image. That changes the
// image past the write log, so the disk's next server sends a photo first.
// The VPS then starts as any stopped one does.
func (m *vpsManager) repairDisk(id string) error {
	d, ok := m.disk(id)
	if !ok {
		return errors.New("this machine has no VPS store")
	}
	log.Printf("vps: %s: its disk went read-only: stopping it to mend its filesystem", id)
	name := vpsContainer(id)
	m.run("unpause", name)
	m.run("stop", "-t", vpsStopWait, name) // stopped already, or never made: the disk is what counts
	if err := m.closeDisk(id, d); err != nil {
		return fmt.Errorf("closing its disk: %w", err)
	}
	// closeDisk leaves a disk on a loop device mounted. e2fsck waits until
	// the kernel has let that go too (diskfree.go): it must never look at a
	// filesystem that is still mounted somewhere.
	if err := m.unmountImage(id, d); err != nil {
		return fmt.Errorf("unmounting its disk: %w", err)
	}
	if m.mounted(d.mnt) {
		return errors.New("its disk is still mounted")
	}
	out, err := m.checkDisk(d.img)
	if err != nil {
		return fmt.Errorf("its filesystem couldn't be mended (%v): restore a copy of it", err)
	}
	st := loadDiskState(d)
	st.Mended = true
	if err := saveDiskState(d, st); err != nil {
		return err
	}
	markChecked(id, d) // no second check when it opens (fscheck.go)
	log.Printf("vps: %s: its filesystem is mended (%s): it starts again", id, lastLines(out, 1))
	return nil
}
