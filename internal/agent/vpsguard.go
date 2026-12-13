package agent

import (
	"bufio"
	"fmt"
	"log"
	"net/netip"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Guardrails around a VPS's network (the EC2 report, E5). A VPS may reach the
// internet, and nothing else around it:
//
//   - not the machine it runs on: only DNS, which Podman's resolver answers
//     at its network's gateway;
//   - not the network around the machine (the volunteer's home: their
//     router, their other computers), nor cloud metadata addresses, nor any
//     other private, link-local, shared (CGNAT) or multicast address;
//   - no mail on port 25: home addresses are on every mail blocklist, and an
//     open port 25 is what spammers look for.
//
// The rules sit in an nftables table of this agent's own
// (meshly_vps_<machine>), keyed by each VPS network's bridge, and are written
// whole and at once (nft -f) whenever the set of bridges changes, before a
// VPS on a new network starts. They run ahead of Podman's own rules
// (priority -10), and a drop in any table is final.

// guardPrivate4 and guardPrivate6 are where a VPS may never go.
const (
	guardPrivate4 = "0.0.0.0/8, 10.0.0.0/8, 100.64.0.0/10, 127.0.0.0/8, 169.254.0.0/16, 172.16.0.0/12, " +
		"192.0.0.0/24, 192.168.0.0/16, 198.18.0.0/15, 224.0.0.0/4, 240.0.0.0/4"
	guardPrivate6 = "::1/128, fc00::/7, fe80::/10, ff00::/8"
	// guardEvery is how often the rules are written again even when nothing
	// changed: something on the machine may have flushed them.
	guardEvery = 10 * time.Minute
)

var notTableChar = regexp.MustCompile(`[^a-zA-Z0-9_]`)

// guardTable is this agent's nftables table.
func guardTable(machine string) string {
	t := "meshly_vps_" + notTableChar.ReplaceAllString(machine, "_")
	if len(t) > 64 {
		t = t[:64]
	}
	return t
}

// guardRules is the whole table for these bridges. resolvers are the private
// name servers the machine itself uses: a VPS network without Podman's
// resolver is given the machine's, which DNS alone may reach. egress are the
// bridges of VPSs whose traffic goes through a gateway (decision 0043):
// nothing they send goes past the machine but DNS (their traffic leaves in
// their tunnels, which the machine itself sends), so without its tunnel such
// a VPS has no internet, never the home's.
func guardRules(table string, bridges, egress, resolvers []string) string {
	var b strings.Builder
	// add then delete: the table goes whether or not it was there, and the
	// new one takes its place in the same transaction.
	fmt.Fprintf(&b, "add table inet %s\ndelete table inet %s\ntable inet %s {\n", table, table, table)
	b.WriteString("\tset vps {\n\t\ttype ifname\n")
	if len(bridges) > 0 {
		q := make([]string, len(bridges))
		for i, br := range bridges {
			q[i] = `"` + br + `"`
		}
		fmt.Fprintf(&b, "\t\telements = { %s }\n", strings.Join(q, ", "))
	}
	b.WriteString("\t}\n")
	b.WriteString("\tset egress {\n\t\ttype ifname\n")
	if len(egress) > 0 {
		q := make([]string, len(egress))
		for i, br := range egress {
			q[i] = `"` + br + `"`
		}
		fmt.Fprintf(&b, "\t\telements = { %s }\n", strings.Join(q, ", "))
	}
	b.WriteString("\t}\n")
	b.WriteString("\tchain out {\n\t\ttype filter hook forward priority -10; policy accept;\n")
	b.WriteString("\t\tiifname @vps tcp dport 25 drop\n")
	if len(resolvers) > 0 {
		fmt.Fprintf(&b, "\t\tiifname @vps ip daddr { %s } meta l4proto { tcp, udp } th dport 53 accept\n", strings.Join(resolvers, ", "))
	}
	b.WriteString("\t\tiifname @egress drop\n")
	fmt.Fprintf(&b, "\t\tiifname @vps ip daddr { %s } drop\n", guardPrivate4)
	fmt.Fprintf(&b, "\t\tiifname @vps ip6 daddr { %s } drop\n", guardPrivate6)
	b.WriteString("\t}\n")
	b.WriteString("\tchain in {\n\t\ttype filter hook input priority -10; policy accept;\n")
	b.WriteString("\t\tiifname @vps ct state established,related accept\n")
	b.WriteString("\t\tiifname @vps meta l4proto { tcp, udp } th dport 53 accept\n")
	b.WriteString("\t\tiifname @vps drop\n\t}\n}\n")
	return b.String()
}

// privateResolvers are the machine's own name servers at private addresses
// (/etc/resolv.conf): a VPS network without Podman's resolver uses them.
func privateResolvers(path string) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fs := strings.Fields(sc.Text())
		if len(fs) < 2 || fs[0] != "nameserver" {
			continue
		}
		ip, err := netip.ParseAddr(fs[1])
		if err != nil || !ip.Is4() || ip.IsLoopback() || !(ip.IsPrivate() || ip.IsLinkLocalUnicast() || netip.MustParsePrefix("100.64.0.0/10").Contains(ip)) {
			continue
		}
		out = append(out, ip.String())
	}
	return out
}

// guard keeps the guardrails for the VPS networks of ids, and says why not
// when it can't ("" when they are in place).
func (m *vpsManager) guard(ids []string) string {
	if isDocker(m.bin) {
		return "" // builders host no VPSs
	}
	var bridges, egress []string
	for _, id := range ids {
		if br := m.bridge(id); br != "" {
			bridges = append(bridges, br)
			m.mu.Lock()
			if m.egress[id] {
				egress = append(egress, br)
			}
			m.mu.Unlock()
		}
	}
	sort.Strings(bridges)
	sort.Strings(egress)
	key := strings.Join(bridges, ",") + "|" + strings.Join(egress, ",")
	m.mu.Lock()
	same := m.guardKey == key && m.guardErr == "" && time.Since(m.guardAt) < guardEvery
	m.mu.Unlock()
	if same {
		return ""
	}
	rules := guardRules(guardTable(m.machine), bridges, egress, privateResolvers("/etc/resolv.conf"))
	cmd := exec.Command(m.nft, "-f", "-")
	cmd.Stdin = strings.NewReader(rules)
	out, err := cmd.CombinedOutput()
	why := ""
	if err != nil {
		why = fmt.Sprintf("nftables: %v %s", err, lastLines(strings.TrimSpace(string(out)), 2))
	}
	m.mu.Lock()
	if why != m.guardErr {
		if why != "" {
			log.Printf("vps: the guardrails around VPS networks aren't in place: %s", why)
		} else {
			log.Printf("vps: guardrails in place around %d VPS network(s)", len(bridges))
		}
	}
	m.guardKey, m.guardErr, m.guardAt = key, why, time.Now()
	m.mu.Unlock()
	return why
}

// bridge is the bridge of VPS id's network ("" for none yet), remembered:
// a network keeps its bridge for its life.
func (m *vpsManager) bridge(id string) string {
	m.mu.Lock()
	br, ok := m.bridges[id]
	m.mu.Unlock()
	if ok {
		return br
	}
	out, err := m.run("network", "inspect", "--format", "{{.NetworkInterface}}", vpsNetwork(id))
	if err != nil || strings.TrimSpace(out) == "" {
		return ""
	}
	br = strings.TrimSpace(out)
	m.mu.Lock()
	m.bridges[id] = br
	m.mu.Unlock()
	return br
}
