package agent

import (
	"net"
	"strconv"
	"sync"
	"testing"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// fakeRuntime stands in for Podman: Start records the call and adds a running container.
type fakeRuntime struct {
	mu        sync.Mutex
	cs        []Container
	started   []string
	restarted []string
}

func (f *fakeRuntime) List() ([]Container, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Container(nil), f.cs...), nil
}

func (f *fakeRuntime) Start(s proto.InstanceSpec, hostPort int, lowPriority bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started = append(f.started, s.ID)
	f.cs = append(f.cs, Container{Name: ContainerName(s.ID), Instance: s.ID, Kind: s.Kind, State: "running"})
	return nil
}

func (f *fakeRuntime) Logs(string) string { return "" }
func (f *fakeRuntime) LogsSince(string, int64) ([]proto.LogLine, error) {
	return nil, nil
}
func (f *fakeRuntime) Remove(string) {}
func (f *fakeRuntime) Restart(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.restarted = append(f.restarted, name)
	return nil
}
func (f *fakeRuntime) Stats(names []string) (map[string]ContainerStat, error) {
	out := map[string]ContainerStat{}
	for _, n := range names {
		out[n] = ContainerStat{CPUPct: 50, MemMB: 100}
	}
	return out, nil
}

// A copy's tunnel opens only once its app accepts connections: before that,
// visitors would meet errors (and during a redeploy the old copy serves them).
// Once it has answered, it is not asked again while its container runs.
func TestTunnelWaitsUntilTheAppAnswers(t *testing.T) {
	a := New(Config{StateDir: t.TempDir()})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	if a.answers("i-1", port) {
		t.Fatal("nothing listens yet, but the app counted as answering")
	}
	if ln, err = net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port)); err != nil {
		t.Skipf("the port was taken meanwhile: %v", err)
	}
	if !a.answers("i-1", port) {
		t.Fatal("the app listens now")
	}
	ln.Close()
	if !a.answers("i-1", port) {
		t.Fatal("an app that answered was asked again")
	}
}

// A start that finished while the reconciler held an old container list used to
// be repeated: the second `podman run` failed on the name, and the service was
// reported failed although its first copy ran. The repeat must now be a no-op.
func TestStartDoesNotRepeatAFinishedStart(t *testing.T) {
	rt := &fakeRuntime{}
	a := New(Config{StateDir: t.TempDir()})
	a.rt = rt
	spec := proto.InstanceSpec{ID: "i-1", Workload: "api", Kind: proto.KindJob, Image: "img"}

	for range 2 { // the original start, then the repeat from a stale list
		a.mu.Lock()
		a.starting[spec.ID] = true
		a.mu.Unlock()
		a.start(spec)
	}

	if len(rt.started) != 1 {
		t.Fatalf("container started %d times, want 1", len(rt.started))
	}
	if a.starting[spec.ID] || a.startErr[spec.ID] != "" {
		t.Fatalf("after the repeat: starting=%v startErr=%q, want neither", a.starting[spec.ID], a.startErr[spec.ID])
	}
}
