package agent

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The guardrails' table: VPS bridges as a set, port 25 and every private
// destination dropped on the way out, nothing of the machine but DNS; and
// nftables takes it (checked without applying, where nft can).
func TestGuardRules(t *testing.T) {
	rules := guardRules(guardTable("m-1"), []string{"podman1", "podman3"}, []string{"podman3"}, []string{"10.255.255.254"})
	for _, want := range []string{
		"add table inet meshly_vps_m_1\ndelete table inet meshly_vps_m_1\ntable inet meshly_vps_m_1 {",
		`elements = { "podman1", "podman3" }`,
		"type filter hook forward priority -10; policy accept;",
		"iifname @vps tcp dport 25 drop",
		"iifname @vps ip daddr { 10.255.255.254 } meta l4proto { tcp, udp } th dport 53 accept",
		"iifname @vps ip daddr { 0.0.0.0/8, 10.0.0.0/8, 100.64.0.0/10, 127.0.0.0/8, 169.254.0.0/16, 172.16.0.0/12, 192.0.0.0/24, 192.168.0.0/16",
		"iifname @vps ip6 daddr { ::1/128, fc00::/7, fe80::/10, ff00::/8 } drop",
		"type filter hook input priority -10; policy accept;",
		"iifname @vps meta l4proto { tcp, udp } th dport 53 accept\n\t\tiifname @vps drop",
		// A VPS whose traffic goes through a gateway (decision 0044): its
		// network fails closed, DNS to the machine's resolvers aside.
		"set egress {\n\t\ttype ifname\n\t\telements = { \"podman3\" }",
		"th dport 53 accept\n\t\tiifname @egress drop",
	} {
		if !strings.Contains(rules, want) {
			t.Fatalf("no %q in\n%s", want, rules)
		}
	}
	if strings.Index(rules, "tcp dport 25 drop") > strings.Index(rules, "th dport 53 accept") {
		t.Fatal("port 25 must be dropped before anything is let through")
	}
	if guardTable("m-x.y/z") != "meshly_vps_m_x_y_z" || len(guardTable(strings.Repeat("a", 100))) != 64 {
		t.Fatalf("table names: %q", guardTable("m-x.y/z"))
	}
	empty := guardRules("meshly_vps_t", nil, nil, nil)
	if strings.Contains(empty, "elements") || strings.Contains(empty, "dport 53 accept\n\t\tiifname @vps ip daddr {") {
		t.Fatalf("no bridges, no resolvers:\n%s", empty)
	}
	// nftables itself: check mode validates without applying (root needed).
	nft, err := exec.LookPath("nft")
	if err != nil || os.Geteuid() != 0 {
		t.Log("not checked by nftables here")
		return
	}
	for _, r := range []string{rules, empty} {
		cmd := exec.Command(nft, "-c", "-f", "-")
		cmd.Stdin = strings.NewReader(r)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("nft -c: %v %s\n%s", err, out, r)
		}
	}
}

func TestPrivateResolvers(t *testing.T) {
	p := filepath.Join(t.TempDir(), "resolv.conf")
	os.WriteFile(p, []byte("# comment\nnameserver 127.0.0.53\nnameserver 10.255.255.254\nnameserver 8.8.8.8\n"+
		"nameserver 192.168.1.1\nnameserver fe80::1\nnameserver 100.100.100.100\nsearch lan\n"), 0o644)
	if got := strings.Join(privateResolvers(p), ","); got != "10.255.255.254,192.168.1.1,100.100.100.100" {
		t.Fatalf("resolvers: %s", got)
	}
	if privateResolvers(filepath.Join(t.TempDir(), "none")) != nil {
		t.Fatal("a missing file has resolvers")
	}
}
