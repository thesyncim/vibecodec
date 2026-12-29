package bp128

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
)

func TestPackUnpackAllBitWidths(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 13))
	for bw := uint8(0); bw <= 32; bw++ {
		var mask uint64
		if bw == 32 {
			mask = ^uint64(0) >> 32
		} else if bw > 0 {
			mask = (uint64(1) << bw) - 1
		}
		for _, n := range []int{0, 1, 2, 7, 8, 15, 16, 17, 63, 128} {
			vals := make([]uint32, n)
			for i := range n {
				vals[i] = uint32(uint64(rng.Uint32()) & mask)
			}
			packed := make([]byte, PackedBytes(n, bw))
			written := Pack(packed, vals, bw)
			if written != len(packed) {
				t.Fatalf("bw=%d n=%d written=%d want=%d", bw, n, written, len(packed))
			}
			if !ValidatePadding(packed, n, bw) {
				t.Fatalf("bw=%d n=%d ValidatePadding failed", bw, n)
			}
			got := make([]uint32, n)
			UnpackSlice(packed, got, 0, n, bw)
			if !slices.Equal(got, vals) {
				t.Fatalf("bw=%d n=%d full mismatch", bw, n)
			}
			// Check sub-slices across unaligned starts.
			if n >= 8 {
				for _, start := range []int{1, 3, 5, 7, n - 5} {
					cnt := min(5, n-start)
					sub := make([]uint32, cnt)
					UnpackSlice(packed, sub, start, cnt, bw)
					if !slices.Equal(sub, vals[start:start+cnt]) {
						t.Fatalf("bw=%d n=%d start=%d cnt=%d sub mismatch", bw, n, start, cnt)
					}
				}
			}
			// Check non-zero padding rejection.
			if n > 0 && bw > 0 && (n*int(bw))&7 != 0 {
				bad := slices.Clone(packed)
				bad[len(bad)-1] |= 0x80
				if ValidatePadding(bad, n, bw) {
					t.Fatalf("bw=%d n=%d failed to reject non-zero padding bit", bw, n)
				}
			}
		}
	}
}

func TestUnpackDeltaChunkAndZeroAlloc(t *testing.T) {
	deltas := []uint32{5, 12, 1, 9, 3, 7, 15, 2}
	bw := BitWidth(15)
	buf := make([]byte, PackedBytes(len(deltas), bw))
	Pack(buf, deltas, bw)
	var chunk [4]uint32
	UnpackDeltaChunk(buf, chunk[:], 0, 4, bw)
	if chunk != [4]uint32{0, 5, 12, 1} {
		t.Fatalf("chunk0 = %v", chunk)
	}
	UnpackDeltaChunk(buf, chunk[:], 4, 4, bw)
	if chunk != [4]uint32{9, 3, 7, 15} {
		t.Fatalf("chunk1 = %v", chunk)
	}

	vals := make([]uint32, 128)
	for i := range vals {
		vals[i] = uint32(i)
	}
	p8 := make([]byte, PackedBytes(len(vals), 8))
	Pack(p8, vals, 8)
	out := make([]uint32, 128)
	allocs := testing.AllocsPerRun(500, func() {
		UnpackSlice(p8, out, 0, len(out), 8)
	})
	if allocs != 0 {
		t.Fatalf("UnpackSlice allocs = %.2f, want 0", allocs)
	}
}

func ExamplePack() {
	vals := []uint32{1, 3, 7, 15, 2, 4, 6, 8}
	bw := BitWidth(15)
	buf := make([]byte, PackedBytes(len(vals), bw))
	Pack(buf, vals, bw)
	out := make([]uint32, len(vals))
	UnpackSlice(buf, out, 0, len(vals), bw)
	fmt.Printf("bw=%d bytes=%d out=%v\n", bw, len(buf), out)
	// Output:
	// bw=4 bytes=4 out=[1 3 7 15 2 4 6 8]
}

func FuzzUnpackRoundTrip(f *testing.F) {
	f.Add(uint8(5), []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10})
	f.Fuzz(func(t *testing.T, bw uint8, raw []byte) {
		bw %= 33
		n := min(len(raw), 128)
		vals := make([]uint32, n)
		var mask uint64
		if bw == 32 {
			mask = ^uint64(0) >> 32
		} else if bw > 0 {
			mask = (uint64(1) << bw) - 1
		}
		for i := range n {
			vals[i] = uint32(uint64(raw[i]) & mask)
		}
		buf := make([]byte, PackedBytes(n, bw))
		Pack(buf, vals, bw)
		if !ValidatePadding(buf, n, bw) {
			t.Fatalf("ValidatePadding failed for bw=%d n=%d", bw, n)
		}
		out := make([]uint32, n)
		UnpackSlice(buf, out, 0, n, bw)
		if !slices.Equal(out, vals) {
			t.Fatalf("round-trip mismatch for bw=%d n=%d", bw, n)
		}
	})
}

func BenchmarkUnpack8_128(b *testing.B) {
	vals := make([]uint32, 128)
	for i := range vals {
		vals[i] = uint32(i)
	}
	src := make([]byte, PackedBytes(len(vals), 8))
	Pack(src, vals, 8)
	dst := make([]uint32, len(vals))
	b.SetBytes(int64(len(dst) * 4))
	b.ReportAllocs()
	for range b.N {
		UnpackSlice(src, dst, 0, len(dst), 8)
	}
}

func BenchmarkUnpack16_128(b *testing.B) {
	vals := make([]uint32, 128)
	for i := range vals {
		vals[i] = uint32(i * 13)
	}
	src := make([]byte, PackedBytes(len(vals), 16))
	Pack(src, vals, 16)
	dst := make([]uint32, len(vals))
	b.SetBytes(int64(len(dst) * 4))
	b.ReportAllocs()
	for range b.N {
		UnpackSlice(src, dst, 0, len(dst), 16)
	}
}
