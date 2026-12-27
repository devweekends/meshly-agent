package version

import (
	"strings"
	"testing"
)

func TestString(t *testing.T) {
	old := Version
	defer func() { Version = old }()

	Version = "v0.1.0"
	if got := String(); got != "v0.1.0" {
		t.Fatalf("a stamped build says %q, want v0.1.0", got)
	}
	Version = ""
	if got := String(); !strings.HasPrefix(got, "dev") {
		t.Fatalf("an unstamped build says %q, want it to start with dev", got)
	}
}
