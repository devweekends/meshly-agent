package main

// Joining again after the platform removed this server.
//
// The agent keeps the identity it was given at its first join in
// identity.json, and while that file holds a token it never uses a key again
// (internal/agent/enroller.go). So a server an admin removed, joined again
// with a new key, went on syncing with its old token and got "401 unknown
// machine token" for good.
//
// join now asks the platform about that identity first:
//
//   - still valid: it is kept, as before (joining again changes settings, not
//     who the server is), and a key given is not used;
//   - removed, or made for another platform: identity.json and state.json are
//     renamed aside (kept, not deleted), so the agent joins with the key as a
//     new machine;
//   - no answer: it is kept, with a warning.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type idState int

const (
	idNone          idState = iota // no identity saved: a first join
	idValid                        // the platform knows it
	idRemoved                      // the platform said 401: removed, or never its machine
	idOtherPlatform                // made by another platform than the one joined now
	idUnknown                      // no clear answer: keep it
)

// savedIdentity reads the machine id and token the agent saved in dir.
func savedIdentity(dir string) (machineID, token string) {
	var id struct {
		MachineID string `json:"machine_id"`
		Token     string `json:"token"`
	}
	b, err := os.ReadFile(filepath.Join(dir, "identity.json"))
	if err != nil || json.Unmarshal(b, &id) != nil {
		return "", ""
	}
	return id.MachineID, id.Token
}

// checkIdentity says what the platform at server thinks of the identity saved
// in dir. oldServer is the platform the agent was set up for (agent.env's CP, read with envValue in update.go),
// empty when unknown.
//
// It asks with a sync that carries no body: the control plane checks the token
// before it reads the body, so a known token gets 400 (bad sync body) and
// changes nothing, and an unknown or removed one gets 401. Every control plane
// version answers so.
func checkIdentity(client *http.Client, dir, server, oldServer string) (string, idState, string) {
	machineID, token := savedIdentity(dir)
	if token == "" {
		return machineID, idNone, ""
	}
	if oldServer != "" && strings.TrimSuffix(oldServer, "/") != strings.TrimSuffix(server, "/") {
		return machineID, idOtherPlatform, ""
	}
	req, err := http.NewRequest(http.MethodPost, strings.TrimSuffix(server, "/")+"/agent/v1/sync", nil)
	if err != nil {
		return machineID, idUnknown, err.Error()
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return machineID, idUnknown, err.Error()
	}
	resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusBadRequest:
		return machineID, idValid, ""
	case http.StatusUnauthorized:
		return machineID, idRemoved, ""
	}
	return machineID, idUnknown, "the platform answered " + resp.Status
}

// setIdentityAside renames identity.json and state.json in dir to
// <name>.removed-<time>, so the agent joins again as a new machine. It
// answers the new names of the files it moved.
func setIdentityAside(dir string, now time.Time) ([]string, error) {
	var moved []string
	for _, name := range []string{"identity.json", "state.json"} {
		p := filepath.Join(dir, name)
		if _, err := os.Stat(p); err != nil {
			continue
		}
		to := p + ".removed-" + now.Format("20060102-150405")
		if err := os.Rename(p, to); err != nil {
			return moved, err
		}
		moved = append(moved, to)
	}
	return moved, nil
}

// rejoinCheck runs before join sets the agent up: it keeps a working identity,
// and sets aside one the platform no longer knows. keyGiven is whether the
// person passed --key.
func rejoinCheck(server string, keyGiven bool) {
	client := &http.Client{Timeout: 15 * time.Second}
	id, st, why := checkIdentity(client, stateDir, server, envValue(agentEnv, "CP"))
	switch st {
	case idValid:
		if keyGiven {
			fmt.Printf("this server is already joined as %s: it keeps that identity, and the key isn't used\n", id)
			fmt.Println("  (to join it as a new machine instead: sudo meshly leave --everything, then join again)")
		}
		return
	case idUnknown:
		fmt.Fprintf(os.Stderr, "warning: couldn't check this server's saved identity (%s): %s; keeping it\n", id, why)
		return
	case idNone:
		return
	}
	if st == idRemoved {
		fmt.Printf("this server was removed from the platform (it was %s): joining again as a new machine\n", id)
	} else {
		fmt.Printf("this server's saved identity (%s) is for another platform: joining this one as a new machine\n", id)
	}
	// Stop the agent first: while it runs on the old identity it may write
	// state.json again. join starts it once it is set up.
	exec.Command("systemctl", "stop", serviceName).Run()
	moved, err := setIdentityAside(stateDir, time.Now())
	if err != nil {
		die("set the old identity aside: %v", err)
	}
	for _, m := range moved {
		fmt.Println("  kept the old one as " + m)
	}
}
