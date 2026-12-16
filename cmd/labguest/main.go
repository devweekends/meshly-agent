//go:build linux

// labguest is the agent inside each lab microVM. Started by the kernel as the
// machine's first process, it sets the machine up and runs itself again as
// "labguest serve", which listens on vsock for the host's agent and runs what
// it asks: checks (exec) and terminals (pty), as root by default. In a
// machine that boots its own systemd, systemd starts it as "labguest
// service" instead. See the control plane's pkg/labguest.
package main

import (
	"log"
	"os"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/labguest"
)

func main() {
	if os.Getpid() == 1 {
		labguest.RunInit()
		return
	}
	if len(os.Args) > 1 && os.Args[1] == labguest.ServiceArg {
		labguest.PrepareService()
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
