package columnbatch

import (
	"fmt"
	"math"
	"slices"
	"testing"
)

func refTopKRows(n int, sel []uint32, hasSel bool, k int, less func(a, b int) bool) []uint32 {
	var cands []int
	if hasSel {
		for _, pr := range sel {
			cands = append(cands, int(pr))
		}
	} else {
		for r := range n {
			cands = append(cands, r)
		}
	}
	slices.SortFunc(cands, func(a, b int) int {
		if less(a, b) {
			return -1
		}
		if less(b, a) {
			return 1
		}
		if a < b {
			return -1
		}
		if a > b {
			return 1
		}
		return 0
	})
	if len(cands) > k {
		cands = cands[:k]
	}
	out := make([]uint32, len(cands))
	for i, r := range cands {
		out[i] = uint32(r)
	}
	slices.Sort(out)
	return out
}

func TestTopKEncodedInt64Parity(t *testing.T) {
	const n = 512
	spec := []ColSpec{
		{Name: "for_col", Type: TypeInt64},
		{Name: "dod_col", Type: TypeInt64},
		{Name: "rle_col", Type: TypeInt64},
		{Name: "const_col", Type: TypeInt64},
		{Name: "dict_col", Type: TypeInt64},
		{Name: "nulls_dod", Type: TypeInt64},
		{Name: "allnull", Type: TypeInt64},
	}
	var wb WideBatch
	wb.ResetSchema(spec...)
	nw := NullWords(n)
	for i := range wb.Cols {
		wb.Cols[i].Nulls = make([]uint64, nw)
		wb.Cols[i].I64 = make([]int64, n)
		wb.Cols[i].Rows = n
	}
	wb.Rows = n
	setNull := func(ci, r int) {
		wb.Cols[ci].SetNull(r)
	}
	isNull := func(ci, r int) bool {
		return wb.Cols[ci].IsNull(r)
	}
	dodV := int64(1_000_000_000)
	for r := range n {
		wb.Cols[0].I64[r] = 500 + int64((uint64(r)*2654435761)%400)
		dodV += 10_000_000 + int64(r%4)
		if r == 100 || r == 350 {
			dodV += 1_000_000_000_000
		}
		wb.Cols[1].I64[r] = dodV
		wb.Cols[2].I64[r] = int64((r/64)%8) * 100
		wb.Cols[3].I64[r] = 77
		wb.Cols[4].I64[r] = int64((r%5)*1000 + 10)
		wb.Cols[5].I64[r] = 1000 + int64(r*3)
		if r%9 == 0 {
			setNull(5, r)
		}
		setNull(6, r)
	}
	_, vs := encodeTestWideStripe(t, &wb)
	if vs.ColEncoding(1) != EncDoD || vs.ColEncoding(2) != EncRLE || vs.ColEncoding(3) != EncConst {
		t.Fatalf("unexpected encodings: dod=%v rle=%v const=%v", vs.ColEncoding(1), vs.ColEncoding(2), vs.ColEncoding(3))
	}

	var sc CompressedOpScratch
	var dst []uint32
	sels := [][]uint32{nil, {2, 9, 18, 63, 64, 128, 250, 511}}
	ks := []int{1, 5, 16}

	for ci := range len(spec) {
		for _, sel := range sels {
			hasSel := sel != nil
			for _, k := range ks {
				for _, desc := range []bool{false, true} {
					for _, nullsFirst := range []bool{false, true} {
						for _, tMode := range []int{0, 1, 2} { // 0=none, 1=val thresh, 2=null thresh
							hasThresh := tMode != 0
							threshIsNull := tMode == 2
							thresh := wb.Cols[ci].I64[n/2]
							got, _, ok, err := vs.TopKEncodedInt64Into(ci, sel, hasSel, k, desc, nullsFirst, hasThresh, threshIsNull, thresh, dst, &sc)
							dst = got
							if err != nil || !ok {
								t.Fatalf("ci=%d err=%v ok=%v", ci, err, ok)
							}
							var cands []uint32
							baseSel := sel
							if !hasSel {
								for r := range n {
									if !hasThresh || cmpInt64Order(wb.Cols[ci].I64[r], isNull(ci, r), thresh, threshIsNull, desc, nullsFirst) < 0 {
										cands = append(cands, uint32(r))
									}
								}
							} else {
								for _, pr := range baseSel {
									r := int(pr)
									if !hasThresh || cmpInt64Order(wb.Cols[ci].I64[r], isNull(ci, r), thresh, threshIsNull, desc, nullsFirst) < 0 {
										cands = append(cands, pr)
									}
								}
							}
							want := refTopKRows(n, cands, true, k, func(a, b int) bool {
								return cmpInt64Order(wb.Cols[ci].I64[a], isNull(ci, a), wb.Cols[ci].I64[b], isNull(ci, b), desc, nullsFirst) < 0
							})
							if !slices.Equal(got, want) {
								t.Fatalf("ci=%d enc=%v hasSel=%v k=%d desc=%v nf=%v tMode=%d got=%v want=%v",
									ci, vs.ColEncoding(ci), hasSel, k, desc, nullsFirst, tMode, got, want)
							}
						}
					}
				}
			}
		}
	}

	// Verify 0 allocs/op warm on EncDoD DESC.
	allocs := testing.AllocsPerRun(50, func() {
		var ok bool
		var err error
		dst, _, ok, err = vs.TopKEncodedInt64Into(1, nil, false, 10, true, false, false, false, 0, dst, &sc)
		if err != nil || !ok || len(dst) != 10 {
			t.Fatalf("err=%v ok=%v len=%d", err, ok, len(dst))
		}
	})
	if allocs != 0 {
		t.Fatalf("TopKEncodedInt64Into allocs=%v want 0", allocs)
	}
}

func TestTopKEncodedFloat64AndDictBytesParity(t *testing.T) {
	const n = 256
	spec := []ColSpec{
		{Name: "alp", Type: TypeFloat64},
		{Name: "rle_f64", Type: TypeFloat64},
		{Name: "dict_str", Type: TypeBytes},
		{Name: "rle_str", Type: TypeBytes},
	}
	var wb WideBatch
	wb.ResetSchema(spec...)
	nw := NullWords(n)
	for i := range wb.Cols {
		wb.Cols[i].Nulls = make([]uint64, nw)
		wb.Cols[i].Rows = n
		if spec[i].Type == TypeFloat64 {
			wb.Cols[i].F64 = make([]float64, n)
		} else {
			wb.Cols[i].Refs = make([]uint64, n)
		}
	}
	wb.Rows = n
	isNull := func(ci, r int) bool {
		return wb.Cols[ci].IsNull(r)
	}
	setNull := func(ci, r int) {
		wb.Cols[ci].SetNull(r)
	}
	strs := []string{"alpha", "beta", "gamma", "delta", "epsilon"}
	setStr := func(ci, r int, s string) {
		off := len(wb.Cols[ci].Arena)
		wb.Cols[ci].Arena = append(wb.Cols[ci].Arena, s...)
		wb.Cols[ci].Refs[r] = PackRef(off, len(s))
	}
	getStr := func(ci, r int) []byte {
		off, ln := UnpackRef(wb.Cols[ci].Refs[r])
		return wb.Cols[ci].Arena[off : off+ln]
	}
	for r := range n {
		wb.Cols[0].F64[r] = float64((uint64(r)*2654435761)%200) * 0.25
		wb.Cols[1].F64[r] = float64((r/32)%4) * 1.5
		setStr(2, r, strs[int((uint64(r)*2654435761)%uint64(len(strs)))])
		setStr(3, r, strs[(r/32)%len(strs)])
		if r%13 == 0 {
			setNull(0, r)
			setNull(2, r)
		}
	}
	// Inject PG float edge cases into ALP column.
	wb.Cols[0].F64[3] = math.NaN()
	wb.Cols[0].F64[7] = math.Inf(1)
	wb.Cols[0].F64[11] = math.Inf(-1)
	wb.Cols[0].F64[15] = math.Copysign(0, -1)
	wb.Cols[0].F64[19] = 0.0
	wb.Cols[0].Nulls[0] &^= (uint64(1) << 3) | (uint64(1) << 7) | (uint64(1) << 11) | (uint64(1) << 15) | (uint64(1) << 19)

	_, vs := encodeTestWideStripe(t, &wb)
	var sc CompressedOpScratch
	var dst []uint32

	for _, ci := range []int{0, 1} {
		for _, desc := range []bool{false, true} {
			for _, nf := range []bool{false, true} {
				for _, tMode := range []int{0, 1, 2} {
					hasThresh := tMode != 0
					tNull := tMode == 2
					thresh := 25.0
					got, _, ok, err := vs.TopKEncodedFloat64Into(ci, nil, false, 12, desc, nf, hasThresh, tNull, thresh, dst, &sc)
					dst = got
					if err != nil || !ok {
						t.Fatalf("f64 ci=%d err=%v ok=%v", ci, err, ok)
					}
					var cands []uint32
					for r := range n {
						if !hasThresh || cmpFloat64Order(wb.Cols[ci].F64[r], isNull(ci, r), thresh, tNull, desc, nf) < 0 {
							cands = append(cands, uint32(r))
						}
					}
					want := refTopKRows(n, cands, true, 12, func(a, b int) bool {
						return cmpFloat64Order(wb.Cols[ci].F64[a], isNull(ci, a), wb.Cols[ci].F64[b], isNull(ci, b), desc, nf) < 0
					})
					if !slices.Equal(got, want) {
						t.Fatalf("f64 ci=%d desc=%v nf=%v tMode=%d got=%v want=%v", ci, desc, nf, tMode, got, want)
					}
				}
			}
		}
	}

	for _, ci := range []int{2, 3} {
		for _, desc := range []bool{false, true} {
			for _, nf := range []bool{false, true} {
				for _, tMode := range []int{0, 1, 2} {
					hasThresh := tMode != 0
					tNull := tMode == 2
					thresh := []byte("delta")
					got, _, ok, err := vs.TopKEncodedDictBytesInto(ci, nil, false, 10, desc, nf, hasThresh, tNull, thresh, dst, &sc)
					dst = got
					if err != nil || !ok {
						t.Fatalf("dict ci=%d err=%v ok=%v", ci, err, ok)
					}
					var cands []uint32
					for r := range n {
						if hasThresh {
							c, h := orderedNullCmp(isNull(ci, r), tNull, nf)
							if !h {
								c = cmpBytesOrder(getStr(ci, r), thresh, desc)
							}
							if c >= 0 {
								continue
							}
						}
						cands = append(cands, uint32(r))
					}
					want := refTopKRows(n, cands, true, 10, func(a, b int) bool {
						c, h := orderedNullCmp(isNull(ci, a), isNull(ci, b), nf)
						if h {
							return c < 0
						}
						return cmpBytesOrder(getStr(ci, a), getStr(ci, b), desc) < 0
					})
					if !slices.Equal(got, want) {
						t.Fatalf("dict ci=%d desc=%v nf=%v tMode=%d got=%v want=%v", ci, desc, nf, tMode, got, want)
					}
				}
			}
		}
	}

	allocs := testing.AllocsPerRun(50, func() {
		var ok bool
		var err error
		dst, _, ok, err = vs.TopKEncodedDictBytesInto(2, nil, false, 10, true, false, false, false, nil, dst, &sc)
		if err != nil || !ok || len(dst) != 10 {
			t.Fatalf("err=%v ok=%v len=%d", err, ok, len(dst))
		}
	})
	if allocs != 0 {
		t.Fatalf("TopKEncodedDictBytesInto allocs=%v want 0", allocs)
	}
	_ = fmt.Sprint
}
