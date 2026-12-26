package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

func TestVPSFencedAt(t *testing.T) {
	now := time.Now()
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	for _, c := range []struct {
		name    string
		sync    int64
		lease   time.Time
		started time.Time
		want    bool
	}{
		{"answered just now", ago(5 * time.Second).UnixMilli(), time.Time{}, ago(time.Hour), false},
		{"not for two minutes", ago(2 * time.Minute).UnixMilli(), ago(time.Second), ago(time.Hour), true},
		{"just started, the last agent heard it 10 s ago", 0, ago(10 * time.Second), ago(time.Second), false},
		{"just started, the last agent heard it 5 minutes ago", 0, ago(5 * time.Minute), ago(time.Second), true},
		{"just started, no beat at all", 0, time.Time{}, ago(time.Second), false},
		{"no answer since it started 2 minutes ago, no beat", 0, time.Time{}, ago(2 * time.Minute), true},
	} {
		if got := vpsFencedAt(c.sync, c.lease, c.started, now); got != c.want {
			t.Errorf("%s: fenced = %v, want %v", c.name, got, c.want)
		}
	}
}

// Each answer moves the beat; an agent that starts long after the last one
// keeps its VPSs fenced until the control plane answers it.
func TestBeatAndLease(t *testing.T) {
	dir := t.TempDir()
	a := New(Config{StateDir: dir})
	a.apply(proto.SyncResponse{Version: 1})
	beat, ok := readBeat(dir)
	if !ok || time.Since(beat) > 5*time.Second {
		t.Fatalf("beat after an answer: %v %v", beat, ok)
	}
	if a.vpsFenced() {
		t.Fatal("fenced right after an answer")
	}

	// The computer stays up, the agent is away for 5 minutes, then starts.
	old := time.Now().Add(-5 * time.Minute)
	os.Chtimes(fenceBeatPath(dir), old, old)
	b := New(Config{StateDir: dir})
	lease, _ := readBeat(dir)
	b.leaseFrom = lease
	if !b.vpsFenced() {
		t.Fatal("an agent away for 5 minutes isn't fenced before the control plane answers")
	}
	b.apply(proto.SyncResponse{Version: 1})
	if b.vpsFenced() {
		t.Fatal("still fenced after the control plane answered")
	}
}

// fakeFenceRT stands in for podman for the fence keeper: `ps` prints the file
// running (the running VPS containers' names), `pause` takes the name out of
// it; every call goes into calls.
const fakeFenceRT = `#!/bin/bash
D=$(dirname "$0")
echo "$*" >> "$D/calls"
case "$1" in
  ps) cat "$D/running" 2>/dev/null ;;
  pause) grep -vx "$2" "$D/running" > "$D/running.new"; mv "$D/running.new" "$D/running" ;;
esac
exit 0
`

func TestFenceKeeper(t *testing.T) {
	rt := t.TempDir()
	bin := filepath.Join(rt, "podman")
	os.WriteFile(bin, []byte(fakeFenceRT), 0o755)
	calls := func() string { b, _ := os.ReadFile(filepath.Join(rt, "calls")); return string(b) }
	state := t.TempDir()
	os.WriteFile(filepath.Join(state, "identity.json"), []byte(`{"machine_id":"m-1","token":"x"}`), 0o600)
	os.WriteFile(filepath.Join(rt, "running"), []byte("fyp-vps-v-1\nfyp-vps-v-2\n"), 0o644)
	k := &fenceKeeper{stateDir: state, bin: bin, machine: "m-1"}
	ctx := context.Background()

	// No beat yet: nothing is asked.
	if k.once(ctx, time.Now()) || calls() != "" {
		t.Fatalf("no beat: %q", calls())
	}
	// A fresh beat: nothing is asked either.
	touchFile(fenceBeatPath(state), time.Now())
	if k.once(ctx, time.Now()) || calls() != "" {
		t.Fatalf("fresh beat: %q", calls())
	}
	// The agent hasn't heard from the control plane for over vpsFence: this
	// machine's running VPSs pause.
	old := time.Now().Add(-vpsFence - 10*time.Second)
	os.Chtimes(fenceBeatPath(state), old, old)
	if k.once(ctx, time.Now()) {
		t.Fatal("done while VPSs ran")
	}
	c := calls()
	for _, want := range []string{"ps --filter label=fyp.vpsmachine=m-1 --filter status=running", "pause fyp-vps-v-1", "pause fyp-vps-v-2"} {
		if !strings.Contains(c, want) {
			t.Fatalf("no %q in\n%s", want, c)
		}
	}
	// Nothing left running, and the agent still away: the keeper stops.
	if !k.once(ctx, time.Now()) {
		t.Fatal("not done with nothing left to fence")
	}
	// The machine left Meshly (identity gone): it stops too.
	os.WriteFile(filepath.Join(rt, "running"), []byte("fyp-vps-v-1\n"), 0o644)
	os.Remove(filepath.Join(state, "identity.json"))
	os.Remove(filepath.Join(rt, "calls"))
	if !k.once(ctx, time.Now()) || calls() != "" {
		t.Fatalf("identity gone: %q", calls())
	}
}

func TestFenceTargets(t *testing.T) {
	got := fenceTargets("fyp-vps-v-1\n\n  fyp-vps-v-2 \nsomething-else\n")
	if strings.Join(got, ",") != "fyp-vps-v-1,fyp-vps-v-2" {
		t.Fatalf("fenceTargets = %v", got)
	}
}
