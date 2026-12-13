package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"runtime"
	"strings"
)

// handleForgot opens the server's "Forgot password" page in the person's own
// browser (decision 0043): passwords are reset on the website, where the
// emailed link comes back to. Only that page of the server this app uses.
func handleForgot(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Email string `json:"email"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&req)
	base := strings.TrimSuffix(currentConfig().Coordinator, "/")
	if !strings.HasPrefix(base, "https://") && !strings.HasPrefix(base, "http://") {
		writeJSON(w, 400, map[string]string{"error": "no Meshly server is set"})
		return
	}
	page := base + "/forgot"
	if e := strings.TrimSpace(req.Email); e != "" && len(e) <= 254 && strings.Contains(e, "@") {
		page += "?email=" + url.QueryEscape(e)
	}
	if err := openInBrowser(page); err != nil {
		writeJSON(w, 500, map[string]string{"error": "couldn't open your browser: go to " + page})
		return
	}
	writeJSON(w, 200, map[string]string{"opened": page})
}

// openInBrowser opens an http(s) address in the default browser.
func openInBrowser(u string) error {
	switch runtime.GOOS {
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", u).Start()
	case "darwin":
		return exec.Command("open", u).Start()
	}
	return exec.Command("xdg-open", u).Start()
}
