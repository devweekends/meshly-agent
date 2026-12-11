//go:build !windows && !darwin

package main

import "log"

// openWindow on Linux: no native window in the MVP; open the URL in a browser.
func openWindow(url string) {
	log.Printf("Meshly is running at %s (open it in a browser)", url)
	select {}
}
