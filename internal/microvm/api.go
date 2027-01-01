package microvm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

// api talks to one Firecracker process over its API socket. Firecracker's Go
// SDK was archived on 2026-11-10, and the few calls needed are plain JSON.
// Cloud Hypervisor's API is the same kind, under /api/v1 (newAPIFor).
type api struct {
	http   *http.Client
	prefix string // what every path starts with
	name   string // the program, for messages
	ping   string // a path that answers once the API is up
}

// newAPIFor is the API of a machine that vmm runs.
func newAPIFor(socket string, vmm VMM) *api {
	a := newAPI(socket)
	if vmm == CloudHypervisor {
		a.prefix, a.name, a.ping = "/api/v1", "cloud-hypervisor", "/vmm.ping"
	}
	return a
}

func newAPI(socket string) *api {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
		DisableKeepAlives: true,
	}
	return &api{http: &http.Client{Transport: tr}, name: "firecracker", ping: "/"}
}

// apiWait is how long a call may take, unless it reads or writes the guest's
// whole memory (memoryWait). A variable for tests.
var apiWait = 60 * time.Second

// memoryWaitBase and memoryWaitPerGiB make memoryWait (variables for tests).
var memoryWaitBase, memoryWaitPerGiB = 2 * time.Minute, time.Minute

// memoryWait is how long a snapshot or a restore of a guest of memMiB may
// take: the VMM writes or reads all of its memory in the one call. 60 s, as
// for every other call, was too little on 2027-01-01: on a 4-core server
// under PVM, busy preparing other labs, three 2800 MiB lab templates failed
// while Cloud Hypervisor still wrote their snapshots. So 2 minutes, and a
// minute more for each GiB: about 4 min 44 s for 2800 MiB, which holds at
// about 10 MB/s. memMiB 0 (not known) counts as 4096, the largest lab VM.
func memoryWait(memMiB int) time.Duration {
	if memMiB <= 0 {
		memMiB = 4096
	}
	return memoryWaitBase + time.Duration(memMiB)*memoryWaitPerGiB/1024
}

// call sends one request and waits at most wait for its answer; a 2xx
// answer is success, anything else carries Firecracker's fault_message.
func (a *api) call(ctx context.Context, wait time.Duration, method, path string, body any) error {
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://localhost"+a.prefix+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := a.http.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && parent.Err() == nil {
			if wait >= time.Second {
				wait = wait.Round(time.Second)
			}
			return fmt.Errorf("%s %s %s: no answer within %s", a.name, method, a.prefix+path, wait)
		}
		return err
	}
	defer res.Body.Close()
	if res.StatusCode/100 == 2 {
		io.Copy(io.Discard, res.Body)
		return nil
	}
	var fault struct {
		FaultMessage string `json:"fault_message"`
	}
	b, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if json.Unmarshal(b, &fault) != nil || fault.FaultMessage == "" {
		fault.FaultMessage = string(bytes.TrimSpace(b))
	}
	return fmt.Errorf("%s %s %s: %d %s", a.name, method, path, res.StatusCode, fault.FaultMessage)
}

func (a *api) put(ctx context.Context, path string, body any) error {
	return a.call(ctx, apiWait, http.MethodPut, path, body)
}

// putMemory is put for a call that saves or restores the whole memory of a
// guest of memMiB: it gets memoryWait.
func (a *api) putMemory(ctx context.Context, memMiB int, path string, body any) error {
	return a.call(ctx, memoryWait(memMiB), http.MethodPut, path, body)
}

func (a *api) patch(ctx context.Context, path string, body any) error {
	return a.call(ctx, apiWait, http.MethodPatch, path, body)
}

// ready says whether the API answers at all.
func (a *api) ready(ctx context.Context) error {
	return a.call(ctx, apiWait, http.MethodGet, a.ping, nil)
}
