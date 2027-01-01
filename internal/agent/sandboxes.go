package agent

// Agent sandboxes (decision 0046): a sandbox is a one-machine lab session
// (labs.go) that the control plane makes for an AI agent's small jobs, on a
// lab machine the platform's admin trusts with them. What differs here:
//
//   - The machine tells the control plane it can run sandboxes only when its
//     guest agent answers the sandbox ops (canSandbox): run, write, read,
//     list and init (internal/labguest/sandbox.go).
//   - A sandbox restored from its template's snapshot wakes with the
//     template's clock, randomness and identity; before it is ready, its
//     guest agent sets the clock to this machine's and gets fresh random
//     bytes, a name and a machine id (sandboxStart).
//   - The sandboxes' built-in templates come in the sync answer, and a
//     trusted machine makes them ahead of time, one at a time (warm), so a
//     sandbox's first start restores in a second instead of waiting minutes
//     for its image.
//   - Every sandbox has a network card (its template's NIC) whose TAP is in
//     a network namespace of its own, with nothing else in it. One given the
//     internet (decision 0049) gets the filter there (sandboxnet.go), when
//     its machine can (canSandboxNet) and its owner hasn't turned sandboxes'
//     internet off (internetOK); its list may change while it runs
//     (setInternet). Its internet leaves only from its gateway (decision
//     0081, sandboxegress.go): one whose spec names none gets none, never
//     this machine's own connection.
//   - One with API keys (decision 0063, sandboxkeys.go) gets their
//     placeholders and this machine's certificate authority in its init
//     (sandboxKeys), and its filter adds the keys to its calls to their
//     websites, when this machine can (canSandboxSecrets).
//
// Runs, files and lists go from the control plane through the agent's tunnel
// straight to the guest agent, as lab checks do (serveLab).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/devweekends/meshly-agent/internal/microvm"
	"github.com/devweekends/meshly-control-plane/pkg/labguest"
	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// sandboxHostname is every sandbox's machine name.
const sandboxHostname = "sandbox"

// sandboxWarmRetry is how long warm waits before it tries a template again
// that failed or that the store's budget threw away.
const sandboxWarmRetry = time.Hour

// canSandbox reports whether this machine's guest agent answers the sandbox
// ops, read once from its program.
func (m *labManager) canSandbox() bool {
	if m == nil {
		return false
	}
	m.sandboxOnce.Do(func() {
		b, err := os.ReadFile(m.guest)
		m.sandboxOK = err == nil && labguest.HasSandboxOps(b)
		m.sandboxNetOK = m.sandboxOK && labguest.HasSandboxNet(b)
		m.sandboxDial = m.sandboxOK && labguest.HasSandboxDial(b)
		m.sandboxEnvOK = m.sandboxOK && labguest.HasSandboxEnv(b)
		m.sandboxVolOK = m.sandboxOK && labguest.HasSandboxVolumes(b)
		if !m.sandboxOK {
			log.Printf("labs: this machine's guest agent (%s) has no sandbox ops: no agent sandboxes here until the lab tools are updated", m.guest)
		}
	})
	return m.sandboxOK
}

// canSandboxNet reports whether this machine can give sandboxes the internet
// (decision 0049, sandboxnet.go): it runs them, jailed (each sandbox's
// network namespace is its jail's), and its guest agent answers the net op.
// Its owner may turn it off (internetOK).
func (m *labManager) canSandboxNet() bool {
	return m.canSandbox() && m.sandboxNetOK && m.jail
}

// canSandboxPreview reports whether this machine can carry its sandboxes'
// preview links (decision 0062): its guest agent answers the dial op. The
// control plane carries the visits through the agent's tunnel to the guest
// agent, as it does runs and files; nothing else is needed here.
func (m *labManager) canSandboxPreview() bool {
	return m.canSandbox() && m.sandboxDial
}

// sandboxNetProblem says why this machine can't give sandboxes the internet,
// for meshly status; "" when it can.
func (m *labManager) sandboxNetProblem() string {
	switch {
	case m == nil:
		return "this machine has no lab tools"
	case !m.canSandbox():
		return "this machine can't run sandboxes"
	case !m.jail:
		return "its lab machines don't run jailed (-labs-jail=false)"
	case !m.sandboxNetOK:
		return "its guest agent is too old: update the lab tools"
	}
	return ""
}

// internetFor is what a sandbox may reach now: its spec's websites, if this
// machine can give them, its owner hasn't turned them off, and its spec
// names the gateway its internet leaves from (decision 0081); nil: nothing.
// Without a gateway a sandbox has no internet: it never goes out from this
// machine's connection, the owner's home or office.
func (m *labManager) internetFor(spec proto.LabSpec) []string {
	if !spec.Sandbox || spec.Internet == nil || len(spec.Internet.Allow) == 0 || spec.Egress == nil || !m.canSandboxNet() || m.internetOK == nil || !m.internetOK() {
		return nil
	}
	return spec.Internet.Allow
}

// internetKey says what a sandbox's internet is, its keys (decision 0063)
// and its gateway (decision 0064) too: compared, it tells reconcile when
// setInternet has something to change. A key's value counts, so a new one
// reaches the filter.
func internetKey(allow []string, secrets []proto.LabSecret, egress *proto.LabEgress) string {
	if allow == nil {
		return ""
	}
	key := strings.Join(allow, ",") + egressKey(egress)
	if len(secrets) > 0 {
		h := sha256.New()
		for _, k := range secrets {
			fmt.Fprintf(h, "%q %q %q %q\n", k.Name, k.Placeholder, k.Value, k.Hosts)
		}
		key += "|" + hex.EncodeToString(h.Sum(nil))
	}
	return key
}

// inetKeyOf is internetKey for what a sandbox's spec and its machine's owner say now.
func (m *labManager) inetKeyOf(spec proto.LabSpec) string {
	return internetKey(m.internetFor(spec), m.secretsFor(spec), spec.Egress)
}

// kickInternet starts setInternet for a running sandbox whose internet is
// not what its spec and its owner say (m.mu held): its list changed, or the
// owner's choice. One at a time per sandbox: reconcile, every two seconds,
// starts another if something is still to change.
func (m *labManager) kickInternet(s *labSession) {
	if !s.spec.Sandbox || s.busy || s.gone || s.report.State != proto.LabReady || m.inetKeyOf(s.spec) == s.inetKey {
		return
	}
	if s.inetBusy.CompareAndSwap(false, true) {
		go func() {
			defer s.inetBusy.Store(false)
			m.setInternet(s)
		}()
	}
}

// setInternet makes a running sandbox's internet what its spec and its
// machine's owner say now: the filter started (with its network card's
// settings sent to the sandbox), its list changed, or stopped.
func (m *labManager) setInternet(s *labSession) {
	m.mu.Lock()
	if s.gone || s.busy || s.report.State != proto.LabReady {
		m.mu.Unlock()
		return
	}
	want, secrets, key, n, ns, id := m.internetFor(s.spec), m.secretsFor(s.spec), m.inetKeyOf(s.spec), s.inet, s.netns, s.spec.ID
	egress := s.spec.Egress
	if ns == "" { // no network card (made before it had one): nothing to connect
		if want != nil && s.inetKey != key {
			log.Printf("labs: sandbox %s: no network card, so no internet", id)
		}
		s.inetKey = key
		m.mu.Unlock()
		return
	}
	var vm *microvm.Machine
	if len(s.spec.Machines) == 1 {
		vm = s.vms[s.spec.Machines[0].Name]
	}
	m.mu.Unlock()
	switch {
	case want == nil && n != nil:
		n.close()
		m.mu.Lock()
		if s.inet == n {
			s.inet = nil
		}
		s.inetKey = ""
		m.mu.Unlock()
	case want != nil && n != nil:
		n.setAllow(want)
		if n.ca != nil {
			n.setSecrets(secrets)
		}
		n.setEgress(egress)
		m.mu.Lock()
		s.inetKey = key
		m.mu.Unlock()
	case want != nil && vm != nil:
		n, err := startSandboxNet(id, ns, want, secrets, m.sandboxCA(), egress, m.notify)
		if err == nil {
			err = guestSetNet(vm)
			if err != nil {
				n.close()
			}
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if err != nil {
			log.Printf("labs: sandbox %s: the internet: %v", id, err)
			s.inetKey = key // not tried again until it changes
			return
		}
		if s.gone || s.netns != ns { // stopped meanwhile
			n.close()
			return
		}
		s.inet, s.inetKey = n, key
	}
}

// guestSetNet gives a running sandbox its network card's settings.
func guestSetNet(vm *microvm.Machine) error {
	dial, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	conn, err := vm.DialVsock(dial, labguest.Port)
	cancel()
	if err != nil {
		return fmt.Errorf("the sandbox's guest agent: %w", err)
	}
	defer conn.Close()
	return labguest.SetNet(conn, sandboxGuestNet)
}

// sandboxStart readies a sandbox just restored from its template's snapshot
// (or, resumed, booted from its disk: sandboxpause.go): with the internet,
// its filter first (so names answer once it is ready), then its guest
// agent's init, with its API keys' placeholders when it has keys.
func (m *labManager) sandboxStart(ctx context.Context, s *labSession, machine proto.LabMachineSpec, vm *microvm.Machine) error {
	netCfg, err := m.sandboxFilter(s)
	if err != nil {
		return err
	}
	env, ca := m.sandboxKeys(s)
	return guestInit(ctx, vm, labguest.Request{Hostname: sandboxHostname, TmpMB: sandboxTmpMB(machine.MemMB), Net: netCfg, Env: env, CA: ca})
}

// sandboxFilter starts a starting sandbox's filter, when it may reach the
// internet, and returns its network card's settings for its guest agent;
// nil: no internet.
func (m *labManager) sandboxFilter(s *labSession) (*labguest.NetConfig, error) {
	m.mu.Lock()
	want, secrets, key, ns, id, egress := m.internetFor(s.spec), m.secretsFor(s.spec), m.inetKeyOf(s.spec), s.netns, s.spec.ID, s.spec.Egress
	m.mu.Unlock()
	if want == nil || ns == "" {
		return nil, nil
	}
	n, err := startSandboxNet(id, ns, want, secrets, m.sandboxCA(), egress, m.notify)
	if err != nil {
		return nil, fmt.Errorf("the sandbox's internet: %w", err)
	}
	m.mu.Lock()
	s.inet, s.inetKey = n, key
	m.mu.Unlock()
	cfg := sandboxGuestNet
	return &cfg, nil
}

// sandboxTmpMB is the size /tmp gets in a sandbox: half its memory, at least 64 MB.
func sandboxTmpMB(memMB int) int { return max(64, memMB/2) }

// warm makes the sandboxes' built-in templates ahead of time, one at a time,
// in the background: each is made at most once an hour, so a store too small
// to keep them all doesn't make them over and over.
func (m *labManager) warm(ctx context.Context, specs []proto.LabMachineSpec) {
	if m == nil || len(specs) == 0 || !m.canSandbox() || m.problem() != "" {
		return
	}
	m.mu.Lock()
	if m.warming || !m.opened {
		m.mu.Unlock()
		return
	}
	if m.warmTried == nil {
		m.warmTried = map[string]time.Time{}
	}
	var todo []proto.LabMachineSpec
	for _, spec := range specs {
		spec = m.prepared(spec) // as a sandbox's machine is made (startOne)
		key := m.templateKey("snap", spec)
		if t := m.templates[key]; t != nil {
			select {
			case <-t.done:
				if t.err == nil {
					if _, ok := readyMark(t.dir); ok {
						continue
					}
				}
			default:
				continue // being made
			}
		}
		if time.Since(m.warmTried[key]) < sandboxWarmRetry {
			continue
		}
		m.warmTried[key] = time.Now()
		todo = append(todo, spec)
	}
	if len(todo) == 0 {
		m.mu.Unlock()
		return
	}
	m.warming = true
	m.mu.Unlock()
	go func() {
		defer func() {
			m.mu.Lock()
			m.warming = false
			m.mu.Unlock()
		}()
		for _, spec := range todo {
			if ctx.Err() != nil || m.diskWait() != "" {
				return
			}
			start := time.Now()
			// Every sandbox's machine is named "sandbox": its image and size name the template.
			what := fmt.Sprintf("%s (%d MB)", spec.Image, spec.MemMB)
			if _, err := m.template(ctx, "snap", spec, func(string, int, string) {}); err != nil {
				log.Printf("labs: the sandbox template %s: %v", what, err)
				continue
			}
			log.Printf("labs: the sandbox template %s is ready (%s)", what, time.Since(start).Round(time.Second))
		}
	}()
}
