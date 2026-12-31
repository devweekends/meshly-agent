package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// The fence outside the agent (F-3 in the VPS move test of 2026-12-25). A
// VPS pauses when its machine hasn't heard from the control plane for
// vpsFence, well before the control plane starts it elsewhere. The agent did
// that itself, so when the agent died, hung or was stopped while the computer
// stayed up, its VPSs ran on, and after a move they ran in two places. Now:
//
//   - Each time the control plane answers, the agent touches a file, the
//     beat: its time is the answer's.
//   - A small process, the fence keeper (agent -vps-fence), outlives the
//     agent: it runs in a session of its own, and under systemd in a scope of
//     its own. Once the beat is older than vpsFence, it pauses this machine's
//     running VPSs. It never resumes one: the agent does, once the control
//     plane answers again and the VPS is still this machine's. With nothing
//     left running and the agent away, it stops; the agent starts it again.
//   - An agent that starts takes the beat as its lease. When the last answer
//     is older than vpsFence, its VPSs stay paused or stopped until the
//     control plane answers. Before, an agent was never fenced before its
//     first answer, and resumed or started VPSs from a stale desired state.

const (
	// fenceEvery is how often the fence keeper looks at the beat.
	fenceEvery = 5 * time.Second
	// beatEvery is how often, at most, the agent touches the beat.
	beatEvery = 2 * time.Second
	// fenceEnsureEvery is how often the agent makes sure its fence keeper runs.
	fenceEnsureEvery = time.Minute
	// fencePauseWait is the longest one pause by the fence keeper may take.
	fencePauseWait = 30 * time.Second
)

func fenceBeatPath(stateDir string) string { return filepath.Join(stateDir, "vps-fence.beat") }
func fencePIDPath(stateDir string) string  { return filepath.Join(stateDir, "vps-fence.pid") }
func fenceLockPath(stateDir string) string { return filepath.Join(stateDir, "vps-fence.lock") }

// readBeat is the beat's time: when the control plane last answered, as the
// agent that heard it noted.
func readBeat(stateDir string) (time.Time, bool) {
	fi, err := os.Stat(fenceBeatPath(stateDir))
	if err != nil {
		return time.Time{}, false
	}
	return fi.ModTime(), true
}

// touchFile sets path's times to t, making it (empty) if need be. Setting a
// file's times needs no room on the disk: it works on a full one too.
func touchFile(path string, t time.Time) error {
	if err := os.Chtimes(path, t, t); err == nil || !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	f.Close()
	return os.Chtimes(path, t, t)
}

// vpsFencedAt says whether VPSs here are fenced at now: the control plane
// last answered at lastSync (Unix ms; 0: not since this agent started), else
// at lease (the beat an earlier agent left; zero: none), else the count
// starts when this agent did.
func vpsFencedAt(lastSync int64, lease, started, now time.Time) bool {
	base := started
	switch {
	case lastSync > 0:
		base = time.UnixMilli(lastSync)
	case !lease.IsZero():
		base = lease
	}
	return now.Sub(base) > vpsFence
}

// machineOf is the machine id in a state folder's identity.json.
func machineOf(stateDir string) (string, error) {
	b, err := os.ReadFile(filepath.Join(stateDir, "identity.json"))
	if err != nil {
		return "", err
	}
	var id identity
	if err := json.Unmarshal(b, &id); err != nil {
		return "", err
	}
	if id.MachineID == "" {
		return "", errors.New("identity.json has no machine id")
	}
	return id.MachineID, nil
}

// fenceTargets reads `ps --format '{{.Names}}'`: the running VPS containers
// to pause, one per line.
func fenceTargets(out string) []string {
	var names []string
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, "fyp-vps-") {
			names = append(names, l)
		}
	}
	return names
}

// fenceKeeper is what the fence keeper keeps between looks.
type fenceKeeper struct {
	stateDir, bin, machine string
	failed                 map[string]time.Time // containers whose pause failed, when it was last logged
	listErr                string               // the last listing's failure, logged once
}

// once looks at the beat and, when it is older than vpsFence, pauses this
// machine's running VPSs. It says whether the keeper is done: the machine
// left (its identity is gone, or another), or the agent is away and none of
// the machine's VPSs runs any more.
func (k *fenceKeeper) once(ctx context.Context, now time.Time) bool {
	if id, err := machineOf(k.stateDir); err != nil || id != k.machine {
		log.Printf("vps-fence: machine %s's identity is gone from %s: nothing more to watch", k.machine, k.stateDir)
		return true
	}
	beat, ok := readBeat(k.stateDir)
	if !ok || now.Sub(beat) <= vpsFence {
		return false
	}
	age := now.Sub(beat).Round(time.Second)
	out, err := k.run(ctx, fencePauseWait, "ps", "--filter", "label="+vpsMachineLabel+"="+k.machine,
		"--filter", "status=running", "--format", "{{.Names}}")
	if err != nil {
		if msg := fmt.Sprintf("%v %s", err, lastLines(out, 1)); msg != k.listErr {
			log.Printf("vps-fence: listing machine %s's VPSs: %s", k.machine, msg)
			k.listErr = msg
		}
		return false
	}
	k.listErr = ""
	names := fenceTargets(out)
	if len(names) == 0 {
		log.Printf("vps-fence: the agent hasn't heard from the control plane for %s, and none of machine %s's VPSs runs: "+
			"stopping until the agent starts the fence keeper again", age, k.machine)
		return true
	}
	if k.failed == nil {
		k.failed = map[string]time.Time{}
	}
	for _, name := range names {
		if b, ok := readBeat(k.stateDir); ok && time.Since(b) <= vpsFence {
			return false // the control plane answered meanwhile: the agent is back
		}
		if out, err := k.run(ctx, fencePauseWait, "pause", name); err != nil {
			if pausedAlready(out, true) {
				delete(k.failed, name) // the agent was first
				continue
			}
			if time.Since(k.failed[name]) >= time.Minute {
				log.Printf("vps-fence: pausing %s: %v %s", name, err, lastLines(out, 1))
				k.failed[name] = time.Now()
			}
			continue
		}
		delete(k.failed, name)
		log.Printf("vps-fence: %s paused: the agent hasn't heard from the control plane for %s "+
			"(it stopped, hung, or lost its connection); the agent resumes it once the control plane answers", name, age)
	}
	return false
}

// run runs the container runtime, giving up after limit.
func (k *fenceKeeper) run(ctx context.Context, limit time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, k.bin, args...)
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	if err != nil && ctx.Err() != nil {
		err = fmt.Errorf("no answer in %s", limit)
	}
	return strings.TrimSpace(string(out)), err
}
