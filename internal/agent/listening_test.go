package agent

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// The ports a container's network listens on, read as the kernel lists them:
// a web UI on every address, AMQP on IPv6, a port only on 127.0.0.1 inside,
// and connections that aren't listening at all.
func TestListeningReadsTheKernelsTables(t *testing.T) {
	root := t.TempDir()
	was := procRoot
	procRoot = root
	defer func() { procRoot = was }()
	dir := filepath.Join(root, "42", "net")
	os.MkdirAll(dir, 0o755)
	head := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
	os.WriteFile(filepath.Join(dir, "tcp"), []byte(head+
		"   0: 00000000:3D50 00000000:0000 0A 00000000:00000000 00:00000000 00000000   999        0 1 1\n"+ // 0.0.0.0:15696
		"   1: 0100007F:1F90 00000000:0000 0A 00000000:00000000 00:00000000 00000000   999        0 2 1\n"+ // 127.0.0.1:8080
		"   2: 0100007F:1F90 0100007F:C350 01 00000000:00000000 00:00000000 00000000   999        0 3 1\n"), 0o644) // established, not listening
	os.WriteFile(filepath.Join(dir, "tcp6"), []byte(head+
		"   0: 00000000000000000000000000000000:1628 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000 999 0 4 1\n"+ // [::]:5672
		"   1: 0000000000000000FFFF00000100007F:0050 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000 999 0 5 1\n"+ // ::ffff:127.0.0.1:80
		"   2: 00000000000000000000000001000000:0050 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000 999 0 6 1\n"), 0o644) // [::1]:80
	got, err := listening(42)
	if err != nil {
		t.Fatal(err)
	}
	want := []proto.ListenPort{{Port: 80, Loopback: true}, {Port: 5672}, {Port: 8080, Loopback: true}, {Port: 15696}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	// A port on 127.0.0.1 and on every address is reachable: not loopback.
	os.WriteFile(filepath.Join(dir, "tcp"), []byte(head+
		"   0: 0100007F:0050 00000000:0000 0A 00000000:00000000 00:00000000 00000000   999        0 1 1\n"+
		"   1: 00000000:0050 00000000:0000 0A 00000000:00000000 00:00000000 00000000   999        0 2 1\n"), 0o644)
	os.Remove(filepath.Join(dir, "tcp6"))
	if got, _ := listening(42); !reflect.DeepEqual(got, []proto.ListenPort{{Port: 80}}) {
		t.Fatalf("80 on both: %+v", got)
	}
	if _, err := listening(7); err == nil {
		t.Fatal("a process with no tables should be unknown, not listening on nothing")
	}
}
