package agent

import (
	"testing"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// The figures of how far behind a VPS's disk is move all the time: if they
// counted as a change, every sync would be cut short and none would finish,
// until the VPSs paused for want of word from the control plane (the dev
// stack caught exactly that). A change of disk mode or slowing still counts.
func TestReportKeyIgnoresMovingFigures(t *testing.T) {
	a := &Agent{}
	base := proto.VPSReport{ID: "v-1", Generation: 1, State: proto.VPSRunning, DiskMode: proto.DiskLog, LagMS: 400, BacklogBytes: 1 << 20, UploadBps: 5 << 20}
	moved := base
	moved.LagMS, moved.BacklogBytes, moved.UploadBps = 2900, 7<<20, 3<<20
	if reportKeyOf(nil, []proto.VPSReport{base}, a) != reportKeyOf(nil, []proto.VPSReport{moved}, a) {
		t.Fatal("moving lag figures count as a change")
	}
	for name, change := range map[string]func(*proto.VPSReport){
		"mode":      func(r *proto.VPSReport) { r.DiskMode = proto.DiskPhotos },
		"throttled": func(r *proto.VPSReport) { r.Throttled = true },
		"state":     func(r *proto.VPSReport) { r.State = proto.VPSStopped },
	} {
		r := base
		change(&r)
		if reportKeyOf(nil, []proto.VPSReport{base}, a) == reportKeyOf(nil, []proto.VPSReport{r}, a) {
			t.Fatalf("a change of %s doesn't count", name)
		}
	}
}
