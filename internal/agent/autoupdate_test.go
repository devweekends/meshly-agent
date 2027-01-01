package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNewerRelease(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"v0.2.1", "v0.2.0", true},
		{"v0.10.0", "v0.9.9", true},
		{"v1.0.0", "v0.99.99", true},
		{"v0.2.0", "v0.2.0", false},
		{"v0.2.0", "v0.2.1", false},
		{"v0.2.1", "dev (abc1234)", false},
		{"v0.2.1-3-gabc1234", "v0.2.0", false},
		{"v0.2.01", "v0.2.0", false},
		{"0.3.0", "v0.2.0", false},
	} {
		if got := newerRelease(c.a, c.b); got != c.want {
			t.Errorf("newerRelease(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

// updaterFor is an autoUpdater asking srv, with a clock the test moves.
func updaterFor(t *testing.T, latest string, own string) (*autoUpdater, *int, *time.Time, *int) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/desktop/latest" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`{"version":"` + latest + `","file":"Meshly.zip"}`))
	}))
	t.Cleanup(srv.Close)
	starts, busy := 0, 0
	clock := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	u := &autoUpdater{
		stateDir: t.TempDir(),
		cp:       srv.URL,
		own:      own,
		http:     srv.Client(),
		busy:     func() int { return busy },
		start:    func() error { starts++; return nil },
		now:      func() time.Time { return clock },
	}
	return u, &starts, &clock, &busy
}

func TestAutoUpdateStartsForANewerRelease(t *testing.T) {
	u, starts, _, _ := updaterFor(t, "v0.2.2", "v0.2.1")
	u.check(context.Background())
	if *starts != 1 {
		t.Fatalf("started %d updates, want 1", *starts)
	}
	// Still here on the next check, soon after: the update is under way.
	u.check(context.Background())
	if *starts != 1 {
		t.Fatalf("started %d updates while one ran, want 1", *starts)
	}
}

func TestAutoUpdateLeavesTheSameRelease(t *testing.T) {
	u, starts, _, _ := updaterFor(t, "v0.2.1", "v0.2.1")
	u.check(context.Background())
	if *starts != 0 {
		t.Fatalf("started %d updates to the release it runs", *starts)
	}
}

func TestAutoUpdateWaitsForSandboxesButNotForEver(t *testing.T) {
	u, starts, clock, busy := updaterFor(t, "v0.2.2", "v0.2.1")
	*busy = 2
	u.check(context.Background())
	*clock = clock.Add(23 * time.Hour)
	u.check(context.Background())
	if *starts != 0 {
		t.Fatalf("updated while sandboxes ran, under a day on")
	}
	*clock = clock.Add(2 * time.Hour)
	u.check(context.Background())
	if *starts != 1 {
		t.Fatalf("a day on, started %d updates, want 1", *starts)
	}
}

func TestAutoUpdateSkipsARolledBackRelease(t *testing.T) {
	u, starts, _, _ := updaterFor(t, "v0.2.2", "v0.2.1")
	os.WriteFile(filepath.Join(u.stateDir, AutoUpdateFailedFile), []byte("v0.2.2\n"), 0o644)
	u.check(context.Background())
	if *starts != 0 {
		t.Fatalf("tried the release that was rolled back again")
	}
}

func TestAutoUpdateOff(t *testing.T) {
	u, starts, _, _ := updaterFor(t, "v0.2.2", "v0.2.1")
	os.WriteFile(filepath.Join(u.stateDir, AutoUpdateOffFile), nil, 0o644)
	u.check(context.Background())
	if *starts != 0 {
		t.Fatalf("updated although the owner turned it off")
	}
}
