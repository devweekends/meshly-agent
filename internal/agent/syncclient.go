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
// long-polled request at a time: status, metrics and logs in, full desired
// state out.

// logsEvery is how often a running service's recent log lines go along, so its
// consumer can read them on the web.
const logsEvery = 30 * time.Second

// syncOnce returns kicked=true if the request was ended early because there is
// something new to report (the next sync carries it at once).
func (a *Agent) syncOnce(ctx context.Context, leaving bool) (proto.SyncResponse, bool, error) {
	var out proto.SyncResponse
	insts := a.report()
	key := a.reportKey(insts)
	host := a.host.Last()
	a.mu.Lock()
	have := a.desired.Version
	a.lastSent, a.lastSentHost = key, host
	offerCPU, offerMem := a.cfg.CPUMilli, a.cfg.MemMB
	runtimeErr := a.runtimeErr
	samples := append([]proto.Sample(nil), a.samples...)
	withLogs := time.Since(a.lastLogs) >= logsEvery
	kinds := map[string]string{}
	followed := map[string]bool{} // someone watches these apps' logs: send them every time
	for _, s := range a.desired.Instances {
		kinds[s.ID] = s.Kind
		followed[s.ID] = s.FollowLogs
	}
	if withLogs {
		a.lastLogs = time.Now()
	}
	a.mu.Unlock()
	for i := range insts {
		if insts[i].State == proto.StateRunning && kinds[insts[i].ID] == proto.KindService && (withLogs || followed[insts[i].ID]) {
			insts[i].Output = a.rt.Logs(ContainerName(insts[i].ID))
		}
	}

	body, _ := json.Marshal(proto.SyncRequest{HaveVersion: have, Leaving: leaving, Instances: insts, Host: host,
		OfferCPUMilli: offerCPU, OfferMemMB: offerMem, RuntimeError: runtimeErr, Samples: samples})
	reqCtx, cancel := context.WithTimeout(ctx, 35*time.Second) // the server holds at most -hold (10 s by default)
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
	// The control plane stores readings before it holds the request, so an
	// answer means they arrived (a repeat after a kick is ignored there).
	if len(samples) > 0 {
		a.sentUpTo(samples[len(samples)-1].At)
	}
	err = json.NewDecoder(resp.Body).Decode(&out)
	return out, kicked.Load() && err != nil, err
}
