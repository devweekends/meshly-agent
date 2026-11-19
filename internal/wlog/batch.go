package wlog

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sort"
)

// BlockSize is the unit batches coalesce in: the disk's logical block (the
// NBD device is set up with it, so every request is aligned to it).
const BlockSize = 4096

// Batch is records From..To made into what they leave behind: zero ranges
// and, for every block a write touched last, its newest bytes. The hub
// applies a batch as one step, all or nothing, so writes in it may be
// merged freely: no state between its first and last record is ever seen.
// Applying it means zeroing the Zero ranges, then writing the Data runs.
type Batch struct {
	From, To uint64
	Zero     []Range // trimmed or zeroed, and not written again later
	Data     []Run   // newest bytes, in offset order, no overlaps
}

type Range struct{ Off, N int64 }

type Run struct {
	Off  int64
	Data []byte
}

// Bytes is the data the batch carries.
func (b Batch) Bytes() int64 {
	var n int64
	for _, r := range b.Data {
		n += int64(len(r.Data))
	}
	return n
}

// ErrUnaligned: a record isn't on block boundaries, so it can't be merged.
var ErrUnaligned = errors.New("wlog: a record isn't block aligned")

// Coalesce turns records (consecutive seqs, in order) into a batch.
func Coalesce(recs []Record) (Batch, error) {
	if len(recs) == 0 {
		return Batch{}, errors.New("wlog: an empty batch")
	}
	b := Batch{From: recs[0].Seq, To: recs[len(recs)-1].Seq}
	blocks := map[int64][]byte{} // block number -> its newest bytes
	var zeros []Range
	for i, r := range recs {
		if r.Seq != b.From+uint64(i) {
			return Batch{}, fmt.Errorf("wlog: records not consecutive at %d", r.Seq)
		}
		if r.Off%BlockSize != 0 || r.N%BlockSize != 0 {
			return Batch{}, fmt.Errorf("%w: %d at %d+%d", ErrUnaligned, r.Seq, r.Off, r.N)
		}
		first, count := r.Off/BlockSize, r.N/BlockSize
		switch r.Kind {
		case KindWrite:
			for j := int64(0); j < count; j++ {
				blocks[first+j] = r.Data[j*BlockSize : (j+1)*BlockSize]
			}
		case KindTrim, KindZeroes:
			zeros = append(zeros, Range{r.Off, r.N})
			if count <= int64(len(blocks)) {
				for j := int64(0); j < count; j++ {
					delete(blocks, first+j)
				}
			} else {
				for k := range blocks {
					if k >= first && k < first+count {
						delete(blocks, k)
					}
				}
			}
		default:
			return Batch{}, fmt.Errorf("wlog: record %d of kind %d", r.Seq, r.Kind)
		}
	}
	b.Zero = mergeRanges(zeros)
	keys := make([]int64, 0, len(blocks))
	for k := range blocks {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	for _, k := range keys {
		off := k * BlockSize
		if n := len(b.Data); n > 0 && b.Data[n-1].Off+int64(len(b.Data[n-1].Data)) == off {
			b.Data[n-1].Data = append(b.Data[n-1].Data, blocks[k]...)
			continue
		}
		b.Data = append(b.Data, Run{Off: off, Data: append([]byte(nil), blocks[k]...)})
	}
	return b, nil
}

func mergeRanges(rs []Range) []Range {
	if len(rs) == 0 {
		return nil
	}
	sort.Slice(rs, func(i, j int) bool { return rs[i].Off < rs[j].Off })
	out := []Range{rs[0]}
	for _, r := range rs[1:] {
		last := &out[len(out)-1]
		if r.Off <= last.Off+last.N {
			if end := r.Off + r.N; end > last.Off+last.N {
				last.N = end - last.Off
			}
			continue
		}
		out = append(out, r)
	}
	return out
}

// Apply writes the batch to w: zero ranges, then data.
func (b Batch) Apply(w Zeroer) error {
	for _, z := range b.Zero {
		if err := w.Zero(z.Off, z.N); err != nil {
			return err
		}
	}
	for _, r := range b.Data {
		if _, err := w.WriteAt(r.Data, r.Off); err != nil {
			return err
		}
	}
	return nil
}

// Zeroer is what a batch is applied to.
type Zeroer interface {
	io.WriterAt
	Zero(off, n int64) error
}

var batchMagic = [4]byte{'M', 'W', 'B', '1'}

// Encode lays the batch out for sealing:
//
//	"MWB1" | from u64 | to u64 | zeros u32 | runs u32 | (off u64, n u64)… | (off u64, len u32, data)…
func (b Batch) Encode() []byte {
	n := 4 + 8 + 8 + 4 + 4 + len(b.Zero)*16
	for _, r := range b.Data {
		n += 12 + len(r.Data)
	}
	out := make([]byte, 0, n)
	out = append(out, batchMagic[:]...)
	out = binary.LittleEndian.AppendUint64(out, b.From)
	out = binary.LittleEndian.AppendUint64(out, b.To)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(b.Zero)))
	out = binary.LittleEndian.AppendUint32(out, uint32(len(b.Data)))
	for _, z := range b.Zero {
		out = binary.LittleEndian.AppendUint64(out, uint64(z.Off))
		out = binary.LittleEndian.AppendUint64(out, uint64(z.N))
	}
	for _, r := range b.Data {
		out = binary.LittleEndian.AppendUint64(out, uint64(r.Off))
		out = binary.LittleEndian.AppendUint32(out, uint32(len(r.Data)))
		out = append(out, r.Data...)
	}
	return out
}

// DecodeBatch reads an encoded batch, checking that it is well formed and
// fits a disk of size bytes.
func DecodeBatch(p []byte, size int64) (Batch, error) {
	bad := func(what string) (Batch, error) { return Batch{}, fmt.Errorf("wlog: bad batch: %s", what) }
	if len(p) < 28 || [4]byte(p[:4]) != batchMagic {
		return bad("header")
	}
	b := Batch{From: binary.LittleEndian.Uint64(p[4:]), To: binary.LittleEndian.Uint64(p[12:])}
	nz, nr := binary.LittleEndian.Uint32(p[20:]), binary.LittleEndian.Uint32(p[24:])
	if b.To < b.From {
		return bad("seqs")
	}
	p = p[28:]
	if uint64(len(p)) < uint64(nz)*16 {
		return bad("zero ranges")
	}
	for i := uint32(0); i < nz; i++ {
		z := Range{int64(binary.LittleEndian.Uint64(p)), int64(binary.LittleEndian.Uint64(p[8:]))}
		p = p[16:]
		if z.Off < 0 || z.N <= 0 || z.Off+z.N > size || z.Off+z.N < z.Off {
			return bad("zero range out of the disk")
		}
		b.Zero = append(b.Zero, z)
	}
	prevEnd := int64(-1)
	for i := uint32(0); i < nr; i++ {
		if len(p) < 12 {
			return bad("run header")
		}
		off := int64(binary.LittleEndian.Uint64(p))
		n := int64(binary.LittleEndian.Uint32(p[8:]))
		p = p[12:]
		if int64(len(p)) < n || off < 0 || n <= 0 || off+n > size || off < prevEnd {
			return bad("run out of the disk or overlapping")
		}
		b.Data = append(b.Data, Run{Off: off, Data: p[:n:n]})
		p = p[n:]
		prevEnd = off + n
	}
	if len(p) != 0 {
		return bad("trailing bytes")
	}
	return b, nil
}
