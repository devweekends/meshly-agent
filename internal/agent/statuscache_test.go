package agent

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// slowRuntime's List takes a while, like podman ps on a busy laptop, and
// counts how many run and how many at once.
type slowRuntime struct {
	fakeRuntime
	calls, now, most atomic.Int32
}

func (s *slowRuntime) List() ([]Container, error) {
	s.calls.Add(1)
	n := s.now.Add(1)
	for {
		m := s.most.Load()
		if n <= m || s.most.CompareAndSwap(m, n) {
			break
		}
	}
	time.Sleep(150 * time.Millisecond)
	s.now.Add(-1)
	return s.fakeRuntime.List()
}

// Many apps asking at once run podman ps once, not once each; a change
// answers with what it changed, and later asks see it.
func TestLocalStatusIsShared(t *testing.T) {
	rt := &slowRuntime{}
	a := New(Config{StateDir: t.TempDir()})
	a.rt = rt
	srv := httptest.NewServer(a.localMux())
	defer srv.Close()
	get := func() localStatus {
		t.Helper()
		res, err := http.Get(srv.URL + "/local/status")
		if err != nil {
			t.Error(err)
			return localStatus{}
		}
		defer res.Body.Close()
		var st localStatus
		json.NewDecoder(res.Body).Decode(&st)
		return st
	}

	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() { defer wg.Done(); get() }()
	}
	wg.Wait()
	if most := rt.most.Load(); most != 1 {
		t.Fatalf("podman ps ran %d at once, want 1", most)
	}
	if calls := rt.calls.Load(); calls != 1 {
		t.Fatalf("20 asks at once ran podman ps %d times, want 1", calls)
	}

	// A change answers with a status built after it, and it's the shared one.
	res, err := http.Post(srv.URL+"/local/pause", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	var paused localStatus
	json.NewDecoder(res.Body).Decode(&paused)
	res.Body.Close()
	if !paused.Paused {
		t.Fatal("pause answered with a status from before it")
	}
	// Pausing also stops the containers in the background, which lists them
	// once more; let it finish, then the next ask must run nothing new.
	time.Sleep(400 * time.Millisecond)
	n := rt.calls.Load()
	if st := get(); !st.Paused || rt.calls.Load() != n {
		t.Fatalf("the next ask saw paused=%v and ran podman ps %d more times, want true and 0", st.Paused, rt.calls.Load()-n)
	}

	// Once it's older than localStatusFresh, the next ask builds a new one.
	time.Sleep(localStatusFresh + 50*time.Millisecond)
	get()
	if more := rt.calls.Load() - n; more != 1 {
		t.Fatalf("an ask after the status went stale ran podman ps %d times, want 1", more)
	}
}
