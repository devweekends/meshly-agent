package main

import (
	"os"
	"strings"
	"testing"
)

// The addresses come built in, and the app's file never overrides them: a
// laptop set up when Meshly was at meshly.vendorzone.tech moves to
// meshlycloud.com with the next Meshly.exe, and stays signed in, since both
// reach the same server.
func TestOldSavedServerIsNotUsed(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MESHLY_DATA", dir)
	t.Setenv("MESHLY_CP", "")
	t.Setenv("MESHLY_PIKO", "")
	defer func(cp, piko string) { defaultCoordinator, defaultPikoUpstream = cp, piko }(defaultCoordinator, defaultPikoUpstream)
	defaultCoordinator, defaultPikoUpstream = "https://meshlycloud.com", "https://tunnel.meshlycloud.com"
	os.WriteFile(userConfigPath(), []byte(`{"coordinator":"https://meshly.vendorzone.tech","piko_upstream":"https://tunnel.meshly.vendorzone.tech",
"session":"s","email":"ada@example.com","name":"Ada","capacity_id":"c-1","agent_api":"http://127.0.0.1:7070"}`), 0o600)
	loadConfig()
	c := currentConfig()
	if c.Coordinator != "https://meshlycloud.com" || c.PikoUpstream != "https://tunnel.meshlycloud.com" {
		t.Fatalf("addresses: %s %s", c.Coordinator, c.PikoUpstream)
	}
	if c.Session != "s" || c.Email != "ada@example.com" || c.CapacityID != "c-1" {
		t.Fatalf("the account was lost: %+v", c)
	}
	if !addressesMoved {
		t.Fatal("the installed agent should be told about the move")
	}
	saveConfig(c)
	b, _ := os.ReadFile(userConfigPath())
	if strings.Contains(string(b), "vendorzone") || strings.Contains(string(b), `"coordinator"`) {
		t.Fatalf("the file still names an address: %s", b)
	}
	loadConfig()
	if addressesMoved || currentConfig().Session != "s" {
		t.Fatalf("after saving: moved %v, %+v", addressesMoved, currentConfig())
	}

	// A session from another server is not sent here.
	os.WriteFile(userConfigPath(), []byte(`{"session":"local","session_server":"http://localhost:9080","email":"ada@example.com","returning":true}`), 0o600)
	loadConfig()
	if c := currentConfig(); c.Session != "" || c.Email != "ada@example.com" || !c.Returning {
		t.Fatalf("another server's session: %+v", c)
	}

	// A developer's copy points elsewhere with MESHLY_CP and MESHLY_PIKO.
	t.Setenv("MESHLY_CP", "http://localhost:9080/")
	t.Setenv("MESHLY_PIKO", "http://127.0.0.1:9001")
	loadConfig()
	if c := currentConfig(); c.Coordinator != "http://localhost:9080" || c.PikoUpstream != "http://127.0.0.1:9001" || c.Session != "local" {
		t.Fatalf("a developer's copy: %+v", c)
	}
}
