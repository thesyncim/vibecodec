package bwv1

import (
	"fmt"
	"math"
	"math/big"
	"testing"
)

func oracleSumI64(vals []int64, mask []uint64) (int64, uint64, bool) {
	var sum big.Int
	var cnt uint64
	for i, v := range vals {
		if mask != nil {
			wi := i >> 6
			if wi >= len(mask) || (mask[wi]>>(uint(i)&63))&1 == 0 {
				continue
			}
		}
		sum.Add(&sum, big.NewInt(v))
		cnt++
	}
	if !sum.IsInt64() {
		return 0, cnt, true
	}
	return sum.Int64(), cnt, false
}

func TestBWV1AndBitSliceSumParityAndZeroAlloc(t *testing.T) {
	cases := []struct {
		name string
		vals []int64
	}{
		{"empty", nil},
		{"single_pos", []int64{42}},
		{"single_min", []int64{math.MinInt64}},
		{"const", func() []int64 {
			v := make([]int64, 130)
			for i := range v {
				v[i] = -999
			}
			return v
		}()},
		{"63_rows", func() []int64 {
			v := make([]int64, 63)
			for i := range v {
				v[i] = int64(i*7 - 100)
			}
			return v
		}()},
		{"64_rows", func() []int64 {
			v := make([]int64, 64)
			for i := range v {
				v[i] = int64(i * 13)
			}
			return v
		}()},
		{"65_rows_neg", func() []int64 {
			v := make([]int64, 65)
			for i := range v {
				v[i] = int64(i*19 - 500)
			}
			return v
		}()},
		{"1025_rows_wide", func() []int64 {
			v := make([]int64, 1025)
			for i := range v {
				v[i] = int64(i)*1000000 - 500000000
			}
			return v
		}()},
		{"extreme_overflow", []int64{math.MaxInt64, 1, math.MinInt64, math.MinInt64}},
		{"exact_cancel", []int64{math.MaxInt64, math.MinInt64, 1}},
		{"exact_min_max", []int64{math.MinInt64, math.MaxInt64}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bwRaw, err := EncodeBWV1Int64(nil, tc.vals)
			if err != nil {
				t.Fatalf("EncodeBWV1Int64: %v", err)
			}
			bw, err := OpenBWV1View(bwRaw)
			if err != nil {
				t.Fatalf("OpenBWV1View: %v", err)
			}
			bsRaw, err := EncodeBitSliceInt64(nil, tc.vals)
			if err != nil {
				t.Fatalf("EncodeBitSliceInt64: %v", err)
			}
			bs, err := OpenBitSliceView(bsRaw)
			if err != nil {
				t.Fatalf("OpenBitSliceView: %v", err)
			}

			wantSum, _, wantOv := oracleSumI64(tc.vals, nil)
			bwSum, _, bwOv := bw.SumAll()
			bsSum, bsOv := bs.SumAll()
			if bwOv != wantOv || (!wantOv && bwSum != wantSum) {
				t.Fatalf("BWV1 SumAll got=(%d,ov=%v) want=(%d,ov=%v)", bwSum, bwOv, wantSum, wantOv)
			}
			if bsOv != wantOv || (!wantOv && bsSum != wantSum) {
				t.Fatalf("BitSlice SumAll got=(%d,ov=%v) want=(%d,ov=%v)", bsSum, bsOv, wantSum, wantOv)
			}

			words := (len(tc.vals) + 63) >> 6
			mask := make([]uint64, max(words, 1))
			for i := range mask {
				mask[i] = 0xaaaaaaaaaaaaaaaa
			}
			// Set unused tail bits to verify both readers ignore them.
			if rem := len(tc.vals) & 63; rem != 0 && words > 0 {
				mask[words-1] |= ^((uint64(1) << uint(rem)) - 1)
			}
			wantMS, wantMC, wantMOv := oracleSumI64(tc.vals, mask)
			bwMS, _, bwMC, bwMOv := bw.SumMasked(mask)
			bsMS, bsMC, bsMOv := bs.SumMasked(mask)
			if bwMC != wantMC || bwMOv != wantMOv || (!wantMOv && bwMS != wantMS) {
				t.Fatalf("BWV1 SumMasked got=(%d,c=%d,ov=%v) want=(%d,c=%d,ov=%v)", bwMS, bwMC, bwMOv, wantMS, wantMC, wantMOv)
			}
			if bsMC != wantMC || bsMOv != wantMOv || (!wantMOv && bsMS != wantMS) {
				t.Fatalf("BitSlice SumMasked got=(%d,c=%d,ov=%v) want=(%d,c=%d,ov=%v)", bsMS, bsMC, bsMOv, wantMS, wantMC, wantMOv)
			}

			if len(tc.vals) > 0 {
				sel := []uint32{0, uint32(len(tc.vals) - 1), uint32(len(tc.vals) + 5)}
				bwSS, _, bwSOv := bw.SumSelected(sel)
				var sWant big.Int
				for _, r := range sel[:2] {
					sWant.Add(&sWant, big.NewInt(tc.vals[r]))
				}
				if bwSOv != !sWant.IsInt64() || (sWant.IsInt64() && bwSS != sWant.Int64()) {
					t.Fatalf("BWV1 SumSelected got=(%d,ov=%v) want=(%s)", bwSS, bwSOv, sWant.String())
				}
			}

			// Warm 0-alloc check.
			if a := testing.AllocsPerRun(50, func() {
				_, _, _ = bw.SumAll()
				_, _, _, _ = bw.SumMasked(mask)
				_, _ = bs.SumAll()
				_, _, _ = bs.SumMasked(mask)
			}); a != 0 {
				t.Fatalf("warm allocs=%.2f want 0", a)
			}
		})
	}
}

func FuzzBWV1AndBitSliceSum(f *testing.F) {
	f.Add(uint8(65), uint8(0x55), int64(100), uint8(12))
	f.Add(uint8(0), uint8(0xff), int64(0), uint8(0))
	f.Add(uint8(128), uint8(0x01), int64(math.MinInt64/2), uint8(60))

	f.Fuzz(func(t *testing.T, rawN uint8, maskByte uint8, base int64, rawShift uint8) {
		n := int(rawN % 130)
		vals := make([]int64, n)
		span := uint64(1) << (rawShift % 63)
		for i := range n {
			vals[i] = base + int64((uint64(i)*2654435761)%span)
		}
		bwRaw, err := EncodeBWV1Int64(nil, vals)
		if err != nil {
			t.Fatal(err)
		}
		bw, err := OpenBWV1View(bwRaw)
		if err != nil {
			t.Fatal(err)
		}
		bsRaw, err := EncodeBitSliceInt64(nil, vals)
		if err != nil {
			t.Fatal(err)
		}
		bs, err := OpenBitSliceView(bsRaw)
		if err != nil {
			t.Fatal(err)
		}
		words := (n + 63) >> 6
		mask := make([]uint64, words)
		for i := range mask {
			m := uint64(maskByte)
			mask[i] = m | m<<8 | m<<16 | m<<24 | m<<32 | m<<40 | m<<48 | m<<56
		}
		wantS, wantC, wantOv := oracleSumI64(vals, mask)
		bwS, _, bwC, bwOv := bw.SumMasked(mask)
		bsS, bsC, bsOv := bs.SumMasked(mask)
		if bwC != wantC || bwOv != wantOv || (!wantOv && bwS != wantS) {
			t.Fatalf("BWV1 fuzz mismatch got=(%d,%d,%v) want=(%d,%d,%v)", bwS, bwC, bwOv, wantS, wantC, wantOv)
		}
		if bsC != wantC || bsOv != wantOv || (!wantOv && bsS != wantS) {
			t.Fatalf("BitSlice fuzz mismatch got=(%d,%d,%v) want=(%d,%d,%v)", bsS, bsC, bsOv, wantS, wantC, wantOv)
		}
	})
}

func BenchmarkBitSliceVsByteSliceVsScalarSum(b *testing.B) {
	const rows = 16384
	for _, width := range []int{4, 8, 12, 16, 32} {
		vals := make([]int64, rows)
		span := uint64(1) << uint(width)
		for i := range rows {
			vals[i] = 1000 + int64((uint64(i)*2654435761)%span)
		}
		bwRaw, err := EncodeBWV1Int64(nil, vals)
		if err != nil {
			b.Fatal(err)
		}
		bw, err := OpenBWV1View(bwRaw)
		if err != nil {
			b.Fatal(err)
		}
		bsRaw, err := EncodeBitSliceInt64(nil, vals)
		if err != nil {
			b.Fatal(err)
		}
		bs, err := OpenBitSliceView(bsRaw)
		if err != nil {
			b.Fatal(err)
		}
		for _, selPct := range []int{1, 10, 50, 100} {
			words := (rows + 63) >> 6
			mask := make([]uint64, words)
			for r := range rows {
				if (r*37)%100 < selPct {
					mask[r>>6] |= uint64(1) << (uint(r) & 63)
				}
			}
			prefix := fmt.Sprintf("w%d/sel%d", width, selPct)
			b.Run(prefix+"/BitSlice", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					_, _, _ = bs.SumMasked(mask)
				}
			})
			b.Run(prefix+"/ByteSlice", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					_, _, _, _ = bw.SumMasked(mask)
				}
			})
			b.Run(prefix+"/ScalarMask", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					var sum int64
					for wi, m := range mask {
						base := wi << 6
						for m != 0 {
							sum += vals[base+trailingZeros64(m)]
							m &= m - 1
						}
					}
					_ = sum
				}
			})
		}
	}
}

func trailingZeros64(x uint64) int {
	n := 0
	if x&0xffffffff == 0 {
		n += 32
		x >>= 32
	}
	if x&0xffff == 0 {
		n += 16
		x >>= 16
	}
	if x&0xff == 0 {
		n += 8
		x >>= 8
	}
	if x&0xf == 0 {
		n += 4
		x >>= 4
	}
	if x&0x3 == 0 {
		n += 2
		x >>= 2
	}
	if x&0x1 == 0 {
		n++
	}
	return n
}

func TestBitSliceMinMaxAndRangeMasked(t *testing.T) {
	cases := []struct {
		name string
		vals []int64
		lo   int64
		hi   int64
	}{
		{"width0_const", []int64{42, 42, 42, 42}, 42, 42},
		{"width1_binary", []int64{-5, -4, -5, -4, -5}, -5, -5},
		{"width16_mixed", func() []int64 {
			v := make([]int64, 257)
			for i := range v {
				v[i] = int64((i*73)%50000) - 25000
			}
			return v
		}(), -10000, 12345},
		{"width64_extremes", []int64{math.MinInt64, -1, 0, 1, math.MaxInt64}, math.MinInt64 / 2, math.MaxInt64 / 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := EncodeBitSliceInt64(nil, tc.vals)
			if err != nil {
				t.Fatal(err)
			}
			bs, err := OpenBitSliceView(raw)
			if err != nil {
				t.Fatal(err)
			}
			words := (len(tc.vals) + 63) >> 6
			inMask := make([]uint64, words)
			for i := range inMask {
				inMask[i] = 0x5555555555555555
			}
			if words > 0 {
				inMask[0] |= 1 // ensure index 0 included
			}
			var sMask, sCand []uint64
			for _, useMask := range []bool{false, true} {
				var m []uint64
				if useMask {
					m = inMask
				}
				var wantCnt uint64
				var wantMn, wantMx int64
				var wantSum big.Int
				has := false
				for i, v := range tc.vals {
					if m != nil && (m[i>>6]>>(uint(i)&63))&1 == 0 {
						continue
					}
					if v < tc.lo || v > tc.hi {
						continue
					}
					wantCnt++
					wantSum.Add(&wantSum, big.NewInt(v))
					if !has {
						wantMn, wantMx, has = v, v, true
					} else {
						wantMn = min(wantMn, v)
						wantMx = max(wantMx, v)
					}
				}
				cnt, sum, mn, mx, gotHas, ov := bs.AggRangeMasked(tc.lo, tc.hi, true, true, m, sMask, sCand)
				if cnt != wantCnt || gotHas != has {
					t.Fatalf("useMask=%v got=(cnt=%d,has=%v) want=(cnt=%d,has=%v)", useMask, cnt, gotHas, wantCnt, has)
				}
				if has {
					if mn != wantMn || mx != wantMx {
						t.Fatalf("minmax got=(%d,%d) want=(%d,%d)", mn, mx, wantMn, wantMx)
					}
					if ov != !wantSum.IsInt64() || (wantSum.IsInt64() && sum != wantSum.Int64()) {
						t.Fatalf("sum got=(%d,ov=%v) want=%s", sum, ov, wantSum.String())
					}
				}
			}
			// Empty mask check.
			empty := make([]uint64, words)
			if _, ok := bs.MinMasked(empty, sCand); ok {
				t.Fatal("expected ok=false on empty mask")
			}
			if _, ok := bs.MaxMasked(empty, sCand); ok {
				t.Fatal("expected ok=false on empty mask")
			}
			// Warm 0-alloc check.
			sMask = make([]uint64, words)
			sCand = make([]uint64, words)
			if a := testing.AllocsPerRun(50, func() {
				_, _, _, _, _, _ = bs.AggRangeMasked(tc.lo, tc.hi, true, true, inMask, sMask, sCand)
			}); a != 0 {
				t.Fatalf("AggRangeMasked allocs=%.2f want 0", a)
			}
		})
	}
}

func BenchmarkBitSliceAggRangeMasked(b *testing.B) {
	const rows = 16384
	vals := make([]int64, rows)
	for i := range rows {
		vals[i] = 1000 + int64((uint64(i)*2654435761)%65536)
	}
	raw, err := EncodeBitSliceInt64(nil, vals)
	if err != nil {
		b.Fatal(err)
	}
	bs, err := OpenBitSliceView(raw)
	if err != nil {
		b.Fatal(err)
	}
	words := (rows + 63) >> 6
	sMask := make([]uint64, words)
	sCand := make([]uint64, words)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, _, _, _, _, _ = bs.AggRangeMasked(10000, 30000, true, true, nil, sMask, sCand)
	}
}
