//go:build windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"

	webview2 "github.com/jchv/go-webview2"
)

// openWindow shows the app in a native window using Microsoft Edge WebView2
// (built into Windows 11). If WebView2 is missing, it opens the default browser.
func openWindow(url string) {
	dataDir := filepath.Join(os.Getenv("LOCALAPPDATA"), "Meshly")
	os.MkdirAll(dataDir, 0o755)
	w := webview2.NewWithOptions(webview2.WebViewOptions{
		AutoFocus: true,
		DataPath:  dataDir,
		WindowOptions: webview2.WindowOptions{
			Title:  "Meshly",
			Width:  1180,
			Height: 820,
			Center: true,
		},
	})
	if w == nil {
		exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
		select {}
	}
	defer w.Destroy()
	w.Navigate(url)
	w.Run()
}
