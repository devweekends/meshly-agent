//go:build darwin

package main

import (
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// On a Mac, Meshly's window is a tab in the default browser. Opened from Finder
// or Launchpad, the app only hands off: the first time it starts Meshly in the
// background, and every time it opens Meshly's page. macOS does not start an
// app again while it runs, so an app that stayed running would open the page
// only once.

// servingFile holds the address of the Meshly that runs in the background.
func servingFile() string { return filepath.Join(dataDir(), "serving") }

// handOff is true when this process has opened Meshly and should end. It
// serves itself when it is the background copy, or was started from Terminal
// (its parent is not launchd).
func handOff() bool {
	if os.Getenv("MESHLY_SERVE") != "" || os.Getppid() != 1 {
		return false
	}
	if u := runningMeshly(); u != "" {
		if err := exec.Command("/usr/bin/open", u).Run(); err != nil {
			log.Printf("open %s: %v", u, err)
		}
		return true
	}
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	os.MkdirAll(dataDir(), 0o755)
	logf, err := os.OpenFile(filepath.Join(dataDir(), "meshly.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return false
	}
	defer logf.Close()
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), "MESHLY_SERVE=1")
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		log.Printf("start Meshly in the background: %v", err)
		return false
	}
	cmd.Process.Release()
	return true
}

// runningMeshly is the address of the Meshly serving in the background, if one
// answers there: its page hands out Meshly's cookie.
func runningMeshly() string {
	b, err := os.ReadFile(servingFile())
	if err != nil {
		return ""
	}
	u := strings.TrimSpace(string(b))
	if !strings.HasPrefix(u, "http://127.0.0.1:") {
		return ""
	}
	c := http.Client{Timeout: 2 * time.Second}
	resp, err := c.Get(u)
	if err != nil {
		return ""
	}
	resp.Body.Close()
	for _, k := range resp.Cookies() {
		if k.Name == appCookie {
			return u
		}
	}
	return ""
}

// bringToFront: on a Mac the app is a tab in the browser the person is
// already in, next to the tab that says the sign-in is done.
func bringToFront() {}

// openWindow opens Meshly's page in the default browser and serves until the
// process ends (when the person logs out, or quits it in Activity Monitor).
func openWindow(url string) {
	os.MkdirAll(dataDir(), 0o755)
	if err := os.WriteFile(servingFile(), []byte(url), 0o600); err != nil {
		log.Printf("serving file: %v", err)
	}
	log.Printf("Meshly is running at %s", url)
	if err := exec.Command("/usr/bin/open", url).Run(); err != nil {
		log.Printf("open %s: %v (open it in a browser)", url, err)
	}
	select {}
}
