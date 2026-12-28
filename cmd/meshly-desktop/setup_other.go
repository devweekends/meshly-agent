//go:build !windows && !darwin

package main

import (
	"net/http"
	"runtime"
)

func afterAddressChange(c Config) string { return "" }

// On Linux the agent is installed with the agent folder's install-agent.sh directly.
func setupRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/setup/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"supported": false, "platform": runtime.GOOS})
	})
}

func prepareAhead() {}

// autoStartLoop: on Linux the agent runs as a service, which starts itself.
func autoStartLoop() {}
