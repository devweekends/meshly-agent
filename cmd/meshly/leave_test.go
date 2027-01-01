package main

import (
	"reflect"
	"strings"
	"testing"
)

func TestMountsInTakesOnlyTheStateFolders(t *testing.T) {
	mountinfo := `22 1 8:1 / / rw,relatime - ext4 /dev/sda1 rw
30 22 0:5 / /var/lib/meshly-server-other rw - tmpfs tmpfs rw
31 22 7:0 / /var/lib/meshly-server/labs/store rw - ext4 /dev/loop0 rw
32 31 43:0 / /var/lib/meshly-server/labs/store/t1/mnt rw - ext4 /dev/nbd0 rw
33 22 0:6 / /var/lib/meshly-server/vps\040root rw - ext4 /dev/nbd1 rw
34 22 0:7 / /home/owner/data rw - ext4 /dev/sdb1 rw
35 22 0:8 / /var/lib/ccloud-agent/vps/x rw - ext4 /dev/nbd2 rw`
	got := mountsIn(mountinfo, []string{"/var/lib/meshly-server", "/var/lib/ccloud-agent"})
	want := []string{
		"/var/lib/meshly-server/labs/store/t1/mnt", // the deepest first
		"/var/lib/meshly-server/labs/store",
		"/var/lib/meshly-server/vps root",
		"/var/lib/ccloud-agent/vps/x",
	}
	if len(got) != len(want) {
		t.Fatalf("mountsIn = %q, want %q", got, want)
	}
	// Same length entries may come in either order; the deepest is first.
	if got[0] != want[0] {
		t.Fatalf("mountsIn = %q: the deepest should be first", got)
	}
	seen := map[string]bool{}
	for _, g := range got {
		seen[g] = true
	}
	for _, w := range want {
		if !seen[w] {
			t.Errorf("mountsIn missed %q: %q", w, got)
		}
	}
	for _, g := range got {
		if g == "/" || g == "/home/owner/data" || g == "/var/lib/meshly-server-other" {
			t.Errorf("mountsIn took %q, outside the state folders", g)
		}
	}
}

func TestUnder(t *testing.T) {
	dirs := []string{"/var/lib/meshly-server"}
	for p, want := range map[string]bool{
		"/var/lib/meshly-server":            true,
		"/var/lib/meshly-server/labs/x.img": true,
		"/var/lib/meshly-server-old/x":      false,
		"/var/lib":                          false,
		"/var/lib/meshly-server/../x":       false,
	} {
		if got := under(p, dirs); got != want {
			t.Errorf("under(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestUniqKeepsOrder(t *testing.T) {
	if got := uniq([]string{"b", "a", "b", "c", "a"}); !reflect.DeepEqual(got, []string{"b", "a", "c"}) {
		t.Fatalf("uniq = %q", got)
	}
}

// leave --everything takes the firewall tables around this machine's apps and
// VPSs, and not the owner's or another agent's.
func TestGuardTablesIn(t *testing.T) {
	out := "table inet filter\ntable inet meshly_vps_m_1\ntable inet meshly_apps_m_1\ntable inet meshly_apps_m_12\ntable ip meshly_apps_m_1\n"
	if got, want := guardTablesIn(out, "m-1"), []string{"meshly_vps_m_1", "meshly_apps_m_1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("machine m-1: %q, want %q", got, want)
	}
	if got, want := guardTablesIn(out, ""), []string{"meshly_vps_m_1", "meshly_apps_m_1", "meshly_apps_m_12"}; !reflect.DeepEqual(got, want) {
		t.Errorf("a machine it doesn't know: %q, want %q", got, want)
	}
	long := strings.Repeat("x", 80) // nft names are cut to 64, as the agent cuts them
	cut := ("meshly_apps_" + long)[:64]
	if got := guardTablesIn("table inet "+cut+"\n", long); !reflect.DeepEqual(got, []string{cut}) {
		t.Errorf("a long name: %q", got)
	}
}
