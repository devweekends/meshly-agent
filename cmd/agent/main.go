package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/devweekends/meshly-agent/internal/agent"
	"github.com/devweekends/meshly-agent/internal/nbd"
	"github.com/devweekends/meshly-agent/internal/version"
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
	flag.StringVar(&c.LabsFirecracker, "labs-firecracker", "", "lab machines: the firecracker binary (with -labs-kernel and -labs-guest)")
	flag.StringVar(&c.LabsKernel, "labs-kernel", "", "lab machines: the uncompressed guest kernel for lab microVMs")
	flag.StringVar(&c.LabsGuest, "labs-guest", "", "lab machines: the guest agent (cmd/labguest) built for this machine's CPU")
	flag.StringVar(&c.LabsJailer, "labs-jailer", "", "lab machines: Firecracker's jailer (default: jailer beside the firecracker binary)")
	flag.StringVar(&c.LabsVMM, "labs-vmm", "", "lab machines: what runs them: firecracker, or cloud-hypervisor (default: Firecracker, or Cloud Hypervisor where /dev/kvm is PVM's)")
	flag.StringVar(&c.LabsCloudHypervisor, "labs-cloud-hypervisor", "", "lab machines: the cloud-hypervisor binary, when Cloud Hypervisor runs them (with -labs-kernel and -labs-guest)")
	labsJail := flag.Bool("labs-jail", true, "lab machines: run each one jailed, by Firecracker's jailer in a locked-down Podman container (false: as root on the host, for development only)")
	flag.StringVar(&c.LabsLocalImages, "labs-local-images", "", "lab machines, development only: a folder lab images may come from as ext4 files (file:///folder/name:tag)")
	flag.StringVar(&c.LabsPodman, "labs-podman", "podman", "lab machines: the Podman that bakes lab images")
	flag.StringVar(&c.LabsVM.Image, "labs-vm-image", "docker.io/library/ubuntu:24.04", "lab machines: the image vm: true labs get in place of edorax-labvm")
	labsVMPackages := flag.String("labs-vm-packages", strings.Join(agent.DefaultLabsVMPackages, ","), "lab machines: packages added to vm: true machines, comma-separated (they boot systemd, so it must be one)")
	flag.IntVar(&c.LabsStoreGB, "labs-store-gb", agent.DefaultLabsStoreGB, "lab machines: the most GB lab templates keep; past it the least recently used go (-1: no limit)")
	flag.BoolVar(&c.LabsShare, "labs-share", false, "lab machines: run lab sessions from the first start; the owner's later choice (meshly labs on|off, the desktop app) wins")
	labsVMImages := flag.String("labs-vm-images", strings.Join(agent.DefaultLabsVMImages, ","), "lab machines: container images loaded into Docker in vm: true machines before their setup, comma-separated (labs have no network; default: those Edorax's Docker labs use)")
	flag.BoolVar(&c.VPSWriteLog, "vps-write-log", true, "serve VPS disks through NBD and send every write to the hub within seconds, where this machine can (false: photos every minute only)")
	release := flag.Int("release-nbd", -1, "let /dev/nbdN go and exit: a VPS disk no agent will serve again (whatever is mounted on it gets I/O errors)")
	fence := flag.Bool("vps-fence", false, "run as the agent's VPS fence keeper (the agent starts it): pause this machine's VPSs once the agent in -state-dir hasn't heard from the control plane for a minute")
	showVersion := flag.Bool("version", false, "print this agent's version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version.String())
		return
	}
	c.LabsVM.Packages = splitList(*labsVMPackages)
	c.LabsUnjailed = !*labsJail
	c.LabsVM.Images = splitList(*labsVMImages)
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
	if *fence {
		if err := agent.RunVPSFence(ctx, c.StateDir, c.RuntimeBin); err != nil {
			log.Fatal(err)
		}
		return
	}
	log.Printf("meshly agent %s", version.String())
	if err := agent.New(c).Run(ctx); err != nil {
		log.Fatal(err)
	}
}

// splitList splits a comma-separated flag, leaving out empty items.
func splitList(s string) []string {
	out := []string{}
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
