package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"html/template"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Signing in with Google or GitHub, as Claude's desktop app does (decision
// 0047 in the control plane's docs). Both refuse to sign in inside an app's own
// window (WebView2 here), and the person's browser already has their accounts:
//
//  1. Continue with Google opens <server>/desktop-signin in the browser, with
//     this app's port, a state and a PKCE challenge (the SHA-256 of a verifier
//     only this process knows).
//  2. The person signs in there (straight at Google or GitHub), and the page
//     sends the browser back to http://127.0.0.1:<port>/auth/callback with a
//     one-time code and the state.
//  3. The app checks the state, trades the code and the verifier for a desktop
//     session, saves it as a password sign-in would, and comes to the front.
//     The browser tab says it is done.
//
// Nothing to copy or compare. The verifier never leaves this process, so a
// code that leaks is useless, and the state stops another page from signing
// the app in as someone else. One sign-in waits at a time.

const browserSigninTTL = 10 * time.Minute

type browserSignin struct {
	mu       sync.Mutex
	state    string // what the callback must bring back
	verifier string // PKCE: its SHA-256 went to the browser, it stays here
	Status   string // "", waiting, signed_in, failed or expired
	Page     string // the page opened in the browser
	Error    string
	expires  time.Time
}

var bsi = &browserSignin{}

// appHost is where this app listens (127.0.0.1:port), set in main.
var appHost string

// openPage opens the sign-in page; tests replace it.
var openPage = openInBrowser

// view is what the window may see: never the state or the verifier.
func (b *browserSignin) view() map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.Status == "waiting" && time.Now().After(b.expires) {
		b.state, b.verifier, b.Status = "", "", "expired"
	}
	return map[string]any{"status": b.Status, "page": b.Page, "error": b.Error}
}

func randomURLSafe(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// handleBrowserSigninStart: Continue with Google or GitHub.
func handleBrowserSigninStart(w http.ResponseWriter, r *http.Request) {
	var req struct {
		With string `json:"with"` // google, github, or "" for the sign-in page
	}
	json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req)
	if req.With != "" && req.With != "google" && req.With != "github" {
		writeJSON(w, 400, map[string]string{"error": "sign in with google or github"})
		return
	}
	_, port, err := net.SplitHostPort(appHost)
	base := strings.TrimRight(currentConfig().Coordinator, "/")
	if err != nil || !(strings.HasPrefix(base, "https://") || strings.HasPrefix(base, "http://")) {
		writeJSON(w, 500, map[string]string{"error": "this Meshly doesn't know its server: download it again from meshlycloud.com"})
		return
	}
	state, verifier := randomURLSafe(24), randomURLSafe(32)
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{"port": {port}, "state": {state}, "challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}}
	if req.With != "" {
		q.Set("with", req.With)
	}
	page := base + "/desktop-signin?" + q.Encode()
	bsi.mu.Lock()
	bsi.state, bsi.verifier, bsi.Status, bsi.Page, bsi.Error = state, verifier, "waiting", page, ""
	bsi.expires = time.Now().Add(browserSigninTTL)
	bsi.mu.Unlock()
	if err := openPage(page); err != nil {
		bsi.mu.Lock()
		bsi.Error = "couldn't open your browser: go to " + page
		bsi.mu.Unlock()
	}
	writeJSON(w, 200, bsi.view())
}

func handleBrowserSigninStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, bsi.view())
}

// handleBrowserSigninOpen opens the page again (the person closed the tab).
func handleBrowserSigninOpen(w http.ResponseWriter, r *http.Request) {
	v := bsi.view()
	page, _ := v["page"].(string)
	if v["status"] != "waiting" || page == "" {
		writeJSON(w, 409, map[string]string{"error": "no sign-in is waiting: start again"})
		return
	}
	if err := openPage(page); err != nil {
		writeJSON(w, 500, map[string]string{"error": "couldn't open your browser: go to " + page})
		return
	}
	writeJSON(w, 200, v)
}

func handleBrowserSigninCancel(w http.ResponseWriter, r *http.Request) {
	bsi.mu.Lock()
	bsi.state, bsi.verifier, bsi.Status, bsi.Page, bsi.Error = "", "", "", "", ""
	bsi.mu.Unlock()
	writeJSON(w, 200, map[string]string{"status": ""})
}

// handleBrowserSigninCallback: the browser comes back with the one-time code.
// It is the only page of this app another site may send someone to, so it
// does nothing without the state this app made for the sign-in waiting now.
func handleBrowserSigninCallback(w http.ResponseWriter, r *http.Request) {
	code, state := r.URL.Query().Get("code"), r.URL.Query().Get("state")
	bsi.mu.Lock()
	verifier := bsi.verifier
	ok := bsi.Status == "waiting" && bsi.state != "" && state == bsi.state && time.Now().Before(bsi.expires)
	if ok {
		bsi.state, bsi.verifier = "", "" // once
	}
	bsi.mu.Unlock()
	if !ok || code == "" {
		callbackPage(w, 400, "This sign-in has ended", "It was cancelled, it took more than 10 minutes, or it wasn't started by the Meshly app on this computer. Go back to the app and press Continue again.")
		return
	}
	var reply struct {
		User struct {
			Email string `json:"email"`
			Name  string `json:"name"`
		} `json:"user"`
		Token string `json:"token"`
		Error string `json:"error"`
	}
	body, _ := json.Marshal(map[string]string{"code": code, "verifier": verifier})
	st, err := cpCall("POST", "/api/v1/desktop/token", "", body, &reply)
	fail := func(msg string) {
		bsi.mu.Lock()
		bsi.Status, bsi.Error = "failed", msg
		bsi.mu.Unlock()
		callbackPage(w, 502, "Signing in didn't finish", msg+" Go back to the Meshly app and press Continue again.")
	}
	switch {
	case err != nil:
		fail("Meshly's server is unreachable: " + err.Error() + ".")
		return
	case st != 200 || reply.Token == "":
		if reply.Error == "" {
			reply.Error = "the server answered " + strconv.Itoa(st)
		}
		fail(strings.TrimRight(reply.Error, ".") + ".")
		return
	}
	c := currentConfig()
	if c.Email != reply.User.Email {
		c.CapacityID = "" // another account's laptop promise
	}
	c.Session, c.SessionServer, c.Email, c.Name, c.Returning = reply.Token, c.Coordinator, reply.User.Email, reply.User.Name, true
	if err := saveConfig(c); err != nil {
		fail("Couldn't save the sign-in: " + err.Error() + ".")
		return
	}
	bsi.mu.Lock()
	bsi.Status, bsi.Error = "signed_in", ""
	bsi.mu.Unlock()
	bringToFront()
	callbackPage(w, 200, "You're signed in to Meshly", "Signed in as "+reply.User.Email+". Go back to the Meshly app: you can close this tab.")
}

var callbackTmpl = template.Must(template.New("cb").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.Title}} · Meshly</title>
<style>
:root{color-scheme:light dark;--bg:#f8fafc;--card:#fff;--fg:#0b1220;--fg3:#556275;--border:#e2e8f0;--ok:#16a34a;--bad:#dc2626}
@media (prefers-color-scheme:dark){:root{--bg:#0b1120;--card:#111a2c;--fg:#f8fafc;--fg3:#94a3b8;--border:#223048}}
body{margin:0;min-height:100vh;display:grid;place-items:center;background:var(--bg);color:var(--fg);font:15px/1.5 system-ui,-apple-system,"Segoe UI",sans-serif}
.card{max-width:420px;margin:24px;padding:32px;border:1px solid var(--border);border-radius:16px;background:var(--card);box-shadow:0 8px 24px rgba(0,0,0,.08)}
.mark{width:44px;height:44px;border-radius:12px;display:grid;place-items:center;margin-bottom:18px;color:#fff;font-weight:700;font-size:20px}
.ok{background:var(--ok)}.bad{background:var(--bad)}
h1{margin:0 0 8px;font-size:22px;letter-spacing:-.01em}p{margin:0;color:var(--fg3)}
</style></head>
<body><div class="card">{{if .OK}}<div class="mark ok" aria-hidden="true"><svg width="22" height="22" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.5" stroke-linecap="round" stroke-linejoin="round"><path d="M20 6 9 17l-5-5"/></svg></div>{{else}}<div class="mark bad" aria-hidden="true">!</div>{{end}}
<h1>{{.Title}}</h1><p>{{.Text}}</p></div></body></html>`))

func callbackPage(w http.ResponseWriter, code int, title, text string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(code)
	callbackTmpl.Execute(w, map[string]any{"OK": code == 200, "Title": title, "Text": text})
}
