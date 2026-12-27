package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/devweekends/meshly-agent/internal/nbd"
	"github.com/devweekends/meshly-control-plane/pkg/proto"
	"github.com/devweekends/meshly-control-plane/pkg/vpsdisk"
)

// Restores that go on where they stopped (C9 in the VPS move test of
// 2026-12-25). A restore downloads a VPS's newest copy into its image, pack
// by pack: about 7 minutes a GB on a 20 Mbps line. A try that stopped (the
// link dropped, the agent restarted, or the 3 hours it was given were up)
// threw the image away, and the next one started again from nothing, so a
// copy too big for its machine's link never came back. Now the image keeps
// beside it the map of the copy it is being made into (restore-map.json) and
// how far that got (restore.json). The next try fetches only what the image
// doesn't hold yet: the rest of the same copy or, for a newer copy of the
// same VPS, only the packs with blocks that changed, the blocks that became
// zeros zeroed. That is also how a planned move's new machine fills a disk
// ahead of the move (prefetch.go, decision 0054).
//
// What an image holds at any moment, by its restore.json: zeros outside its
// map's blocks, but for the blocks in Dirty; each block of the map as the
// map has it, but for the blocks of the packs in Todo[Done:], which may hold
// anything (the pack being written when it stopped, or an older copy's
// bytes). Packs are written in order, synced, and only then counted done.
// The notes go before anything they say is in the image is changed: a fresh
// start drops them before it empties the image, and blocks are noted in
// Dirty before they are zeroed.

// restoreState is how far a restore has come (restore.json).
type restoreState struct {
	Seq    int64   `json:"seq"` // the copy the image is being made into
	DiskMB int     `json:"disk_mb"`
	Sum    string  `json:"sum"`  // restore-map.json's sha256: the map this goes with
	Todo   []int64 `json:"todo"` // the map's packs to write, in the map's order
	Done   int     `json:"done"` // how many of Todo are written and synced
	// Dirty: blocks outside the map that may not be zeros yet (zeroing them
	// was under way when a try stopped).
	Dirty []int64 `json:"dirty,omitempty"`
	// Log: every pack is in and base.img made from the image; the write log's
	// batches LogIDs are being applied on top. A try that stops applies them
	// all again: applied in order from any point of them, they end the same.
	Log    bool    `json:"log,omitempty"`
	LogIDs []int64 `json:"log_ids,omitempty"`
}

// restoreMap is the copy an image is being made into (restore-map.json).
type restoreMap struct {
	Seq    int64              `json:"seq"`
	DiskMB int                `json:"disk_mb"`
	Packs  []proto.VPSPackRef `json:"packs"`
}

func restorePaths(dir string) (state, mapFile string) {
	return filepath.Join(dir, "restore.json"), filepath.Join(dir, "restore-map.json")
}

// hasRestore says whether dir holds a restore that stopped.
func hasRestore(dir string) bool {
	st, _ := restorePaths(dir)
	return exists(st)
}

// loadRestore reads what an earlier try left in dir: nil if nothing whole.
func loadRestore(dir string) (restoreState, *restoreMap) {
	stFile, mapFile := restorePaths(dir)
	var st restoreState
	b, err := os.ReadFile(stFile)
	if err != nil || json.Unmarshal(b, &st) != nil {
		return restoreState{}, nil
	}
	mb, err := os.ReadFile(mapFile)
	if err != nil {
		return restoreState{}, nil
	}
	if h := sha256.Sum256(mb); hex.EncodeToString(h[:]) != st.Sum {
		return restoreState{}, nil // the map of another try: a power cut between the two
	}
	var mp restoreMap
	if json.Unmarshal(mb, &mp) != nil {
		return restoreState{}, nil
	}
	return st, &mp
}

func saveRestoreState(dir string, st restoreState) error {
	stFile, _ := restorePaths(dir)
	b, _ := json.Marshal(st)
	return writeDurably(stFile, b)
}

// dropRestore forgets a restore's notes once its disk is whole.
func dropRestore(dir string) {
	stFile, mapFile := restorePaths(dir)
	os.Remove(stFile)
	os.Remove(mapFile)
}

// restoreKeeps are the files a restore that stopped goes on from; makeDisk
// throws the rest away.
var restoreKeeps = []string{"disk.img", "base.img", "copy.json", "restore.json", "restore-map.json"}

// keepRestore empties dir but for what a restore goes on from.
func keepRestore(dir string) {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if !slices.Contains(restoreKeeps, e.Name()) {
			os.RemoveAll(filepath.Join(dir, e.Name()))
		}
	}
}

// posOf is block i's place in pack p.
func posOf(p proto.VPSPackRef, i int) int32 {
	if p.Pos != nil {
		return p.Pos[i]
	}
	return int32(i)
}

func logIDs(mp proto.VPSCopyMap) []int64 {
	out := make([]int64, 0, len(mp.Log))
	for _, l := range mp.Log {
		out = append(out, l.ID)
	}
	return out
}

func packIDs(mp proto.VPSCopyMap) []int64 {
	out := make([]int64, 0, len(mp.Packs))
	for _, p := range mp.Packs {
		out = append(out, p.Pack)
	}
	return out
}

// planRestore says what a restore into an image an earlier try left as old
// (and oldMap; nil for none) still has to do to make it copy mp: the packs to
// write (st.Todo), the blocks to zero first, or that it starts from an image
// of zeros (fresh).
func planRestore(old restoreState, oldMap *restoreMap, mp proto.VPSCopyMap) (st restoreState, zero []int64, fresh bool) {
	st = restoreState{Seq: mp.Seq, DiskMB: mp.DiskMB}
	afresh := func() (restoreState, []int64, bool) {
		st.Todo = packIDs(mp)
		return st, nil, true
	}
	if oldMap == nil || old.DiskMB != mp.DiskMB || oldMap.DiskMB != mp.DiskMB || old.Done < 0 || old.Done > len(old.Todo) {
		return afresh()
	}
	if old.Log {
		// Its batches changed the image beyond any map: it goes on only for
		// the same copy, with a log that goes on from the batches it applied.
		if old.Seq != mp.Seq || old.Done != len(old.Todo) || !hasPrefix(logIDs(mp), old.LogIDs) {
			return afresh()
		}
		return old, nil, false // its map file stays the one the image was made from
	}
	n := int64(mp.DiskMB) << 20 / vpsdisk.BlockSize
	type loc struct {
		pack int64
		pos  int32
	}
	have := make([]loc, n) // what the image surely holds, by block; pack 0: not known
	pending := map[int64]bool{}
	for _, id := range old.Todo[old.Done:] {
		pending[id] = true
	}
	var maybe []int64 // the old map's blocks and its dirty ones: all that may not be zeros
	for _, b := range old.Dirty {
		if b < 0 || b >= n {
			return afresh()
		}
		maybe = append(maybe, b)
	}
	for _, p := range oldMap.Packs {
		if p.Pos != nil && len(p.Pos) != len(p.Blocks) {
			return afresh()
		}
		for i, b := range p.Blocks {
			if b < 0 || b >= n {
				return afresh()
			}
			maybe = append(maybe, b)
			if !pending[p.Pack] {
				have[b] = loc{p.Pack, posOf(p, i)}
			}
		}
	}
	in := make([]bool, n) // blocks of the new map
	for _, p := range mp.Packs {
		if p.Pos != nil && len(p.Pos) != len(p.Blocks) {
			return afresh()
		}
		need := false
		for i, b := range p.Blocks {
			if b < 0 || b >= n {
				return afresh()
			}
			in[b] = true
			if have[b] != (loc{p.Pack, posOf(p, i)}) {
				need = true
			}
		}
		if need {
			st.Todo = append(st.Todo, p.Pack)
		}
	}
	for _, b := range maybe {
		if !in[b] {
			zero = append(zero, b)
		}
	}
	slices.Sort(zero)
	return st, slices.Compact(zero), false
}

func hasPrefix(s, prefix []int64) bool {
	return len(prefix) <= len(s) && slices.Equal(s[:len(prefix)], prefix)
}

// zeroBlocks zeroes blocks of an image (sorted), runs of them at a time.
func zeroBlocks(f *nbd.File, blocks []int64) error {
	for i := 0; i < len(blocks); {
		j := i + 1
		for j < len(blocks) && blocks[j] == blocks[j-1]+1 {
			j++
		}
		if err := f.Trim(blocks[i]*vpsdisk.BlockSize, int64(j-i)*vpsdisk.BlockSize); err != nil {
			return err
		}
		i = j
	}
	return nil
}

// errPackGone: the hub has no such pack (any more), or no such VPS.
var errPackGone = errors.New("the control plane has no such pack")

// restoreTries is how often one pack is asked for before a restore stops
// (its next try goes on from there); restoreAhead how many are fetched ahead
// of the one being written; restoreSaveEvery how often what is written is
// synced and noted.
const (
	restoreTries     = 6
	restoreAhead     = 2
	restoreSaveEvery = 5 * time.Second
	restoreLogEvery  = 30 * time.Second
)

// restoreWait is how long a try waits before asking again: 5 s, 20 s, 45 s,
// then a minute. A variable for the tests.
var restoreWait = func(try int) time.Duration { return min(time.Duration(try*try)*5*time.Second, time.Minute) }

// fetchPack fetches one pack and opens it, trying again a few times: a link
// that drops for a minute doesn't stop a restore of hours.
func (m *vpsManager) fetchPack(ctx context.Context, id string, gen, pack int64, key []byte) ([]byte, int, error) {
	var err error
	for try := 0; try < restoreTries; try++ {
		if try > 0 {
			select {
			case <-time.After(restoreWait(try)):
			case <-ctx.Done():
				return nil, 0, ctx.Err()
			}
		}
		var sealed []byte
		if sealed, err = m.hub.getPack(ctx, id, gen, pack); err == nil {
			plain, oerr := vpsdisk.OpenPack(key, packAAD(id), sealed)
			if oerr == nil {
				return plain, len(sealed), nil
			}
			err = fmt.Errorf("it doesn't open (cut short on the way?): %w", oerr)
			continue
		}
		if errors.Is(err, errFenced) || errors.Is(err, errPackGone) || ctx.Err() != nil {
			return nil, 0, err
		}
	}
	return nil, 0, err
}

// copyMapOf fetches a VPS's newest copy's map, trying again a few times.
func (m *vpsManager) copyMapOf(ctx context.Context, id string, gen int64) (proto.VPSCopyMap, error) {
	var mp proto.VPSCopyMap
	var err error
	for try := 0; try < restoreTries; try++ {
		if try > 0 {
			select {
			case <-time.After(restoreWait(try)):
			case <-ctx.Done():
				return mp, ctx.Err()
			}
		}
		if mp, err = m.hub.copyMap(ctx, id, gen); err == nil || errors.Is(err, errFenced) || ctx.Err() != nil {
			return mp, err
		}
	}
	return mp, err
}

// restoreInto makes the image in dir (disk.img) copy mp of VPS s, read at
// generation gen, going on from what an earlier try left there. Only the
// packs: the write log is restore's. progress hears how far it is now and
// then ("420 of 940 MB (45%)", and the bytes this try wrote). The state it
// returns has every pack in.
func (m *vpsManager) restoreInto(ctx context.Context, s proto.VPSSpec, gen int64, key []byte, dir string, mp proto.VPSCopyMap,
	progress func(text string, written int64)) (restoreState, error) {
	_, mapFile := restorePaths(dir)
	old, oldMap := loadRestore(dir)
	st, zero, fresh := planRestore(old, oldMap, mp)
	if st.Log {
		st.Sum = old.Sum
		return st, nil // its packs are all in; its log goes on (restore)
	}
	f, err := os.OpenFile(filepath.Join(dir, "disk.img"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return st, err
	}
	defer f.Close()
	file := nbd.NewFile(f)
	size := int64(mp.DiskMB) << 20
	hadNotes := hasRestore(dir)
	if fresh {
		// From an image of zeros: blocks no pack holds are zeros in the copy.
		// An earlier try's notes go first, as they describe what is thrown
		// away here; a base it made is of no copy now.
		if hadNotes {
			dropRestore(dir)
			if err := syncDir(dir); err != nil {
				return st, err
			}
		}
		os.Remove(filepath.Join(dir, "base.img"))
		os.Remove(filepath.Join(dir, "copy.json"))
		if err := f.Truncate(0); err != nil {
			return st, err
		}
	}
	if err := f.Truncate(size); err != nil {
		return st, err
	}
	if err := f.Sync(); err != nil {
		return st, err
	}
	// The map first, then the plan that goes with it (Sum): a power cut
	// between the two leaves a plan whose map isn't there, so the next try
	// starts afresh rather than trust it. The blocks to zero are in the plan
	// (Dirty) before they are zeroed.
	b, _ := json.Marshal(restoreMap{Seq: mp.Seq, DiskMB: mp.DiskMB, Packs: mp.Packs})
	h := sha256.Sum256(b)
	if st.Sum = hex.EncodeToString(h[:]); fresh || oldMap == nil || st.Sum != old.Sum {
		if err := writeDurably(mapFile, b); err != nil {
			return st, err
		}
	}
	st.Dirty = zero
	if err := saveRestoreState(dir, st); err != nil {
		return st, err
	}
	if len(zero) > 0 {
		if err := zeroBlocks(file, zero); err != nil {
			return st, err
		}
		if err := f.Sync(); err != nil {
			return st, err
		}
		st.Dirty = nil
		if err := saveRestoreState(dir, st); err != nil {
			return st, err
		}
	}
	byID := make(map[int64]proto.VPSPackRef, len(mp.Packs))
	var total int64
	for _, p := range mp.Packs {
		byID[p.Pack] = p
	}
	for _, id := range st.Todo {
		total += int64(len(byID[id].Blocks)) * vpsdisk.BlockSize
	}
	all := int64(0)
	for _, p := range mp.Packs {
		all += int64(len(p.Blocks)) * vpsdisk.BlockSize
	}
	switch {
	case fresh && hadNotes:
		log.Printf("vps %s: restoring copy %d (%s in %d packs): what an earlier try left is of no use for it, so from the start",
			s.Name, mp.Seq, mbText(all), len(mp.Packs))
	case !fresh:
		log.Printf("vps %s: restoring copy %d goes on from what an earlier try left: %d of its %d packs to fetch (%s of %s), %d blocks to zero",
			s.Name, mp.Seq, len(st.Todo), len(mp.Packs), mbText(total), mbText(all), len(zero))
	}

	type fetched struct {
		plain  []byte
		sealed int
		err    error
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	todo := st.Todo
	results := make([]chan fetched, len(todo))
	for i := range results {
		results[i] = make(chan fetched, 1)
	}
	sem := make(chan struct{}, restoreAhead+1)
	go func() {
		for i, id := range todo {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			go func() {
				plain, n, err := m.fetchPack(ctx, s.ID, gen, id, key)
				results[i] <- fetched{plain, n, err}
			}()
		}
	}()
	// What is written stays: synced and noted before a try gives up.
	save := func() error {
		if err := f.Sync(); err != nil {
			return err
		}
		return saveRestoreState(dir, st)
	}
	start, lastSave, lastLog := time.Now(), time.Now(), time.Now()
	var done, sealed int64
	tell := func() string {
		pct := int64(100)
		if total > 0 {
			pct = done * 100 / total
		}
		return fmt.Sprintf("%s of %s (%d%%)", mbText(done), mbText(total), pct)
	}
	progress(tell(), done)
	for i, id := range todo {
		var r fetched
		select {
		case r = <-results[i]:
		case <-ctx.Done():
			save()
			return st, ctx.Err()
		}
		<-sem
		if r.err != nil {
			save()
			return st, fmt.Errorf("pack %d: %w", id, r.err)
		}
		p := byID[id]
		for j, b := range p.Blocks {
			off := int(posOf(p, j)) * vpsdisk.BlockSize
			if off < 0 || off+vpsdisk.BlockSize > len(r.plain) {
				save()
				return st, fmt.Errorf("pack %d is shorter than its blocks", id)
			}
			if _, err := f.WriteAt(r.plain[off:off+vpsdisk.BlockSize], b*vpsdisk.BlockSize); err != nil {
				save()
				return st, err
			}
		}
		st.Done = i + 1
		done += int64(len(p.Blocks)) * vpsdisk.BlockSize
		sealed += int64(r.sealed)
		if time.Since(lastSave) >= restoreSaveEvery {
			if err := save(); err != nil {
				return st, err
			}
			lastSave = time.Now()
			progress(tell(), done)
		}
		if time.Since(lastLog) >= restoreLogEvery {
			lastLog = time.Now()
			took := time.Since(start).Seconds()
			left := ""
			if done > 0 && total > done {
				secs := float64(total-done) / (float64(done) / took)
				left = fmt.Sprintf(", about %s left", time.Duration(secs*float64(time.Second)).Round(time.Second))
			}
			log.Printf("vps %s: restoring copy %d: %s, %.1f MB/s%s", s.Name, mp.Seq, tell(), float64(sealed)/took/(1<<20), left)
		}
	}
	if err := save(); err != nil {
		return st, err
	}
	progress(tell(), done)
	return st, nil
}

// mbText is a size in MB, to a tenth below 10 MB.
func mbText(b int64) string {
	if b < 10<<20 {
		return fmt.Sprintf("%.1f MB", float64(b)/(1<<20))
	}
	return fmt.Sprintf("%d MB", b>>20)
}
