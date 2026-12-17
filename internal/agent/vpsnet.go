package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
	"github.com/devweekends/meshly-control-plane/pkg/wgkey"
)

// A VPS's tunnel to its gateway (decision 0044). Its WireGuard interface is
// made here, in the machine's own network namespace, so that its UDP socket
// stays on the machine's internet; then it moves into the VPS's namespace,
// where it is meshly0 with the VPS's private address, and routes send the
// VPS's network (and, egress, all its traffic) through it. Its key is made
// for its placement on this machine and never leaves it: only the public
// half is reported (VPSReport.WGKey), and the gateway lists the VPS with the
// key of its current placement only.
//
// A VPS whose traffic goes through the gateway (Net.Egress) fails closed:
// the guardrails (vpsguard.go) drop everything its network sends past the
// machine, so without the tunnel it has no internet at all, never the home's.

const (
	netIface      = "meshly0"
	netKeepalive  = "25"             // seconds: keeps the home router's mapping, and the gateway's knowledge of where it is
	netCheckEvery = time.Minute      // a tunnel in place is looked at this often
	netRetry      = 30 * time.Second // after a failure
	netCanEvery   = 10 * time.Minute // what this machine can do is asked again this often
)

// netState is a VPS's tunnel as last made: want, what it was made of
// (netKey); ns, the namespace it was made in; at, when it was made or last
// looked at; err, why it couldn't be.
type netState struct {
	want, ns string
	at       time.Time
	err      string
}

// netKey is what a VPS's tunnel is made of ("" for none).
func netKey(s proto.VPSSpec) string {
	n := s.Net
	if n == nil {
		return ""
	}
	return fmt.Sprintf("%s|%s|%s|%s|%t|%d|%d", n.Address, n.Network, n.Gateway, n.GatewayKey, n.Egress, netMTU(n), s.Generation)
}

func netMTU(n *proto.VPSNet) int {
	if n.MTU > 0 {
		return n.MTU
	}
	return proto.NetMTU
}

// tunnelName is VPS id's interface while it is made, in the machine's own
// namespace (at most 15 characters).
func tunnelName(id string) string {
	h := sha256.Sum256([]byte(id))
	return "mwg" + hex.EncodeToString(h[:4])
}

func execNet(stdin, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, lastLines(strings.TrimSpace(string(out)), 2))
	}
	return string(out), nil
}

// netCan says whether this machine can make VPSs' tunnels: WireGuard's tools
// are installed and the kernel makes WireGuard interfaces. Asked again now
// and then: they may be installed while the agent runs.
func (m *vpsManager) netCan() (bool, string) {
	if isDocker(m.bin) {
		return false, "builders host no VPSs"
	}
	m.mu.Lock()
	if !m.netCanAt.IsZero() && time.Since(m.netCanAt) < netCanEvery {
		ok, why := m.netCanOK, m.netCanWhy
		m.mu.Unlock()
		return ok, why
	}
	m.mu.Unlock()
	ok, why := m.netProbe()
	m.mu.Lock()
	if ok != m.netCanOK || m.netCanAt.IsZero() {
		if ok {
			log.Printf("vps: VPSs here can have tunnels to Meshly's gateways (WireGuard)")
		} else {
			log.Printf("vps: VPSs here can't have tunnels to Meshly's gateways: %s", why)
		}
	}
	m.netCanOK, m.netCanWhy, m.netCanAt = ok, why, time.Now()
	m.mu.Unlock()
	return ok, why
}

// probeNet makes and removes a WireGuard interface.
func (m *vpsManager) probeNet() (bool, string) {
	if _, err := exec.LookPath("wg"); err != nil {
		return false, "this machine has no WireGuard tools (apt install wireguard-tools, then restart Meshly's agent)"
	}
	probe := "mwgp" + tunnelName(m.machine)[3:9] // one of its own: two agents on one computer probe apart
	m.netCmd("", "ip", "link", "del", "dev", probe)
	if out, err := m.netCmd("", "ip", "link", "add", "dev", probe, "type", "wireguard"); err != nil {
		return false, "this machine's kernel can't make WireGuard interfaces: " + lastLines(strings.TrimSpace(out), 1)
	}
	m.netCmd("", "ip", "link", "del", "dev", probe)
	return true, ""
}

// netWanted says whether VPS s's tunnel needs making, looking at or taking
// down now. Call with m.mu held.
func (m *vpsManager) netWanted(s proto.VPSSpec, box vpsBox) bool {
	if box.State != "running" {
		return false
	}
	st, had := m.nets[s.ID]
	want := netKey(s)
	switch {
	case want == "":
		return had && st.want != ""
	case st.err != "" && st.want == want:
		return time.Since(st.at) >= netRetry
	case st.want != want:
		return true
	}
	return time.Since(st.at) >= netCheckEvery
}

// keyPathNet is where VPS id's WireGuard key for placement gen is kept.
func (m *vpsManager) keyPathNet(id string, gen int64) string {
	return filepath.Join(m.dir, id, fmt.Sprintf("wg-%d.key", gen))
}

// wgKeyDir is where the agent puts a VPS's tunnel key for wg to read.
const wgKeyDir = "/etc/wireguard/meshly"

// keyForWG is a path wg may read VPS id's key for placement gen from, and
// what to call when it has: a copy in m.wgDir, gone again at once, or the
// key where it is kept.
func (m *vpsManager) keyForWG(id string, gen int64) (string, func(), error) {
	kept := m.keyPathNet(id, gen)
	if m.wgDir == "" {
		return kept, func() {}, nil
	}
	b, err := os.ReadFile(kept)
	if err != nil {
		return "", nil, err
	}
	if err := os.MkdirAll(m.wgDir, 0o700); err != nil {
		return "", nil, err
	}
	f, err := os.CreateTemp(m.wgDir, id+"-*.key")
	if err != nil {
		return "", nil, err
	}
	gone := func() { os.Remove(f.Name()) }
	if _, err := f.Write(b); err != nil {
		f.Close()
		gone()
		return "", nil, err
	}
	if err := f.Close(); err != nil {
		gone()
		return "", nil, err
	}
	return f.Name(), gone, nil
}

// netKeyOf is VPS id's WireGuard key for placement gen, made the first time
// (an older placement's goes then).
func (m *vpsManager) netKeyOf(id string, gen int64) (priv, pub string, err error) {
	path := m.keyPathNet(id, gen)
	if b, err := os.ReadFile(path); err == nil {
		priv = strings.TrimSpace(string(b))
		pub, err = wgkey.Public(priv)
		return priv, pub, err
	}
	if priv, pub, err = wgkey.New(); err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", "", err
	}
	if err := os.WriteFile(path+".new", []byte(priv+"\n"), 0o600); err != nil {
		return "", "", err
	}
	if err := os.Rename(path+".new", path); err != nil {
		return "", "", err
	}
	if old, _ := filepath.Glob(filepath.Join(m.dir, id, "wg-*.key")); len(old) > 0 {
		for _, o := range old {
			if o != path {
				os.Remove(o)
			}
		}
	}
	return priv, pub, nil
}

// netPublicKey is the public key of VPS id's placement gen, if it has one.
func (m *vpsManager) netPublicKey(id string, gen int64) string {
	b, err := os.ReadFile(m.keyPathNet(id, gen))
	if err != nil {
		return ""
	}
	pub, _ := wgkey.Public(strings.TrimSpace(string(b)))
	return pub
}

// connectNet makes VPS s's tunnel as its spec says, takes it down when the
// spec has none, or looks at the one in place. A tunnel that can't be made
// isn't the VPS failing: its page says why (VPSReport.NetError).
func (m *vpsManager) connectNet(s proto.VPSSpec) {
	want := netKey(s)
	ns, err := m.syncNet(s, want)
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case err != nil:
		if prev := m.nets[s.ID]; prev.err != err.Error() {
			log.Printf("vps: %s's tunnel to its gateway: %v", s.Name, err)
		}
		m.nets[s.ID] = netState{want: want, at: time.Now(), err: err.Error()}
	case want == "":
		delete(m.nets, s.ID)
	default:
		m.nets[s.ID] = netState{want: want, ns: ns, at: time.Now()}
	}
}

func (m *vpsManager) syncNet(s proto.VPSSpec, want string) (string, error) {
	path, err := m.netns(s.ID)
	if err != nil {
		return "", err
	}
	ns, _ := os.Readlink(path)
	in := func(args ...string) (string, error) {
		return m.netCmd("", "nsenter", append([]string{"--net=" + path}, args...)...)
	}
	m.mu.Lock()
	st := m.nets[s.ID]
	m.mu.Unlock()
	if want == "" { // turned off: its interface goes, and its own default route comes back
		in("ip", "link", "del", "dev", netIface)
		return ns, m.homeRoute(s.ID, in)
	}
	if ok, why := m.netCan(); !ok {
		return "", errors.New(why)
	}
	if st.want == want && st.ns == ns && st.err == "" && netInPlace(s.Net, in) {
		return ns, nil
	}
	if _, _, err := m.netKeyOf(s.ID, s.Generation); err != nil {
		return "", fmt.Errorf("its WireGuard key: %w", err)
	}
	pid := strings.TrimSuffix(strings.TrimPrefix(path, "/proc/"), "/ns/net")
	if _, err := strconv.Atoi(pid); err != nil {
		return "", fmt.Errorf("no process for its namespace (%s)", path)
	}
	n := s.Net
	allowed := proto.NetRange
	if n.Egress {
		allowed = "0.0.0.0/0"
	}
	// Made whole each time: whatever was there (a half-made one here, an
	// older one inside) goes first.
	tmp := tunnelName(s.ID)
	m.netCmd("", "ip", "link", "del", "dev", tmp)
	in("ip", "link", "del", "dev", netIface)
	if _, err := m.netCmd("", "ip", "link", "add", "dev", tmp, "type", "wireguard"); err != nil {
		return "", err
	}
	key, gone, err := m.keyForWG(s.ID, s.Generation)
	if err != nil {
		m.netCmd("", "ip", "link", "del", "dev", tmp)
		return "", fmt.Errorf("its tunnel key: %w", err)
	}
	defer gone()
	steps := [][]string{
		{"wg", "set", tmp, "private-key", key,
			"peer", n.GatewayKey, "endpoint", n.Gateway, "allowed-ips", allowed, "persistent-keepalive", netKeepalive},
		{"ip", "link", "set", "dev", tmp, "netns", pid},
	}
	for _, c := range steps {
		if _, err := m.netCmd("", c[0], c[1:]...); err != nil {
			m.netCmd("", "ip", "link", "del", "dev", tmp)
			return "", err
		}
	}
	for _, c := range [][]string{
		{"ip", "link", "set", "dev", tmp, "name", netIface},
		{"ip", "address", "add", n.Address + "/32", "dev", netIface},
		{"ip", "link", "set", "dev", netIface, "mtu", strconv.Itoa(netMTU(n)), "up"},
		{"ip", "route", "replace", proto.NetRange, "dev", netIface},
	} {
		if _, err := in(c...); err != nil {
			in("ip", "link", "del", "dev", tmp)
			in("ip", "link", "del", "dev", netIface)
			return "", err
		}
	}
	if n.Egress {
		if _, err := in("ip", "route", "replace", "default", "dev", netIface); err != nil {
			return "", err
		}
	} else if err := m.homeRoute(s.ID, in); err != nil {
		return "", err
	}
	log.Printf("vps: %s is on its private network at %s, through %s (all its traffic: %t)", s.Name, n.Address, n.Gateway, n.Egress)
	return ns, nil
}

// netInPlace says whether a VPS's tunnel is still as it was made: meshly0
// there and up, the private network routed through it and, with egress, its
// default route too. Root on the machine can change any of them (a VPS
// can't); anything amiss makes the tunnel again, whole.
func netInPlace(n *proto.VPSNet, in func(args ...string) (string, error)) bool {
	if out, err := in("ip", "link", "show", "dev", netIface); err != nil || !linkUp(out) {
		return false
	}
	if out, err := in("ip", "-4", "route", "show", proto.NetRange); err != nil || !strings.Contains(out, "dev "+netIface) {
		return false
	}
	if n.Egress {
		out, err := in("ip", "-4", "route", "show", "default")
		return err == nil && strings.Contains(out, "dev "+netIface)
	}
	return true
}

// linkUp says whether `ip link show` printed an interface that is up: UP
// among the flags between < and >.
func linkUp(out string) bool {
	i := strings.Index(out, "<")
	j := strings.Index(out, ">")
	if i < 0 || j < i {
		return false
	}
	for _, f := range strings.Split(out[i+1:j], ",") {
		if f == "UP" {
			return true
		}
	}
	return false
}

// homeRoute gives VPS id back its default route through its own network on
// this machine (its bridge's gateway) when it has none (the tunnel that
// carried it went) or it goes through the tunnel.
func (m *vpsManager) homeRoute(id string, in func(args ...string) (string, error)) error {
	out, _ := in("ip", "-4", "route", "show", "default")
	if strings.Contains(out, "via ") && !strings.Contains(out, netIface) {
		return nil // its own
	}
	gw := m.bridgeGateway(id)
	switch {
	case gw == "" && strings.Contains(out, netIface):
		return errors.New("its network here has no gateway to send its traffic to")
	case gw == "":
		return nil // no network of its own here to route through
	}
	_, err := in("ip", "route", "replace", "default", "via", gw)
	return err
}

// bridgeGateway is the address of VPS id's network's gateway on this machine.
func (m *vpsManager) bridgeGateway(id string) string {
	out, err := m.run("container", "inspect", "--format", "{{range .NetworkSettings.Networks}}{{.Gateway}} {{end}}{{.NetworkSettings.Gateway}}", vpsContainer(id))
	if err != nil {
		return ""
	}
	for _, f := range strings.Fields(out) {
		if f != "<no" && f != "value>" && !strings.HasPrefix(f, "<") {
			return f
		}
	}
	return ""
}

// netReport says what a VPS's report carries about its tunnel: its
// placement's public key, and why it couldn't be made. Call with m.mu held.
func (m *vpsManager) netReport(s proto.VPSSpec, r *proto.VPSReport) {
	if s.Net == nil {
		return
	}
	r.WGKey = m.netPublicKey(s.ID, s.Generation)
	r.NetError = m.nets[s.ID].err
}
