package agent

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Requests through a tunnel are counted by class and timed, and the bytes
// reach both sides unchanged: keep-alive, a body, HEAD, a 500.
func TestTrafficIsCountedAndPassesUnchanged(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/boom":
			http.Error(w, "boom", 500)
		case "/missing":
			http.NotFound(w, r)
		case "/echo":
			b, _ := io.ReadAll(r.Body)
			w.Write(b)
		default:
			w.Write([]byte("hello"))
		}
	}))
	defer app.Close()
	m := &trafficMeter{}
	visitor, stream := net.Pipe()
	done := make(chan struct{})
	go func() {
		forward(stream, app.Listener.Addr().String(), "web", m)
		close(done)
	}()

	br := bufio.NewReader(visitor)
	ask := func(method, path, body string) (*http.Response, string) {
		t.Helper()
		req, _ := http.NewRequest(method, "http://web.example"+path, strings.NewReader(body))
		if err := req.Write(visitor); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(br, req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}
	if resp, b := ask("GET", "/", ""); resp.StatusCode != 200 || b != "hello" {
		t.Fatalf("GET /: %d %q", resp.StatusCode, b)
	}
	if resp, b := ask("POST", "/echo", "a body that must arrive whole"); resp.StatusCode != 200 || b != "a body that must arrive whole" {
		t.Fatalf("POST /echo: %d %q", resp.StatusCode, b)
	}
	if resp, b := ask("HEAD", "/", ""); resp.StatusCode != 200 || b != "" {
		t.Fatalf("HEAD /: %d %q", resp.StatusCode, b)
	}
	ask("GET", "/missing", "")
	ask("GET", "/boom", "")
	visitor.Close()
	<-done

	var got map[string]int
	eventually(t, "five answers counted", func() bool {
		tr := m.take()["web"]
		if got == nil {
			got = map[string]int{}
		}
		got["requests"] += tr.Requests
		got["errors"] += tr.Errors
		got["client"] += tr.ClientErrors
		got["timed"] += tr.Timed
		return got["requests"] == 5
	})
	if got["errors"] != 1 || got["client"] != 1 || got["timed"] != 5 {
		t.Fatalf("counts: %v", got)
	}
}

// A stream that isn't HTTP passes through untouched and isn't counted.
func TestTrafficLeavesOtherProtocolsAlone(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		c.Write([]byte("GREETING from a database\r\n")) // the server speaks first
		io.Copy(c, c)                                   // then echoes
	}()
	m := &trafficMeter{}
	visitor, stream := net.Pipe()
	go forward(stream, ln.Addr().String(), "db", m)
	br := bufio.NewReader(visitor)
	if line, _ := br.ReadString('\n'); line != "GREETING from a database\r\n" {
		t.Fatalf("greeting: %q", line)
	}
	visitor.Write([]byte("\x00\x01binary\n"))
	if line, _ := br.ReadString('\n'); line != "\x00\x01binary\n" {
		t.Fatalf("echo: %q", line)
	}
	visitor.Close()
	time.Sleep(50 * time.Millisecond)
	if tr := m.take(); len(tr) != 0 {
		t.Fatalf("counted a stream that isn't HTTP: %+v", tr)
	}
}

// A connection the app doesn't accept is a failed request: Piko answered 502.
func TestTrafficCountsRefusedConnections(t *testing.T) {
	gone, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := gone.Addr().String()
	gone.Close()
	m := &trafficMeter{}
	_, stream := net.Pipe()
	forward(stream, addr, "web", m)
	if tr := m.take()["web"]; tr.Requests != 1 || tr.Errors != 1 {
		t.Fatalf("refused: %+v", tr)
	}
}

// The tap never holds up the stream: with nobody reading it, it shuts.
func TestTapNeverBlocks(t *testing.T) {
	tp := newTap()
	done := make(chan struct{})
	go func() {
		for range 1000 {
			tp.Write([]byte("x"))
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("writes to an unread tap blocked")
	}
	if !tp.shut {
		t.Fatal("an unread tap should have shut")
	}
}
