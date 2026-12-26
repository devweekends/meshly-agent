package agent

import (
	"slices"
	"testing"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
	"github.com/devweekends/meshly-control-plane/pkg/vpsdisk"
)

// A restore that stopped goes on from what it left (C9 in the VPS move test
// of 2026-12-25): planRestore says what is still to do, for the same copy or
// a newer one, and starts again from nothing only when what is there can't
// be trusted.
func TestPlanRestore(t *testing.T) {
	const diskMB = 4 // 64 blocks
	pk := func(id int64, blocks ...int64) proto.VPSPackRef { return proto.VPSPackRef{Pack: id, Blocks: blocks} }
	pkAt := func(id int64, blocks []int64, pos []int32) proto.VPSPackRef {
		return proto.VPSPackRef{Pack: id, Blocks: blocks, Pos: pos}
	}
	copyOf := func(seq int64, packs ...proto.VPSPackRef) proto.VPSCopyMap {
		return proto.VPSCopyMap{Seq: seq, DiskMB: diskMB, BlockSize: vpsdisk.BlockSize, Packs: packs}
	}
	mapOf := func(mp proto.VPSCopyMap) *restoreMap {
		return &restoreMap{Seq: mp.Seq, DiskMB: mp.DiskMB, Packs: mp.Packs}
	}
	m1 := copyOf(1, pk(1, 0, 1, 2), pk(2, 3, 4), pk(3, 5))
	// Copy 2: block 1 became zeros, block 4 was written again (pack 4, with a
	// new block 6), and block 5 became zeros, so pack 3 is gone.
	m2 := copyOf(2, pkAt(1, []int64{0, 2}, []int32{0, 2}), pkAt(2, []int64{3}, []int32{0}), pk(4, 4, 6))
	all := func(mp proto.VPSCopyMap) restoreState {
		return restoreState{Seq: mp.Seq, DiskMB: diskMB, Todo: packIDs(mp), Done: len(mp.Packs)}
	}

	cases := []struct {
		name      string
		old       restoreState
		oldMap    *restoreMap
		mp        proto.VPSCopyMap
		todo      []int64
		zero      []int64
		fresh     bool
		keepsLogs bool
	}{
		{name: "nothing there", mp: m1, todo: []int64{1, 2, 3}, fresh: true},
		{name: "the same copy, stopped after a pack",
			old: restoreState{Seq: 1, DiskMB: diskMB, Todo: []int64{1, 2, 3}, Done: 1}, oldMap: mapOf(m1), mp: m1,
			todo: []int64{2, 3}},
		{name: "the same copy, all in", old: all(m1), oldMap: mapOf(m1), mp: m1},
		{name: "a newer copy: only what changed, and the new zeros",
			old: all(m1), oldMap: mapOf(m1), mp: m2, todo: []int64{4}, zero: []int64{1, 5}},
		{name: "a newer copy after a try that stopped: the packs it hadn't written as well",
			old: restoreState{Seq: 1, DiskMB: diskMB, Todo: []int64{1, 2, 3}, Done: 1}, oldMap: mapOf(m1), mp: m2,
			todo: []int64{2, 4}, zero: []int64{1, 5}},
		{name: "the same pack, another place in it: fetched again",
			old: all(m1), oldMap: mapOf(m1), mp: copyOf(2, pkAt(1, []int64{0, 1, 2}, []int32{0, 2, 1}), pk(2, 3, 4), pk(3, 5)),
			todo: []int64{1}},
		{name: "blocks being zeroed when it stopped are zeroed again",
			old: restoreState{Seq: 1, DiskMB: diskMB, Todo: []int64{1, 2, 3}, Done: 3, Dirty: []int64{9, 10}}, oldMap: mapOf(m1),
			mp: copyOf(2, pk(1, 0, 1, 2), pk(2, 3, 4), pk(3, 5), pk(5, 10)), todo: []int64{5}, zero: []int64{9}},
		{name: "another size", old: all(m1), oldMap: &restoreMap{Seq: 1, DiskMB: 8, Packs: m1.Packs}, mp: m1,
			todo: []int64{1, 2, 3}, fresh: true},
		{name: "a block past the end", old: all(m1), oldMap: mapOf(copyOf(1, pk(1, 0, 64))), mp: m1,
			todo: []int64{1, 2, 3}, fresh: true},
		{name: "a dirty block past the end", old: restoreState{Seq: 1, DiskMB: diskMB, Todo: []int64{1, 2, 3}, Done: 3, Dirty: []int64{99}},
			oldMap: mapOf(m1), mp: m1, todo: []int64{1, 2, 3}, fresh: true},
		{name: "places that don't match its blocks", old: all(m1),
			oldMap: mapOf(copyOf(1, pkAt(1, []int64{0, 1}, []int32{0}))), mp: m1, todo: []int64{1, 2, 3}, fresh: true},
		{name: "more done than there is", old: restoreState{Seq: 1, DiskMB: diskMB, Todo: []int64{1}, Done: 2}, oldMap: mapOf(m1),
			mp: m1, todo: []int64{1, 2, 3}, fresh: true},
		{name: "applying its log: the same copy, the log going on",
			old:    restoreState{Seq: 1, DiskMB: diskMB, Todo: []int64{1, 2, 3}, Done: 3, Log: true, LogIDs: []int64{10, 11}},
			oldMap: mapOf(m1), mp: withLog(m1, 10, 11, 12), todo: []int64{1, 2, 3}, keepsLogs: true},
		{name: "applying its log: a log that doesn't go on from it",
			old:    restoreState{Seq: 1, DiskMB: diskMB, Todo: []int64{1, 2, 3}, Done: 3, Log: true, LogIDs: []int64{10, 11}},
			oldMap: mapOf(m1), mp: withLog(m1, 10, 12), todo: []int64{1, 2, 3}, fresh: true},
		{name: "applying its log: a newer copy",
			old:    restoreState{Seq: 1, DiskMB: diskMB, Todo: []int64{1, 2, 3}, Done: 3, Log: true, LogIDs: []int64{10}},
			oldMap: mapOf(m1), mp: m2, todo: []int64{1, 2, 4}, fresh: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st, zero, fresh := planRestore(c.old, c.oldMap, c.mp)
			if fresh != c.fresh {
				t.Fatalf("fresh %v, want %v", fresh, c.fresh)
			}
			if c.keepsLogs {
				if !st.Log || !slices.Equal(st.LogIDs, c.old.LogIDs) || st.Done != len(st.Todo) {
					t.Fatalf("its log phase: %+v", st)
				}
				return
			}
			if st.Seq != c.mp.Seq || st.DiskMB != diskMB || st.Done != 0 || st.Log {
				t.Fatalf("state %+v", st)
			}
			if !slices.Equal(st.Todo, c.todo) {
				t.Fatalf("todo %v, want %v", st.Todo, c.todo)
			}
			if !slices.Equal(zero, c.zero) {
				t.Fatalf("zero %v, want %v", zero, c.zero)
			}
		})
	}
}

func withLog(mp proto.VPSCopyMap, ids ...int64) proto.VPSCopyMap {
	mp.Log = nil
	for i, id := range ids {
		mp.Log = append(mp.Log, proto.VPSLogRef{ID: id, From: int64(i + 1), To: int64(i + 1)})
	}
	return mp
}
