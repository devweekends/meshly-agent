package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// Local state cache: the latest desired state, saved to disk, so a reboot or a
// lost connection changes nothing about what the machine runs.

func (a *Agent) loadState() {
	if b, err := os.ReadFile(filepath.Join(a.cfg.StateDir, "state.json")); err == nil {
		json.Unmarshal(b, &a.desired)
	}
}

// saveState must be called with a.mu held.
func (a *Agent) saveState() {
	b, _ := json.MarshalIndent(a.desired, "", "  ")
	tmp := filepath.Join(a.cfg.StateDir, "state.json.tmp")
	if os.WriteFile(tmp, b, 0o600) == nil {
		os.Rename(tmp, filepath.Join(a.cfg.StateDir, "state.json"))
	}
}
