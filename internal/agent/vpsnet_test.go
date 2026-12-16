package agent

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
	"github.com/devweekends/meshly-control-plane/pkg/wgkey"
)

// A VPS's tunnel (decision 0044): made once its VPS runs, looked at now and
// then, tried again a while after a failure, made again when its spec
// changes, taken down when its spec has none. Its key is its placement's:
// a new placement makes a new one, and the old one goes. A report carries
// the key's public half and why the tunnel isn't there.
func TestVPSNetState(t *testing.T) {
	m := newVPSManager("podman", "m-1", t.TempDir(), 10, nil)
	s := proto.VPSSpec{ID: "v-1", Name: "box", Generation: 3,
		Net: &proto.VPSNet{Address: "100.64.4.1", Network: "100.64.4.0/22", Gateway: "gw.example:51820", GatewayKey: "K"}}
	running, stopped := vpsBox{State: "running"}, vpsBox{State: "exited"}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.netWanted(s, running) || m.netWanted(s, stopped) {
		t.Fatal("a new tunnel is made while its VPS runs, and only then")
	}
	m.nets[s.ID] = netState{want: netKey(s), at: time.Now()}
	if m.netWanted(s, running) {
		t.Fatal("a tunnel just made")
	}
	m.nets[s.ID] = netState{want: netKey(s), at: time.Now().Add(-netCheckEvery - time.Second)}
	if !m.netWanted(s, running) {
		t.Fatal("a tunnel is looked at now and then")
	}
	m.nets[s.ID] = netState{want: netKey(s), at: time.Now(), err: "no WireGuard"}
	if m.netWanted(s, running) {
		t.Fatal("a failure is tried again only after a while")
	}
	m.nets[s.ID] = netState{want: netKey(s), at: time.Now().Add(-netRetry - time.Second), err: "no WireGuard"}
	if !m.netWanted(s, running) {
		t.Fatal("tried again")
	}
	m.nets[s.ID] = netState{want: netKey(s), at: time.Now()}
	egress := s
	n := *s.Net
	n.Egress = true
	egress.Net = &n
	if !m.netWanted(egress, running) {
		t.Fatal("a changed spec makes it again")
	}
	moved := s
	moved.Generation = 4
	if !m.netWanted(moved, running) {
		t.Fatal("a new placement makes it again")
	}
	off := s
	off.Net = nil
	if !m.netWanted(off, running) {
		t.Fatal("turned off: taken down")
	}
	delete(m.nets, s.ID)
	if m.netWanted(off, running) {
		t.Fatal("nothing to take down")
	}
	if n := tunnelName("v-0123456789abcdef"); len(n) > 15 || !strings.HasPrefix(n, "mwg") || n == tunnelName("v-1") {
		t.Fatalf("interface name: %q", n)
	}

	// Its key, per placement.
	priv, pub, err := m.netKeyOf(s.ID, 3)
	if err != nil || !wgkey.Valid(priv) || !wgkey.Valid(pub) {
		t.Fatalf("key: %v", err)
	}
	if _, again, _ := m.netKeyOf(s.ID, 3); again != pub {
		t.Fatal("a placement keeps its key")
	}
	if info, err := os.Stat(m.keyPathNet(s.ID, 3)); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("its key file: %v %v", info, err)
	}
	var r proto.VPSReport
	m.nets[s.ID] = netState{want: netKey(s), err: "this machine has no WireGuard tools"}
	m.netReport(s, &r)
	if r.WGKey != pub || r.NetError != "this machine has no WireGuard tools" {
		t.Fatalf("report: %+v", r)
	}
	_, pub4, _ := m.netKeyOf(s.ID, 4)
	if pub4 == pub || m.netPublicKey(s.ID, 3) != "" || m.netPublicKey(s.ID, 4) != pub4 {
		t.Fatal("a new placement has a new key, and the old one goes")
	}
	r = proto.VPSReport{}
	m.netReport(off, &r)
	if r.WGKey != "" || r.NetError != "" {
		t.Fatalf("no network, nothing reported: %+v", r)
	}
}
