package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

// Config says where the coordinator is and who this member is. It is read from
// meshly.json next to Meshly.exe (the copy you send a friend), and saved changes
// go to %LOCALAPPDATA%\Meshly\meshly.json, which wins over the bundled one.
type Config struct {
	Coordinator  string `json:"coordinator"`   // control plane URL, e.g. https://abc.trycloudflare.com
	PikoUpstream string `json:"piko_upstream"` // where agents open their tunnels
	Token        string `json:"token"`         // member token
	EnrollKey    string `json:"enroll_key"`    // one-time key so this laptop can join
	AgentAPI     string `json:"agent_api"`     // local agent API on this laptop
}

var (
	cfgMu sync.RWMutex
	cfg   Config
)

// Built-in defaults, set at package time with -ldflags "-X main.defaultX=...",
// so the app works even if someone starts it from inside the zip, where
// meshly.json is not next to it.
var (
	defaultCoordinator  = "http://localhost:8080"
	defaultPikoUpstream = "http://localhost:8001"
	defaultToken        = ""
	defaultEnrollKey    = ""
)

func exeDir() string {
	exe, err := os.Executable()
	if err != nil {
		return "."
	}
	return filepath.Dir(exe)
}

func userConfigPath() string {
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		base, _ = os.UserConfigDir()
	}
	return filepath.Join(base, "Meshly", "meshly.json")
}

func loadConfig() {
	c := Config{Coordinator: defaultCoordinator, PikoUpstream: defaultPikoUpstream, Token: defaultToken,
		EnrollKey: defaultEnrollKey, AgentAPI: "http://127.0.0.1:7070"}
	for _, p := range []string{filepath.Join(exeDir(), "meshly.json"), userConfigPath()} {
		if b, err := os.ReadFile(p); err == nil {
			json.Unmarshal(b, &c)
		}
	}
	if v := os.Getenv("MESHLY_CP"); v != "" {
		c.Coordinator = v
	}
	if v := os.Getenv("MESHLY_TOKEN"); v != "" {
		c.Token = v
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
