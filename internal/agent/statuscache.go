package agent

import (
	"sync"
	"time"
)

// The local status, shared by everyone who asks for it.
//
// Building it runs podman ps (report), which takes seconds on a busy laptop.
// The desktop app used to ask every two seconds without waiting for the last
// answer, so on a slow machine the requests piled up, each with its own
// podman ps: 69 at once on one PC (2026-12-27). Now callers that arrive while
// one is being built wait for that one, and a GET within localStatusFresh of
// the last answer gets that answer. However many ask, podman ps runs at most
// once at a time, and at most about once a second.
//
// A change (pause, limits, labs and so on) answers with a status built after
// it, and that becomes the shared one.
const localStatusFresh = time.Second

type statusCache struct {
	mu sync.Mutex // held while one is built: the others wait for it
	at time.Time  // when st was built; zero: never
	st localStatus
}

// sharedLocalStatus answers GET /local/status.
func (a *Agent) sharedLocalStatus() localStatus {
	c := &a.status
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.at.IsZero() && time.Since(c.at) < localStatusFresh {
		return c.st
	}
	c.st, c.at = a.localStatus(), time.Now()
	return c.st
}

// freshLocalStatus answers a change: always built now, then shared.
func (a *Agent) freshLocalStatus() localStatus {
	c := &a.status
	c.mu.Lock()
	defer c.mu.Unlock()
	c.st, c.at = a.localStatus(), time.Now()
	return c.st
}
