package columnbatch

import (
	"fmt"
	"math"
	"math/big"
	"slices"
	"testing"
)

func mustEncodeStripe(t testing.TB, b *Batch) []byte {
	t.Helper()
	raw, err := EncodeBatch(nil, b)
	if err != nil {
		t.Fatalf("EncodeBatch: %v", err)
	}
	return raw
}

func mustOpenVerified(t testing.TB, raw []byte) VerifiedStripe {
	t.Helper()
	var vs VerifiedStripe
	if err := OpenVerifiedStripe(raw, &vs); err != nil {
		t.Fatalf("OpenVerifiedStripe: %v", err)
	}
	return vs
}

func setNull(col *Column, r int) {
	col.hasNulls = true
	nw := NullWords(col.Rows)
	if len(col.Nulls) < nw {
		ns := make([]uint64, nw)
		copy(ns, col.Nulls)
		col.Nulls = ns
	}
	col.Nulls[r>>6] |= uint64(1) << (uint(r) & 63)
}

func makeForceEncInt64(enc Encoding, rows int, nullEvery int) ([]int64, []bool) {
	vals := make([]int64, rows)
	nulls := make([]bool, rows)
	for r := range rows {
		if nullEvery > 0 && r%nullEvery == 0 {
			nulls[r] = true
			continue
		}
		switch enc {
		case EncConst:
			vals[r] = 420
		case EncRLE:
			vals[r] = int64((r / 16) % 5 * 100)
		case EncDict:
			vals[r] = int64((r%7)*1111111 + 1000)
		case EncDeltaFOR:
			vals[r] = 10000 + int64((r*37)%128)
		case EncDoD:
			// Periodic large gap so EncDoD strictly beats fixed-width DeltaFOR.
			ts := int64(1_700_000_000) + int64(r)*1000
			ts += int64(r/64) * 1_000_000
			vals[r] = ts
		}
	}
	return vals, nulls
}

func makeForceEncBytes(enc Encoding, rows int, nullEvery int) ([][]byte, []bool) {
	vals := make([][]byte, rows)
	nulls := make([]bool, rows)
	dict := [][]byte{[]byte("alpha"), []byte("beta"), []byte("gamma"), []byte("delta"), []byte("eps")}
	for r := range rows {
		if nullEvery > 0 && r%nullEvery == 0 {
			nulls[r] = true
			continue
		}
		switch enc {
		case EncConst:
			vals[r] = dict[0]
		case EncRLE:
			vals[r] = dict[(r/64)%len(dict)]
		case EncDict:
			vals[r] = dict[(r*3)%len(dict)]
		}
	}
	return vals, nulls
}

func buildInt64ColBatch(t testing.TB, vals []int64, nulls []bool) *Batch {
	t.Helper()
	b := GetBatch()
	b.ResetSchema(ColSpec{Name: "x", Type: TypeInt64})
	for i, v := range vals {
		if nulls != nil && nulls[i] {
			b.Cols[0].AppendNull()
		} else {
			b.Cols[0].AppendInt64(v)
		}
	}
	b.Rows = len(vals)
	return b
}

func TestWave4NullAndNotInFilters(t *testing.T) {
	const rows = 193 // non-multiple of 64 to exercise tail mask
	var sc CompressedOpScratch
	var got []uint32

	// 1. FilterIsNull / FilterIsNotNull across none, partial, all nulls.
	for _, tc := range []struct {
		name      string
		nullEvery int
	}{
		{"no_nulls", 0},
		{"partial_nulls", 7},
		{"all_nulls", 1},
	} {
		t.Run("null/"+tc.name, func(t *testing.T) {
			vals, nulls := makeForceEncInt64(EncDeltaFOR, rows, tc.nullEvery)
			b := buildInt64ColBatch(t, vals, nulls)
			defer PutBatch(b)
			vs := mustOpenVerified(t, mustEncodeStripe(t, b))

			var wantNull, wantNotNull []uint32
			for r := range rows {
				if nulls[r] {
					wantNull = append(wantNull, uint32(r))
				} else {
					wantNotNull = append(wantNotNull, uint32(r))
				}
			}
			var ok bool
			var err error
			got, ok, err = vs.FilterIsNull(0, got, &sc)
			if err != nil || !ok || !slices.Equal(got, wantNull) {
				t.Fatalf("FilterIsNull ok=%v err=%v got=%d want=%d", ok, err, len(got), len(wantNull))
			}
			got, ok, err = vs.FilterIsNotNull(0, got, &sc)
			if err != nil || !ok || !slices.Equal(got, wantNotNull) {
				t.Fatalf("FilterIsNotNull ok=%v err=%v got=%d want=%d", ok, err, len(got), len(wantNotNull))
			}
			if a := testing.AllocsPerRun(50, func() {
				got, _, _ = vs.FilterIsNull(0, got, &sc)
				got, _, _ = vs.FilterIsNotNull(0, got, &sc)
			}); a != 0 {
				t.Fatalf("null filters allocs=%.2f want 0", a)
			}
		})
	}

	// 2. FilterDictNotInBytes.
	for _, enc := range []Encoding{EncConst, EncRLE, EncDict} {
		t.Run(fmt.Sprintf("dict_notin_%d", enc), func(t *testing.T) {
			vals, nulls := makeForceEncBytes(enc, rows, 9)
			if enc == EncRLE {
				// Long runs with few distinct strings force EncRLE over EncDict.
				dict := [][]byte{[]byte("alpha-long-prefix"), []byte("gamma-long-prefix"), []byte("beta-long-prefix")}
				for r := range rows {
					vals[r] = dict[(r/64)%len(dict)]
					nulls[r] = r == 5
				}
			}
			b := GetBatch()
			defer PutBatch(b)
			b.ResetSchema(ColSpec{Name: "s", Type: TypeBytes})
			for i, v := range vals {
				if nulls[i] {
					b.Cols[0].AppendNull()
				} else {
					b.Cols[0].AppendBytes(v)
				}
			}
			b.Rows = rows
			vs := mustOpenVerified(t, mustEncodeStripe(t, b))
			if vs.ColEncoding(0) != enc {
				t.Fatalf("expected enc=%d got %d", enc, vs.ColEncoding(0))
			}
			needles := [][]byte{[]byte("alpha"), []byte("gamma"), []byte("missing")}
			var want []uint32
			for r := range rows {
				if !nulls[r] && string(vals[r]) != "alpha" && string(vals[r]) != "gamma" {
					want = append(want, uint32(r))
				}
			}
			var ok bool
			var err error
			got, ok, err = vs.FilterDictNotInBytes(0, needles, got, &sc)
			if err != nil || !ok || !slices.Equal(got, want) {
				t.Fatalf("FilterDictNotInBytes ok=%v err=%v got=%v want=%v", ok, err, len(got), len(want))
			}
			// Empty needles -> all non-null rows.
			var wantAll []uint32
			for r := range rows {
				if !nulls[r] {
					wantAll = append(wantAll, uint32(r))
				}
			}
			got, ok, err = vs.FilterDictNotInBytes(0, nil, got, &sc)
			if err != nil || !ok || !slices.Equal(got, wantAll) {
				t.Fatalf("FilterDictNotInBytes(empty) ok=%v err=%v", ok, err)
			}
			if a := testing.AllocsPerRun(50, func() {
				got, _, _ = vs.FilterDictNotInBytes(0, needles, got, &sc)
			}); a != 0 {
				t.Fatalf("FilterDictNotInBytes allocs=%.2f want 0", a)
			}
		})
	}

	// 3. FilterInt64In / FilterInt64NotIn across EncConst, EncRLE, EncDict, EncDeltaFOR, EncDoD.
	for _, enc := range []Encoding{EncConst, EncRLE, EncDict, EncDeltaFOR, EncDoD} {
		t.Run(fmt.Sprintf("i64_in_notin_%d", enc), func(t *testing.T) {
			nRows := rows
			if enc == EncDoD {
				nRows = 513
			}
			vals, nulls := makeForceEncInt64(enc, nRows, 11)
			b := buildInt64ColBatch(t, vals, nulls)
			defer PutBatch(b)
			vs := mustOpenVerified(t, mustEncodeStripe(t, b))
			if enc == EncDoD && vs.ColEncoding(0) != EncDoD {
				t.Fatalf("expected EncDoD got %d", vs.ColEncoding(0))
			}
			needles := []int64{vals[1], vals[17], -999999}
			var wantIn, wantNotIn []uint32
			for r := range nRows {
				if nulls[r] {
					continue
				}
				if slices.Contains(needles, vals[r]) {
					wantIn = append(wantIn, uint32(r))
				} else {
					wantNotIn = append(wantNotIn, uint32(r))
				}
			}
			var ok bool
			var err error
			got, ok, err = vs.FilterInt64In(0, needles, got, &sc)
			if err != nil || !ok || !slices.Equal(got, wantIn) {
				t.Fatalf("FilterInt64In enc=%d ok=%v err=%v got=%d want=%d", enc, ok, err, len(got), len(wantIn))
			}
			got, ok, err = vs.FilterInt64NotIn(0, needles, got, &sc)
			if err != nil || !ok || !slices.Equal(got, wantNotIn) {
				t.Fatalf("FilterInt64NotIn enc=%d ok=%v err=%v got=%d want=%d", enc, ok, err, len(got), len(wantNotIn))
			}
			if a := testing.AllocsPerRun(50, func() {
				got, _, _ = vs.FilterInt64In(0, needles, got, &sc)
				got, _, _ = vs.FilterInt64NotIn(0, needles, got, &sc)
			}); a != 0 {
				t.Fatalf("FilterInt64In/NotIn enc=%d allocs=%.2f want 0", enc, a)
			}
		})
	}
}

func TestWave4AggEncodedDoDAndFloat64(t *testing.T) {
	var sc CompressedOpScratch

	// EncDoD AggEncodedInt64.
	for _, nullEvery := range []int{0, 13} {
		vals, nulls := makeForceEncInt64(EncDoD, 513, nullEvery)
		b := buildInt64ColBatch(t, vals, nulls)
		vs := mustOpenVerified(t, mustEncodeStripe(t, b))
		PutBatch(b)
		if vs.ColEncoding(0) != EncDoD {
			t.Fatalf("expected EncDoD got %d", vs.ColEncoding(0))
		}
		var sel []uint32
		for r := 0; r < len(vals); r += 3 {
			sel = append(sel, uint32(r))
		}
		for _, useSel := range []bool{false, true} {
			for _, wantSum := range []bool{false, true} {
				var wantCnt uint64
				var wantMn, wantMx int64
				var wantS big.Int
				has := false
				check := func(r int) {
					if nulls[r] {
						return
					}
					v := vals[r]
					wantCnt++
					wantS.Add(&wantS, big.NewInt(v))
					if !has {
						wantMn, wantMx, has = v, v, true
					} else {
						wantMn = min(wantMn, v)
						wantMx = max(wantMx, v)
					}
				}
				if useSel {
					for _, r := range sel {
						check(int(r))
					}
				} else {
					for r := range vals {
						check(r)
					}
				}
				res, ok, err := vs.AggEncodedInt64(0, sel, useSel, wantSum, &sc)
				if err != nil || !ok || res.Count != wantCnt || res.HasValue != has {
					t.Fatalf("DoD agg sel=%v sum=%v ok=%v err=%v res=%+v", useSel, wantSum, ok, err, res)
				}
				if has && (res.Min != wantMn || res.Max != wantMx) {
					t.Fatalf("DoD min/max got=(%d,%d) want=(%d,%d)", res.Min, res.Max, wantMn, wantMx)
				}
				if wantSum && res.Sum != wantS.Int64() {
					t.Fatalf("DoD sum got=%d want=%d", res.Sum, wantS.Int64())
				}
				if !wantSum && !useSel && nullEvery == 0 && res.Unpacked != 0 {
					t.Fatalf("expected 0 unpacked rows for DoD header-only minmax, got %d", res.Unpacked)
				}
			}
		}
		if a := testing.AllocsPerRun(50, func() {
			_, _, _ = vs.AggEncodedInt64(0, nil, false, false, &sc)
			_, _, _ = vs.AggEncodedInt64(0, sel, true, true, &sc)
		}); a != 0 {
			t.Fatalf("DoD AggEncodedInt64 allocs=%.2f want 0", a)
		}
	}

	// EncConst, EncRLE, EncALP (exp=0 exact, exp>0 decimal, and exceptions with NaN).
	f64Cases := []struct {
		name      string
		vals      []float64
		nullEvery int
		exactSum  bool
	}{
		{"const", func() []float64 {
			v := make([]float64, 128)
			for i := range v {
				v[i] = 12.5
			}
			return v
		}(), 10, true},
		{"rle_with_nan", func() []float64 {
			v := make([]float64, 128)
			for i := range v {
				if i >= 32 && i < 64 {
					v[i] = math.NaN()
				} else {
					v[i] = float64((i/16)%4) * 3.5
				}
			}
			return v
		}(), 0, true},
		{"alp_exp0_exact", func() []float64 {
			v := make([]float64, 512)
			for i := range v {
				v[i] = float64(1000 + (i*73)%400)
			}
			return v
		}(), 11, true},
		{"alp_exp2_decimal", func() []float64 {
			v := make([]float64, 512)
			for i := range v {
				v[i] = float64(1000+(i*73)%400) / 100.0
			}
			return v
		}(), 0, false},
		{"alp_with_exc_nan", func() []float64 {
			v := make([]float64, 512)
			for i := range v {
				v[i] = float64(1000+(i*73)%400) / 100.0
			}
			v[10] = math.NaN()
			v[55] = 1.23456789012345
			return v
		}(), 0, false},
	}
	for _, tc := range f64Cases {
		t.Run("f64/"+tc.name, func(t *testing.T) {
			b := GetBatch()
			defer PutBatch(b)
			b.ResetSchema(ColSpec{Name: "f", Type: TypeFloat64})
			for i, v := range tc.vals {
				if tc.nullEvery > 0 && i%tc.nullEvery == 0 {
					b.Cols[0].AppendNull()
				} else {
					b.Cols[0].AppendFloat64(v)
				}
			}
			b.Rows = len(tc.vals)
			vs := mustOpenVerified(t, mustEncodeStripe(t, b))
			var wantCnt uint64
			var wantSum, wantMn, wantMx float64
			has := false
			for i, v := range tc.vals {
				if tc.nullEvery > 0 && i%tc.nullEvery == 0 {
					continue
				}
				wantCnt++
				wantSum += v
				if !has {
					wantMn, wantMx, has = v, v, true
				} else {
					if pgFloat64LT(v, wantMn) {
						wantMn = v
					}
					if pgFloat64GT(v, wantMx) {
						wantMx = v
					}
				}
			}
			res, ok, err := vs.AggEncodedFloat64(0, nil, false, true, &sc)
			if err != nil || !ok || res.Count != wantCnt || res.HasValue != has {
				t.Fatalf("AggEncodedFloat64 ok=%v err=%v res=%+v", ok, err, res)
			}
			if math.IsNaN(wantMn) != math.IsNaN(res.Min) || (!math.IsNaN(wantMn) && res.Min != wantMn) {
				t.Fatalf("min got=%v want=%v", res.Min, wantMn)
			}
			if math.IsNaN(wantMx) != math.IsNaN(res.Max) || (!math.IsNaN(wantMx) && res.Max != wantMx) {
				t.Fatalf("max got=%v want=%v", res.Max, wantMx)
			}
			if math.IsNaN(wantSum) != math.IsNaN(res.Sum) {
				t.Fatalf("sum NaN mismatch got=%v want=%v", res.Sum, wantSum)
			} else if !math.IsNaN(wantSum) {
				if tc.exactSum && res.Sum != wantSum {
					t.Fatalf("sum exact got=%.17g want=%.17g", res.Sum, wantSum)
				} else if !tc.exactSum && math.Abs(res.Sum-wantSum) > 1e-12*math.Max(1, math.Abs(wantSum)) {
					t.Fatalf("sum approx got=%.17g want=%.17g", res.Sum, wantSum)
				}
			}
			if a := testing.AllocsPerRun(50, func() {
				_, _, _ = vs.AggEncodedFloat64(0, nil, false, true, &sc)
			}); a != 0 {
				t.Fatalf("AggEncodedFloat64 allocs=%.2f want 0", a)
			}
		})
	}
}

func TestWave4SemiAntiAndTouchedDictCodes(t *testing.T) {
	var sc CompressedOpScratch
	const rows = 192
	var dst []uint32

	for _, enc := range []Encoding{EncConst, EncRLE, EncDict} {
		t.Run(fmt.Sprintf("semi_anti_%d", enc), func(t *testing.T) {
			vals, nulls := makeForceEncBytes(enc, rows, 8)
			b := GetBatch()
			defer PutBatch(b)
			b.ResetSchema(ColSpec{Name: "k", Type: TypeBytes})
			for i, v := range vals {
				if nulls[i] {
					b.Cols[0].AppendNull()
				} else {
					b.Cols[0].AppendBytes(v)
				}
			}
			b.Rows = rows
			vs := mustOpenVerified(t, mustEncodeStripe(t, b))
			var dv DictLikeView
			if ok, err := vs.OpenDictLikeView(0, &dv, &sc); err != nil || !ok {
				t.Fatalf("OpenDictLikeView ok=%v err=%v", ok, err)
			}
			present := make([]uint8, dv.DictCount())
			for d := range dv.DictCount() {
				s := string(dv.BytesAt(uint32(d)))
				if s == "alpha" || s == "delta" {
					present[d] = 1
				}
			}
			sel := []uint32{0, 1, 8, 17, 33, 64, 96, 128, 160, 191}
			for _, anti := range []bool{false, true} {
				for _, useSel := range []bool{false, true} {
					var want []uint32
					check := func(r int) {
						in := !nulls[r] && (string(vals[r]) == "alpha" || string(vals[r]) == "delta")
						if (anti && !in) || (!anti && in) {
							want = append(want, uint32(r))
						}
					}
					if useSel {
						for _, r := range sel {
							check(int(r))
						}
					} else {
						for r := range rows {
							check(r)
						}
					}
					var ok bool
					var err error
					dst, _, ok, err = vs.ExtractFactSemiAntiRowsInto(0, sel, useSel, present, anti, dst, &sc)
					if err != nil || !ok || !slices.Equal(dst, want) {
						t.Fatalf("anti=%v sel=%v ok=%v err=%v got=%d want=%d", anti, useSel, ok, err, len(dst), len(want))
					}
				}
			}

			// CollectTouchedDictCodes matches set of unique non-null codes in sel.
			var touched []uint32
			touched, ok, err := vs.CollectTouchedDictCodes(0, sel, touched, &sc)
			if err != nil || !ok {
				t.Fatalf("CollectTouchedDictCodes ok=%v err=%v", ok, err)
			}
			gotSet := map[string]bool{}
			for _, c := range touched {
				gotSet[string(dv.BytesAt(c))] = true
			}
			wantSet := map[string]bool{}
			for _, r := range sel {
				if !nulls[r] {
					wantSet[string(vals[r])] = true
				}
			}
			if len(gotSet) != len(wantSet) {
				t.Fatalf("touched=%v want=%v", gotSet, wantSet)
			}
			for k := range wantSet {
				if !gotSet[k] {
					t.Fatalf("missing touched key %q", k)
				}
			}
			if a := testing.AllocsPerRun(50, func() {
				dst, _, _, _ = vs.ExtractFactSemiAntiRowsInto(0, sel, true, present, false, dst, &sc)
				touched, _, _ = vs.CollectTouchedDictCodes(0, sel, touched, &sc)
			}); a != 0 {
				t.Fatalf("semi/anti/touched allocs=%.2f want 0", a)
			}
		})
	}
}

func TestWave4FusedWeightedJoinGroupAggAllCombos(t *testing.T) {
	const rows = 192
	var sc CompressedOpScratch
	var slots []FusedWeightedGroupSlot
	var touched []uint32
	freqs := map[string]uint64{
		"alpha": 3,
		"beta":  0,
		"gamma": 2,
		"delta": 1,
		"eps":   4,
	}

	joinEncs := []Encoding{EncConst, EncRLE, EncDict}
	grpEncs := []Encoding{EncConst, EncRLE, EncDict}
	valEncs := []Encoding{EncConst, EncRLE, EncDict, EncDeltaFOR}

	for _, jEnc := range joinEncs {
		for _, gEnc := range grpEncs {
			for _, vEnc := range valEncs {
				jVals, jNulls := makeForceEncBytes(jEnc, rows, 13)
				gVals, gNulls := makeForceEncBytes(gEnc, rows, 17)
				vVals, vNulls := makeForceEncInt64(vEnc, rows, 19)

				b := GetBatch()
				b.ResetSchema(
					ColSpec{Name: "sku", Type: TypeBytes},
					ColSpec{Name: "region", Type: TypeBytes},
					ColSpec{Name: "cents", Type: TypeInt64},
				)
				for r := range rows {
					if jNulls[r] {
						b.Cols[0].AppendNull()
					} else {
						b.Cols[0].AppendBytes(jVals[r])
					}
					if gNulls[r] {
						b.Cols[1].AppendNull()
					} else {
						b.Cols[1].AppendBytes(gVals[r])
					}
					if vNulls[r] {
						b.Cols[2].AppendNull()
					} else {
						b.Cols[2].AppendInt64(vVals[r])
					}
				}
				b.Rows = rows
				vs := mustOpenVerified(t, mustEncodeStripe(t, b))
				PutBatch(b)

				var jView DictLikeView
				if ok, err := vs.OpenDictLikeView(0, &jView, &sc); err != nil || !ok {
					t.Fatalf("OpenDictLikeView failed: ok=%v err=%v", ok, err)
				}
				codeFreq := make([]uint64, jView.DictCount())
				for d := range jView.DictCount() {
					codeFreq[d] = freqs[string(jView.BytesAt(uint32(d)))]
				}

				var sel []uint32
				for r := 0; r < rows; r += 2 {
					sel = append(sel, uint32(r))
				}

				for _, useSel := range []bool{false, true} {
					type agg struct {
						rc, vc uint64
						sum    int64
						mn, mx int64
						has    bool
					}
					want := map[string]*agg{}
					visitWant := func(r int) {
						if jNulls[r] {
							return
						}
						wt := freqs[string(jVals[r])]
						if wt == 0 {
							return
						}
						key := "<NULL>"
						if !gNulls[r] {
							key = string(gVals[r])
						}
						a := want[key]
						if a == nil {
							a = &agg{}
							want[key] = a
						}
						a.rc += wt
						if !vNulls[r] {
							a.vc += wt
							a.sum += vVals[r] * int64(wt)
							if !a.has {
								a.mn, a.mx, a.has = vVals[r], vVals[r], true
							} else {
								a.mn = min(a.mn, vVals[r])
								a.mx = max(a.mx, vVals[r])
							}
						}
					}
					if useSel {
						for _, r := range sel {
							visitWant(int(r))
						}
					} else {
						for r := range rows {
							visitWant(r)
						}
					}

					var gView DictLikeView
					var hasNullGrp bool
					var nullSlot uint32
					var ov, ok bool
					var err error
					slots, touched, gView, hasNullGrp, nullSlot, _, ov, ok, err = vs.FusedWeightedJoinGroupAggInt64(
						0, 1, 2, sel, useSel, codeFreq, true, true, true, slots, touched, &sc,
					)
					if err != nil || !ok || ov {
						t.Fatalf("combo (%d,%d,%d) sel=%v err=%v ok=%v ov=%v", jEnc, gEnc, vEnc, useSel, err, ok, ov)
					}
					if len(touched) != len(want) {
						t.Fatalf("combo (%d,%d,%d) sel=%v touched=%d want=%d", jEnc, gEnc, vEnc, useSel, len(touched), len(want))
					}
					for _, s := range touched {
						key := "<NULL>"
						if !(hasNullGrp && s == nullSlot) {
							key = string(gView.BytesAt(s))
						}
						w := want[key]
						if w == nil {
							t.Fatalf("unexpected group %q", key)
						}
						g := slots[s]
						if g.RowCount != w.rc || g.ValCount != w.vc || g.Sum != w.sum || g.HasVal != w.has ||
							(w.has && (g.Min != w.mn || g.Max != w.mx)) {
							t.Fatalf("combo (%d,%d,%d) key=%q got=%+v want=%+v", jEnc, gEnc, vEnc, key, g, *w)
						}
					}
				}
			}
		}
	}

	// Overflow guard check + 0 allocs warm.
	b := GetBatch()
	defer PutBatch(b)
	b.ResetSchema(
		ColSpec{Name: "sku", Type: TypeBytes},
		ColSpec{Name: "region", Type: TypeBytes},
		ColSpec{Name: "cents", Type: TypeInt64},
	)
	for range 64 {
		b.Cols[0].AppendBytes([]byte("a"))
		b.Cols[1].AppendBytes([]byte("eu"))
		b.Cols[2].AppendInt64(math.MaxInt64 / 2)
	}
	b.Rows = 64
	vs := mustOpenVerified(t, mustEncodeStripe(t, b))
	codeFreq := []uint64{4}
	var ov, ok bool
	slots, touched, _, _, _, _, ov, ok, _ = vs.FusedWeightedJoinGroupAggInt64(0, 1, 2, nil, false, codeFreq, true, true, true, slots, touched, &sc)
	if !ok || !ov {
		t.Fatalf("expected overflow=true ok=true, got ok=%v ov=%v", ok, ov)
	}
	codeFreq = []uint64{1}
	if a := testing.AllocsPerRun(50, func() {
		slots, touched, _, _, _, _, _, _, _ = vs.FusedWeightedJoinGroupAggInt64(0, 1, 2, nil, false, codeFreq, false, true, true, slots, touched, &sc)
	}); a != 0 {
		t.Fatalf("FusedWeightedJoinGroupAggInt64 allocs=%.2f want 0", a)
	}
}

func FuzzWave4CompressedOps(f *testing.F) {
	f.Add(uint8(64), uint8(5), int64(100))
	f.Add(uint8(129), uint8(1), int64(-50))
	f.Fuzz(func(t *testing.T, rawN uint8, nullMod uint8, base int64) {
		n := int(rawN%130) + 1
		b := GetBatch()
		defer PutBatch(b)
		b.ResetSchema(
			ColSpec{Name: "s", Type: TypeBytes},
			ColSpec{Name: "v", Type: TypeInt64},
		)
		keys := [][]byte{[]byte("a"), []byte("b"), []byte("c")}
		for r := range n {
			if nullMod > 0 && r%int(nullMod) == 0 {
				b.Cols[0].AppendNull()
				b.Cols[1].AppendNull()
			} else {
				b.Cols[0].AppendBytes(keys[r%len(keys)])
				b.Cols[1].AppendInt64(base + int64(r%17))
			}
		}
		b.Rows = n
		vs := mustOpenVerified(t, mustEncodeStripe(t, b))
		var sc CompressedOpScratch
		var out []uint32
		var ok bool
		var err error
		out, ok, err = vs.FilterIsNull(0, out, &sc)
		if err != nil || !ok {
			t.Fatal(err)
		}
		nNull := len(out)
		out, ok, err = vs.FilterIsNotNull(0, out, &sc)
		if err != nil || !ok {
			t.Fatal(err)
		}
		if nNull+len(out) != n {
			t.Fatalf("null(%d)+notnull(%d) != %d", nNull, len(out), n)
		}
	})
}

func BenchmarkWave4EncodedOps(b *testing.B) {
	const rows = 4096
	batch := GetBatch()
	defer PutBatch(batch)
	batch.ResetSchema(
		ColSpec{Name: "sku", Type: TypeBytes},
		ColSpec{Name: "region", Type: TypeBytes},
		ColSpec{Name: "cents", Type: TypeInt64},
	)
	skus := [][]byte{[]byte("s0"), []byte("s1"), []byte("s2"), []byte("s3"), []byte("s4"), []byte("s5"), []byte("s6"), []byte("s7")}
	regs := [][]byte{[]byte("eu-w"), []byte("eu-c"), []byte("us-e"), []byte("ap-s")}
	for r := range rows {
		batch.Cols[0].AppendBytes(skus[(r*3)%len(skus)])
		batch.Cols[1].AppendBytes(regs[(r*5)%len(regs)])
		batch.Cols[2].AppendInt64(1000 + int64((uint64(r)*2654435761)%512))
	}
	batch.Rows = rows
	vs := mustOpenVerified(b, mustEncodeStripe(b, batch))

	var sc CompressedOpScratch
	var jView DictLikeView
	_, _ = vs.OpenDictLikeView(0, &jView, &sc)
	codeFreq := make([]uint64, jView.DictCount())
	for d := range jView.DictCount() {
		if d%2 == 0 {
			codeFreq[d] = uint64(1 + d%3)
		}
	}

	b.Run("FusedWeightedJoinGroupAgg", func(b *testing.B) {
		var slots []FusedWeightedGroupSlot
		var touched []uint32
		var ov, ok bool
		var err error
		slots, touched, _, _, _, _, ov, ok, err = vs.FusedWeightedJoinGroupAggInt64(
			0, 1, 2, nil, false, codeFreq, true, true, true, slots, touched, &sc,
		)
		if err != nil || !ok || ov || len(touched) == 0 {
			b.Fatalf("FusedWeightedJoinGroupAgg not executed: enc=(%d,%d,%d) ok=%v ov=%v err=%v touched=%d",
				vs.ColEncoding(0), vs.ColEncoding(1), vs.ColEncoding(2), ok, ov, err, len(touched))
		}
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			slots, touched, _, _, _, _, _, _, _ = vs.FusedWeightedJoinGroupAggInt64(
				0, 1, 2, nil, false, codeFreq, true, true, true, slots, touched, &sc,
			)
		}
		_ = touched
	})

	b.Run("UnfusedWeightedJoinGroupAgg", func(b *testing.B) {
		var mRows, gCodes []uint32
		var mWeights []uint64
		var gNulls, mNulls []uint8
		var mVals []int64
		var slots [16]FusedWeightedGroupSlot
		var ok1, ok2, ok3 bool
		mRows, mWeights, _, ok1, _ = vs.ExtractFactJoinWeightsInto(0, nil, false, codeFreq, mRows, mWeights, &sc)
		_, gCodes, gNulls, _, ok2, _ = vs.GatherDictLikeCodesInto(1, mRows, gCodes, gNulls, &sc)
		mVals, mNulls, _, _, ok3, _ = vs.GatherEncodedInt64Into(2, mRows, mVals, mNulls, &sc)
		if !ok1 || !ok2 || !ok3 || len(mRows) == 0 {
			b.Fatalf("UnfusedWeightedJoinGroupAgg not executed: enc=(%d,%d,%d) ok=(%v,%v,%v)",
				vs.ColEncoding(0), vs.ColEncoding(1), vs.ColEncoding(2), ok1, ok2, ok3)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			clear(slots[:])
			mRows, mWeights, _, _, _ = vs.ExtractFactJoinWeightsInto(0, nil, false, codeFreq, mRows, mWeights, &sc)
			_, gCodes, gNulls, _, _, _ = vs.GatherDictLikeCodesInto(1, mRows, gCodes, gNulls, &sc)
			mVals, mNulls, _, _, _, _ = vs.GatherEncodedInt64Into(2, mRows, mVals, mNulls, &sc)
			for i, wt := range mWeights {
				st := &slots[gCodes[i]]
				st.RowCount += wt
				v := mVals[i]
				st.ValCount += wt
				st.Sum += v * int64(wt)
				if !st.HasVal {
					st.Min, st.Max, st.HasVal = v, v, true
				} else {
					st.Min = min(st.Min, v)
					st.Max = max(st.Max, v)
				}
			}
		}
	})
}
