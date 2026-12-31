package agent

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// testCopyKey is a VPS's copy key, as a spec brings it.
var testCopyKey = base64.StdEncoding.EncodeToString(make([]byte, 32))

// fencedHub is a hub that says another machine has every VPS now.
func fencedHub(t *testing.T) *hubClient {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(proto.VPSCopyAnswer{Error: "fenced"})
	}))
	t.Cleanup(srv.Close)
	return &hubClient{base: srv.URL, token: "t", http: srv.Client()}
}

// What round 2 of the VPS move test found (report of 2026-12-27, run on
// 2026-12-28): O-15 to O-20.

// O-15: a VPS that has copies is never made blank. Without the key to open
// them (the control plane's SECRETS_KEY changed) it fails with the reason,
// and what a restore of it had fetched stays.
func TestVPSWithSealedCopiesIsNotMadeBlank(t *testing.T) {
	f := newFakeRT(t)
	m := newTestVPSManager(t, f)
	d, _ := m.disk("v-1")
	os.MkdirAll(d.dir, 0o700)
	st, _ := restorePaths(d.dir)
	os.WriteFile(st, []byte("{}"), 0o600)
	os.WriteFile(d.img, []byte("half a restore"), 0o600)
	spec := proto.VPSSpec{ID: "v-1", Name: "box", Image: "docker.io/library/ubuntu:24.04", CPUMilli: 500, MemMB: 512, DiskMB: 64,
		Power: proto.VPSOn, Generation: 2, CopySeq: 7} // and no CopyKey
	m.reconcile([]proto.VPSSpec{spec}, nil, true, false, false)
	settle(t, m)
	r, _ := reportOf(m.reports([]proto.VPSSpec{spec}, nil), "v-1")
	if r.State != proto.VPSFailed || !strings.Contains(r.Error, "SECRETS_KEY") || !strings.Contains(r.Error, "copy 7") {
		t.Fatalf("a VPS whose copies don't open: %+v", r)
	}
	if b, err := os.ReadFile(d.img); err != nil || string(b) != "half a restore" || !hasRestore(d.dir) {
		t.Fatalf("what its restore had fetched is gone: %v %q", err, b)
	}
	if c := f.calls(); exists(d.ready) || strings.Contains(c, "create --name") {
		t.Fatalf("made all the same:\n%s", c)
	}

	// An older disk of it here isn't set aside for a disk that can't be
	// made: it may be all that is left of it.
	old := ownedDisk(t, m, "v-2", 1, 4)
	os.WriteFile(filepath.Join(old.dir, "marker"), []byte("laptop-1 wrote this"), 0o600)
	spec2 := spec
	spec2.ID, spec2.Name, spec2.Generation, spec2.AdoptGen = "v-2", "box2", 3, 2
	m.reconcile([]proto.VPSSpec{spec, spec2}, nil, true, false, false)
	settle(t, m)
	if r, _ := reportOf(m.reports([]proto.VPSSpec{spec2}, nil), "v-2"); r.State != proto.VPSFailed || !strings.Contains(r.Error, "SECRETS_KEY") {
		t.Fatalf("a VPS whose copies don't open, with an older disk here: %+v", r)
	}
	if b, err := os.ReadFile(filepath.Join(old.dir, "marker")); err != nil || string(b) != "laptop-1 wrote this" || len(m.asideDirs("v-2")) != 0 {
		t.Fatalf("its older disk was moved: %v %q, set aside %v", err, b, m.asideDirs("v-2"))
	}
}

// O-16: the disk of a VPS not listed here whose takeover fails is tried
// again only after vpsRetry, and orphanTries times at most, not every pass
// with no end. Listed here again, it is taken over as before.
func TestUnlistedDiskTakeoverGivesUp(t *testing.T) {
	f := newFakeRT(t)
	m := newTestVPSManager(t, f)
	m.useNBD = true
	d := orphanDisk(t, m, "v-2", 3)
	m.mounted = func(dir string) bool { return dir == d.mnt }
	tries := 0
	m.takeOver = func(proto.VPSSpec, vpsDisk) error {
		tries++
		return errors.New("nbd2 can't be taken over (nbd: reconfigure: invalid argument), and is still held")
	}
	try := func(specs []proto.VPSSpec) int {
		m.takeOverOrphans(specs)
		settle(t, m)
		return tries
	}
	if n := try(nil); n != 1 {
		t.Fatalf("not taken over: %d tries", n)
	}
	if n := try(nil); n != 1 {
		t.Fatalf("tried again at once: %d tries", n)
	}
	for want := 2; want <= orphanTries; want++ {
		m.mu.Lock()
		m.failedAt["v-2"] = time.Now().Add(-vpsRetry)
		m.mu.Unlock()
		if n := try(nil); n != want {
			t.Fatalf("after vpsRetry: %d tries, want %d", n, want)
		}
	}
	m.mu.Lock()
	m.failedAt["v-2"] = time.Now().Add(-time.Hour)
	m.mu.Unlock()
	if n := try(nil); n != orphanTries {
		t.Fatalf("not left after %d tries: %d", orphanTries, n)
	}
	if n := try([]proto.VPSSpec{{ID: "v-2", Name: "box", Power: proto.VPSOn, Generation: 3}}); n != orphanTries+1 {
		t.Fatalf("listed here again, it isn't taken over: %d tries", n)
	}
}

// O-17: a VPS listed here again doesn't show the error it had here before
// it left; one that stayed listed keeps its error until its next try.
func TestReturningVPSForgetsItsOldError(t *testing.T) {
	f := newFakeRT(t)
	m := newTestVPSManager(t, f)
	spec := func(id string) proto.VPSSpec {
		return proto.VPSSpec{ID: id, Name: id, Image: "docker.io/library/ubuntu:24.04", CPUMilli: 500, MemMB: 512,
			Power: proto.VPSOn, Generation: 2}
	}
	old := "creating: mkdir /x/vps-store/v-1: operation not permitted"
	m.mu.Lock()
	m.lastListed = map[string]bool{"v-2": true} // v-1 had left, v-2 hadn't
	for _, id := range []string{"v-1", "v-2"} {
		m.errs[id], m.failedAt[id], m.failPower[id] = old, time.Now(), proto.VPSOn
	}
	m.mu.Unlock()
	specs := []proto.VPSSpec{spec("v-1"), spec("v-2")}
	m.reconcile(specs, nil, true, false, false)
	settle(t, m)
	rs := m.reports(specs, nil)
	if r, _ := reportOf(rs, "v-1"); strings.Contains(r.Error, "operation not permitted") {
		t.Fatalf("its error from before it left shows: %+v", r)
	}
	if r, _ := reportOf(rs, "v-2"); r.State != proto.VPSFailed || r.Error != old {
		t.Fatalf("a VPS that stayed listed lost its error: %+v", r)
	}
}

// O-20: the agent and its fence keeper may pause a VPS in the same second;
// the runtime's "already so" is no failure.
func TestPausedAlready(t *testing.T) {
	for _, c := range []struct {
		out      string
		on, want bool
	}{
		{`Error: "fyp-vps-v-1" is already paused: container state improper`, true, true},
		{`Error: "fyp-vps-v-1" is not paused, can't unpause: container state improper`, false, true},
		{`Error: no container with name or ID "fyp-vps-v-1" found: no such container`, true, false},
		{`Error: "fyp-vps-v-1" is already paused: container state improper`, false, false},
	} {
		if got := pausedAlready(c.out, c.on); got != c.want {
			t.Errorf("pausedAlready(%q, %v) = %v", c.out, c.on, got)
		}
	}
}

// O-18 and O-19: after a while with no answer, a sync asks for one at once
// (a version no state has), and a held sync isn't ended early, so one
// finishes long before the VPSs would pause.
func TestSyncAfterSilence(t *testing.T) {
	now := time.Now()
	ago := func(d time.Duration) int64 { return now.Add(-d).UnixMilli() }
	if v := haveVersion(5, 0, now); v != -1 {
		t.Errorf("no answer yet: says it has %d", v)
	}
	if v := haveVersion(5, ago(2*time.Second), now); v != 5 {
		t.Errorf("answered 2 s ago: says it has %d", v)
	}
	if v := haveVersion(5, ago(answerNowAfter), now); v != -1 {
		t.Errorf("no answer for %s: says it has %d", answerNowAfter, v)
	}
	if cutAllowed(0, now) || !cutAllowed(ago(time.Second), now) || cutAllowed(ago(cutQuiet), now) {
		t.Error("a held sync is ended early only within cutQuiet of the last answer")
	}
	if cutQuiet >= answerNowAfter || answerNowAfter+10*time.Second >= vpsFence { // 10 s: the control plane's hold
		t.Errorf("cutQuiet %s, answerNowAfter %s: a sync must finish well inside vpsFence %s", cutQuiet, answerNowAfter, vpsFence)
	}
}
