package agent

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/vpsdisk"
)

// The owner's limit for the labs' disk (POST /local/labs/disk) is kept in
// owner.json and wins over -labs-store-gb after a restart; until they set
// one, the flag says. The other choices stay as they were.
func TestLocalLabsDiskKept(t *testing.T) {
	dir := t.TempDir()
	start := func() *Agent {
		a := New(Config{StateDir: dir, CPUMilli: 2000, MemMB: 2048, LabsStoreGB: 30})
		a.labs = &labManager{templates: map[string]*labTemplate{}, storeMB: 30 << 10}
		a.loadOwner()
		return a
	}
	a := start()
	if got := a.labs.disk().LimitGB; got != 30 {
		t.Fatalf("until the owner chooses, the flag says: %d GB", got)
	}
	a.labsShare.Store(true)
	srv := httptest.NewServer(a.localMux())
	defer srv.Close()
	post := func(body string) (int, string) {
		t.Helper()
		res, err := http.Post(srv.URL+"/local/labs/disk", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out struct {
			Error string `json:"error"`
			Labs  struct {
				Share bool     `json:"share"`
				Disk  labsDisk `json:"disk"`
			} `json:"labs"`
		}
		json.NewDecoder(res.Body).Decode(&out)
		if res.StatusCode == http.StatusOK && (!out.Labs.Share || out.Labs.Disk.LimitGB != 12) {
			t.Fatalf("the answer is the new status: %+v", out.Labs)
		}
		return res.StatusCode, out.Error
	}
	for _, body := range []string{`{}`, `{"limit_gb": 0}`, `{"limit_gb": 4}`, `{"limit_gb": 96}`, `nonsense`} {
		if c, msg := post(body); c != http.StatusBadRequest || !strings.Contains(msg, "5 to 95") {
			t.Fatalf("%s: %d %q", body, c, msg)
		}
	}
	if got := a.labs.disk().LimitGB; got != 30 {
		t.Fatalf("a refused limit changed it: %d GB", got)
	}
	if c, msg := post(`{"limit_gb": 12}`); c != http.StatusOK {
		t.Fatalf("set the limit: %d %q", c, msg)
	}
	again := start()
	if got := again.labs.disk().LimitGB; got != 12 || !again.labsShare.Load() {
		t.Fatalf("after a restart: %d GB, shared %v", got, again.labsShare.Load())
	}
	if again.cfg.CPUMilli != 2000 || again.cfg.MemMB != 2048 {
		t.Fatalf("the disk's limit changed the offer: %d mCPU %d MB", again.cfg.CPUMilli, again.cfg.MemMB)
	}
}

// Without the lab tools there is no lab disk to limit: the call says so, and
// the status leaves the disk out, so the app shows no control for it.
func TestLocalLabsDiskWithoutTools(t *testing.T) {
	a := New(Config{StateDir: t.TempDir()})
	srv := httptest.NewServer(a.localMux())
	defer srv.Close()
	res, err := http.Post(srv.URL+"/local/labs/disk", "application/json", strings.NewReader(`{"limit_gb": 12}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusConflict {
		t.Fatalf("no lab tools: %d", res.StatusCode)
	}
	if b, _ := json.Marshal(a.localStatus()); strings.Contains(string(b), `"disk"`) {
		t.Fatalf("status without the lab tools: %s", b)
	}
}

// What the owner is told of the labs' disk: the limit, what the labs hold,
// and how high the limit may go here: what they hold, and the free space past
// what stays the owner's. It never says less than the limit that is set.
func TestLabDiskStatus(t *testing.T) {
	m := &labManager{templates: map[string]*labTemplate{}, storeMB: 20 << 10}
	free := -1
	m.hostFreeMB = func() int { return free }
	if d := m.disk(); d.LimitGB != 20 || d.MinGB != 5 || d.MaxGB != 95 || d.UsedMB != 0 || d.FreeMB != 0 || d.KeepFreeGB != 0 {
		t.Fatalf("nothing measured: %+v", d)
	}
	free = 40 << 10
	if d := m.disk(); d.MaxGB != 30 || d.FreeMB != 40<<10 || d.KeepFreeGB != 10 {
		t.Fatalf("40 GB free, 10 stay the owner's: %+v", d)
	}
	free = 14 << 10
	if d := m.disk(); d.MaxGB != 20 {
		t.Fatalf("never less than the limit that is set: %+v", d)
	}
	m.storeMB = 0
	if d := m.disk(); d.LimitGB != 0 || d.MaxGB != 5 {
		t.Fatalf("no limit (-labs-store-gb -1): %+v", d)
	}
}

// A lower limit makes room at once, not only when the next lab is prepared.
func TestLabSetDiskLimitMakesRoom(t *testing.T) {
	dir := t.TempDir()
	reserve := labStoreReserveMB
	labStoreReserveMB = 1 << 40 // any store counts as full: what may go, goes
	defer func() { labStoreReserveMB = reserve }()
	m := &labManager{store: &vpsdisk.Store{Dir: dir}, templates: map[string]*labTemplate{}, storeMB: 20 << 10}
	old := filepath.Join(dir, "templates", "old")
	os.MkdirAll(old, 0o700)
	ready := filepath.Join(old, "ready")
	os.WriteFile(ready, []byte("ubuntu:24.04\n"), 0o600)
	at := time.Now().Add(-time.Hour)
	os.Chtimes(ready, at, at)
	<-m.setDiskLimit(12)
	if _, err := os.Stat(old); err == nil {
		t.Fatal("the idle template is still there")
	}
	if got := m.disk().LimitGB; got != 12 {
		t.Fatalf("the limit is %d GB", got)
	}
}
