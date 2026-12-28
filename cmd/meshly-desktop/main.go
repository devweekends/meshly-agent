// meshly-desktop is Meshly's provider app: people who share a laptop use it. It
// shows a native window (WebView2 on Windows; on a Mac, a tab in the default
// browser) with three views:
//
//   - This laptop: set it up once (the agent runs inside WSL on Windows, and in
//     a Linux VM made with Lima on a Mac), share it, set limits, pause, and
//     watch live graphs of the whole laptop and Meshly's part.
//   - Earnings: credits earned, time in the pool, how much apps ran here.
//   - Settings: the account.
//
// People log in with a password here, or with Google or GitHub in their own
// browser (browsersignin.go).
//
// The app is only a front end: the agent enforces every limit, so closing the
// app changes nothing about what the laptop shares. On Windows it also keeps
// Ubuntu running while the agent runs, and that outlives the window too
// (keepAwake in setup_windows.go); on a Mac, Lima keeps the VM running.
// Consumers use the web app.
package main

import (
	"bytes"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/devweekends/meshly-agent/internal/version"
)

//go:embed ui
var uiFiles embed.FS

// appKey proves a request comes from the app's own window: the page gets it as
// a same-site cookie, which other websites in the person's browser never send.
var appKey = func() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}()

const appCookie = "meshly_app"

func main() {
	if handOff() { // a Mac: Meshly serves in the background (window_darwin.go)
		return
	}
	// A checked update from the last run: put in place, and the new Meshly
	// carries on (update.go, decision 0060).
	if applyStagedAtStart() {
		return
	}
	loadConfig()
	go followMovedServer()
	prepareAhead()     // a Mac's first run: Lima and the VM while the person signs up
	go autoStartLoop() // start sharing again by itself when the agent stopped (decision 0059)
	go deviceLoop()
	go updateLoop()          // keep Meshly current (decision 0060)
	go updateAgentWhenIdle() // and the agent with it

	l, err := net.Listen("tcp", listenAddr())
	if err != nil {
		log.Fatal(err)
	}
	host := l.Addr().String()
	appHost = host
	mux := http.NewServeMux()
	ui, _ := fs.Sub(uiFiles, "ui")
	files := http.FileServer(http.FS(ui))
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: appCookie, Value: appKey, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
		files.ServeHTTP(w, r)
	}))
	api := http.NewServeMux()
	api.HandleFunc("GET /api/account", handleAccount)
	api.HandleFunc("POST /api/login", handleSignIn("/api/v1/auth/login"))
	api.HandleFunc("POST /api/signup", handleSignIn("/api/v1/auth/signup"))
	api.HandleFunc("POST /api/logout", handleLogout)
	api.HandleFunc("POST /api/forgot", handleForgot) // forgot.go
	// Google and GitHub: signing in in the person's browser (browsersignin.go)
	api.HandleFunc("POST /api/browser-signin", handleBrowserSigninStart)
	api.HandleFunc("GET /api/browser-signin", handleBrowserSigninStatus)
	api.HandleFunc("POST /api/browser-signin/open", handleBrowserSigninOpen)
	api.HandleFunc("POST /api/browser-signin/cancel", handleBrowserSigninCancel)
	api.Handle("/api/cp/", proxy(func(c Config) (string, string) { return c.Coordinator, "" }, "/api/cp", true))
	api.Handle("/api/local/", proxy(func(c Config) (string, string) { return c.AgentAPI, "/local" }, "/api/local", false))
	api.HandleFunc("GET /api/device", handleDeviceHistory)
	updateRoutes(api) // Settings' Updates: check now, restart to update
	setupRoutes(api)  // This-laptop setup: install and start the agent (Windows: WSL; Mac: a Lima VM)
	mux.Handle("/api/", ownWindowOnly(host, api))
	// The browser comes back here after Continue with Google: the one page
	// another site may send someone to, so it checks the sign-in's own state.
	mux.HandleFunc("GET /auth/callback", handleBrowserSigninCallback)

	go http.Serve(l, mux)
	openWindow("http://" + host + "/")
}

// listenAddr is a free port on loopback, or MESHLY_ADDR when it is a loopback
// address (a fixed port, for testing; anything reachable from another
// computer would hand the page's cookie, and so the session, to it).
func listenAddr() string {
	if v := os.Getenv("MESHLY_ADDR"); v != "" {
		if h, _, err := net.SplitHostPort(v); err == nil {
			if ip := net.ParseIP(h); ip != nil && ip.IsLoopback() {
				return v
			}
		}
		log.Printf("MESHLY_ADDR %q is not a loopback address: using a free port", v)
	}
	return "127.0.0.1:0"
}

// ownWindowOnly answers only the app's own page: the right host (no DNS
// rebinding) and the cookie it handed out (no other website).
func ownWindowOnly(host string, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(appCookie)
		if r.Host != host || err != nil || c.Value != appKey {
			writeJSON(w, 403, map[string]string{"error": "only the Meshly window may use this"})
			return
		}
		h.ServeHTTP(w, r)
	})
}

// --- account: the app signs in on the provider's behalf and keeps the session.

func handleAccount(w http.ResponseWriter, r *http.Request) {
	c := currentConfig()
	// returning: someone signed in on this app before, so it opens on Log in;
	// a first run opens on Sign up.
	writeJSON(w, 200, map[string]any{"signed_in": c.Session != "", "email": c.Email, "name": c.Name, "coordinator": c.Coordinator,
		"returning": c.Returning || c.Email != "", "version": version.String()})
}

func handleSignIn(path string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		var reply struct {
			User struct {
				Email string `json:"email"`
				Name  string `json:"name"`
			} `json:"user"`
			Token string `json:"token"`
			Error string `json:"error"`
		}
		code, err := cpCall("POST", path, "", body, &reply)
		if err != nil {
			writeJSON(w, 502, map[string]string{"error": "Meshly's server is unreachable: " + err.Error()})
			return
		}
		if code != 200 || reply.Token == "" {
			writeJSON(w, code, map[string]string{"error": reply.Error})
			return
		}
		c := currentConfig()
		c.Session, c.SessionServer, c.Email, c.Name, c.Returning = reply.Token, c.Coordinator, reply.User.Email, reply.User.Name, true
		if err := saveConfig(c); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"email": c.Email, "name": c.Name})
	}
}

func handleLogout(w http.ResponseWriter, r *http.Request) {
	c := currentConfig()
	if c.Session != "" {
		cpCall("POST", "/api/v1/auth/logout", c.Session, []byte("{}"), nil)
	}
	c.Session, c.SessionServer, c.Email, c.Name, c.CapacityID = "", "", "", "", ""
	saveConfig(c)
	writeJSON(w, 200, map[string]string{"logged_out": "ok"})
}

// cpCall sends one request to Meshly's server as the desktop app.
func cpCall(method, path, session string, body []byte, out any) (int, error) {
	req, err := http.NewRequest(method, strings.TrimRight(currentConfig().Coordinator, "/")+path, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Meshly-Client", "desktop")
	if session != "" {
		req.Header.Set("Authorization", "Bearer "+session)
	}
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if out != nil {
		json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode, nil
}

// Shared by default when a laptop joins; the agent caps it at what the laptop
// has, and the owner changes it any time under "What you share".
const (
	defaultShareCPU = 2000
	defaultShareMem = 2048
)

// providerKey gets the one-time key that joins this laptop as the signed-in
// provider's: it promises the laptop's capacity on the server (status
// "promised"), or, when the laptop joins again, reuses its earlier promise.
func providerKey() (string, error) {
	c := currentConfig()
	if c.Session == "" {
		return "", fmt.Errorf("log in first")
	}
	var reply struct {
		Key      string `json:"key"`
		Capacity struct {
			ID string `json:"id"`
		} `json:"capacity"`
		Join struct {
			Key string `json:"key"`
		} `json:"join"`
		Error string `json:"error"`
	}
	code, err := 404, error(nil)
	if c.CapacityID != "" {
		code, err = cpCall("POST", "/api/v1/capacity/"+c.CapacityID+"/key", c.Session, []byte("{}"), &reply)
	}
	if err == nil && code == 404 {
		host, _ := os.Hostname()
		body, _ := json.Marshal(map[string]any{"name": host, "cpu_milli": defaultShareCPU, "mem_mb": defaultShareMem})
		code, err = cpCall("POST", "/api/v1/capacity", c.Session, body, &reply)
		reply.Key = reply.Join.Key
		if code == 200 {
			c.CapacityID = reply.Capacity.ID
			saveConfig(c)
		}
	}
	switch {
	case err != nil:
		return "", fmt.Errorf("Meshly's server is unreachable: %v", err)
	case code == 401:
		return "", fmt.Errorf("your session ended: log in again")
	case code != 200 || reply.Key == "":
		return "", fmt.Errorf("the server would not give a key: %s", reply.Error)
	}
	return reply.Key, nil
}

// followMovedServer points the agent this app installed at Meshly's current
// addresses, once, when the app's file still named the server Meshly used to
// be at (addressesMoved in config.go). The old addresses reach the same server
// for now, so an agent that can't be updated yet keeps working.
func followMovedServer() {
	if !addressesMoved {
		return
	}
	c := currentConfig()
	if err := saveConfig(c); err != nil { // the file no longer names the old server
		log.Printf("moving to %s: %v", c.Coordinator, err)
		return
	}
	if note := afterAddressChange(c); note != "" {
		log.Printf("moving to %s: %s", c.Coordinator, note)
	}
}

// proxy forwards /api/<x>/rest to the server or the agent; for the server it
// adds the session, so the page never holds it or makes cross-origin requests.
func proxy(target func(Config) (base, prefix string), strip string, withSession bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := currentConfig()
		base, prefix := target(c)
		u, err := url.Parse(base)
		if err != nil || u.Host == "" {
			writeJSON(w, 502, map[string]string{"error": "not configured"})
			return
		}
		rp := httputil.NewSingleHostReverseProxy(u)
		director := rp.Director
		rp.Director = func(req *http.Request) {
			director(req)
			req.URL.Path = strings.TrimRight(u.Path, "/") + prefix + strings.TrimPrefix(r.URL.Path, strip)
			req.Host = u.Host
			req.Header.Del("Authorization")
			req.Header.Del("Cookie")
			if withSession {
				req.Header.Set("X-Meshly-Client", "desktop")
				if c.Session != "" {
					req.Header.Set("Authorization", "Bearer "+c.Session)
				}
			}
		}
		if !withSession {
			rp.Transport = localTransport
		}
		rp.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
			writeJSON(w, 502, map[string]string{"error": "unreachable"})
		}
		rp.ServeHTTP(w, r)
	})
}

// localTransport reaches the agent on this computer: when it isn't running,
// the window learns so in seconds, not after the default 30-second dial
// timeout (WSL's forwarded localhost can leave a connection hanging while
// Ubuntu is stopped or booting).
var localTransport = &http.Transport{
	DialContext:           (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
	ResponseHeaderTimeout: 10 * time.Second,
	IdleConnTimeout:       30 * time.Second,
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}
