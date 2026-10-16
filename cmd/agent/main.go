package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"

	"fyp/internal/agent"
)

func main() {
	var c agent.Config
	host, _ := os.Hostname()
	flag.StringVar(&c.CP, "cp", "http://localhost:8080", "control plane URL")
	flag.StringVar(&c.Key, "key", "", "enrollment key (only needed the first time)")
	flag.StringVar(&c.Name, "name", host, "machine name shown in the CLI")
	flag.IntVar(&c.CPUMilli, "cpu", 2000, "CPU to share, in millicores (1000 = 1 core)")
	flag.IntVar(&c.MemMB, "mem", 2048, "memory to share, in MB")
	flag.IntVar(&c.ReserveMemMB, "reserve-mem", 0, "MB always kept free for the owner (Meshly); 0 = 512 MB or 10% of RAM")
	flag.StringVar(&c.StateDir, "state-dir", "/var/lib/fyp-agent", "where identity.json and state.json live")
	flag.StringVar(&c.RuntimeBin, "runtime", "podman", "container CLI (podman or docker)")
	flag.StringVar(&c.PikoBin, "piko", "piko", "path to the piko binary, used for tunnels")
	flag.StringVar(&c.PikoURL, "piko-url", "http://localhost:8001", "Piko upstream URL")
	flag.StringVar(&c.LocalAddr, "local", "127.0.0.1:7070", "local API for the desktop app (empty = off)")
	flag.Parse()
	log.SetPrefix("[" + c.Name + "] ")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := agent.New(c).Run(ctx); err != nil {
		log.Fatal(err)
	}
}
