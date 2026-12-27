//go:build linux

package agent

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/devweekends/meshly-control-plane/pkg/gateway"
	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// TestVPSNetReal sends real traffic through real WireGuard tunnels (decision
// 0044), made the way the agent and the gateway make them, in network
// namespaces of its own: a provider's machine, a gateway and the internet,
// each joined by a cable (veth), and three VPSs on the machine. Nothing
// outside those namespaces is touched. It needs root and ip, wg, nft,
// nsenter, unshare and ping.
//
// It checks that two VPSs of one network reach each other and a third, on
// another network, is out of reach; that a VPS on its network only has no
// way to the internet; that one whose traffic goes through the gateway
// leaves from the gateway's address, and one with a public address leaves
// from it, and is reached at it from the internet; that port 25 never goes
// out; and that a tunnel turned off goes.
func TestVPSNetReal(t *testing.T) {
	if os.Getenv("MESHLY_NET_INNER") != "" {
		netRealInner(t)
		return
	}
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	for _, tool := range []string{"ip", "wg", "nft", "nsenter", "unshare", "ping", "sysctl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("needs %s", tool)
		}
	}
	sh := func(args ...string) {
		t.Helper()
		if out, err := exec.Command(args[0], args[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %v %s", args, err, out)
		}
	}
	suffix := strconv.Itoa(os.Getpid())
	home, gw, inet := "mt-home-"+suffix, "mt-gw-"+suffix, "mt-inet-"+suffix
	for _, ns := range []string{home, gw, inet} {
		sh("ip", "netns", "add", ns)
		ns := ns
		t.Cleanup(func() { exec.Command("ip", "netns", "del", ns).Run() })
	}
	// The machine's cable to the gateway, and the gateway's to the internet.
	sh("ip", "link", "add", "home0", "netns", home, "type", "veth", "peer", "name", "gwhome0", "netns", gw)
	sh("ip", "link", "add", "gwinet0", "netns", gw, "type", "veth", "peer", "name", "inet0", "netns", inet)
	in := func(ns string, args ...string) {
		t.Helper()
		sh(append([]string{"ip", "netns", "exec", ns}, args...)...)
	}
	in(home, "ip", "address", "add", "10.77.0.2/24", "dev", "home0")
	in(gw, "ip", "address", "add", "10.77.0.1/24", "dev", "gwhome0")
	in(gw, "ip", "address", "add", "5.161.200.1/24", "dev", "gwinet0")
	in(inet, "ip", "address", "add", "5.161.200.2/24", "dev", "inet0")
	for _, x := range [][2]string{{home, "home0"}, {home, "lo"}, {gw, "gwhome0"}, {gw, "gwinet0"}, {gw, "lo"}, {inet, "inet0"}, {inet, "lo"}} {
		in(x[0], "ip", "link", "set", "dev", x[1], "up")
	}
	in(gw, "ip", "route", "add", "default", "via", "5.161.200.2")
	cmd := exec.Command("ip", "netns", "exec", home, os.Args[0], "-test.run", "^TestVPSNetReal$", "-test.v", "-test.count=1")
	cmd.Env = append(os.Environ(), "MESHLY_NET_INNER=1", "MESHLY_NET_GW="+gw, "MESHLY_NET_INET="+inet)
	out, err := cmd.CombinedOutput()
	t.Logf("inside the machine's namespace:\n%s", out)
	if err != nil || !strings.Contains(string(out), "--- PASS: TestVPSNetReal") {
		t.Fatalf("it failed: %v", err)
	}
}

// netRealInner runs inside the machine's namespace.
func netRealInner(t *testing.T) {
	gwNS, inetNS := os.Getenv("MESHLY_NET_GW"), os.Getenv("MESHLY_NET_INET")
	inNS := func(ns string) gateway.Runner {
		return func(stdin, name string, args ...string) (string, error) {
			cmd := exec.Command("ip", append([]string{"netns", "exec", ns, name}, args...)...)
			if stdin != "" {
				cmd.Stdin = strings.NewReader(stdin)
			}
			out, err := cmd.CombinedOutput()
			if err != nil {
				return string(out), fmt.Errorf("%s %v: %v: %s", name, args, err, out)
			}
			return string(out), nil
		}
	}
	g, err := gateway.New(gateway.Config{Server: "http://unused.test", Token: "t", StateDir: t.TempDir(), WGDir: t.TempDir(), WAN: "gwinet0", Run: inNS(gwNS)})
	if err != nil {
		t.Fatal(err)
	}
	m := newVPSManager("podman", "m-net", t.TempDir(), 10, nil)
	m.wgDir = t.TempDir() // as the agent does under /etc/wireguard
	type box struct {
		id   string
		ns   string
		spec proto.VPSSpec
	}
	own := ownNetns()
	newBox := func(id string, n proto.VPSNet) *box {
		cmd := exec.Command("unshare", "-n", "sleep", "600")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
		path := fmt.Sprintf("/proc/%d/ns/net", cmd.Process.Pid)
		var link string
		for i := 0; i < 100; i++ { // until unshare has its namespace
			if link, _ = os.Readlink(path); link != "" && link != own {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if out, err := exec.Command("nsenter", "--net="+path, "ip", "link", "set", "dev", "lo", "up").CombinedOutput(); err != nil {
			t.Fatalf("%s: %v %s", id, err, out)
		}
		m.pids[id] = vpsPID{pid: cmd.Process.Pid, ns: link}
		n.Gateway, n.GatewayKey = "10.77.0.1:51820", g.PublicKey()
		return &box{id: id, ns: path, spec: proto.VPSSpec{ID: id, Name: id, Generation: 1, Net: &n}}
	}
	a := newBox("v-a", proto.VPSNet{Address: "100.64.4.1", Network: "100.64.4.0/22"})
	b := newBox("v-b", proto.VPSNet{Address: "100.64.4.2", Network: "100.64.4.0/22", Egress: true})
	c := newBox("v-c", proto.VPSNet{Address: "100.64.8.1", Network: "100.64.8.0/22", Egress: true}) // it has a public address
	for _, x := range []*box{a, b, c} {
		m.connectNet(x.spec)
		if st := m.nets[x.id]; st.err != "" || st.want == "" {
			t.Fatalf("%s's tunnel: %+v", x.id, st)
		}
	}
	peer := func(x *box, public string) proto.GatewayPeer {
		return proto.GatewayPeer{VPS: x.id, PublicKey: m.netPublicKey(x.id, 1), Address: x.spec.Net.Address, Network: x.spec.Net.Network,
			Egress: x.spec.Net.Egress, PublicIP: public}
	}
	if err := g.Apply(proto.GatewayState{Version: 1, Peers: []proto.GatewayPeer{peer(a, ""), peer(b, ""), peer(c, "5.161.200.50")},
		Addresses: []string{"5.161.200.50"}}); err != nil {
		t.Fatal(err)
	}
	ping := func(x *box, to string, tries int) bool {
		for i := 0; i < tries; i++ {
			if exec.Command("nsenter", "--net="+x.ns, "ping", "-c", "1", "-W", "2", to).Run() == nil {
				return true
			}
		}
		return false
	}
	for _, x := range []*box{a, b, c} {
		if !ping(x, proto.GatewayAddress, 6) {
			t.Fatalf("%s can't reach its gateway", x.id)
		}
	}
	if !ping(a, "100.64.4.2", 3) {
		t.Fatal("a can't reach b, on its network")
	}
	if ping(a, "100.64.8.1", 1) {
		t.Fatal("a reached c, on another network")
	}

	// The internet: a server there says who called.
	serve(t, listenIn(t, "/var/run/netns/"+inetNS, "0.0.0.0:8080"))
	from := func(x *box, addr string) (string, error) {
		conn, err := dialInNetns(x.ns, addr, 3*time.Second)
		if err != nil {
			return "", err
		}
		defer conn.Close()
		conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		buf := make([]byte, 64)
		n, err := conn.Read(buf)
		return string(buf[:n]), err
	}
	if got, err := from(a, "5.161.200.2:8080"); err == nil {
		t.Fatalf("a, on its network only, reached the internet (as %s)", got)
	}
	// a's machine sends a's traffic through its tunnel anyway: the gateway
	// lets none of it out.
	for _, c := range [][]string{
		{"wg", "set", netIface, "peer", g.PublicKey(), "allowed-ips", "0.0.0.0/0"},
		{"ip", "route", "replace", "default", "dev", netIface},
	} {
		if out, err := exec.Command("nsenter", append([]string{"--net=" + a.ns}, c...)...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %v %s", c, err, out)
		}
	}
	if got, err := from(a, "5.161.200.2:8080"); err == nil {
		t.Fatalf("the gateway let a, on its network only, out to the internet (as %s)", got)
	}
	if got, err := from(b, "5.161.200.2:8080"); err != nil || got != "5.161.200.1" {
		t.Fatalf("b's traffic leaves from the gateway's address: %q %v", got, err)
	}
	if got, err := from(c, "5.161.200.2:8080"); err != nil || got != "5.161.200.50" {
		t.Fatalf("c's traffic leaves from its own address: %q %v", got, err)
	}
	serve(t, listenIn(t, "/var/run/netns/"+inetNS, "0.0.0.0:25"))
	if _, err := from(b, "5.161.200.2:25"); err == nil {
		t.Fatal("mail went out on port 25")
	}
	// c's public address reaches c, which sees who called.
	serve(t, listenIn(t, c.ns, "0.0.0.0:9090"))
	conn, err := dialInNetns("/var/run/netns/"+inetNS, "5.161.200.50:9090", 3*time.Second)
	if err != nil {
		t.Fatalf("c's public address from the internet: %v", err)
	}
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 64)
	n, _ := conn.Read(buf)
	conn.Close()
	if string(buf[:n]) != "5.161.200.2" {
		t.Fatalf("c saw the call come from %q", buf[:n])
	}

	// c's firewall (decision 0045): only what its rules let in, from where
	// they say; its own connections' answers still get back.
	walled := func(rules ...proto.FirewallRule) {
		t.Helper()
		pc := peer(c, "5.161.200.50")
		pc.Firewall = &proto.Firewall{Rules: rules}
		if err := g.Apply(proto.GatewayState{Version: 2, Peers: []proto.GatewayPeer{peer(a, ""), peer(b, ""), pc},
			Addresses: []string{"5.161.200.50"}}); err != nil {
			t.Fatal(err)
		}
	}
	reaches := func(nsPath string) bool {
		conn, err := dialInNetns(nsPath, "5.161.200.50:9090", 2*time.Second)
		if err != nil {
			return false
		}
		conn.Close()
		return true
	}
	pings := func() bool {
		return exec.Command("nsenter", "--net=/var/run/netns/"+inetNS, "ping", "-c", "1", "-W", "2", "5.161.200.50").Run() == nil
	}
	inet := "/var/run/netns/" + inetNS
	if !pings() || !reaches(b.ns) {
		t.Fatal("before its firewall: ping and b reach c's public address")
	}
	walled(proto.FirewallRule{Proto: "tcp", Ports: "9091"})
	if reaches(inet) || pings() {
		t.Fatal("c's firewall let in a port (or a ping) it has no rule for")
	}
	if got, err := from(c, "5.161.200.2:8080"); err != nil || got != "5.161.200.50" {
		t.Fatalf("behind its firewall, c's own connections still work: %q %v", got, err)
	}
	walled(proto.FirewallRule{Proto: "tcp", Ports: "9000-9100", From: "5.161.200.2"}, proto.FirewallRule{Proto: "icmp"})
	if !reaches(inet) || !pings() {
		t.Fatal("c's firewall kept out what its rules let in")
	}
	if reaches(b.ns) {
		t.Fatal("c's firewall let in b, from an address its rule doesn't name")
	}
	walled(proto.FirewallRule{Proto: "tcp", Ports: "9090", From: "203.0.113.0/24"})
	if reaches(inet) {
		t.Fatal("c's firewall let in the internet from an address its rule doesn't name")
	}
	if err := g.Apply(proto.GatewayState{Version: 3, Peers: []proto.GatewayPeer{peer(a, ""), peer(b, ""), peer(c, "5.161.200.50")},
		Addresses: []string{"5.161.200.50"}}); err != nil || !reaches(inet) {
		t.Fatalf("with its firewall off, everything reaches c again: %v", err)
	}

	// Looked at again: still in place, nothing remade.
	m.nets[a.id] = netState{want: m.nets[a.id].want, ns: m.nets[a.id].ns, at: time.Now().Add(-2 * netCheckEvery)}
	m.connectNet(a.spec)
	if !ping(a, "100.64.4.2", 2) {
		t.Fatal("a lost b after a look")
	}
	// Turned off: its interface goes.
	off := a.spec
	off.Net = nil
	m.connectNet(off)
	if exec.Command("nsenter", "--net="+a.ns, "ip", "link", "show", "dev", netIface).Run() == nil {
		t.Fatal("a's tunnel stayed after it was turned off")
	}
	if _, ok := m.nets[a.id]; ok {
		t.Fatal("a's tunnel is still remembered")
	}
}

// listenIn listens on addr inside the network namespace at nsPath. The
// socket stays there; the thread that made it ends with its goroutine.
func listenIn(t *testing.T, nsPath, addr string) net.Listener {
	t.Helper()
	ch := make(chan any, 1)
	go func() {
		runtime.LockOSThread() // never unlocked
		f, err := os.Open(nsPath)
		if err != nil {
			ch <- err
			return
		}
		defer f.Close()
		if err := unix.Setns(int(f.Fd()), unix.CLONE_NEWNET); err != nil {
			ch <- err
			return
		}
		ln, err := net.Listen("tcp4", addr)
		if err != nil {
			ch <- err
			return
		}
		ch <- ln
	}()
	switch v := (<-ch).(type) {
	case net.Listener:
		t.Cleanup(func() { v.Close() })
		return v
	case error:
		t.Fatalf("listen in %s: %v", nsPath, v)
	}
	return nil
}

// serve answers each connection with the caller's address.
func serve(t *testing.T, ln net.Listener) {
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			host, _, _ := net.SplitHostPort(c.RemoteAddr().String())
			c.Write([]byte(host))
			c.Close()
		}
	}()
}
