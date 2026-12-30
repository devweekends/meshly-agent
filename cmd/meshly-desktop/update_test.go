package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/devweekends/meshly-agent/internal/version"
)

// fakeRelease is Meshly's server with one build to hand out.
type fakeRelease struct {
	body    []byte
	latest  latestBuild
	fetches atomic.Int32
}

func (f *fakeRelease) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/desktop/latest", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(f.latest)
	})
	mux.HandleFunc("GET /download/{file}", func(w http.ResponseWriter, r *http.Request) {
		f.fetches.Add(1)
		w.Write(f.body)
	})
	return mux
}

func setupUpdate(t *testing.T, here string) *fakeRelease {
	t.Helper()
	t.Setenv("MESHLY_DATA", t.TempDir())
	f := &fakeRelease{body: []byte("the new Meshly")}
	h := sha256.Sum256(f.body)
	f.latest = latestBuild{Version: "v0.2.0", File: "Meshly.zip", SHA256: hex.EncodeToString(h[:]), Size: int64(len(f.body))}
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	t.Setenv("MESHLY_CP", srv.URL)
	loadConfig()
	oldV, oldR := version.Version, replaceCheck
	replaceCheck = func() error { return nil }
	version.Version = here
	t.Cleanup(func() {
		version.Version, replaceCheck = oldV, oldR
		updater.Lock()
		updater.v, updater.ready = updateView{}, nil
		updater.Unlock()
	})
	return f
}

// A newer build is downloaded, checked and kept ready; it survives a restart
// of the app (staged.json) until it is applied or a newer app runs.
func TestUpdateDownloadsANewerBuild(t *testing.T) {
	f := setupUpdate(t, "v0.1.1")
	checkForUpdate()
	v := updateStatus()
	if v.State != "ready" || v.Latest == nil || v.Latest.Version != "v0.2.0" || v.Got != int64(len(f.body)) {
		t.Fatalf("after the check: %+v", v)
	}
	s := readStaged()
	if s == nil || s.Version != "v0.2.0" {
		t.Fatalf("staged: %+v", s)
	}
	if b, _ := os.ReadFile(s.Path); string(b) != string(f.body) {
		t.Fatalf("staged file: %q", b)
	}
	// Asked again: already ready, not downloaded twice.
	checkForUpdate()
	if f.fetches.Load() != 1 || updateStatus().State != "ready" {
		t.Errorf("second check: %d fetches, %s", f.fetches.Load(), updateStatus().State)
	}
	// A file changed on disk since it was checked is not used.
	os.WriteFile(s.Path, []byte("tampered"), 0o644)
	if readStaged() != nil {
		t.Error("a changed staged file was kept")
	}
	if _, err := os.Stat(updateDir()); !os.IsNotExist(err) {
		t.Error("the changed update was left on disk")
	}
}

func TestUpdateKeepsCurrentAndRefusesBadDownloads(t *testing.T) {
	// This build or a newer one: nothing to do.
	f := setupUpdate(t, "v0.2.0")
	checkForUpdate()
	if v := updateStatus(); v.State != "current" || f.fetches.Load() != 0 {
		t.Fatalf("same build: %+v, %d fetches", v, f.fetches.Load())
	}
	version.Version = "v0.10.0" // newer than the server's (numbers, not text: 10 > 2)
	checkForUpdate()
	if v := updateStatus(); v.State != "current" || f.fetches.Load() != 0 {
		t.Fatalf("newer here: %+v", v)
	}

	// Older here, but the download isn't what the server said: never kept.
	version.Version = "v0.1.9"
	f.body = []byte("something else entirely")
	checkForUpdate()
	if v := updateStatus(); v.State != "failed" || !strings.Contains(v.Error, "doesn't match") {
		t.Fatalf("bad download: %+v", v)
	}
	if readStaged() != nil {
		t.Error("a bad download was staged")
	}
	// An answer that names odd files or sizes is refused before downloading.
	for _, l := range []latestBuild{
		{Version: "v0.2.0", File: "../../evil.exe", SHA256: strings.Repeat("a", 64), Size: 10},
		{Version: "v0.2.0", File: "Meshly.zip", SHA256: "short", Size: 10},
		{Version: "v0.2.0", File: "Meshly.zip", SHA256: strings.Repeat("a", 64), Size: updateMaxSize + 1},
		{Version: "latest", File: "Meshly.zip", SHA256: strings.Repeat("a", 64), Size: 10},
	} {
		if _, err := downloadUpdate(l); err == nil {
			t.Errorf("downloaded %+v", l)
		}
	}
}

// A server from before decision 0060 has no answer: the app says updates
// aren't offered, not that something failed.
func TestUpdateFromAnOlderServer(t *testing.T) {
	setupUpdate(t, "v0.1.1")
	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	t.Setenv("MESHLY_CP", srv.URL)
	loadConfig()
	checkForUpdate()
	if v := updateStatus(); v.State != "unavailable" || v.Error != "" {
		t.Fatalf("older server: %+v", v)
	}
}

// A development build (no release stamped, or one some commits after a
// release) never updates itself.
func TestDevelopmentBuildsDontUpdate(t *testing.T) {
	for _, v := range []string{"", "v0.1.1-3-gabc1234", "v0.1.1-dirty"} {
		version.Version = v
		if release() != nil {
			t.Errorf("%q counted as a release", v)
		}
	}
	setupUpdate(t, "")
	if v := updateStatus(); !v.Dev {
		t.Fatalf("not a development build: %+v", v)
	}
	if applyStagedAtStart() {
		t.Error("a development build applied an update")
	}
	rec := httptest.NewRecorder()
	mux := http.NewServeMux()
	updateRoutes(mux)
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/update/check", nil))
	if rec.Code != 400 {
		t.Errorf("check now on a development build: %d", rec.Code)
	}
}
