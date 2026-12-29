package vcd1

import (
	"encoding/binary"
	"errors"
	"math"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/thesyncim/vibekit/crc32c"
)

func TestCrossDeltaParityAndSIMD(t *testing.T) {
	rng := rand.New(rand.NewPCG(17, 23))
	var sc Scratch

	cases := []struct {
		name        string
		colA        []int64
		colB        []int64
		validB      []bool
		nullPayload []byte
		maxBytes    int
	}{
		{"empty", nil, nil, nil, nil, 0},
		{"constant_offset",
			[]int64{100, 200, 300, 400, 500, 600, 700, 800, 900},
			[]int64{160, 260, 360, 460, 560, 660, 760, 860, 960},
			nil, nil, 0},
		{"correlated_with_outliers_and_nulls", func() []int64 {
			a := make([]int64, 4096)
			for i := range a {
				a[i] = 1_700_000_000 + int64(i)*3
			}
			return a
		}(), func() []int64 {
			b := make([]int64, 4096)
			for i := range b {
				d := int64(rng.IntN(3600))
				if i%400 == 0 {
					d = 86400 * 365 * 2 // outlier -> PFOR exception
				}
				b[i] = 1_700_000_000 + int64(i)*3 + d
			}
			return b
		}(), func() []bool {
			ok := make([]bool, 4096)
			for i := range ok {
				ok[i] = i%29 != 0
			}
			return ok
		}(), []byte("VRP1-opaque-null-fixture"), 0},
		{"all_nulls",
			[]int64{1, 2, 3, 4, 5, 6, 7, 8},
			[]int64{9, 9, 9, 9, 9, 9, 9, 9},
			[]bool{false, false, false, false, false, false, false, false},
			[]byte{1, 2, 3, 4}, 0},
		{"wraparound_extreme",
			[]int64{math.MinInt64, math.MaxInt64, 0, -5, 5, math.MinInt64 + 1, math.MaxInt64 - 1, 10, 20},
			[]int64{math.MinInt64 + 7, math.MinInt64 + 6, 7, 2, 12, math.MinInt64 + 8, math.MinInt64 + 5, 17, 27},
			nil, nil, 0},
		{"validB_all_true_no_payload",
			[]int64{1, 2, 3, 4, 5, 6, 7, 8, 9},
			[]int64{11, 12, 13, 14, 15, 16, 17, 18, 19},
			[]bool{true, true, true, true, true, true, true, true, true},
			[]byte("ignored-when-no-nulls"), 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := BuildInto(nil, tc.colA, tc.colB, tc.validB, tc.nullPayload, tc.maxBytes, &sc)
			if err != nil {
				t.Fatalf("build: %v", err)
			}
			var v View
			if err := OpenInto(raw, &v); err != nil {
				t.Fatalf("open: %v", err)
			}
			if v.Rows() != len(tc.colB) || v.Bytes() != len(raw) {
				t.Fatalf("header mismatch: rows=%d bytes=%d", v.Rows(), v.Bytes())
			}
			nullIDs := CollectNullIDs(nil, tc.validB)
			if len(nullIDs) > 0 {
				if !v.HasNulls() || !slices.Equal(v.NullBytes(), tc.nullPayload) {
					t.Fatalf("null payload mismatch: hasNulls=%v got=%q want=%q", v.HasNulls(), v.NullBytes(), tc.nullPayload)
				}
			} else if v.HasNulls() || len(v.NullBytes()) != 0 {
				t.Fatalf("unexpected null payload: hasNulls=%v len=%d", v.HasNulls(), len(v.NullBytes()))
			}
			got, err := v.DecodeInto(nil, tc.colA, &sc)
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			for i := range tc.colB {
				if len(tc.validB) > 0 && !tc.validB[i] {
					continue
				}
				if got[i] != tc.colB[i] {
					t.Fatalf("row %d: got %d want %d", i, got[i], tc.colB[i])
				}
			}
			for i := range v.ExceptionCount() {
				id, val := v.ExceptionAt(i)
				if got[id] != val {
					t.Fatalf("exception[%d] row %d: got %d want %d", i, id, got[id], val)
				}
			}

			if len(tc.colA) >= 8 {
				dstConstS := make([]int64, len(tc.colA))
				dstConstV := make([]int64, len(tc.colA))
				addConstScalar(dstConstS, tc.colA, 42)
				AddConst(dstConstV, tc.colA, 42)
				if !slices.Equal(dstConstS, dstConstV) {
					t.Fatalf("AddConst mismatch")
				}
				dstDeltaS := make([]int64, len(tc.colA))
				dstDeltaV := make([]int64, len(tc.colA))
				addDeltaScalar(dstDeltaS, tc.colA, got, -19)
				AddDelta(dstDeltaV, tc.colA, got, -19)
				if !slices.Equal(dstDeltaS, dstDeltaV) {
					t.Fatalf("AddDelta mismatch")
				}
			}
		})
	}
	if sc.RetainedBytes() == 0 {
		t.Fatal("expected scratch retained bytes > 0")
	}
	if (*Scratch)(nil).RetainedBytes() != 0 {
		t.Fatal("expected nil scratch retained bytes == 0")
	}
}

func TestCrossDeltaAllBitWidthsAndUnalignedLengths(t *testing.T) {
	rng := rand.New(rand.NewPCG(101, 202))
	var sc Scratch
	widths := []int{0, 1, 3, 7, 8, 12, 16, 24, 32, 48, 57, 58, 63, 64}
	lengths := []int{1, 2, 3, 4, 7, 8, 9, 15, 16, 31, 32, 67}
	for _, bw := range widths {
		for _, n := range lengths {
			colA := make([]int64, n)
			colB := make([]int64, n)
			var mask uint64
			if bw == 64 {
				mask = ^uint64(0)
			} else if bw > 0 {
				mask = (uint64(1) << bw) - 1
			}
			for i := range n {
				colA[i] = int64(i) * 100
				d := rng.Uint64() & mask
				if i == 0 && bw > 0 {
					d = 0
				}
				if i == n-1 && bw > 0 {
					d = mask
				}
				colB[i] = colA[i] + int64(d)
			}
			raw, err := BuildInto(nil, colA, colB, nil, nil, n*16+128, &sc)
			if err != nil {
				if !errors.Is(err, ErrNoBenefit) {
					t.Fatalf("bw=%d n=%d build: %v", bw, n, err)
				}
				// Verify exact pack/unpack/open/decode round-trip directly when
				// frame overhead exceeds the 8 B/row compression gate.
				deltas := make([]uint64, n)
				minD := colB[0] - colA[0]
				for i := range n {
					if d := colB[i] - colA[i]; d < minD {
						minD = d
					}
				}
				for i := range n {
					deltas[i] = uint64(colB[i]-colA[i]) - uint64(minD)
				}
				packed := make([]byte, packedBytes(n, uint8(bw)))
				if bw > 0 {
					packU64LE(packed, deltas, uint8(bw))
				}
				raw = finalize(nil, uint32(n), uint8(bw), 0, minD, packed, nil, nil)
			}
			var v View
			if err := OpenInto(raw, &v); err != nil {
				t.Fatalf("bw=%d n=%d open: %v", bw, n, err)
			}
			got, err := v.DecodeInto(nil, colA, &sc)
			if err != nil {
				t.Fatalf("bw=%d n=%d decode: %v", bw, n, err)
			}
			if !slices.Equal(got, colB) {
				t.Fatalf("bw=%d n=%d mismatch", bw, n)
			}
		}
	}
}

func TestCrossDeltaSIMDParityLengths(t *testing.T) {
	rng := rand.New(rand.NewPCG(55, 66))
	for n := 0; n <= 129; n++ {
		colA := make([]int64, n)
		delta := make([]int64, n)
		for i := range n {
			colA[i] = int64(rng.Uint64())
			delta[i] = int64(rng.Uint64())
		}
		off := int64(rng.Uint64())
		minD := int64(rng.Uint64())

		sConst := make([]int64, n)
		vConst := make([]int64, n)
		addConstScalar(sConst, colA, off)
		AddConst(vConst, colA, off)
		if !slices.Equal(sConst, vConst) {
			t.Fatalf("n=%d AddConst mismatch", n)
		}

		sDelta := make([]int64, n)
		vDelta := make([]int64, n)
		addDeltaScalar(sDelta, colA, delta, minD)
		AddDelta(vDelta, colA, delta, minD)
		if !slices.Equal(sDelta, vDelta) {
			t.Fatalf("n=%d AddDelta mismatch", n)
		}
	}
}

func TestCrossDeltaErrorsAndCorruption(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 8))
	var sc Scratch

	// Length mismatches.
	if _, err := BuildInto(nil, []int64{1}, []int64{1, 2}, nil, nil, 0, &sc); !errors.Is(err, ErrLengthMismatch) {
		t.Fatalf("expected ErrLengthMismatch, got %v", err)
	}
	if _, err := BuildInto(nil, []int64{1, 2}, []int64{1, 2}, []bool{true}, nil, 0, &sc); !errors.Is(err, ErrLengthMismatch) {
		t.Fatalf("expected ErrLengthMismatch for validB, got %v", err)
	}
	// Missing nullPayload when validB has false.
	if _, err := BuildInto(nil, []int64{1, 2}, []int64{1, 2}, []bool{true, false}, nil, 0, &sc); !errors.Is(err, ErrNullPayloadRequired) {
		t.Fatalf("expected ErrNullPayloadRequired, got %v", err)
	}
	// Uncorrelated random 64-bit values -> ErrNoBenefit.
	randA := make([]int64, 512)
	randB := make([]int64, 512)
	for i := range randA {
		randA[i] = int64(rng.Uint64())
		randB[i] = int64(rng.Uint64())
	}
	if _, err := BuildInto(nil, randA, randB, nil, nil, 0, &sc); !errors.Is(err, ErrNoBenefit) {
		t.Fatalf("expected ErrNoBenefit, got %v", err)
	}

	// Build a valid frame with nulls and corrupt every header/trailer invariant.
	a := []int64{10, 20, 30, 40, 50, 60, 70, 80, 90}
	b := []int64{15, 25, 35, 45, 55, 65, 75, 85, 95}
	valid := []bool{true, false, true, true, true, true, true, true, true}
	raw, err := BuildInto(nil, a, b, valid, []byte("nulls"), 0, &sc)
	if err != nil {
		t.Fatal(err)
	}

	var tmp View
	if err := OpenInto(raw, nil); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("nil dst: %v", err)
	}
	for _, cut := range []int{0, 4, HeaderLen, len(raw) - 1} {
		if err := OpenInto(raw[:cut], &tmp); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("trunc %d: %v", cut, err)
		}
	}
	reCRC := func(mutate func([]byte)) []byte {
		out := append([]byte(nil), raw...)
		mutate(out)
		end := len(out) - TrailerLen
		binary.LittleEndian.PutUint32(out[end:], crc32c.Checksum(out[:end]))
		return out
	}

	// Mutate CRC trailer.
	bad := append([]byte(nil), raw...)
	bad[len(bad)-1] ^= 1
	if err := OpenInto(bad, &tmp); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("bad crc: %v", err)
	}
	for _, tc := range []struct {
		name   string
		mutate func([]byte)
	}{
		{"bad_magic", func(b []byte) { b[0] = 'X' }},
		{"bad_version", func(b []byte) { b[4] = Version + 1 }},
		{"bad_bitwidth", func(b []byte) { b[5] = 65 }},
		{"bad_flags", func(b []byte) { b[6] |= 1 << 7 }},
		{"bad_reserved", func(b []byte) { b[7] = 1 }},
		{"bad_packedLen", func(b []byte) { binary.LittleEndian.PutUint32(b[28:32], 999) }},
	} {
		if err := OpenInto(reCRC(tc.mutate), &tmp); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("%s: got %v, want ErrCorrupt", tc.name, err)
		}
	}

	// DecodeInto length mismatch.
	if err := OpenInto(raw, &tmp); err != nil {
		t.Fatal(err)
	}
	if _, err := tmp.DecodeInto(nil, a[:3], &sc); !errors.Is(err, ErrLengthMismatch) {
		t.Fatalf("decode len mismatch: %v", err)
	}

	// FlagHasNullB with nullLen == 0 rejected fail-closed.
	noNullRaw := finalize(nil, 2, 0, FlagHasNullB, 0, nil, nil, nil)
	if err := OpenInto(noNullRaw, &tmp); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("flagHasNullB with empty payload: %v", err)
	}
	// !FlagHasNullB with nullLen > 0 rejected fail-closed.
	extraNullRaw := finalize(nil, 2, 0, 0, 0, nil, nil, []byte{1, 2})
	if err := OpenInto(extraNullRaw, &tmp); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("null payload without flag: %v", err)
	}
	// Unsorted / duplicate exception rowIDs rejected fail-closed.
	badExc := make([]byte, 2*excEntryLen)
	binary.LittleEndian.PutUint32(badExc[0:4], 1)
	binary.LittleEndian.PutUint32(badExc[12:16], 1)
	dupExcRaw := finalize(nil, 4, 0, 0, 0, nil, badExc, nil)
	if err := OpenInto(dupExcRaw, &tmp); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("duplicate exc rowID: %v", err)
	}
	// Out-of-bounds exception rowID rejected fail-closed.
	oobExc := make([]byte, excEntryLen)
	binary.LittleEndian.PutUint32(oobExc[0:4], 4)
	oobExcRaw := finalize(nil, 4, 0, 0, 0, nil, oobExc, nil)
	if err := OpenInto(oobExcRaw, &tmp); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("oob exc rowID: %v", err)
	}
}

func TestCrossDeltaZeroAllocs(t *testing.T) {
	rng := rand.New(rand.NewPCG(9, 12))
	const rows = 4096
	colA := make([]int64, rows)
	colB := make([]int64, rows)
	for i := range rows {
		colA[i] = 1_700_000_000 + int64(i)
		colB[i] = colA[i] + int64(rng.IntN(1024))
		if i%500 == 0 {
			colB[i] += 86400 * 30
		}
	}
	var sc Scratch
	raw := make([]byte, 0, rows*8)
	raw, err := BuildInto(raw[:0], colA, colB, nil, nil, 0, &sc)
	if err != nil {
		t.Fatal(err)
	}
	var dv View
	if err := OpenInto(raw, &dv); err != nil {
		t.Fatal(err)
	}
	dst := make([]int64, rows)
	dst, _ = dv.DecodeInto(dst[:0], colA, &sc)

	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{"BuildInto", func() { raw, _ = BuildInto(raw[:0], colA, colB, nil, nil, 0, &sc) }},
		{"OpenInto", func() { _ = OpenInto(raw, &dv) }},
		{"DecodeInto", func() { dst, _ = dv.DecodeInto(dst[:0], colA, &sc) }},
	} {
		if a := testing.AllocsPerRun(50, tc.fn); a != 0 {
			t.Fatalf("%s: got %.2f allocs/run, want 0", tc.name, a)
		}
	}
}

func FuzzVCD1(f *testing.F) {
	f.Add([]byte("VCD1"))
	f.Add([]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10})
	f.Add([]byte{0, 255, 128, 127, 0, 0, 1, 2})
	f.Fuzz(func(t *testing.T, data []byte) {
		var tmp View
		_ = OpenInto(data, &tmp)

		n := min(len(data), 64)
		if n < 2 {
			return
		}
		colA := make([]int64, n)
		colB := make([]int64, n)
		for i := range n {
			colA[i] = int64(i) * 100
			colB[i] = colA[i] + int64(int8(data[i]))
		}
		var sc Scratch
		raw, err := BuildInto(nil, colA, colB, nil, nil, n*16+128, &sc)
		if err != nil {
			if errors.Is(err, ErrNoBenefit) {
				return
			}
			t.Fatalf("build: %v", err)
		}
		var dv View
		if err := OpenInto(raw, &dv); err != nil {
			t.Fatalf("open: %v", err)
		}
		got, err := dv.DecodeInto(nil, colA, &sc)
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		if !slices.Equal(got, colB) {
			t.Fatalf("mismatch: got %v want %v", got, colB)
		}
	})
}

func BenchmarkVCD1(b *testing.B) {
	const rows = 32768
	rng := rand.New(rand.NewPCG(77, 88))
	colA := make([]int64, rows)
	colB := make([]int64, rows)
	for i := range rows {
		colA[i] = 1_700_000_000 + int64(i)*2
		d := int64(rng.IntN(1024))
		if i%500 == 0 {
			d = 86400 * 30
		}
		colB[i] = colA[i] + d
	}
	var sc Scratch
	raw, err := BuildInto(nil, colA, colB, nil, nil, 0, &sc)
	if err != nil {
		b.Fatal(err)
	}
	var dv View
	if err := OpenInto(raw, &dv); err != nil {
		b.Fatal(err)
	}
	dst := make([]int64, rows)
	b.Run("Decode_32k", func(b *testing.B) {
		b.SetBytes(rows * 8)
		b.ReportAllocs()
		for b.Loop() {
			dst, _ = dv.DecodeInto(dst[:0], colA, &sc)
		}
	})
	b.Run("AddDelta_32k", func(b *testing.B) {
		tmp := make([]int64, rows)
		b.SetBytes(rows * 8)
		b.ReportAllocs()
		for b.Loop() {
			AddDelta(dst, colA, tmp, dv.MinDelta())
		}
	})
}
