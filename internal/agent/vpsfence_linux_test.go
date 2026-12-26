//go:build linux

package agent

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// A new fence keeper takes over from an older one: the older one is asked to
// stop, and its lock is the new one's once it has. A process that only has
// the older one's number now is left alone.
func TestFenceKeeperTakesOver(t *testing.T) {
	state := t.TempDir()
	first, err := takeFenceLock(state)
	if err != nil {
		t.Fatal(err)
	}
	// Some other program with the number in the pid file: never signalled.
	other := exec.Command("sleep", "30")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	defer other.Process.Kill()
	os.WriteFile(fencePIDPath(state), []byte(strconv.Itoa(other.Process.Pid)+"\n"), 0o600)
	if isFenceKeeper(other.Process.Pid, state) || fenceKeeperRunning(state) {
		t.Fatal("sleep taken for a fence keeper")
	}

	// The older keeper: stops on SIGTERM, and its lock goes with it.
	old := exec.Command("sh", "-c", "sleep 30; : -vps-fence "+state, "-vps-fence", state)
	if err := old.Start(); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(fencePIDPath(state), []byte(strconv.Itoa(old.Process.Pid)+"\n"), 0o600)
	// A process's command line shows a moment after it starts.
	for i := 0; i < 200 && !fenceKeeperRunning(state); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if !fenceKeeperRunning(state) {
		t.Fatal("the older keeper isn't seen")
	}
	go func() {
		old.Wait()
		first.Close()
	}()
	start := time.Now()
	second, err := takeFenceLock(state)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if time.Since(start) > 5*time.Second {
		t.Fatalf("took %s", time.Since(start))
	}
	if syscall.Kill(other.Process.Pid, 0) != nil {
		t.Fatal("the other program was stopped")
	}
}
