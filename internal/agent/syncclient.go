package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/devweekends/meshly-agent/internal/labsvm"
	"github.com/devweekends/meshly-agent/internal/version"
	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// Sync client: the only part of the agent that talks to the control plane. One
// long-polled request at a time: status, metrics and log lines in, full desired
// state out.

// syncOnce returns kicked=true if the request was ended early because there is
// something new to report (the next sync carries it at once).
func (a *Agent) syncOnce(ctx context.Context, leaving bool) (proto.SyncResponse, bool, error) {
	var out proto.SyncResponse
	// A kick that came before this report is read is answered by it. Left in the
	// channel, it ended the request the moment it was sent: on a slow machine,
	// where asking Podman takes longer than the watch loop's round, no sync
	// finished, and after syncFence the tunnels closed.
	select {
	case <-a.kick:
	default:
	}
	insts := a.report()
	key := a.reportKey(insts)
	host := a.host.Last()
	if a.vps != nil {
		host.VPSStore, host.VPSRoomMB, host.VPSStoreError = a.vps.hostInfo()
		host.VPSSetAside = host.VPSStore                     // decision 0023: an older disk of a VPS is set aside, never taken for its own
		host.VPSSystemd = host.VPSStore && a.vps.systemdHost // decision 0035
		if host.VPSStore {
			host.VPSCan = []string{proto.VPSCanRescue, proto.VPSCanSetup, proto.VPSCanMetadata, // decision 0037
				proto.VPSCanSnapshot, proto.VPSCanGrow, // decisions 0039, 0038
				proto.VPSCanPrecopy} // decision 0054 (prefetch.go)
			if ok, _ := a.vps.netCan(); ok {
				host.VPSCan = append(host.VPSCan, proto.VPSCanNet) // decision 0044
			}
		}
	}
	host.Labs, host.LabsError, host.Arch = a.labs.hostInfo()
	if host.Labs && labsVM().Kind == labsvm.PVM {
		host.LabsVM = proto.LabsVMPVM // the control plane places sessions on machines with KVM first
	}
	host.Sandboxes = host.Labs && a.labs.canSandbox()                                           // decision 0046 (sandboxes.go)
	host.SandboxInternet = host.Sandboxes && a.labs.canSandboxNet() && a.sandboxInternet.Load() // decisions 0049, 0081: on unless the owner says off
	host.SandboxPause = host.Sandboxes                                                          // decision 0061 (sandboxpause.go)
	host.SandboxPreview = host.Sandboxes && a.labs.canSandboxPreview()                          // decision 0062
	host.SandboxSecrets = host.SandboxInternet && a.labs.canSandboxSecrets()                    // decision 0063
	host.SandboxEgress = host.SandboxInternet                                                   // decision 0064 (sandboxegress.go)
	host.SandboxDockerfile = host.Sandboxes                                                     // decision 0065 (sandboxdockerfile.go)
	host.SandboxVolumes = host.Sandboxes && a.labs.canSandboxVolumes()                          // decision 0066 (sandboxvolumes.go)
	host.SandboxCopies = host.SandboxVolumes && a.labs.canSandboxCopies()                       // decision 0067 (sandboxvolumecopies.go)
	host.LabsShare = a.labsShare.Load()
	host.AgentVersion = version.String() // decision 0057: the dashboard asks owners of old agents to update
	a.mu.Lock()
	have := haveVersion(a.desired.Version, a.lastSyncOK, time.Now())
	a.lastSent, a.lastSentHost = key, host
	offerCPU, offerMem := a.cfg.CPUMilli, a.cfg.MemMB
	runtimeErr := a.runtimeErr
	samples := append([]proto.Sample(nil), a.samples...)
	cursor := maps.Clone(a.logCursor)
	a.mu.Unlock()
	// Every sync carries each copy's new lines (while someone follows an app's
	// logs, the control plane answers each sync within a second). The cursor
	// moves only once an answer shows they arrived.
	sentTo := map[string]int64{}
	for i := range insts {
		switch insts[i].State {
		case proto.StateRunning, proto.StateExited, proto.StateFailed:
			lines, err := a.rt.LogsSince(ContainerName(insts[i].ID), cursor[insts[i].ID])
			if err == nil && len(lines) > 0 {
				insts[i].Lines = lines
				sentTo[insts[i].ID] = lines[len(lines)-1].At
			}
		}
	}

	builds, buildLines := a.buildReports()

	body, _ := json.Marshal(proto.SyncRequest{HaveVersion: have, Leaving: leaving, Instances: insts, Host: host,
		OfferCPUMilli: offerCPU, OfferMemMB: offerMem, RuntimeError: runtimeErr, Samples: samples, Builds: builds,
		VPS: a.vpsReports(), VPSPrefetch: a.prefetchReports(), Labs: a.labs.reports(), LabsPrefetch: a.labs.prefetchReport()})
	reqCtx, cancel := context.WithTimeout(ctx, 35*time.Second) // the server holds at most -hold (10 s by default)
	defer cancel()
	var kicked atomic.Bool
	if !leaving {
		go func() {
			for {
				select {
				case <-a.kick:
					// A sync ended early isn't an answer. Ended every round (a disk
					// tried again every 10 s), none finished, and after vpsFence the
					// machine's VPSs paused (O-19 in the VPS move test of
					// 2026-12-28). So once the last answer is cutQuiet old, the held
					// sync finishes first; the next one carries what changed.
					if !a.mayCut() {
						continue
					}
					kicked.Store(true)
					cancel()
					return
				case <-reqCtx.Done():
					return
				}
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
		return out, false, syncError(resp.StatusCode, e["error"])
	}
	// The control plane stores readings before it holds the request, so an
	// answer means they arrived (a repeat after a kick is ignored there).
	if len(samples) > 0 {
		a.sentUpTo(samples[len(samples)-1].At)
	}
	a.mu.Lock()
	maps.Copy(a.logCursor, sentTo)
	a.mu.Unlock()
	a.buildLinesDelivered(buildLines)
	err = json.NewDecoder(resp.Body).Decode(&out)
	return out, kicked.Load() && err != nil, err
}

// cutQuiet: once the last answer is this old, a held sync isn't ended early
// (O-19). answerNowAfter: once it is this old, the control plane is asked to
// answer at once (O-18). Both well inside vpsFence, after which VPSs pause.
const (
	cutQuiet       = 20 * time.Second
	answerNowAfter = 30 * time.Second
)

// mayCut says whether a held sync may be ended early for a new report.
func (a *Agent) mayCut() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return cutAllowed(a.lastSyncOK, time.Now())
}

// cutAllowed says whether a held sync may be ended early, the last answer
// having come at lastOK (Unix ms; 0: none yet).
func cutAllowed(lastOK int64, now time.Time) bool {
	return lastOK > 0 && now.Sub(time.UnixMilli(lastOK)) < cutQuiet
}

// haveVersion is the version a sync says it has. After a while with no
// answer (a cut, the start) it is -1, which no version is: the control
// plane answers at once rather than hold the sync because nothing changed,
// so paused VPSs resume as soon as it answers, not 10 s later (O-18 in the
// VPS move test of 2026-12-28).
func haveVersion(version, lastOK int64, now time.Time) int64 {
	if lastOK == 0 || now.Sub(time.UnixMilli(lastOK)) >= answerNowAfter {
		return -1
	}
	return version
}

// errRemoved is the control plane's 401 "unknown machine token": it no longer
// knows this machine's identity, because an admin removed the machine, it left
// for good, or its identity.json is another platform's. Syncing can't work
// again until the server joins with a new key (meshly join, rejoin.go there),
// so the loop says how once and then tries again only now and then: a
// control plane restored from an older backup may know it again.
var errRemoved = errors.New("control plane said 401: unknown machine token")

// syncError is the error for a sync the control plane answered with status
// and its error text.
func syncError(status int, msg string) error {
	if status == http.StatusUnauthorized && msg == "unknown machine token" {
		return errRemoved
	}
	return fmt.Errorf("control plane said %d: %s", status, msg)
}

// removedRetry is how often a machine the control plane doesn't know tries
// again.
const removedRetry = 5 * time.Minute

// removedHelp is what the log says, once, when the control plane doesn't know
// this machine.
func (a *Agent) removedHelp() string {
	join := "sudo meshly join --key NEW_KEY"
	if a.cfg.RailpackBin != "" {
		join = "sudo meshly join --builder --key NEW_KEY"
	}
	return fmt.Sprintf("the platform no longer knows this machine (%s): it was removed, or left for good. "+
		"What runs here keeps running, but gets no new work. To add this server again, get a new key and run: %s",
		a.id.MachineID, join)
}
