package agent

import (
	"fmt"
	"log"
	"os/exec"
	"strings"
	"time"
)

// Guardrails around apps and jobs, the same as VPSs have (vpsguard.go): on a
// shared laptop they reach the internet, and not the home it stands in (the
// router, the other computers), nor the laptop itself, nor port 25.
//
// They run on a Podman network of this agent's own (meshly-apps-<machine>),
// not on Podman's default one, so that the rules, which go by the network's
// bridge, leave the owner's own containers alone. The network has no resolver
// of its own: a container uses the machine's name servers, as it did on the
// default network, and can't look its neighbours up by name.
//
// An organization's servers (joined with its server key, sk_…) keep the
// default network: their apps may need a database on the organization's own
// network, and its admin answers for both.
//
// Without nftables, or if the network can't be made, apps still run, as VPSs
// do, and the log says what is missing.

// orgServer: the machine joined with an organization's server key.
func orgServer(key string) bool { return strings.HasPrefix(key, "sk_") }

func appNetwork(machine string) string { return "meshly-apps-" + machine }

// appGuardTable is the nftables table for this machine's apps, next to the
// VPSs' (guardTable).
func appGuardTable(machine string) string {
	t := "meshly_apps_" + notTableChar.ReplaceAllString(machine, "_")
	return t[:min(len(t), 64)]
}

// Where a machine's name servers are written. Podman gives containers
// systemd-resolved's own list when /etc/resolv.conf only names its stub.
var resolvConfs = []string{"/etc/resolv.conf", "/run/systemd/resolve/resolv.conf"}

// guardedNetwork is the network apps start on, its guardrails in place, or ""
// for the default one.
func (p *Podman) guardedNetwork() string {
	if !p.GuardApps || isDocker(p.Bin) {
		return ""
	}
	p.guardMu.Lock()
	defer p.guardMu.Unlock()
	name := appNetwork(p.Machine)
	if p.appBridge == "" {
		if _, err := p.run("network", "inspect", name); err != nil {
			if out, err := p.run("network", "create", "--disable-dns", name); err != nil {
				p.noteGuard("no network of their own: " + lastLines(out, 1))
				return ""
			}
		}
		br, err := p.run("network", "inspect", "--format", "{{.NetworkInterface}}", name)
		if err != nil || br == "" || strings.ContainsAny(br, " \n") {
			p.noteGuard("the bridge of their network is unknown: " + lastLines(br, 1))
			return name
		}
		p.appBridge = br
	}
	p.writeGuard()
	return name
}

// KeepGuard writes the guardrails again now and then, once apps have run
// here: something on the machine may have flushed them.
func (p *Podman) KeepGuard() {
	p.guardMu.Lock()
	defer p.guardMu.Unlock()
	if p.appBridge != "" {
		p.writeGuard()
	}
}

// writeGuard puts the rules in place unless they were lately. Called with
// guardMu held.
func (p *Podman) writeGuard() {
	if p.guardWhy == "" && time.Since(p.guardAt) < guardEvery {
		return
	}
	var resolvers []string
	seen := map[string]bool{}
	for _, f := range resolvConfs {
		for _, ip := range privateResolvers(f) {
			if !seen[ip] {
				seen[ip] = true
				resolvers = append(resolvers, ip)
			}
		}
	}
	nft := p.nft
	if nft == "" {
		nft = "nft"
	}
	cmd := exec.Command(nft, "-f", "-")
	cmd.Stdin = strings.NewReader(guardRules(appGuardTable(p.Machine), []string{p.appBridge}, nil, resolvers))
	why := ""
	if out, err := cmd.CombinedOutput(); err != nil {
		why = fmt.Sprintf("nftables: %v %s", err, lastLines(strings.TrimSpace(string(out)), 2))
	}
	p.noteGuard(why)
	p.guardAt = time.Now()
}

// noteGuard logs a change in whether the guardrails are in place.
func (p *Podman) noteGuard(why string) {
	switch {
	case why != "" && why != p.guardWhy:
		log.Printf("apps: the guardrails around apps and jobs aren't in place, so they can reach the network around this machine: %s", why)
	case why == "" && (p.guardWhy != "" || p.guardAt.IsZero()):
		log.Printf("apps: guardrails in place: apps and jobs reach the internet, not the network around this machine")
	}
	p.guardWhy = why
}
