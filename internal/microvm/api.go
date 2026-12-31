package microvm

import (
	"bytes"
	"context"
	"encoding/json"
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
	return &api{http: &http.Client{Transport: tr, Timeout: 60 * time.Second}, name: "firecracker", ping: "/"}
}

// call sends one request; a 2xx answer is success, anything else carries
// Firecracker's fault_message.
func (a *api) call(ctx context.Context, method, path string, body any) error {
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
	return a.call(ctx, http.MethodPut, path, body)
}

func (a *api) patch(ctx context.Context, path string, body any) error {
	return a.call(ctx, http.MethodPatch, path, body)
}

// ready says whether the API answers at all.
func (a *api) ready(ctx context.Context) error {
	return a.call(ctx, http.MethodGet, a.ping, nil)
}
