package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// fakeDesktopToken answers /api/v1/desktop/token as Meshly's server does
// (decision 0047): the code it handed out, and a verifier whose SHA-256 is
// the challenge the browser brought.
type fakeDesktopToken struct {
	mu        sync.Mutex
	challenge string
	trades    int
}

func (f *fakeDesktopToken) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.URL.Path != "/api/v1/desktop/token" || r.Header.Get("X-Meshly-Client") != "desktop" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		f.trades++
		var req struct{ Code, Verifier string }
		json.NewDecoder(r.Body).Decode(&req)
		sum := sha256.Sum256([]byte(req.Verifier))
		if req.Code != "one-time" || base64.RawURLEncoding.EncodeToString(sum[:]) != f.challenge {
			w.WriteHeader(400)
			json.NewEncoder(w).Encode(map[string]string{"error": "this sign-in code is not valid any more"})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"token": "tok", "user": map[string]string{"email": "ada@example.com", "name": "Ada"}})
	})
}

// startSignin presses Continue with Google and returns the page it opened.
func startSignin(t *testing.T, fake *fakeDesktopToken) url.Values {
	t.Helper()
	var opened string
	openPage = func(u string) error { opened = u; return nil }
	w := httptest.NewRecorder()
	handleBrowserSigninStart(w, httptest.NewRequest("POST", "/api/browser-signin", strings.NewReader(`{"with":"google"}`)))
	if w.Code != 200 {
		t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	u, err := url.Parse(opened)
	if err != nil || u.Path != "/desktop-signin" {
		t.Fatalf("opened: %q", opened)
	}
	q := u.Query()
	fake.mu.Lock()
	fake.challenge = q.Get("challenge")
	fake.mu.Unlock()
	return q
}

func callback(code, state string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	handleBrowserSigninCallback(w, httptest.NewRequest("GET", "/auth/callback?code="+url.QueryEscape(code)+"&state="+url.QueryEscape(state), nil))
	return w
}

func setupSignin(t *testing.T) *fakeDesktopToken {
	t.Helper()
	t.Setenv("MESHLY_DATA", t.TempDir())
	fake := &fakeDesktopToken{}
	srv := httptest.NewServer(fake.handler(t))
	t.Cleanup(srv.Close)
	t.Setenv("MESHLY_CP", srv.URL)
	loadConfig()
	appHost = "127.0.0.1:51234"
	t.Cleanup(func() { openPage = openInBrowser; handleBrowserSigninCancel(httptest.NewRecorder(), nil) })
	return fake
}

// Continue with Google: the browser opens the server's page with this app's
// port, a state and a PKCE challenge, comes back with a code, and the app
// trades it with the verifier and saves the session.
func TestBrowserSigninComesBackToTheApp(t *testing.T) {
	fake := setupSignin(t)
	c := currentConfig()
	c.Email, c.CapacityID = "old@example.com", "c-old" // someone else signed in here before
	saveConfig(c)

	q := startSignin(t, fake)
	if q.Get("port") != "51234" || q.Get("with") != "google" || len(q.Get("state")) < 16 || len(q.Get("challenge")) != 43 {
		t.Fatalf("the page's address: %v", q)
	}
	if v := bsi.view(); v["status"] != "waiting" {
		t.Fatalf("waiting: %v", v)
	}
	w := callback("one-time", q.Get("state"))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "signed in to Meshly") {
		t.Fatalf("callback: %d %s", w.Code, w.Body)
	}
	if v := bsi.view(); v["status"] != "signed_in" {
		t.Fatalf("after: %v", v)
	}
	c = currentConfig()
	if c.Session != "tok" || c.Email != "ada@example.com" || c.Name != "Ada" || !c.Returning || c.SessionServer != c.Coordinator {
		t.Fatalf("saved: %+v", c)
	}
	if c.CapacityID != "" {
		t.Fatal("another account's laptop promise was kept")
	}
	// The callback works once.
	if w := callback("one-time", q.Get("state")); w.Code != 400 {
		t.Fatalf("a second callback: %d", w.Code)
	}
}

// The callback does nothing for another state, after Cancel, or when the
// server refuses the code.
func TestBrowserSigninCallbackRefusals(t *testing.T) {
	fake := setupSignin(t)

	q := startSignin(t, fake)
	if w := callback("one-time", "someone-elses-state-123"); w.Code != 400 {
		t.Fatalf("another state: %d", w.Code)
	}
	if fake.trades != 0 || currentConfig().Session != "" {
		t.Fatal("another state reached the server or signed in")
	}
	// The right state still works after a wrong one.
	if w := callback("one-time", q.Get("state")); w.Code != 200 {
		t.Fatalf("the right state: %d", w.Code)
	}

	saveConfig(Config{Coordinator: currentConfig().Coordinator})
	q = startSignin(t, fake)
	handleBrowserSigninCancel(httptest.NewRecorder(), httptest.NewRequest("POST", "/api/browser-signin/cancel", nil))
	if w := callback("one-time", q.Get("state")); w.Code != 400 || currentConfig().Session != "" {
		t.Fatalf("after Cancel: %d", w.Code)
	}

	q = startSignin(t, fake)
	if w := callback("leaked-code", q.Get("state")); w.Code != 502 || currentConfig().Session != "" {
		t.Fatalf("a code the server refuses: %d", w.Code)
	}
	if v := bsi.view(); v["status"] != "failed" || !strings.Contains(v["error"].(string), "not valid") {
		t.Fatalf("the window should say why: %v", v)
	}

	w := httptest.NewRecorder()
	handleBrowserSigninStart(w, httptest.NewRequest("POST", "/api/browser-signin", strings.NewReader(`{"with":"facebook"}`)))
	if w.Code != 400 {
		t.Fatalf("with facebook: %d", w.Code)
	}
}
