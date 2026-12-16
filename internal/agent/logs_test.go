package agent

import (
	"strings"
	"testing"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

func TestParseLogLines(t *testing.T) {
	out := "2026-11-01T12:57:15.063987000+05:00 two\n" + // stderr, read apart from stdout: out of order
		"2026-11-01T12:57:15.055983000+05:00 one\n" +
		"2026-11-01T12:57:15.066264000+05:00   indented\n" +
		"no timestamp: continues the line before\n" +
		"2026-11-01T12:57:17.057264000+05:00"
	at := func(s string) int64 { t, _ := time.Parse(time.RFC3339Nano, s); return t.UnixNano() }
	lines := parseLogLines(out, 0)
	var texts []string
	for _, l := range lines {
		texts = append(texts, l.Text)
	}
	if strings.Join(texts, "|") != "one|two|  indented|no timestamp: continues the line before|" ||
		lines[0].At != at("2026-11-01T12:57:15.055983000+05:00") || lines[3].At != lines[2].At {
		t.Fatalf("parsed: %+v", lines)
	}
	// --since includes its own instant: a line at the cursor was sent already.
	if again := parseLogLines(out, at("2026-11-01T12:57:15.066264000+05:00")); len(again) != 1 || again[0].Text != "" {
		t.Fatalf("after the cursor: %+v", again)
	}
	long := parseLogLines("2026-11-01T12:57:15Z "+strings.Repeat("é", logLineBytes), 0)
	if len(long) != 1 || len(long[0].Text) > logLineBytes+4 || !strings.HasSuffix(long[0].Text, " …") {
		t.Fatalf("a long line is cut: %d bytes", len(long[0].Text))
	}
}

func TestCapLines(t *testing.T) {
	small := []proto.LogLine{{At: 1, Text: "a"}, {At: 2, Text: "b"}}
	if got := capLines(small, false); len(got) != 2 {
		t.Fatalf("nothing to cut: %+v", got)
	}
	if got := capLines(small, true); len(got) != 3 || !strings.Contains(got[0].Text, "skipped") || got[0].At != 1 {
		t.Fatalf("podman had more: %+v", got)
	}
	var big []proto.LogLine
	for i := range 100 {
		big = append(big, proto.LogLine{At: int64(i), Text: strings.Repeat("x", 4000)})
	}
	got := capLines(big, false)
	size := 0
	for _, l := range got[1:] {
		size += len(l.Text)
	}
	if size > logBatchBytes || got[len(got)-1].At != 99 || !strings.Contains(got[0].Text, "skipped") {
		t.Fatalf("kept %d lines, %d bytes", len(got), size)
	}
}
