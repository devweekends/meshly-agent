package wlog

import (
	"bytes"
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
)

// memDisk is a disk in memory that batches can be applied to.
type memDisk []byte

func (d memDisk) WriteAt(p []byte, off int64) (int, error) { return copy(d[off:], p), nil }
func (d memDisk) Zero(off, n int64) error                  { clear(d[off : off+n]); return nil }

const testDisk = 512 << 10 // 128 blocks: writes overlap often

// randomOps applies n random writes, trims and zeroings to model and the
// log, flushing now and then: onFlush gets the newest seq a flush covered.
func randomOps(t *testing.T, r *rand.Rand, l *Log, model []byte, n int, onFlush func(uint64)) {
	t.Helper()
	blocks := int64(len(model) / BlockSize)
	for i := 0; i < n; i++ {
		first := r.Int64N(blocks)
		count := 1 + r.Int64N(min(16, blocks-first))
		off, size := first*BlockSize, count*BlockSize
		switch k := r.IntN(10); {
		case k < 7:
			data := make([]byte, size)
			for j := range data {
				data[j] = byte(r.Uint32())
			}
			copy(model[off:], data)
			if _, err := l.Append(KindWrite, off, size, data); err != nil {
				t.Fatal(err)
			}
		case k < 9:
			clear(model[off : off+size])
			if _, err := l.Append(KindTrim, off, size, nil); err != nil {
				t.Fatal(err)
			}
		default:
			clear(model[off : off+size])
			if _, err := l.Append(KindZeroes, off, size, nil); err != nil {
				t.Fatal(err)
			}
		}
		if r.IntN(8) == 0 {
			l.MarkFlushed(l.Next())
			onFlush(l.Next() - 1)
		}
	}
}

// The core promise: batches cut at flush points (some skipped, so a batch
// spans several flushes), merged, encoded, decoded and applied in order to
// the starting disk give exactly the disk as it was at each cut.
func TestBatchesReplayToTheSameDisk(t *testing.T) {
	for seed := uint64(1); seed <= 30; seed++ {
		r := rand.New(rand.NewPCG(seed, 99))
		l, err := Open(t.TempDir(), 0)
		if err != nil {
			t.Fatal(err)
		}
		model := make([]byte, testDisk)
		snaps := map[uint64][]byte{} // the disk at each flush point
		var flushes []uint64
		onFlush := func(seq uint64) {
			snaps[seq] = append([]byte(nil), model...)
			flushes = append(flushes, seq)
		}
		randomOps(t, r, l, model, 400, onFlush)
		l.MarkFlushed(l.Next()) // a last flush covers everything
		onFlush(l.Next() - 1)
		replica := make(memDisk, testDisk)
		from := uint64(1)
		for i, cut := range flushes {
			if cut < from || (i < len(flushes)-1 && r.IntN(3) == 0) {
				continue // skipped: the next batch covers it too
			}
			recs, err := l.Read(from, 1<<40)
			if err != nil {
				t.Fatal(err)
			}
			var upTo []Record
			for _, rec := range recs {
				if rec.Seq <= cut {
					upTo = append(upTo, rec)
				}
			}
			if len(upTo) == 0 {
				continue
			}
			b, err := Coalesce(upTo)
			if err != nil {
				t.Fatal(err)
			}
			dec, err := DecodeBatch(b.Encode(), testDisk)
			if err != nil {
				t.Fatalf("seed %d: decode: %v", seed, err)
			}
			if err := dec.Apply(replica); err != nil {
				t.Fatal(err)
			}
			from = cut + 1
			if !bytes.Equal(replica, snaps[cut]) {
				t.Fatalf("seed %d: the replica differs from the disk at flush %d", seed, cut)
			}
		}
		if !bytes.Equal(replica, model) {
			t.Fatalf("seed %d: the replica differs from the final disk", seed)
		}
		l.Close()
	}
}

// Merging keeps the newest bytes of each block and drops what a later trim
// erased, but keeps a write that came after the trim.
func TestCoalesceOrder(t *testing.T) {
	blk := func(c byte) []byte { return bytes.Repeat([]byte{c}, BlockSize) }
	recs := []Record{
		{Seq: 1, Kind: KindWrite, Off: 0, N: 2 * BlockSize, Data: append(blk('a'), blk('b')...)},
		{Seq: 2, Kind: KindWrite, Off: 0, N: BlockSize, Data: blk('c')},
		{Seq: 3, Kind: KindTrim, Off: BlockSize, N: 2 * BlockSize},
		{Seq: 4, Kind: KindWrite, Off: 2 * BlockSize, N: BlockSize, Data: blk('d')},
	}
	b, err := Coalesce(recs)
	if err != nil {
		t.Fatal(err)
	}
	if b.Bytes() != 2*BlockSize {
		t.Fatalf("batch carries %d bytes, want 2 blocks (c and d)", b.Bytes())
	}
	disk := make(memDisk, 4*BlockSize)
	copy(disk, bytes.Repeat([]byte{'x'}, len(disk)))
	b.Apply(disk)
	want := append(append(append(blk('c'), make([]byte, BlockSize)...), blk('d')...), blk('x')...)
	if !bytes.Equal(disk, want) {
		t.Fatal("applying the batch gave the wrong disk")
	}
	if _, err := Coalesce([]Record{{Seq: 1, Kind: KindWrite, Off: 512, N: 512, Data: make([]byte, 512)}}); !errors.Is(err, ErrUnaligned) {
		t.Fatalf("an unaligned record: %v", err)
	}
}

// Only what a flush covered can be read for shipping.
func TestReadStopsAtTheFlush(t *testing.T) {
	l, _ := Open(t.TempDir(), 0)
	defer l.Close()
	for i := 0; i < 3; i++ {
		l.Append(KindWrite, int64(i)*BlockSize, BlockSize, make([]byte, BlockSize))
	}
	if recs, _ := l.Read(1, 1<<20); len(recs) != 0 {
		t.Fatalf("read %d records before any flush", len(recs))
	}
	l.MarkFlushed(l.Next()) // covers 1..3
	l.Append(KindWrite, 0, BlockSize, make([]byte, BlockSize))
	recs, _ := l.Read(1, 1<<20)
	if len(recs) != 3 || recs[2].Seq != 3 {
		t.Fatalf("read %d records, want 1..3", len(recs))
	}
	if recs, _ := l.Read(2, BlockSize); len(recs) != 1 || recs[0].Seq != 2 {
		t.Fatalf("a read capped at one block: %d records", len(recs))
	}
	if err := l.Ack(4); err == nil {
		t.Fatal("an ack past the flushed point was taken")
	}
}

// Reopening finds every record; a torn tail is cut; damage in the middle
// is reported, not skipped.
func TestReopenTornAndCorrupt(t *testing.T) {
	dir := t.TempDir()
	l, _ := Open(dir, 0)
	for i := 0; i < 10; i++ {
		l.Append(KindWrite, int64(i)*BlockSize, BlockSize, bytes.Repeat([]byte{byte(i)}, BlockSize))
	}
	l.Close()
	seg := filepath.Join(dir, "00000000000000000001.wlog")
	fi, _ := os.Stat(seg)

	l, err := Open(dir, 0)
	if err != nil || l.Next() != 11 {
		t.Fatalf("reopen: next %d, %v", l.Next(), err)
	}
	l.Close()

	// A torn tail: the last record half written.
	os.Truncate(seg, fi.Size()-100)
	l, err = Open(dir, 0)
	if err != nil || l.Next() != 10 {
		t.Fatalf("after a torn tail: next %d, %v (want 10: record 10 cut)", l.Next(), err)
	}
	// It goes on writing after the cut.
	if seq, _ := l.Append(KindWrite, 0, BlockSize, make([]byte, BlockSize)); seq != 10 {
		t.Fatalf("the next record after a cut got seq %d", seq)
	}
	l.MarkFlushed(l.Next())
	if recs, err := l.Read(1, 1<<30); err != nil || len(recs) != 10 {
		t.Fatalf("read after the cut: %d records, %v", len(recs), err)
	}
	l.Close()

	// Damage inside a whole record, with good records after it: not a torn
	// tail. Cutting there would silently drop writes the image has.
	f, _ := os.OpenFile(seg, os.O_RDWR, 0)
	f.WriteAt([]byte{0xff, 0xff}, 3*(headerSize+BlockSize)+100)
	f.Close()
	if _, err := Open(dir, 0); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("a damaged record in the middle: %v, want ErrCorrupt", err)
	}
	if fi2, _ := os.Stat(seg); fi2.Size() < 9*(headerSize+BlockSize) {
		t.Fatal("the damaged log was cut")
	}
}

// Segments roll over, and an ack removes the ones the hub has fully.
func TestSegmentsAndAck(t *testing.T) {
	dir := t.TempDir()
	l, _ := Open(dir, 0)
	defer l.Close()
	big := make([]byte, 1<<20)
	for i := 0; i < 150; i++ { // 150 MiB: three segments
		l.Append(KindWrite, 0, int64(len(big)), big)
	}
	segs, _ := filepath.Glob(filepath.Join(dir, "*.wlog"))
	if len(segs) != 3 {
		t.Fatalf("%d segments, want 3", len(segs))
	}
	l.MarkFlushed(l.Next())
	if err := l.Ack(100); err != nil {
		t.Fatal(err)
	}
	segs, _ = filepath.Glob(filepath.Join(dir, "*.wlog"))
	if len(segs) != 2 {
		t.Fatalf("after acking 100: %d segments, want 2", len(segs))
	}
	if st := l.State(); st.Acked != 100 || st.Bytes > 100<<20 {
		t.Fatalf("state after ack: %+v", st)
	}
	// Reopened, it starts after the removed segment.
	l.Close()
	l2, err := Open(dir, 0)
	if err != nil || l2.State().Acked != 64 || l2.Next() != 151 { // the first segment held 1..64
		t.Fatalf("reopen after ack: %+v %v", l2.State(), err)
	}
	l2.Close()
}

func TestReset(t *testing.T) {
	dir := t.TempDir()
	l, _ := Open(dir, 0)
	l.Append(KindWrite, 0, BlockSize, make([]byte, BlockSize))
	if err := l.Reset(500); err != nil {
		t.Fatal(err)
	}
	if seq, _ := l.Append(KindWrite, 0, BlockSize, make([]byte, BlockSize)); seq != 501 {
		t.Fatalf("after reset the next seq is %d, want 501", seq)
	}
	l.Close()
	l2, _ := Open(dir, 0)
	if l2.Next() != 502 {
		t.Fatalf("reopened after reset: next %d", l2.Next())
	}
	l2.Close()
}

// A sealed batch opens only with its key and in its place.
func TestSeal(t *testing.T) {
	key := bytes.Repeat([]byte{7}, 32)
	plain := bytes.Repeat([]byte("batch "), 1000)
	sealed, err := SealBatch(key, AAD("v-1", 11, 20), plain)
	if err != nil {
		t.Fatal(err)
	}
	if len(sealed) > len(plain)/4 {
		t.Fatalf("not compressed: %d bytes from %d", len(sealed), len(plain))
	}
	got, err := OpenBatch(key, AAD("v-1", 11, 20), sealed, 1<<20)
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("open: %v", err)
	}
	for name, try := range map[string]func() error{
		"another place": func() error { _, err := OpenBatch(key, AAD("v-1", 21, 30), sealed, 1<<20); return err },
		"another VPS":   func() error { _, err := OpenBatch(key, AAD("v-2", 11, 20), sealed, 1<<20); return err },
		"another key": func() error {
			_, err := OpenBatch(bytes.Repeat([]byte{8}, 32), AAD("v-1", 11, 20), sealed, 1<<20)
			return err
		},
		"too large": func() error { _, err := OpenBatch(key, AAD("v-1", 11, 20), sealed, 100); return err },
		"changed a byte": func() error {
			s := append([]byte(nil), sealed...)
			s[len(s)-1] ^= 1
			_, err := OpenBatch(key, AAD("v-1", 11, 20), s, 1<<20)
			return err
		},
	} {
		if try() == nil {
			t.Fatalf("%s: opened", name)
		}
	}
}

// A batch that doesn't fit the disk or is malformed is refused.
func FuzzDecodeBatch(f *testing.F) {
	b, _ := Coalesce([]Record{{Seq: 1, Kind: KindWrite, Off: 0, N: BlockSize, Data: make([]byte, BlockSize)},
		{Seq: 2, Kind: KindTrim, Off: BlockSize, N: BlockSize}})
	f.Add(b.Encode())
	f.Fuzz(func(t *testing.T, p []byte) {
		dec, err := DecodeBatch(p, 1<<20)
		if err != nil {
			return
		}
		disk := make(memDisk, 1<<20)
		if err := dec.Apply(disk); err != nil {
			t.Fatal(err)
		}
	})
}
