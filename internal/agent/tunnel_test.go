package agent

import (
	"testing"
	"time"
)

// A Piko token's expiry is in Unix seconds. A fresh one every sync must not
// swap the tunnel until the current token is near its end.
func TestTunnelRenewsOnlyNearTheTokensEnd(t *testing.T) {
	now := time.Now()
	in := func(d time.Duration) int64 { return now.Add(d).Unix() }
	if renewDue(in(10*time.Minute), in(10*time.Minute)+10, now) {
		t.Fatal("a token with 10 minutes left was renewed")
	}
	if !renewDue(in(3*time.Minute), in(10*time.Minute), now) {
		t.Fatal("a token with 3 minutes left was not renewed")
	}
	if renewDue(in(3*time.Minute), in(3*time.Minute), now) {
		t.Fatal("renewed with no later token")
	}
}
