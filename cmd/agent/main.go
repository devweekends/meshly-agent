package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"

	"fyp/internal/agent"
	"fyp/internal/nbd"
)

func main() {
	var c agent.Config
	host, _ := os.Hostname()
	flag.StringVar(&c.CP, "cp", "http://localhost:8080", "control plane URL")
	flag.StringVar(&c.Key, "key", "", "join key (only needed the first time)")
	flag.StringVar(&c.Name, "name", host, "machine name shown in the dashboard")
	flag.IntVar(&c.CPUMilli, "cpu", 2000, "CPU to share, in millicores (1000 = 1 core); capped at what the machine has")
	flag.IntVar(&c.MemMB, "mem", 2048, "memory to share, in MB; capped at what the machine has")
	flag.IntVar(&c.ReserveMemMB, "reserve-mem", 0, "MB always kept free for the owner; 0 = 512 MB or 10% of RAM")
	flag.StringVar(&c.StateDir, "state-dir", "/var/lib/fyp-agent", "where identity.json and state.json live")
	flag.StringVar(&c.RuntimeBin, "runtime", "podman", "container CLI (podman or docker)")
	flag.StringVar(&c.PikoURL, "piko-url", "http://localhost:8001", "Piko upstream URL, where app tunnels connect")
	flag.String("piko", "", "ignored: tunnels now use Piko's Go library inside the agent (kept so old scripts still start)")
	flag.StringVar(&c.LocalAddr, "local", "127.0.0.1:7070", "local API for the desktop app (empty = off)")
	flag.StringVar(&c.RailpackBin, "railpack", "railpack", "builder machines: the Railpack CLI, for apps without a Dockerfile")
	buildkit := os.Getenv("BUILDKIT_HOST")
	if buildkit == "" {
		buildkit = "docker-container://buildkit"
	}
	flag.StringVar(&c.BuildKitHost, "buildkit-host", buildkit, "builder machines: the BuildKit Railpack builds on (env BUILDKIT_HOST)")
	flag.IntVar(&c.VPSStoreGB, "vps-store-gb", 200, "the most the VPS store may grow to, in GB, when it is an XFS image (it takes only what its disks use)")
	flag.BoolVar(&c.VPSWriteLog, "vps-write-log", true, "serve VPS disks through NBD and send every write to the hub within seconds, where this machine can (false: photos every minute only)")
	release := flag.Int("release-nbd", -1, "let /dev/nbdN go and exit: a VPS disk no agent will serve again (whatever is mounted on it gets I/O errors)")
	flag.Parse()
	log.SetPrefix("[" + c.Name + "] ")
	if *release >= 0 {
		if err := nbd.Release(*release); err != nil {
			log.Fatal(err)
		}
		log.Printf("nbd%d released", *release)
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := agent.New(c).Run(ctx); err != nil {
		log.Fatal(err)
	}
}
