package main

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Config says where Meshly's server is and who is signed in.
//
// The addresses are built into Meshly.exe (see scripts/package-provider.sh).
// People can't change them in the app: a provider has no reason to, and a
// wrong or planted address would sign them in somewhere else. A developer
// points a copy at another server with MESHLY_CP and MESHLY_PIKO, or with a
// meshly.json next to the exe. The app's own file,
// %LOCALAPPDATA%\Meshly\meshly.json, keeps the account and the laptop's
// state, never the addresses: Meshly before December 2026 saved them there,
// so a laptop set up then stayed on meshly.vendorzone.tech after Meshly
// moved to meshlycloud.com, whatever a new Meshly.exe had built in.
//
// No secret ships with the app: the session token appears only after the
// provider logs in.
type Config struct {
	Coordinator  string `json:"coordinator,omitempty"`   // Meshly's server, e.g. https://meshlycloud.com
	PikoUpstream string `json:"piko_upstream,omitempty"` // where the agent opens its tunnels
	Session      string `json:"session,omitempty"`       // the signed-in provider's session token
	// SessionServer is the server the session belongs to: a copy started
	// against another server doesn't send it there.
	SessionServer string `json:"session_server,omitempty"`
	Email         string `json:"email,omitempty"`
	Name          string `json:"name,omitempty"`
	AgentAPI      string `json:"agent_api"`             // the agent's local API on this laptop
	CapacityID    string `json:"capacity_id,omitempty"` // this laptop's capacity promise, reused when it joins again
	Returning     bool   `json:"returning,omitempty"`   // someone signed in on this app before (kept when logging out)
}

var (
	cfgMu sync.RWMutex
	cfg   Config
)

// Built-in addresses, set when packaging with -ldflags "-X main.defaultX=...".
var (
	defaultCoordinator  = "http://localhost:8080"
	defaultPikoUpstream = "http://localhost:8001"
)

func exeDir() string {
	exe, err := os.Executable()
	if err != nil {
		return "."
	}
	return filepath.Dir(exe)
}

// dataDir holds the app's settings and the window's data:
// %LOCALAPPDATA%\Meshly, or MESHLY_DATA when set (a separate copy for testing).
func dataDir() string {
	if v := os.Getenv("MESHLY_DATA"); v != "" {
		return v
	}
	return filepath.Join(localAppData(), "Meshly")
}

func userConfigPath() string {
	return filepath.Join(dataDir(), "meshly.json")
}

// movedAddresses: what Meshly's own addresses used to be, and are now.
var movedAddresses = map[string]string{
	"meshly.vendorzone.tech":        "meshlycloud.com",
	"tunnel.meshly.vendorzone.tech": "tunnel.meshlycloud.com",
}

// addressesMoved is set when the app's file still named the server Meshly
// used to be at: the agent this app installed may still use it too, and is
// pointed at the new addresses (followMovedServer).
var addressesMoved bool

func loadConfig() {
	c := Config{Coordinator: defaultCoordinator, PikoUpstream: defaultPikoUpstream, AgentAPI: "http://127.0.0.1:7070"}
	// Next to Meshly.exe: a build for another server may carry its addresses.
	if b, err := os.ReadFile(filepath.Join(exeDir(), "meshly.json")); err == nil {
		json.Unmarshal(b, &c)
	}
	if v := os.Getenv("MESHLY_CP"); v != "" {
		c.Coordinator = v
	}
	if v := os.Getenv("MESHLY_PIKO"); v != "" {
		c.PikoUpstream = v
	}
	c.Coordinator, c.PikoUpstream = strings.TrimRight(c.Coordinator, "/"), strings.TrimRight(c.PikoUpstream, "/")
	// The app's own file: the account and the laptop's state. Addresses an
	// older Meshly saved there are not used.
	if b, err := os.ReadFile(userConfigPath()); err == nil {
		var u Config
		json.Unmarshal(b, &u)
		if u.SessionServer == "" {
			u.SessionServer = u.Coordinator // saved by an older Meshly, with its session
		}
		addressesMoved = u.Coordinator != "" && movedAddresses[hostOf(u.Coordinator)] == hostOf(c.Coordinator)
		c.Session, c.SessionServer, c.Email, c.Name, c.CapacityID, c.Returning = u.Session, u.SessionServer, u.Email, u.Name, u.CapacityID, u.Returning
		if u.AgentAPI != "" {
			c.AgentAPI = u.AgentAPI
		}
	}
	switch {
	case c.Session == "":
		c.SessionServer = ""
	case sameServer(c.SessionServer, c.Coordinator):
		c.SessionServer = c.Coordinator // the same server, perhaps by its old name
	default:
		c.Session, c.SessionServer = "", "" // another server's session: log in again here
	}
	if c.AgentAPI == "" {
		c.AgentAPI = "http://127.0.0.1:7070"
	}
	cfgMu.Lock()
	cfg = c
	cfgMu.Unlock()
}

func hostOf(u string) string {
	p, err := url.Parse(u)
	if err != nil {
		return ""
	}
	return strings.ToLower(p.Host)
}

// sameServer: the same address, or the one Meshly moved to from the other
// (both reach the same server, and its sessions).
func sameServer(a, b string) bool {
	ha, hb := hostOf(a), hostOf(b)
	if ha == "" || hb == "" {
		return false
	}
	return ha == hb || movedAddresses[ha] == hb || movedAddresses[hb] == ha
}

func currentConfig() Config {
	cfgMu.RLock()
	defer cfgMu.RUnlock()
	return cfg
}

// saveConfig keeps the settings in the user's folder, readable only by them
// (the session token is in it).
func saveConfig(c Config) error {
	p := userConfigPath()
	os.MkdirAll(filepath.Dir(p), 0o755)
	keep := c
	keep.Coordinator, keep.PikoUpstream = "", "" // built in, never saved (see Config)
	if keep.Session != "" && keep.SessionServer == "" {
		keep.SessionServer = c.Coordinator
		c.SessionServer = c.Coordinator
	}
	b, _ := json.MarshalIndent(keep, "", "  ")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		return err
	}
	cfgMu.Lock()
	cfg = c
	cfgMu.Unlock()
	return nil
}
