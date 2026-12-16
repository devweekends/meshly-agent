package agent

import (
	"math"
	"runtime"
	"testing"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

func TestParseBytes(t *testing.T) {
	for in, want := range map[string]float64{
		"2.871MB": 2.871e6, "134.2MB ": 134.2e6, "512B": 512, "1.5GB": 1.5e9, "2.7MiB": 2.7 * (1 << 20), "0B": 0, "junk": 0,
	} {
		if got := parseBytes(in); math.Abs(got-want) > 1e-6*max(1, want) {
			t.Errorf("parseBytes(%q) = %v, want %v", in, got, want)
		}
	}
}

// One reading round gives the device (the desktop app's Windows numbers),
// Meshly's total and each running container; delivered readings are dropped.
func TestSampleUsesDeviceAndDropsDelivered(t *testing.T) {
	rt := &fakeRuntime{}
	a := New(Config{StateDir: t.TempDir()})
	a.rt = rt
	rt.Start(proto.InstanceSpec{ID: "i-1", Kind: proto.KindService}, 0, true)
	a.host.SetDevice(proto.DeviceReport{CPUBusyPct: 40, MemTotalMB: 16000, MemAvailMB: 6000})
	a.host.Read()

	a.sample()
	byInst := map[string]proto.Sample{}
	for _, s := range a.samples {
		byInst[s.Instance] = s
	}
	cores := float64(runtime.NumCPU())
	if d := byInst[""]; d.CPUPct != 40 || d.MemMB != 10000 || d.MemTotalMB != 16000 {
		t.Fatalf("device reading %+v, want the desktop app's numbers", d)
	}
	if i := byInst["i-1"]; i.CPUMilli != 500 || i.MemMB != 100 || i.CPUPct != 50/cores {
		t.Fatalf("container reading %+v", i)
	}
	if m := byInst["*"]; m.CPUMilli != 500 || m.MemMB != 100 {
		t.Fatalf("Meshly total %+v", m)
	}
	if st := a.localStatus(); st.Host.Device == nil || st.Host.Device.MemTotalMB != 16000 {
		t.Fatalf("local status has no device: %+v", st.Host)
	}

	a.sentUpTo(a.samples[len(a.samples)-1].At)
	if len(a.samples) != 0 {
		t.Fatalf("%d readings left after delivery", len(a.samples))
	}
}
