package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"

	"fyp/internal/proto"
)

// Sync client: the only part of the agent that talks to the control plane. One
// long-polled request at a time: status in, full desired state out.

// syncOnce returns kicked=true if the request was ended early because there is
// something new to report (the next sync carries it at once).
func (a *Agent) syncOnce(ctx context.Context, leaving bool) (proto.SyncResponse, bool, error) {
	var out proto.SyncResponse
	insts := a.report()
	host := a.host.Last()
	a.mu.Lock()
	have := a.desired.Version
	key, _ := json.Marshal(insts)
	a.lastSent, a.lastSentHost = string(key), host
	offerCPU, offerMem := a.cfg.CPUMilli, a.cfg.MemMB
	a.mu.Unlock()

	body, _ := json.Marshal(proto.SyncRequest{HaveVersion: have, Leaving: leaving, Instances: insts, Host: host,
		OfferCPUMilli: offerCPU, OfferMemMB: offerMem})
	reqCtx, cancel := context.WithTimeout(ctx, 35*time.Second) // the server holds at most 25 s
	defer cancel()
	var kicked atomic.Bool
	if !leaving {
		go func() {
			select {
			case <-a.kick:
				kicked.Store(true)
				cancel()
			case <-reqCtx.Done():
			}
		}()
	}
	req, _ := http.NewRequestWithContext(reqCtx, http.MethodPost, a.cfg.CP+"/agent/v1/sync", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+a.id.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.http.Do(req)
	if err != nil {
		return out, kicked.Load(), err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var e map[string]string
		json.NewDecoder(resp.Body).Decode(&e)
		return out, false, fmt.Errorf("control plane said %d: %s", resp.StatusCode, e["error"])
	}
	err = json.NewDecoder(resp.Body).Decode(&out)
	return out, kicked.Load() && err != nil, err
}
