package agent

// Servers keep themselves current (meshly-control-plane decision 0077). A
// Linux server that joined with the meshly CLI asks its control plane every
// hour which release it hands out, and when that is newer than this agent it
// runs `meshly update --auto` in a unit of its own, so the restart that
// update does doesn't stop the update itself. The CLI puts the old agent back
// when the new one doesn't answer, and writes down which release failed, so
// the same release isn't tried every hour.
//
// It waits while lab sessions or sandboxes run here, since the restart ends
// them, but not for ever: a day after it first saw the release it updates
// anyway (a sandbox lives 24 hours at most). VPSs and apps carry on across
// an agent's restart. The desktop app's agent never does this: the app
// updates itself and the agent it brings (decision 0060).
//
// The owner turns it off with `meshly autoupdate off`, which leaves
// AutoUpdateOffFile in the state folder.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/devweekends/meshly-agent/internal/version"
)

const (
	// AutoUpdateOffFile in the state folder turns automatic updates off.
	AutoUpdateOffFile = "no-auto-update"
	// AutoUpdateFailedFile in the state folder holds the release whose update
	// was rolled back: it isn't tried again, a newer one is.
	AutoUpdateFailedFile = "auto-update-failed"
	// AutoUpdateUnit is the transient systemd unit the update runs in.
	AutoUpdateUnit = "meshly-auto-update"

	autoUpdateFirst   = 10 * time.Minute
	autoUpdateEvery   = time.Hour
	autoUpdateMaxWait = 24 * time.Hour
)

// What a server that joined with the CLI has; tests point them elsewhere.
var (
	autoUpdateCLI   = "/usr/local/bin/meshly"
	autoUpdateUnits = []string{"/etc/systemd/system/meshly-agent.service", "/etc/systemd/system/ccloud-agent.service"}
	// desktopStateDir is where the desktop app's agent keeps its identity
	// (packaging/agent/start-agent.sh): that agent is the app's to update.
	desktopStateDir = "/var/lib/meshly-agent"
	// startUpdate runs the CLI's update in its own unit.
	startUpdate = func() error {
		out, err := exec.Command("systemd-run", "--unit="+AutoUpdateUnit, "--collect", "--quiet",
			"--description=Meshly updates itself", autoUpdateCLI, "update", "--auto").CombinedOutput()
		if err != nil {
			return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
		}
		return nil
	}
)

// autoUpdater decides, once an hour, whether this server updates now.
type autoUpdater struct {
	stateDir string
	cp       string
	own      string // this agent's release
	http     *http.Client
	busy     func() int // lab sessions and sandboxes running here
	start    func() error
	now      func() time.Time

	seen     string    // the newest release seen
	seenAt   time.Time // when it was first seen
	lastWhy  string    // what was last logged, so an hourly check isn't noisy
	starting time.Time // when an update was last started
}

// autoUpdatable says whether this agent keeps itself current, and why not.
func (a *Agent) autoUpdatable() (bool, string) {
	if runtime.GOOS != "linux" {
		return false, "not a Linux server"
	}
	if semverOf(version.String()) == nil {
		return false, "this agent isn't a release (" + version.String() + ")"
	}
	if filepath.Clean(a.cfg.StateDir) == desktopStateDir {
		return false, "the desktop app updates this agent"
	}
	if _, err := os.Stat(autoUpdateCLI); err != nil {
		return false, "no meshly CLI at " + autoUpdateCLI
	}
	for _, u := range autoUpdateUnits {
		if _, err := os.Stat(u); err == nil {
			return true, ""
		}
	}
	return false, "no agent service installed by the meshly CLI"
}

func (a *Agent) autoUpdateLoop(ctx context.Context) {
	if ok, why := a.autoUpdatable(); !ok {
		log.Printf("auto-update: off (%s)", why)
		return
	}
	u := &autoUpdater{
		stateDir: a.cfg.StateDir,
		cp:       strings.TrimSuffix(a.cfg.CP, "/"),
		own:      version.String(),
		http:     &http.Client{Timeout: 30 * time.Second},
		busy:     a.labs.liveSessions,
		start:    startUpdate,
		now:      time.Now,
	}
	t := time.NewTimer(autoUpdateFirst)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		u.check(ctx)
		t.Reset(autoUpdateEvery)
	}
}

// check looks once, and starts the update when it should.
func (u *autoUpdater) check(ctx context.Context) {
	if _, err := os.Stat(filepath.Join(u.stateDir, AutoUpdateOffFile)); err == nil {
		u.say("off: the owner ran meshly autoupdate off")
		return
	}
	latest, err := u.latest(ctx)
	if err != nil {
		u.say("can't ask which release is the newest: " + err.Error())
		return
	}
	if !newerRelease(latest, u.own) {
		u.seen = ""
		return
	}
	if b, err := os.ReadFile(filepath.Join(u.stateDir, AutoUpdateFailedFile)); err == nil && strings.TrimSpace(string(b)) == latest {
		u.say(latest + " was rolled back here before: waiting for a newer release")
		return
	}
	if u.seen != latest {
		u.seen, u.seenAt = latest, u.now()
	}
	if n := u.busy(); n > 0 && u.now().Sub(u.seenAt) < autoUpdateMaxWait {
		u.say(fmt.Sprintf("%s is out: waiting while %d lab session(s) or sandbox(es) run here", latest, n))
		return
	}
	// An update that started restarts this agent; one still here an hour on
	// didn't take, and the CLI wrote down why.
	if !u.starting.IsZero() && u.now().Sub(u.starting) < autoUpdateEvery/2 {
		return
	}
	log.Printf("auto-update: %s → %s", u.own, latest)
	u.starting = u.now()
	if err := u.start(); err != nil {
		u.say("couldn't start the update: " + err.Error())
	}
}

func (u *autoUpdater) say(why string) {
	if why != u.lastWhy {
		log.Printf("auto-update: %s", why)
		u.lastWhy = why
	}
}

// latest asks the control plane which release it hands out. The desktop
// app's answer is the release's: Meshly.zip and the Linux files come out of
// the same release (meshly-control-plane decision 0060).
func (u *autoUpdater) latest(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.cp+"/api/v1/desktop/latest", nil)
	if err != nil {
		return "", err
	}
	resp, err := u.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s answered %s", u.cp, resp.Status)
	}
	var out struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out); err != nil {
		return "", err
	}
	if semverOf(out.Version) == nil {
		return "", fmt.Errorf("%q isn't a release", out.Version)
	}
	return out.Version, nil
}

// semverOf reads vMAJOR.MINOR.PATCH, nil for anything else (dev builds,
// v0.2.0-3-gabc1234, -dirty).
func semverOf(v string) []int {
	s, ok := strings.CutPrefix(strings.TrimSpace(v), "v")
	if !ok {
		return nil
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return nil
	}
	out := make([]int, 3)
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || strconv.Itoa(n) != p {
			return nil
		}
		out[i] = n
	}
	return out
}

// newerRelease says whether release a comes after release b.
func newerRelease(a, b string) bool {
	x, y := semverOf(a), semverOf(b)
	if x == nil || y == nil {
		return false
	}
	for i := range x {
		if x[i] != y[i] {
			return x[i] > y[i]
		}
	}
	return false
}
