package agent

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// guardedPodman is a Podman whose programs are scripts that note what they
// were asked; nft answers with nftExit.
func guardedPodman(t *testing.T, nftExit string) (p *Podman, calls func() string) {
	t.Helper()
	dir := t.TempDir()
	noted := filepath.Join(dir, "calls")
	write := func(name, body string) string {
		f := filepath.Join(dir, name)
		if err := os.WriteFile(f, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
		return f
	}
	podman := write("podman", `echo "podman $*" >> `+noted+`
case "$*" in
  *--format*) echo podman7 ;;
  "network inspect "*) [ -e `+dir+`/made ] || exit 1 ;;
  "network create "*) touch `+dir+`/made ;;
esac
`)
	nft := write("nft", `{ echo "nft $*"; cat; } >> `+noted+"\nexit "+nftExit+"\n")
	p = &Podman{Bin: podman, Machine: "m-1", GuardApps: true, nft: nft}
	return p, func() string { b, _ := os.ReadFile(noted); return string(b) }
}

// An app or job on a shared laptop starts on the agent's own network, its
// guardrails in place first.
func TestAppsStartBehindTheGuard(t *testing.T) {
	p, calls := guardedPodman(t, "0")
	for _, id := range []string{"i-1", "i-2"} {
		if err := p.Start(proto.InstanceSpec{ID: id, Kind: proto.KindJob, Image: "img", CPUMilli: 250, MemMB: 128}, 0, true); err != nil {
			t.Fatal(err)
		}
	}
	got := calls()
	rules, run := strings.Index(got, "add table inet meshly_apps_m_1"), strings.Index(got, "podman run ")
	if rules < 0 || run < 0 || rules > run {
		t.Fatalf("the rules must come before the first container:\n%s", got)
	}
	if !strings.Contains(got, `elements = { "podman7" }`) || strings.Count(got, "--network meshly-apps-m-1 ") != 2 {
		t.Fatalf("not on the guarded network:\n%s", got)
	}
	if strings.Count(got, "network create") != 1 || strings.Count(got, "nft -f") != 1 {
		t.Fatalf("the network and rules are made once:\n%s", got)
	}
	// Written again after a while, in case something flushed them.
	p.KeepGuard()
	p.guardAt = time.Now().Add(-2 * guardEvery)
	p.KeepGuard()
	if n := strings.Count(calls(), "nft -f"); n != 2 {
		t.Fatalf("rules written %d times, want 2", n)
	}
}

// Without nftables apps still run, as VPSs do, and it is tried again.
func TestAppsRunWithoutNftables(t *testing.T) {
	p, calls := guardedPodman(t, "1")
	for range 2 {
		if err := p.Start(proto.InstanceSpec{ID: "i-1", Kind: proto.KindJob, Image: "img"}, 0, true); err != nil {
			t.Fatal(err)
		}
	}
	if p.guardWhy == "" || strings.Count(calls(), "podman run ") != 2 || strings.Count(calls(), "nft -f") != 2 {
		t.Fatalf("why %q:\n%s", p.guardWhy, calls())
	}
}

// An organization's servers keep the default network; community ones don't.
func TestGuardIsForSharedLaptops(t *testing.T) {
	if !orgServer("sk_abc") || orgServer("ek_abc") || orgServer("") {
		t.Fatal("which machines are an organization's")
	}
	p, calls := guardedPodman(t, "0")
	p.GuardApps = false
	if err := p.Start(proto.InstanceSpec{ID: "i-1", Kind: proto.KindJob, Image: "img"}, 0, false); err != nil {
		t.Fatal(err)
	}
	if got := calls(); strings.Contains(got, "network") || strings.Contains(got, "nft") {
		t.Fatalf("an organization's server was fenced:\n%s", got)
	}
}

// The real thing, as root with Podman and nftables: a container started by the
// agent reaches the internet, and neither a neighbour of the machine nor the
// machine itself, while its published port still answers.
// MESHLY_APPS_REAL_LAN and MESHLY_APPS_REAL_SELF are pages at private
// addresses, on another computer and on this one.
func TestAppGuardReal(t *testing.T) {
	lan, self := os.Getenv("MESHLY_APPS_REAL_LAN"), os.Getenv("MESHLY_APPS_REAL_SELF")
	if lan == "" || self == "" {
		t.Skip("set MESHLY_APPS_REAL_LAN and MESHLY_APPS_REAL_SELF, as root with Podman and nftables")
	}
	const image = "docker.io/library/alpine:3.20"
	p := &Podman{Bin: "podman", Machine: "guardtest", GuardApps: true, EnvDir: t.TempDir()}
	t.Cleanup(func() {
		p.Remove(ContainerName("g-job"))
		p.Remove(ContainerName("g-web"))
		p.run("network", "rm", "-f", appNetwork(p.Machine))
		exec.Command("nft", "delete", "table", "inet", appGuardTable(p.Machine)).Run()
	})
	try := func(name, url string) string {
		return "wget -qO /dev/null -T 5 " + url + " 2>/dev/null && echo " + name + "=open || echo " + name + "=shut; "
	}
	if err := p.Start(proto.InstanceSpec{ID: "g-job", Kind: proto.KindJob, Image: image, CPUMilli: 250, MemMB: 128,
		Cmd: []string{"sh", "-c", try("lan", lan) + try("self", self) + try("net", "https://example.com/")}}, 0, true); err != nil {
		t.Fatal(err)
	}
	p.run("wait", ContainerName("g-job"))
	if out := strings.Join(strings.Fields(p.Logs(ContainerName("g-job"))), " "); out != "lan=shut self=shut net=open" {
		t.Fatalf("what the job reached: %s", out)
	}
	port, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Start(proto.InstanceSpec{ID: "g-web", Kind: proto.KindService, Image: image, CPUMilli: 250, MemMB: 128, Port: 8000,
		Cmd: []string{"nc", "-lk", "-p", "8000", "-e", "echo", "hi"}}, port, true); err != nil {
		t.Fatal(err)
	}
	a := New(Config{StateDir: t.TempDir()})
	for end := time.Now().Add(10 * time.Second); !a.answers("g-web", port); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the app's published port doesn't answer the agent")
		}
	}
}
