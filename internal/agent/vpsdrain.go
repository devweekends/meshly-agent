package agent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// Planned moves (decision 0024). When its owner moves a VPS to another
// machine, its spec here says Drain: the VPS is stopped (and kept so), its
// disk closed cleanly, and one last copy is sent, which holds everything it
// saved. The report then says Drained, with that copy's number; the control
// plane moves the VPS once that copy is still the newest, and the other
// machine restores it from there. Nothing is lost.

// drainMark is a VPS drained here: for placement gen, copy seq holds all.
type drainMark struct {
	gen, seq int64
}

// drainTimeout bounds the last copy (a slow upload takes a while).
const drainTimeout = 30 * time.Minute

// drain sends a stopped VPS's last copy and marks it drained.
func (m *vpsManager) drain(s proto.VPSSpec) error {
	if m.hub == nil || s.CopyKey == "" {
		return errors.New("copies are off here: it can't move")
	}
	d, ok := m.disk(s.ID)
	if !ok || !exists(d.ready) {
		return errors.New("it has no disk here to send")
	}
	// Its disk is closed when it stops (its write log synced, its device let
	// go); a VPS stopped some other way may still have a disk server.
	if m.server(s.ID) != nil {
		if err := m.closeDisk(s.ID, d); err != nil {
			return fmt.Errorf("closing its disk: %w", err)
		}
	}
	// The photo of a stopped disk holds every write: the hub's write log,
	// if it has one, starts over after it (no batch of it can come after).
	last := s
	if last.LogSeq == 0 && loadDiskState(d).Mode == "nbd" {
		last.LogSeq = 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), drainTimeout)
	defer cancel()
	if err := m.takeCopy(ctx, last, d); err != nil {
		return fmt.Errorf("its last copy: %w", err)
	}
	st, ok := loadCopyState(d.state)
	if !ok || st.Generation != s.Generation {
		return errors.New("its last copy left no record")
	}
	m.mu.Lock()
	m.drained[s.ID] = drainMark{gen: s.Generation, seq: st.Seq}
	m.mu.Unlock()
	log.Printf("vps %s: stopped for its move, with everything it saved in copy %d", s.Name, st.Seq)
	return nil
}
