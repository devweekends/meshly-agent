package agent

import (
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// The store in an XFS image gives its free room back a minute after a disk
// is deleted, and once a day; never while a trim runs, never a store on the
// machine's own disk.
func TestStoreTrimmed(t *testing.T) {
	f := newFakeRT(t)
	m := newTestVPSManager(t, f)
	m.trimAt = time.Now().Add(trimFirst - trimEvery) // as a new agent has it
	var trims atomic.Int32
	release := make(chan struct{})
	m.trim = func(string) error { trims.Add(1); <-release; return nil }
	wait := func(n int32) {
		t.Helper()
		for i := 0; i < 200 && trims.Load() != n; i++ {
			time.Sleep(5 * time.Millisecond)
		}
		if got := trims.Load(); got != n {
			t.Fatalf("trims = %d, want %d", got, n)
		}
	}

	// On the machine's own disk: never.
	m.noteDeleted()
	m.mu.Lock()
	m.deletedAt = time.Now().Add(-time.Hour)
	m.mu.Unlock()
	m.trimIfDue()
	wait(0)

	// In an XFS image: not right after the agent starts...
	m.store.Image = filepath.Join(t.TempDir(), "vps-store.xfs")
	m.mu.Lock()
	m.trimWanted = false
	m.mu.Unlock()
	m.trimIfDue()
	wait(0)

	// ...nor at once after a deletion, but a minute after it.
	m.noteDeleted()
	m.trimIfDue()
	wait(0)
	m.mu.Lock()
	m.deletedAt = time.Now().Add(-2 * trimAfterDelete)
	m.mu.Unlock()
	m.trimIfDue()
	wait(1)
	m.trimIfDue() // one runs: no second
	close(release)
	for i := 0; i < 200; i++ {
		m.mu.Lock()
		busy := m.trimming
		m.mu.Unlock()
		if !busy {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	m.trimIfDue() // done, and nothing deleted since: not again
	wait(1)

	// A day later: again.
	m.mu.Lock()
	m.trimAt = time.Now().Add(-trimEvery - time.Minute)
	m.mu.Unlock()
	m.trimIfDue()
	wait(2)
}

// Deleting a VPS asks for a trim.
func TestRemoveAsksForTrim(t *testing.T) {
	f := newFakeRT(t)
	m := newTestVPSManager(t, f)
	readyDisk(t, m, "v-1")
	if err := m.remove("v-1"); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	wanted := m.trimWanted
	m.mu.Unlock()
	if !wanted {
		t.Fatal("a deleted disk asked for no trim")
	}
}
