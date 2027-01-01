package microvm

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// shortDir is a folder with a short path: Unix socket paths are limited to
// about 100 bytes, and test folders on macOS are long.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "mv")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func TestDialVsockSpeaksFirecrackersHandshake(t *testing.T) {
	dir := shortDir(t)
	l, err := net.Listen("unix", filepath.Join(dir, VsockSocket))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		line, _ := readLine(c)
		if line == "CONNECT 10789" {
			io.WriteString(c, "OK 1073741824\nhello")
		} else {
			io.WriteString(c, "NO\n")
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := (&Machine{Dir: dir}).DialVsock(ctx, 10789)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	got := make([]byte, 5)
	if _, err := io.ReadFull(conn, got); err != nil || string(got) != "hello" {
		t.Fatalf("read %q, %v", got, err)
	}
}

func TestDialVsockRefused(t *testing.T) {
	dir := shortDir(t)
	l, err := net.Listen("unix", filepath.Join(dir, VsockSocket))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		if c, err := l.Accept(); err == nil {
			readLine(c)
			c.Close() // nothing listens on that port in the guest
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := (&Machine{Dir: dir}).DialVsock(ctx, 1); err == nil {
		t.Fatal("dialed a port nobody listens on")
	}
}

func TestAPISendsJSONAndReportsFaults(t *testing.T) {
	dir := shortDir(t)
	sock := filepath.Join(dir, APISocket)
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var seen []string
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path+" "+string(b))
		mu.Unlock()
		if r.URL.Path == "/snapshot/load" {
			w.WriteHeader(400)
			json.NewEncoder(w).Encode(map[string]string{"fault_message": "Load snapshot error: the memory file is too short"})
			return
		}
		w.WriteHeader(204)
	})}
	go srv.Serve(l)
	defer srv.Close()

	a := newAPI(sock)
	ctx := context.Background()
	if err := a.ready(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.patch(ctx, "/vm", map[string]any{"state": "Paused"}); err != nil {
		t.Fatal(err)
	}
	err = a.put(ctx, "/snapshot/load", map[string]any{"snapshot_path": "s"})
	if err == nil || !strings.Contains(err.Error(), "400 Load snapshot error: the memory file is too short") {
		t.Fatalf("got %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"GET / ", `PATCH /vm {"state":"Paused"}`, `PUT /snapshot/load {"snapshot_path":"s"}`}
	if strings.Join(seen, "|") != strings.Join(want, "|") {
		t.Fatalf("requests:\n%s\nwant:\n%s", strings.Join(seen, "\n"), strings.Join(want, "\n"))
	}
}

// A snapshot or a restore writes or reads the guest's whole memory in one
// call, so it gets memoryWait where every other call gets apiWait: three lab
// templates failed on 2027-01-01 when a snapshot took over the 60 s all
// calls had.
func TestAPIGivesMemoryCallsMoreTime(t *testing.T) {
	if got := memoryWait(2800); got < 4*time.Minute+40*time.Second || got > 4*time.Minute+50*time.Second {
		t.Fatalf("memoryWait(2800) = %s, want about 4m44s", got)
	}
	if memoryWait(0) != memoryWait(4096) {
		t.Fatalf("an unknown size waits %s, want %s, as for the largest lab VM", memoryWait(0), memoryWait(4096))
	}

	saved := [3]time.Duration{apiWait, memoryWaitBase, memoryWaitPerGiB}
	t.Cleanup(func() { apiWait, memoryWaitBase, memoryWaitPerGiB = saved[0], saved[1], saved[2] })
	apiWait, memoryWaitBase, memoryWaitPerGiB = 100*time.Millisecond, 5*time.Second, 0

	dir := shortDir(t)
	sock := filepath.Join(dir, APISocket)
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(400 * time.Millisecond) // longer than apiWait, far shorter than memoryWait
		w.WriteHeader(204)
	})}
	go srv.Serve(l)
	defer srv.Close()

	a := newAPIFor(sock, CloudHypervisor)
	ctx := context.Background()
	err = a.put(ctx, "/vm.pause", nil)
	if err == nil || !strings.Contains(err.Error(), "cloud-hypervisor PUT /api/v1/vm.pause: no answer within") {
		t.Fatalf("an ordinary call slower than apiWait: got %v", err)
	}
	if err := a.putMemory(ctx, 2800, "/vm.snapshot", map[string]any{"destination_url": "file:///vm/snapshot"}); err != nil {
		t.Fatalf("a snapshot slower than apiWait but within memoryWait: %v", err)
	}

	// The caller's own end still ends it, with the caller's error.
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := a.putMemory(short, 2800, "/vm.snapshot", nil); err == nil || strings.Contains(err.Error(), "no answer within") {
		t.Fatalf("a caller that gave up: got %v", err)
	}
}

func TestUpdateDriveOpensItsFileAgain(t *testing.T) {
	dir := shortDir(t)
	sock := filepath.Join(dir, APISocket)
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	seen := make(chan string, 1)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		seen <- r.Method + " " + r.URL.Path + " " + string(b)
		w.WriteHeader(204)
	})}
	go srv.Serve(l)
	defer srv.Close()
	m := &Machine{api: newAPI(sock)}
	if err := m.UpdateDrive(context.Background(), "vol1"); err != nil {
		t.Fatal(err)
	}
	if got, want := <-seen, `PATCH /drives/vol1 {"drive_id":"vol1","path_on_host":"vol1.img"}`; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}
