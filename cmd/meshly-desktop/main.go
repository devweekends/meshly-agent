// meshly-desktop is the Meshly desktop app. It shows a native window (WebView2 on
// Windows) with three sides:
//
//   - This laptop: the owner sets this laptop up once (agent inside WSL), shares
//     it, sets limits and pauses. It talks to the local agent's API.
//   - Run code / Pool: a member submits jobs, reads results, and sees the pool.
//     It talks to the coordinator (control plane).
//   - Settings: where the coordinator is, and the member token.
//
// The app is only a front end: the agent enforces every limit, so closing the
// app changes nothing about what the laptop shares.
package main

import (
	"embed"
	"encoding/json"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
)

//go:embed ui
var uiFiles embed.FS

func main() {
	loadConfig()
	mux := http.NewServeMux()
	ui, _ := fs.Sub(uiFiles, "ui")
	mux.Handle("/", http.FileServer(http.FS(ui)))
	mux.Handle("/api/cp/", proxy(func(c Config) (string, string, string) { return c.Coordinator, "", c.Token }, "/api/cp"))
	mux.Handle("/api/local/", proxy(func(c Config) (string, string, string) { return c.AgentAPI, "/local", "" }, "/api/local"))
	mux.HandleFunc("GET /api/config", func(w http.ResponseWriter, r *http.Request) {
		c := currentConfig()
		c.Token = mask(c.Token)
		c.EnrollKey = mask(c.EnrollKey)
		writeJSON(w, 200, c)
	})
	mux.HandleFunc("POST /api/config", func(w http.ResponseWriter, r *http.Request) {
		var in Config
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, 400, map[string]string{"error": "bad settings"})
			return
		}
		c := currentConfig()
		if in.Coordinator != "" {
			c.Coordinator = strings.TrimRight(in.Coordinator, "/")
		}
		if in.PikoUpstream != "" {
			c.PikoUpstream = strings.TrimRight(in.PikoUpstream, "/")
		}
		if in.Token != "" && !strings.Contains(in.Token, "•") {
			c.Token = in.Token
		}
		if in.EnrollKey != "" && !strings.Contains(in.EnrollKey, "•") {
			c.EnrollKey = in.EnrollKey
		}
		old := currentConfig()
		if err := saveConfig(c); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		note := ""
		if c.Coordinator != old.Coordinator || c.PikoUpstream != old.PikoUpstream {
			note = afterAddressChange(c) // the installed agent follows the new addresses
		}
		writeJSON(w, 200, map[string]string{"saved": "ok", "note": note})
	})
	setupRoutes(mux) // This-laptop setup: install and start the agent (Windows + WSL)

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	go http.Serve(l, mux)
	openWindow("http://" + l.Addr().String() + "/")
}

// proxy forwards /api/<x>/rest to the configured target, adding the token if
// any, so the page never sees the token or needs cross-origin requests.
func proxy(target func(Config) (base, prefix, token string), strip string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		base, prefix, token := target(currentConfig())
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
			if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
		}
		rp.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
			writeJSON(w, 502, map[string]string{"error": "unreachable"})
		}
		rp.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func mask(s string) string {
	if len(s) <= 6 {
		return strings.Repeat("•", len(s))
	}
	return s[:4] + strings.Repeat("•", 8)
}
