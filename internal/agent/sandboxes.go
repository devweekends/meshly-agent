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
//     bytes, a name and a machine id (sandboxInit).
//   - The sandboxes' built-in templates come in the sync answer, and a
//     trusted machine makes them ahead of time, one at a time (warm), so a
//     sandbox's first start restores in a second instead of waiting minutes
//     for its image.
//
// Runs, files and lists go from the control plane through the agent's tunnel
// straight to the guest agent, as lab checks do (serveLab).

import (
	"context"
	"crypto/rand"
	"fmt"
	"log"
	"os"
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
		if !m.sandboxOK {
			log.Printf("labs: this machine's guest agent (%s) has no sandbox ops: no agent sandboxes here until the lab tools are updated", m.guest)
		}
	})
	return m.sandboxOK
}

// sandboxTmpMB is the size /tmp gets in a sandbox: half its memory, at least 64 MB.
func sandboxTmpMB(memMB int) int { return max(64, memMB/2) }

// sandboxInit readies a sandbox just restored from its template's snapshot.
func sandboxInit(ctx context.Context, machine proto.LabMachineSpec, vm *microvm.Machine) error {
	seed := make([]byte, 64)
	if _, err := rand.Read(seed); err != nil {
		return err
	}
	dial, cancel := context.WithTimeout(ctx, 5*time.Second)
	conn, err := vm.DialVsock(dial, labguest.Port)
	cancel()
	if err != nil {
		return fmt.Errorf("the sandbox's guest agent: %w", err)
	}
	defer conn.Close()
	if err := labguest.Init(conn, labguest.Request{UnixMS: time.Now().UnixMilli(), Hostname: sandboxHostname, Seed: seed,
		TmpMB: sandboxTmpMB(machine.MemMB)}); err != nil {
		return fmt.Errorf("readying the sandbox: %w", err)
	}
	return nil
}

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
			if _, err := m.template(ctx, "snap", spec, func(string, int, string) {}); err != nil {
				log.Printf("labs: the sandbox template %s: %v", spec.Name, err)
				continue
			}
			log.Printf("labs: the sandbox template %s is ready (%s)", spec.Name, time.Since(start).Round(time.Second))
		}
	}()
}
