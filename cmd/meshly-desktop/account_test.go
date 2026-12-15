package main

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
)

// A first run opens on Sign up; once someone signed in on this app, it opens
// on Log in, also after they log out.
func TestAccountSaysWhetherSomeoneSignedInBefore(t *testing.T) {
	t.Setenv("MESHLY_DATA", t.TempDir())
	loadConfig()
	returning := func() bool {
		w := httptest.NewRecorder()
		handleAccount(w, httptest.NewRequest("GET", "/api/account", nil))
		var a struct{ Returning bool }
		json.NewDecoder(w.Body).Decode(&a)
		return a.Returning
	}
	if returning() {
		t.Fatal("a first run says someone signed in before")
	}
	c := currentConfig()
	c.Session, c.Email, c.Returning = "s", "ada@example.com", true
	saveConfig(c)
	if !returning() {
		t.Fatal("signed in: not returning")
	}
	c.Session, c.Email = "", "" // logged out
	saveConfig(c)
	if !returning() {
		t.Fatal("logged out: not returning")
	}
}
