package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/devweekends/meshly-agent/internal/version"
)

// Meshly keeps itself current (meshly-control-plane decision 0060). It asks
// Meshly's server which release is the latest (GET /api/v1/desktop/latest),
// downloads a newer one in
// the background, checks it against the SHA-256 the server gives, and keeps
// it ready. The window offers Restart to update, and a Meshly that opens with
// a checked update ready applies it before anything else. The new app brings
// its agent, which the next start of sharing installs (Update the agent, decision
// 0059); an idle agent is restarted for it (updateAgentWhenIdle).
//
// Which release this is comes from internal/version (decision 0056), stamped
// by the build scripts from the release tag. A build that isn't a release
// (dev, or a build some commits after one) is a development build: it says
// so, and never replaces itself.

// replaceCheck is canReplaceSelf, which tests on other systems stand in for.
var replaceCheck = func() error { return canReplaceSelf() }

// release is this build's version as numbers, or nil for a development build.
func release() []int { return semver(version.Version) }

// semver reads vMAJOR.MINOR.PATCH exactly: a build some commits after a
// release (v0.2.0-3-gabc1234), a changed one (-dirty) or a pre-release is
// not one, and neither is "".
func semver(v string) []int {
	v, ok := strings.CutPrefix(strings.TrimSpace(v), "v")
	if !ok {
		return nil
	}
	parts := strings.Split(v, ".")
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

// newer: release a comes after b.
func newer(a, b []int) bool {
	if a == nil || b == nil {
		return false
	}
	for i := range 3 {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}

const (
	updateFirstCheck = 20 * time.Second
	updateEvery      = 6 * time.Hour
	updateMaxSize    = 512 << 20 // no desktop app is near this; a bound on what is written to disk
)

// latestBuild is the server's answer.
type latestBuild struct {
	Version string `json:"version"`
	File    string `json:"file"`
	URL     string `json:"url"`
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size"`
}

// updateView is what the window shows in Settings, and in the top bar once an
// update is ready.
type updateView struct {
	Version string       `json:"version"`
	Dev     bool         `json:"dev,omitempty"`     // a development build: no updates
	State   string       `json:"state"`             // idle, checking, current, unavailable, downloading, ready, failed, manual
	Checked int64        `json:"checked,omitempty"` // Unix ms of the last check that answered
	Error   string       `json:"error,omitempty"`
	Got     int64        `json:"got,omitempty"` // bytes of the download so far
	Latest  *latestBuild `json:"latest,omitempty"`
}

var updater struct {
	sync.Mutex
	v     updateView
	kick  chan struct{}
	ready *stagedUpdate
}

// stagedUpdate is a downloaded, checked build, waiting to be applied.
type stagedUpdate struct {
	Version string `json:"version"`
	File    string `json:"file"`
	SHA256  string `json:"sha256"`
	Path    string `json:"path"`
}

func updateDir() string { return filepath.Join(dataDir(), "update") }

func stagedPath() string { return filepath.Join(updateDir(), "staged.json") }

func updateStatus() updateView {
	updater.Lock()
	defer updater.Unlock()
	v := updater.v
	v.Version, v.Dev = version.String(), release() == nil
	if v.State == "" {
		v.State = "idle"
	}
	return v
}

func setUpdate(f func(v *updateView)) {
	updater.Lock()
	f(&updater.v)
	updater.Unlock()
}

// readStaged is the update ready on disk when it is newer than this build and
// still matches its hash; anything else there is removed.
func readStaged() *stagedUpdate {
	b, err := os.ReadFile(stagedPath())
	if err != nil {
		return nil
	}
	var s stagedUpdate
	if json.Unmarshal(b, &s) != nil || !newer(semver(s.Version), release()) || filepath.Dir(s.Path) != updateDir() {
		os.RemoveAll(updateDir())
		return nil
	}
	if sum, err := fileSHA256(s.Path); err != nil || sum != s.SHA256 {
		os.RemoveAll(updateDir())
		return nil
	}
	return &s
}

func fileSHA256(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// applyStagedAtStart runs first thing in main: a checked update waiting from
// the last run is applied now, before the window opens, and this process ends
// (the new one carries on). It also tidies what an earlier update left.
func applyStagedAtStart() bool {
	waitForOldMeshly()
	cleanAfterUpdate()
	if release() == nil {
		return false
	}
	s := readStaged()
	if s == nil {
		return false
	}
	log.Printf("update: applying %s, downloaded earlier", s.Version)
	if err := applyUpdate(s); err != nil {
		log.Printf("update: %v", err)
		setUpdate(func(v *updateView) { v.State, v.Error = "failed", err.Error() })
		return false
	}
	return true
}

// updateLoop checks a little after Meshly opens and every 6 hours, or at once
// when the window asks (Check now).
func updateLoop() {
	updater.Lock()
	updater.kick = make(chan struct{}, 1)
	updater.Unlock()
	if release() == nil {
		return // a development build
	}
	if s := readStaged(); s != nil {
		updater.Lock()
		updater.ready = s
		updater.v.State = "ready"
		updater.v.Latest = &latestBuild{Version: s.Version, File: s.File, SHA256: s.SHA256}
		updater.Unlock()
	}
	t := time.NewTimer(updateFirstCheck)
	for {
		select {
		case <-t.C:
		case <-updater.kick:
			t.Stop()
		}
		checkForUpdate()
		t.Reset(updateEvery)
	}
}

func kickUpdate() {
	updater.Lock()
	k := updater.kick
	updater.Unlock()
	if k != nil {
		select {
		case k <- struct{}{}:
		default:
		}
	}
}

func updateOS() string {
	if runtime.GOOS == "darwin" {
		return "mac"
	}
	return "windows"
}

func checkForUpdate() {
	if updateStatus().State == "downloading" {
		return
	}
	setUpdate(func(v *updateView) { v.State, v.Error = "checking", "" })
	var l latestBuild
	code, err := cpCall("GET", "/api/v1/desktop/latest?os="+updateOS(), "", nil, &l)
	if err == nil && code == 404 {
		// A server from before decision 0060, or one whose downloads don't
		// say which release they are: nothing to compare with, and nothing wrong.
		setUpdate(func(v *updateView) { v.State, v.Checked, v.Latest = "unavailable", time.Now().UnixMilli(), nil })
		return
	}
	if err == nil && code != 200 {
		err = fmt.Errorf("Meshly's server answered %d", code)
	}
	if err != nil {
		setUpdate(func(v *updateView) { v.State, v.Error = "failed", "couldn't ask Meshly's server: "+err.Error() })
		return
	}
	now := time.Now().UnixMilli()
	if !newer(semver(l.Version), release()) {
		setUpdate(func(v *updateView) { v.State, v.Checked, v.Latest = "current", now, &l })
		return
	}
	updater.Lock()
	ready := updater.ready
	updater.Unlock()
	if ready != nil && ready.Version == l.Version {
		setUpdate(func(v *updateView) { v.State, v.Checked, v.Latest = "ready", now, &l })
		return
	}
	if err := replaceCheck(); err != nil {
		setUpdate(func(v *updateView) { v.State, v.Checked, v.Latest, v.Error = "manual", now, &l, err.Error() })
		return
	}
	setUpdate(func(v *updateView) { v.State, v.Checked, v.Latest, v.Got = "downloading", now, &l, 0 })
	s, err := downloadUpdate(l)
	if err != nil {
		log.Printf("update: %v", err)
		setUpdate(func(v *updateView) { v.State, v.Error = "failed", err.Error() })
		return
	}
	updater.Lock()
	updater.ready = s
	updater.v.State = "ready"
	updater.Unlock()
	log.Printf("update: %s is ready", s.Version)
}

// downloadUpdate fetches the build, checking its size and SHA-256 as it comes,
// and keeps it with a note of what it is (staged.json).
func downloadUpdate(l latestBuild) (*stagedUpdate, error) {
	if semver(l.Version) == nil || len(l.SHA256) != 64 || l.Size <= 0 || l.Size > updateMaxSize || (l.File != "Meshly.zip" && l.File != "meshly-desktop-macos") {
		return nil, errors.New("Meshly's server described the new build oddly")
	}
	// From this Meshly's own server: the address it was built with or moved
	// to, never one the answer names.
	url := currentConfig().Coordinator + "/download/" + l.File
	os.RemoveAll(updateDir())
	if err := os.MkdirAll(updateDir(), 0o755); err != nil {
		return nil, err
	}
	part := filepath.Join(updateDir(), l.File+".part")
	f, err := os.Create(part)
	if err != nil {
		return nil, err
	}
	defer os.Remove(part)
	resp, err := (&http.Client{Timeout: 30 * time.Minute}).Get(url)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("download: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		f.Close()
		return nil, fmt.Errorf("download: Meshly's server answered %d", resp.StatusCode)
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h, progressWriter{}), io.LimitReader(resp.Body, l.Size+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, fmt.Errorf("download: %w", err)
	}
	if n != l.Size || hex.EncodeToString(h.Sum(nil)) != l.SHA256 {
		return nil, errors.New("the download doesn't match what Meshly's server said it is (size or SHA-256): not used")
	}
	final := filepath.Join(updateDir(), l.File)
	if err := os.Rename(part, final); err != nil {
		return nil, err
	}
	s := &stagedUpdate{Version: l.Version, File: l.File, SHA256: l.SHA256, Path: final}
	b, _ := json.Marshal(s)
	if err := os.WriteFile(stagedPath(), b, 0o644); err != nil {
		return nil, err
	}
	return s, nil
}

type progressWriter struct{}

func (progressWriter) Write(p []byte) (int, error) {
	setUpdate(func(v *updateView) { v.Got += int64(len(p)) })
	return len(p), nil
}

// restartToUpdate applies the ready update now (the window's Restart to
// update). Not while setup runs: it would be cut off halfway.
func restartToUpdate() error {
	updater.Lock()
	s := updater.ready
	updater.Unlock()
	if s == nil {
		return errors.New("no update is ready")
	}
	if setupBusy() {
		return errors.New("Meshly is setting this laptop up: restart once it has finished")
	}
	if err := applyUpdate(s); err != nil {
		setUpdate(func(v *updateView) { v.State, v.Error = "failed", err.Error() })
		return err
	}
	return nil
}

func updateRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/update", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, updateStatus())
	})
	mux.HandleFunc("POST /api/update/check", func(w http.ResponseWriter, r *http.Request) {
		if updateStatus().Dev {
			writeJSON(w, 400, map[string]string{"error": "this is a development build of Meshly: it doesn't update itself"})
			return
		}
		kickUpdate()
		writeJSON(w, 200, updateStatus())
	})
	mux.HandleFunc("POST /api/update/restart", func(w http.ResponseWriter, r *http.Request) {
		if err := restartToUpdate(); err != nil {
			writeJSON(w, 409, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]bool{"restarting": true})
		go func() { time.Sleep(300 * time.Millisecond); os.Exit(0) }()
	})
}

// updateAgentWhenIdle brings a running agent up to the one this Meshly brings,
// once a run: a Meshly that just updated itself carries a newer agent, which
// otherwise waits for the agent's next start. When the installed agent is
// older and runs nothing for the community, it is stopped, and autoStartLoop
// starts it again within seconds, with Update the agent (decision 0059). An
// agent that runs apps or labs is left until it runs none: stopping it would
// move them.
func updateAgentWhenIdle() {
	time.Sleep(time.Minute)
	checked := false
	for ; ; time.Sleep(30 * time.Second) {
		if currentConfig().Session == "" || setupBusy() || !autoStartReady() {
			continue
		}
		var st struct {
			Instances []json.RawMessage `json:"instances"`
		}
		if localGet("/local/status", &st) != nil {
			continue // not running: its next start updates it anyway
		}
		if !checked {
			if !agentOutdated() {
				return
			}
			checked = true
			log.Printf("update: the agent here is older than this Meshly's; it is updated once it runs nothing")
		}
		if len(st.Instances) > 0 || !startSetup() {
			continue
		}
		err := stopAgentForUpdate()
		endSetup()
		if err != nil {
			log.Printf("update: stopping the agent to update it: %v", err)
			return
		}
		log.Printf("update: stopped the idle agent; sharing starts again with the new one")
		return
	}
}
