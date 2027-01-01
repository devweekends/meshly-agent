package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"
)

// fakeCP answers a sync as the control plane does: 401 for a token it doesn't
// know, 400 (bad sync body) for a known one with no body.
func fakeCP(t *testing.T, known string, calls *int) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*calls++
		if r.Method != http.MethodPost || r.URL.Path != "/agent/v1/sync" {
			t.Errorf("asked %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer "+known {
			http.Error(w, `{"error":"unknown machine token"}`, http.StatusUnauthorized)
			return
		}
		http.Error(w, `{"error":"bad sync body"}`, http.StatusBadRequest)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func writeIdentity(t *testing.T, dir, token string) {
	t.Helper()
	b := []byte(`{"machine_id":"m-7aebd92b","token":"` + token + `","mode":"nbd"}`)
	if err := os.WriteFile(filepath.Join(dir, "identity.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCheckIdentity(t *testing.T) {
	calls := 0
	srv := fakeCP(t, "good", &calls)
	client := srv.Client()

	dir := t.TempDir()
	if _, st, _ := checkIdentity(client, dir, srv.URL, ""); st != idNone {
		t.Fatalf("no identity: got %v, want idNone", st)
	}
	if calls != 0 {
		t.Fatalf("asked the platform %d times with no identity", calls)
	}

	writeIdentity(t, dir, "good")
	if id, st, _ := checkIdentity(client, dir, srv.URL, srv.URL+"/"); st != idValid || id != "m-7aebd92b" {
		t.Fatalf("known token: got %q %v, want m-7aebd92b idValid", id, st)
	}

	writeIdentity(t, dir, "revoked")
	if _, st, _ := checkIdentity(client, dir, srv.URL, srv.URL); st != idRemoved {
		t.Fatalf("removed machine: got %v, want idRemoved", st)
	}

	before := calls
	if _, st, _ := checkIdentity(client, dir, srv.URL, "https://other.example"); st != idOtherPlatform {
		t.Fatalf("another platform's identity: got %v, want idOtherPlatform", st)
	}
	if calls != before {
		t.Fatal("asked this platform about another platform's identity")
	}

	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad gateway", http.StatusBadGateway)
	}))
	if _, st, why := checkIdentity(down.Client(), dir, down.URL, ""); st != idUnknown || why == "" {
		t.Fatalf("502: got %v %q, want idUnknown with a reason", st, why)
	}
	down.Close()
	if _, st, _ := checkIdentity(client, dir, down.URL, ""); st != idUnknown {
		t.Fatalf("no answer: got %v, want idUnknown", st)
	}
}

func TestSetIdentityAside(t *testing.T) {
	dir := t.TempDir()
	writeIdentity(t, dir, "revoked")
	for _, name := range []string{"state.json", "owner.json"} {
		os.WriteFile(filepath.Join(dir, name), []byte("{}"), 0o600)
	}
	now := time.Date(2027, 1, 1, 6, 13, 13, 0, time.UTC)
	moved, err := setIdentityAside(dir, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(moved) != 2 {
		t.Fatalf("moved %v, want identity.json and state.json", moved)
	}
	entries, _ := os.ReadDir(dir)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	want := []string{"identity.json.removed-20270101-061313", "owner.json", "state.json.removed-20270101-061313"}
	if len(names) != len(want) {
		t.Fatalf("folder holds %v, want %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("folder holds %v, want %v", names, want)
		}
	}
	if _, _, st := savedIdentityState(dir); st {
		t.Fatal("an identity is still saved")
	}

	// Without a state.json (a builder that never synced) only the identity moves.
	dir = t.TempDir()
	writeIdentity(t, dir, "revoked")
	if moved, err := setIdentityAside(dir, now); err != nil || len(moved) != 1 {
		t.Fatalf("got %v %v, want the identity alone moved", moved, err)
	}
}

// savedIdentityState says whether dir still holds an identity with a token.
func savedIdentityState(dir string) (string, string, bool) {
	id, token := savedIdentity(dir)
	return id, token, token != ""
}
