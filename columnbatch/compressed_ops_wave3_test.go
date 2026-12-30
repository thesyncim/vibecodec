package columnbatch

import (
	"fmt"
	"math"
	"slices"
	"testing"
)

func encodeWave3Stripe(t testing.TB, cols []ColSpec, fill func(wb *WideBatch)) ([]byte, VerifiedStripe) {
	t.Helper()
	var wb WideBatch
	wb.ResetSchema(cols...)
	fill(&wb)
	stripe, err := EncodeWideStripe(nil, &wb)
	if err != nil {
		t.Fatalf("EncodeWideStripe: %v", err)
	}
	var vs VerifiedStripe
	if err := OpenVerifiedStripe(stripe, &vs); err != nil {
		t.Fatalf("OpenVerifiedStripe: %v", err)
	}
	return stripe, vs
}

func TestWave3CheckedMulAddInt64(t *testing.T) {
	cases := []struct {
		sum, val int64
		w        uint64
		want     int64
		ok       bool
	}{
		{0, 0, math.MaxUint64, 0, true},
		{5, 10, 0, 5, true},
		{0, math.MaxInt64, 1, math.MaxInt64, true},
		{1, math.MaxInt64, 1, 0, false},
		{0, math.MinInt64, 1, math.MinInt64, true},
		{-1, math.MinInt64, 1, 0, false},
		{1, math.MinInt64, 1, math.MinInt64 + 1, true},
		{0, math.MinInt64, 2, 0, false},
		{math.MaxInt64, math.MinInt64, 1, -1, true},
		{-10, 5, 3, 5, true},
	}
	for i, tc := range cases {
		got, ok := checkedMulAddInt64(tc.sum, tc.val, tc.w)
		if ok != tc.ok || (ok && got != tc.want) {
			t.Fatalf("case %d (%d + %d*%d): got=(%d,%v) want=(%d,%v)", i, tc.sum, tc.val, tc.w, got, ok, tc.want, tc.ok)
		}
	}
}

func TestWave3AggEncodedInt64AndWarmZeroAlloc(t *testing.T) {
	const rows = 512
	spec := []ColSpec{
		{Name: "c_const", Type: TypeInt64},
		{Name: "c_rle", Type: TypeInt64},
		{Name: "c_dict", Type: TypeInt64},
		{Name: "c_for", Type: TypeInt64},
		{Name: "c_null", Type: TypeInt64},
	}
	_, vs := encodeWave3Stripe(t, spec, func(wb *WideBatch) {
		for r := range rows {
			wb.Cols[0].AppendInt64(42)
			if r%17 == 0 {
				wb.Cols[1].AppendNull()
			} else {
				wb.Cols[1].AppendInt64(int64((r / 64) * 10))
			}
			if r%23 == 0 {
				wb.Cols[2].AppendNull()
			} else {
				wb.Cols[2].AppendInt64(int64((r%4)*100 - 150))
			}
			if r%19 == 0 {
				wb.Cols[3].AppendNull()
			} else {
				wb.Cols[3].AppendInt64(int64(1000 + ((uint64(r)*2654435761)^0x5a5a5a5a)&1023))
			}
			wb.Cols[4].AppendNull()
		}
		wb.Rows = rows
	})
	var decoded Batch
	if err := vs.DecodeWideChunkWithScratchInto(&decoded, 0, rows, []int{0, 1, 2, 3, 4}, &CompressedOpScratch{}); err != nil {
		t.Fatal(err)
	}
	sel := []uint32{0, 1, 17, 63, 64, 128, 255, 300, 511}
	var sc CompressedOpScratch
	for col := range spec {
		for _, hasSel := range []bool{false, true} {
			var want EncodedInt64AggResult
			for r := range rows {
				if hasSel && !slices.Contains(sel, uint32(r)) {
					continue
				}
				if decoded.Cols[col].IsNull(r) {
					continue
				}
				want.addVal(decoded.Cols[col].I64[r], 1, true)
			}
			got, ok, err := vs.AggEncodedInt64(col, sel, hasSel, true, &sc)
			if err != nil || !ok {
				t.Fatalf("col=%s enc=%v hasSel=%v: ok=%v err=%v", spec[col].Name, vs.ColEncoding(col), hasSel, ok, err)
			}
			if got.Count != want.Count || got.Sum != want.Sum || got.Min != want.Min || got.Max != want.Max || got.HasValue != want.HasValue || got.Overflow != want.Overflow {
				t.Fatalf("col=%s hasSel=%v got=%+v want=%+v", spec[col].Name, hasSel, got, want)
			}
			// Warm 0-alloc check.
			if a := testing.AllocsPerRun(50, func() {
				g, ok2, e2 := vs.AggEncodedInt64(col, sel, hasSel, true, &sc)
				if e2 != nil || !ok2 || g.Count != want.Count {
					t.Fatalf("warm col=%s failed: %+v %v %v", spec[col].Name, g, ok2, e2)
				}
			}); a != 0 {
				t.Fatalf("col=%s hasSel=%v warm allocs=%.2f want 0", spec[col].Name, hasSel, a)
			}
		}
	}

	// Overflow check on constant math.MaxInt64.
	_, ovs := encodeWave3Stripe(t, []ColSpec{{Name: "ov", Type: TypeInt64}}, func(wb *WideBatch) {
		wb.Cols[0].AppendInt64(math.MaxInt64)
		wb.Cols[0].AppendInt64(math.MaxInt64)
		wb.Rows = 2
	})
	or, ok, err := ovs.AggEncodedInt64(0, nil, false, true, &sc)
	if err != nil || !ok || !or.Overflow {
		t.Fatalf("expected overflow=true on 2*MaxInt64, got=%+v ok=%v err=%v", or, ok, err)
	}
}

func TestWave3GroupByEncodedDictWithNullAndSel(t *testing.T) {
	const rows = 256
	spec := []ColSpec{
		{Name: "region", Type: TypeBytes},
		{Name: "cents", Type: TypeInt64},
		{Name: "score", Type: TypeFloat64},
	}
	regions := []string{"eu", "us", "ap", "sa"}
	_, vs := encodeWave3Stripe(t, spec, func(wb *WideBatch) {
		for r := range rows {
			if r%11 == 0 {
				wb.Cols[0].AppendNull()
			} else {
				wb.Cols[0].AppendBytes([]byte(regions[r%len(regions)]))
			}
			if r%13 == 0 {
				wb.Cols[1].AppendNull()
			} else {
				wb.Cols[1].AppendInt64(int64(100 + (r*17)%500))
			}
			if r%15 == 0 {
				wb.Cols[2].AppendNull()
			} else {
				wb.Cols[2].AppendFloat64(float64(r%10) * 1.25)
			}
		}
		wb.Rows = rows
	})
	var decoded Batch
	var sc CompressedOpScratch
	if err := vs.DecodeWideChunkWithScratchInto(&decoded, 0, rows, []int{0, 1, 2}, &sc); err != nil {
		t.Fatal(err)
	}
	sel := []uint32{0, 1, 2, 11, 13, 22, 50, 100, 110, 255}
	for _, hasSel := range []bool{false, true} {
		for _, tc := range []struct {
			name   string
			aggCol int
			op     DictAggOp
		}{
			{"count_star", -1, DictAggCount},
			{"count_cents", 1, DictAggCount},
			{"sum_i64", 1, DictAggSumInt64},
			{"min_i64", 1, DictAggMinInt64},
			{"max_i64", 1, DictAggMaxInt64},
			{"sum_f64", 2, DictAggSumFloat64},
			{"min_f64", 2, DictAggMinFloat64},
			{"max_f64", 2, DictAggMaxFloat64},
		} {
			out, gv, ng, hasNull, overflow, ok, err := vs.GroupByEncodedDict(0, tc.aggCol, tc.op, sel, hasSel, nil, &sc)
			if err != nil || !ok || overflow {
				t.Fatalf("%s hasSel=%v: ok=%v ov=%v err=%v", tc.name, hasSel, ok, overflow, err)
			}
			wantCnt := map[string]uint64{}
			wantI64 := map[string]int64{}
			wantF64 := map[string]float64{}
			var wantNullCnt uint64
			var wantNullI64 int64
			var wantNullF64 float64
			for r := range rows {
				if hasSel && !slices.Contains(sel, uint32(r)) {
					continue
				}
				if tc.aggCol >= 0 && decoded.Cols[tc.aggCol].IsNull(r) {
					continue
				}
				if decoded.Cols[0].IsNull(r) {
					if tc.op >= DictAggSumInt64 && tc.op <= DictAggMaxInt64 {
						wantNullI64, _ = combineInt64Agg(tc.op, wantNullI64, decoded.Cols[tc.aggCol].I64[r], wantNullCnt)
					} else if tc.op >= DictAggSumFloat64 {
						wantNullF64, _ = combineFloat64Agg(tc.op, wantNullF64, decoded.Cols[tc.aggCol].F64[r], wantNullCnt)
					}
					wantNullCnt++
					continue
				}
				k := string(decoded.Cols[0].Bytes(r))
				c := wantCnt[k]
				if tc.op >= DictAggSumInt64 && tc.op <= DictAggMaxInt64 {
					wantI64[k], _ = combineInt64Agg(tc.op, wantI64[k], decoded.Cols[tc.aggCol].I64[r], c)
				} else if tc.op >= DictAggSumFloat64 {
					wantF64[k], _ = combineFloat64Agg(tc.op, wantF64[k], decoded.Cols[tc.aggCol].F64[r], c)
				}
				wantCnt[k] = c + 1
			}
			if hasNull != (wantNullCnt > 0) || ng.Count != wantNullCnt {
				t.Fatalf("%s hasSel=%v null got=(%v,%+v) wantCnt=%d", tc.name, hasSel, hasNull, ng, wantNullCnt)
			}
			if hasNull && tc.op >= DictAggSumInt64 && tc.op <= DictAggMaxInt64 && ng.IntVal != wantNullI64 {
				t.Fatalf("%s hasSel=%v null int got=%d want=%d", tc.name, hasSel, ng.IntVal, wantNullI64)
			}
			if hasNull && tc.op >= DictAggSumFloat64 && ng.FloatVal != wantNullF64 {
				t.Fatalf("%s hasSel=%v null f64 got=%v want=%v", tc.name, hasSel, ng.FloatVal, wantNullF64)
			}
			if len(out) != len(wantCnt) {
				t.Fatalf("%s hasSel=%v groups len=%d want=%d", tc.name, hasSel, len(out), len(wantCnt))
			}
			for _, g := range out {
				k := string(gv.BytesAt(g.Code))
				if g.Count != wantCnt[k] {
					t.Fatalf("%s hasSel=%v key=%q cnt=%d want=%d", tc.name, hasSel, k, g.Count, wantCnt[k])
				}
				if tc.op >= DictAggSumInt64 && tc.op <= DictAggMaxInt64 && g.IntVal != wantI64[k] {
					t.Fatalf("%s hasSel=%v key=%q int=%d want=%d", tc.name, hasSel, k, g.IntVal, wantI64[k])
				}
				if tc.op >= DictAggSumFloat64 && g.FloatVal != wantF64[k] {
					t.Fatalf("%s hasSel=%v key=%q f64=%v want=%v", tc.name, hasSel, k, g.FloatVal, wantF64[k])
				}
			}
		}
	}
}

func TestWave3FilterBoolAndInAndGathers(t *testing.T) {
	const rows = 257
	spec := []ColSpec{
		{Name: "b_raw", Type: TypeBool},
		{Name: "b_const", Type: TypeBool},
		{Name: "b_rle", Type: TypeBool},
		{Name: "status", Type: TypeBytes},
		{Name: "tier", Type: TypeInt64},
		{Name: "sku", Type: TypeBytes},
	}
	statuses := []string{"paid", "pending", "failed", "settled", "refund"}
	skus := []string{"s0", "s1", "s2", "s3"}
	_, vs := encodeWave3Stripe(t, spec, func(wb *WideBatch) {
		for r := range rows {
			if r%29 == 0 {
				wb.Cols[0].AppendNull()
			} else {
				wb.Cols[0].AppendBool((r*7+3)%3 == 0)
			}
			wb.Cols[1].AppendBool(true)
			wb.Cols[2].AppendBool(r >= 100 && r < 200)
			if r%17 == 0 {
				wb.Cols[3].AppendNull()
			} else {
				wb.Cols[3].AppendBytes([]byte(statuses[r%len(statuses)]))
			}
			if r%19 == 0 {
				wb.Cols[4].AppendNull()
			} else {
				wb.Cols[4].AppendInt64(int64(10 + (r%5)*10))
			}
			wb.Cols[5].AppendBytes([]byte(skus[r%len(skus)]))
		}
		wb.Rows = rows
	})
	var decoded Batch
	var sc CompressedOpScratch
	if err := vs.DecodeWideChunkWithScratchInto(&decoded, 0, rows, []int{0, 1, 2, 3, 4, 5}, &sc); err != nil {
		t.Fatal(err)
	}
	var got []uint32
	for _, col := range []int{0, 1, 2} {
		for _, wantBool := range []bool{true, false} {
			var want []uint32
			for r := range rows {
				if !decoded.Cols[col].IsNull(r) && decoded.Cols[col].Bool(r) == wantBool {
					want = append(want, uint32(r))
				}
			}
			var ok bool
			var err error
			got, ok, err = vs.FilterBoolEq(col, wantBool, got, &sc)
			if err != nil || !ok || !slices.Equal(got, want) {
				t.Fatalf("FilterBoolEq col=%d wantBool=%v ok=%v err=%v got=%v want=%v", col, wantBool, ok, err, got, want)
			}
			if a := testing.AllocsPerRun(50, func() {
				got, _, _ = vs.FilterBoolEq(col, wantBool, got, &sc)
			}); a != 0 {
				t.Fatalf("FilterBoolEq warm allocs=%.2f want 0", a)
			}
		}
	}
	inBytes := [][]byte{[]byte("paid"), []byte("settled")}
	var wantB []uint32
	for r := range rows {
		if !decoded.Cols[3].IsNull(r) && bytesInList(decoded.Cols[3].Bytes(r), inBytes) {
			wantB = append(wantB, uint32(r))
		}
	}
	got, ok, err := vs.FilterDictInBytes(3, inBytes, got, &sc)
	if err != nil || !ok || !slices.Equal(got, wantB) {
		t.Fatalf("FilterDictInBytes ok=%v err=%v got=%v want=%v", ok, err, got, wantB)
	}
	inI64 := []int64{20, 40, 999}
	var wantI []uint32
	for r := range rows {
		if !decoded.Cols[4].IsNull(r) && int64InList(decoded.Cols[4].I64[r], inI64) {
			wantI = append(wantI, uint32(r))
		}
	}
	got, ok, err = vs.FilterInt64In(4, inI64, got, &sc)
	if err != nil || !ok || !slices.Equal(got, wantI) {
		t.Fatalf("FilterInt64In ok=%v err=%v got=%v want=%v", ok, err, got, wantI)
	}
	if a := testing.AllocsPerRun(50, func() {
		got, _, _ = vs.FilterDictInBytes(3, inBytes, got, &sc)
		got, _, _ = vs.FilterInt64In(4, inI64, got, &sc)
	}); a != 0 {
		t.Fatalf("FilterIn warm allocs=%.2f want 0", a)
	}

	// Test ExtractFactJoinWeightsInto + GatherDictLikeCodesInto + GatherEncodedInt64Into.
	var dv DictLikeView
	okD, err := vs.OpenDictLikeView(5, &dv, &sc)
	if err != nil || !okD {
		t.Fatalf("OpenDictLikeView: %v %v", okD, err)
	}
	freq := make([]uint64, dv.DictCount())
	for d := range dv.DictCount() {
		switch string(dv.BytesAt(uint32(d))) {
		case "s1":
			freq[d] = 3
		case "s3":
			freq[d] = 7
		}
	}
	mRows, mWeights, _, ok, err := vs.ExtractFactJoinWeightsInto(5, got, true, freq, nil, nil, &sc)
	if err != nil || !ok {
		t.Fatalf("ExtractFactJoinWeightsInto: %v %v", ok, err)
	}
	gv, gCodes, gNulls, _, okG, err := vs.GatherDictLikeCodesInto(3, mRows, nil, nil, &sc)
	if err != nil || !okG {
		t.Fatalf("GatherDictLikeCodesInto: %v %v", okG, err)
	}
	tVals, tNulls, _, _, okT, err := vs.GatherEncodedInt64Into(4, mRows, nil, nil, &sc)
	if err != nil || !okT {
		t.Fatalf("GatherEncodedInt64Into: %v %v", okT, err)
	}
	for i, r := range mRows {
		sku := string(decoded.Cols[5].Bytes(int(r)))
		wantW := uint64(0)
		if sku == "s1" {
			wantW = 3
		} else if sku == "s3" {
			wantW = 7
		}
		if mWeights[i] != wantW {
			t.Fatalf("row %d weight got=%d want=%d", r, mWeights[i], wantW)
		}
		if (gNulls[i] != 0) != decoded.Cols[3].IsNull(int(r)) {
			t.Fatalf("row %d status null mismatch", r)
		}
		if gNulls[i] == 0 && string(gv.BytesAt(gCodes[i])) != string(decoded.Cols[3].Bytes(int(r))) {
			t.Fatalf("row %d status value mismatch", r)
		}
		if (tNulls[i] != 0) != decoded.Cols[4].IsNull(int(r)) {
			t.Fatalf("row %d tier null mismatch", r)
		}
		if tNulls[i] == 0 && tVals[i] != decoded.Cols[4].I64[int(r)] {
			t.Fatalf("row %d tier value mismatch", r)
		}
	}
	if a := testing.AllocsPerRun(50, func() {
		var e error
		mRows, mWeights, _, _, e = vs.ExtractFactJoinWeightsInto(5, got, true, freq, mRows, mWeights, &sc)
		if e != nil {
			t.Fatal(e)
		}
		_, gCodes, gNulls, _, _, e = vs.GatherDictLikeCodesInto(3, mRows, gCodes, gNulls, &sc)
		if e != nil {
			t.Fatal(e)
		}
		tVals, tNulls, _, _, _, e = vs.GatherEncodedInt64Into(4, mRows, tVals, tNulls, &sc)
		if e != nil {
			t.Fatal(e)
		}
	}); a != 0 {
		t.Fatalf("gather pipeline warm allocs=%.2f want 0", a)
	}
}

func FuzzAggAndGroupByEncoded(f *testing.F) {
	f.Add(uint8(32), uint8(5), uint8(3), int64(10))
	f.Add(uint8(128), uint8(1), uint8(7), int64(-100))
	f.Add(uint8(1), uint8(0), uint8(2), int64(math.MaxInt64))

	f.Fuzz(func(t *testing.T, rawN, rawK, rawM uint8, seed int64) {
		n := 1 + int(rawN%128)
		k := 1 + int(rawK%8)
		m := int(rawM%16) + 1
		spec := []ColSpec{
			{Name: "g", Type: TypeBytes},
			{Name: "v", Type: TypeInt64},
			{Name: "b", Type: TypeBool},
		}
		_, vs := encodeWave3Stripe(t, spec, func(wb *WideBatch) {
			for r := range n {
				if (seed+int64(r))%7 == 0 {
					wb.Cols[0].AppendNull()
				} else {
					wb.Cols[0].AppendBytes([]byte(fmt.Sprintf("g%d", (r*3)%k)))
				}
				if (seed+int64(r))%11 == 0 {
					wb.Cols[1].AppendNull()
				} else {
					wb.Cols[1].AppendInt64(seed/1024 + int64((r*13)%m))
				}
				if (seed+int64(r))%9 == 0 {
					wb.Cols[2].AppendNull()
				} else {
					wb.Cols[2].AppendBool((r+int(rawM))%2 == 0)
				}
			}
			wb.Rows = n
		})
		var decoded Batch
		var sc CompressedOpScratch
		if err := vs.DecodeWideChunkWithScratchInto(&decoded, 0, n, []int{0, 1, 2}, &sc); err != nil {
			t.Fatal(err)
		}
		got, ok, err := vs.AggEncodedInt64(1, nil, false, true, &sc)
		if err != nil {
			t.Fatalf("AggEncodedInt64 err: %v", err)
		}
		if ok && !got.Overflow {
			var want EncodedInt64AggResult
			for r := range n {
				if !decoded.Cols[1].IsNull(r) {
					want.addVal(decoded.Cols[1].I64[r], 1, true)
				}
			}
			if got.Count != want.Count || got.Sum != want.Sum || got.Min != want.Min || got.Max != want.Max {
				t.Fatalf("Agg mismatch got=%+v want=%+v", got, want)
			}
		}
		bGot, bOK, bErr := vs.FilterBoolEq(2, true, nil, &sc)
		if bErr != nil || !bOK {
			t.Fatalf("FilterBoolEq: ok=%v err=%v", bOK, bErr)
		}
		var bWant []uint32
		for r := range n {
			if !decoded.Cols[2].IsNull(r) && decoded.Cols[2].Bool(r) {
				bWant = append(bWant, uint32(r))
			}
		}
		if !slices.Equal(bGot, bWant) {
			t.Fatalf("FilterBoolEq mismatch got=%v want=%v", bGot, bWant)
		}
	})
}

func BenchmarkWave3EncodedOps(b *testing.B) {
	const rows = MaxBatchRows
	spec := []ColSpec{
		{Name: "rle", Type: TypeInt64},
		{Name: "region", Type: TypeBytes},
		{Name: "cents", Type: TypeInt64},
	}
	regions := []string{"eu", "us", "ap", "sa", "af", "oc", "na", "me"}
	_, vs := encodeWave3Stripe(b, spec, func(wb *WideBatch) {
		for r := range rows {
			wb.Cols[0].AppendInt64(int64(r / 256))
			wb.Cols[1].AppendBytes([]byte(regions[r%len(regions)]))
			wb.Cols[2].AppendInt64(int64(100 + (r*37)%10000))
		}
		wb.Rows = rows
	})
	var sc CompressedOpScratch
	b.Run("AggEncodedInt64_RLE_4096", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			res, ok, err := vs.AggEncodedInt64(0, nil, false, true, &sc)
			if err != nil || !ok || res.Overflow {
				b.Fatalf("agg: %+v %v %v", res, ok, err)
			}
		}
	})
	b.Run("DecodeWideChunk_Sum_RLE_4096", func(b *testing.B) {
		var dst Batch
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			var sum int64
			if err := vs.DecodeWideChunkWithScratchInto(&dst, 0, rows, []int{0}, &sc); err != nil {
				b.Fatal(err)
			}
			for _, v := range dst.Cols[0].I64 {
				sum += v
			}
			_ = sum
		}
	})
	b.Run("GroupByEncodedDict_CountStar_4096", func(b *testing.B) {
		var dst []DictGroupAgg
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			var ok bool
			var err error
			dst, _, _, _, _, ok, err = vs.GroupByEncodedDict(1, -1, DictAggCount, nil, false, dst, &sc)
			if err != nil || !ok {
				b.Fatalf("groupby: %v %v", ok, err)
			}
		}
	})
}
