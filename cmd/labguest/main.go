//go:build linux

// labguest is the agent inside each lab microVM. Started by the kernel as the
// machine's first process, it sets the machine up and runs itself again as
// "labguest serve", which listens on vsock for the host's agent and runs what
// it asks: checks (exec) and terminals (pty), as root by default. See
// internal/labguest.
package main

import (
	"log"
	"os"
	"time"

	"fyp/internal/labguest"
)

func main() {
	if os.Getpid() == 1 {
		labguest.RunInit()
		return
	}
	l, err := labguest.ListenVsock(labguest.Port)
	if err != nil {
		log.Fatalf("labguest: %v", err)
	}
	log.Printf("labguest: listening on vsock port %d", labguest.Port)
	for {
		conn, err := l.Accept()
		if err != nil {
			log.Printf("labguest: %v", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		go labguest.Serve(conn)
	}
}
