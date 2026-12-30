//go:build windows

package main

import (
	"os"
	"os/exec"
	"sync/atomic"

	webview2 "github.com/jchv/go-webview2"
	"golang.org/x/sys/windows"
)

// mainWindow is the app's window handle, for bringToFront.
var mainWindow atomic.Uintptr

var (
	user32                  = windows.NewLazySystemDLL("user32.dll")
	procIsIconic            = user32.NewProc("IsIconic")
	procShowWindow          = user32.NewProc("ShowWindow")
	procSetForegroundWindow = user32.NewProc("SetForegroundWindow")
)

// bringToFront shows the window again after the browser finished signing in.
// Windows may only flash it in the taskbar when another app has the focus.
func bringToFront() {
	h := mainWindow.Load()
	if h == 0 {
		return
	}
	if r, _, _ := procIsIconic.Call(h); r != 0 {
		procShowWindow.Call(h, 9) // SW_RESTORE
	}
	procSetForegroundWindow.Call(h)
}

// openWindow shows the app in a native window using Microsoft Edge WebView2
// (built into Windows 11). If WebView2 is missing, it opens the default browser.
func openWindow(url string) {
	dir := dataDir()
	os.MkdirAll(dir, 0o755)
	w := webview2.NewWithOptions(webview2.WebViewOptions{
		AutoFocus: true,
		DataPath:  dir,
		WindowOptions: webview2.WindowOptions{
			Title:  "Meshly",
			Width:  1180,
			Height: 820,
			Center: true,
			IconId: 1, // the Meshly icon in rsrc_windows_amd64.syso (winres/)
		},
	})
	if w == nil {
		exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
		select {}
	}
	defer w.Destroy()
	mainWindow.Store(uintptr(w.Window()))
	w.Navigate(url)
	w.Run()
}
