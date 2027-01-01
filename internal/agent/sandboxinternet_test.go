package agent

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/devweekends/meshly-control-plane/pkg/labguest"
	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// netLabs is a lab manager whose guest agent's program carries marks (its
// ops), jailed or not.
func netLabs(t *testing.T, jailed bool, marks ...string) *labManager {
	t.Helper()
	guest := filepath.Join(t.TempDir(), "labguest")
	if err := os.WriteFile(guest, []byte("ELF..."+strings.Join(marks, "...")+"..."), 0o755); err != nil {
		t.Fatal(err)
	}
	m := &labManager{guest: guest, sessions: map[string]*labSession{}}
	if jailed {
		m.jail, m.jailer = true, "/usr/local/bin/jailer"
	}
	return m
}

// Sandboxes here reach the internet unless the owner turns it off (meshly
// labs internet off, decision 0081): on where the machine can't is refused,
// off is kept in owner.json, and both are in the status.
func TestLocalSandboxInternetChoice(t *testing.T) {
	dir := t.TempDir()
	// An older agent's "yes" means nothing now; neither does its absence.
	os.WriteFile(filepath.Join(dir, "owner.json"), []byte(`{"labs_share": true, "sandbox_internet": false}`), 0o600)
	a := New(Config{StateDir: dir})
	a.loadOwner()
	if !a.sandboxInternet.Load() {
		t.Fatal("sandboxes' internet is off before the owner said anything")
	}
	srv := httptest.NewServer(a.localMux())
	defer srv.Close()
	post := func(body string) (int, proto.LocalLabs, string) {
		t.Helper()
		res, err := http.Post(srv.URL+"/local/labs/internet", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var raw json.RawMessage
		json.NewDecoder(res.Body).Decode(&raw)
		var st proto.LocalStatus
		var e struct{ Error string }
		json.Unmarshal(raw, &st)
		json.Unmarshal(raw, &e)
		return res.StatusCode, st.Labs, e.Error
	}
	if c, _, msg := post(`{"internet": true}`); c != http.StatusConflict || !strings.Contains(msg, "no lab tools") {
		t.Fatalf("without the lab tools: %d %q", c, msg)
	}
	if c, _, _ := post(`{}`); c != http.StatusBadRequest {
		t.Fatalf("no choice: %d", c)
	}
	if c, l, _ := post(`{"internet": false}`); c != http.StatusOK || l.Internet || l.InternetProblem == "" {
		t.Fatalf("off without the lab tools: %d %+v", c, l)
	}

	for _, c := range []struct {
		m    *labManager
		says string
	}{
		{netLabs(t, true, labguest.SandboxOps), "guest agent is too old"},
		{netLabs(t, false, labguest.SandboxOps, labguest.SandboxNet), "don't run jailed"},
		{netLabs(t, true), "can't run sandboxes"},
	} {
		a.labs = c.m
		if code, _, msg := post(`{"internet": true}`); code != http.StatusConflict || !strings.Contains(msg, c.says) {
			t.Fatalf("want %q: %d %q", c.says, code, msg)
		}
	}

	a.labs = netLabs(t, true, labguest.SandboxOps, labguest.SandboxNet)
	if c, l, _ := post(`{"internet": true}`); c != http.StatusOK || !l.Internet || l.InternetProblem != "" {
		t.Fatalf("on: %d %+v", c, l)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "owner.json")); strings.Contains(string(b), "sandbox_internet") {
		t.Fatalf("owner.json when on: %s", b)
	}
	if c, l, _ := post(`{"internet": false}`); c != http.StatusOK || l.Internet {
		t.Fatalf("off: %d %+v", c, l)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "owner.json")); err != nil || !strings.Contains(string(b), `"sandbox_internet_off": true`) {
		t.Fatalf("owner.json after off: %s %v", b, err)
	}
	again := New(Config{StateDir: dir})
	again.loadOwner()
	if again.sandboxInternet.Load() {
		t.Fatal("after a restart, the owner's off was forgotten")
	}
}

// A sandbox gets the websites its spec lists only where its machine can give
// them, its owner hasn't turned them off, and its spec names its gateway
// (decision 0081): never from this machine's own connection.
func TestInternetFor(t *testing.T) {
	allowed := false
	m := netLabs(t, true, labguest.SandboxOps, labguest.SandboxNet)
	m.internetOK = func() bool { return allowed }
	spec := proto.LabSpec{ID: "sbx_1", Sandbox: true, Internet: &proto.LabInternet{Allow: []string{"pypi.org", "*.github.com"}},
		Egress: &proto.LabEgress{Token: "sbe_x", Gateway: "gw.example:443", Pin: "pin"}}
	if got := m.internetFor(spec); got != nil {
		t.Fatalf("with the owner's off: %q", got)
	}
	allowed = true
	if got := m.internetFor(spec); !slices.Equal(got, spec.Internet.Allow) {
		t.Fatalf("on: %q", got)
	}
	direct := spec
	direct.Egress = nil
	if got := m.internetFor(direct); got != nil {
		t.Fatalf("no gateway: it went out from the machine: %q", got)
	}
	if !m.canSandboxNet() || m.sandboxNetProblem() != "" {
		t.Fatalf("can: %v %q", m.canSandboxNet(), m.sandboxNetProblem())
	}
	lab := spec
	lab.Sandbox = false
	none := spec
	none.Internet = &proto.LabInternet{}
	for name, s := range map[string]proto.LabSpec{"a lab": lab, "an empty list": none, "no internet": {ID: "sbx_2", Sandbox: true}} {
		if got := m.internetFor(s); got != nil {
			t.Fatalf("%s: %q", name, got)
		}
	}
	for name, other := range map[string]*labManager{
		"not jailed":     netLabs(t, false, labguest.SandboxOps, labguest.SandboxNet),
		"an older guest": netLabs(t, true, labguest.SandboxOps),
	} {
		other.internetOK = func() bool { return true }
		if got := other.internetFor(spec); got != nil {
			t.Fatalf("%s: %q", name, got)
		}
	}
	var no *labManager
	if no.canSandboxNet() || no.sandboxNetProblem() == "" {
		t.Fatal("no lab manager")
	}
}

// A sandbox with no network card (made before its template had one) is not
// tried again every two seconds.
func TestKickInternetWithoutACard(t *testing.T) {
	m := netLabs(t, true, labguest.SandboxOps, labguest.SandboxNet)
	m.internetOK = func() bool { return true }
	egress := &proto.LabEgress{Token: "sbe_x"}
	s := &labSession{spec: proto.LabSpec{ID: "sbx_1", Generation: 1, Sandbox: true, Internet: &proto.LabInternet{Allow: []string{"pypi.org"}}, Egress: egress},
		report: proto.LabReport{ID: "sbx_1", Generation: 1, State: proto.LabReady}}
	m.sessions["sbx_1"] = s
	m.mu.Lock()
	m.kickInternet(s)
	m.mu.Unlock()
	eventually(t, "setInternet to finish", func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return !s.inetBusy.Load() && s.inetKey == "pypi.org"+egressKey(egress)
	})
	m.mu.Lock()
	m.kickInternet(s) // nothing changed: nothing started
	busy := s.inetBusy.Load()
	m.mu.Unlock()
	if busy || s.inet != nil {
		t.Fatalf("started again: busy %v, filter %v", busy, s.inet)
	}
	// Not while it starts, nor once it has gone.
	for _, st := range []func(*labSession){
		func(s *labSession) { s.report.State = proto.LabPreparing },
		func(s *labSession) { s.busy = true },
		func(s *labSession) { s.gone = true },
	} {
		x := &labSession{spec: s.spec, report: proto.LabReport{State: proto.LabReady}}
		st(x)
		m.mu.Lock()
		m.kickInternet(x)
		started := x.inetBusy.Load()
		m.mu.Unlock()
		if started {
			t.Fatalf("kicked a session that isn't ready: %+v", x.report)
		}
	}
}

// A network card only where a machine is jailed; and only a template with a
// card has a key of its own: its disk is shared with those without.
func TestSandboxNetworkCard(t *testing.T) {
	card := proto.LabMachineSpec{Name: "sandbox", Image: "docker.io/library/python:3.12-slim", MemMB: 512, CPUs: 1, NIC: true}
	plain := card
	plain.NIC = false
	jailed, open := netLabs(t, true), netLabs(t, false)
	if !jailed.prepared(card).NIC || open.prepared(card).NIC {
		t.Fatal("prepared: a card only when jailed")
	}
	if jailed.templateKey("snap", card) == jailed.templateKey("snap", plain) {
		t.Fatal("a snapshot with a card has the key of one without")
	}
	if jailed.templateKey("disk", card) != jailed.templateKey("disk", plain) {
		t.Fatal("a card changed its disk's key")
	}
}
