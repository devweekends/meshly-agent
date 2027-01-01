package agent

import (
	"errors"
	"strings"
	"testing"
)

func TestSyncErrorKnowsARemovedMachine(t *testing.T) {
	if err := syncError(401, "unknown machine token"); !errors.Is(err, errRemoved) {
		t.Fatalf("401 unknown machine token: got %v, want errRemoved", err)
	}
	// The same words as before, so logs and meshly status read as they did.
	if got := errRemoved.Error(); got != "control plane said 401: unknown machine token" {
		t.Fatalf("errRemoved says %q", got)
	}
	for _, c := range []struct {
		status int
		msg    string
	}{{401, "something else"}, {403, "unknown machine token"}, {500, "boom"}} {
		if err := syncError(c.status, c.msg); errors.Is(err, errRemoved) {
			t.Errorf("%d %q: counted as removed", c.status, c.msg)
		}
	}
}

func TestRemovedHelpSaysHowToJoinAgain(t *testing.T) {
	a := New(Config{StateDir: t.TempDir()})
	a.id.MachineID = "m-7aebd92b"
	if got := a.removedHelp(); !strings.Contains(got, "m-7aebd92b") || !strings.Contains(got, "sudo meshly join --key NEW_KEY") {
		t.Fatalf("a server's help: %q", got)
	}
	a.cfg.RailpackBin = "/usr/local/bin/railpack"
	if got := a.removedHelp(); !strings.Contains(got, "sudo meshly join --builder --key NEW_KEY") {
		t.Fatalf("a builder's help: %q", got)
	}
}
