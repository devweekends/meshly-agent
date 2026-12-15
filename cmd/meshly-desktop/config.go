package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

// Config says where Meshly's server is and who is signed in. The addresses are
// built into Meshly.exe (see scripts/package-provider.sh); a meshly.json next to
// the exe may change them, and what the app saves goes to
// %LOCALAPPDATA%\Meshly\meshly.json, which wins over both. No secret ships with
// the app: the session token appears only after the provider logs in.
type Config struct {
	Coordinator  string `json:"coordinator"`       // Meshly's server, e.g. https://meshly.vendorzone.tech
	PikoUpstream string `json:"piko_upstream"`     // where the agent opens its tunnels
	Session      string `json:"session,omitempty"` // the signed-in provider's session token
	Email        string `json:"email,omitempty"`
	Name         string `json:"name,omitempty"`
	AgentAPI     string `json:"agent_api"`             // the agent's local API on this laptop
	CapacityID   string `json:"capacity_id,omitempty"` // this laptop's capacity promise, reused when it joins again
	Returning    bool   `json:"returning,omitempty"`   // someone signed in on this app before (kept when logging out)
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

func loadConfig() {
	c := Config{Coordinator: defaultCoordinator, PikoUpstream: defaultPikoUpstream, AgentAPI: "http://127.0.0.1:7070"}
	for _, p := range []string{filepath.Join(exeDir(), "meshly.json"), userConfigPath()} {
		if b, err := os.ReadFile(p); err == nil {
			json.Unmarshal(b, &c)
		}
	}
	if v := os.Getenv("MESHLY_CP"); v != "" {
		c.Coordinator = v
	}
	if c.AgentAPI == "" {
		c.AgentAPI = "http://127.0.0.1:7070"
	}
	cfgMu.Lock()
	cfg = c
	cfgMu.Unlock()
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
	b, _ := json.MarshalIndent(c, "", "  ")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		return err
	}
	cfgMu.Lock()
	cfg = c
	cfgMu.Unlock()
	return nil
}
