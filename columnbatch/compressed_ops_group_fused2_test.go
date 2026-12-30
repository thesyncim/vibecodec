package columnbatch

import (
	"math"
	"testing"
)

func TestFusedEncodedDict2ColGroupAggInt64Parity(t *testing.T) {
	const n = 2048
	spec := []ColSpec{
		{Name: "g0_dict", Type: TypeBytes},
		{Name: "g1_rle", Type: TypeBytes},
		{Name: "g0_nulls", Type: TypeBytes},
		{Name: "g1_nulls", Type: TypeBytes},
		{Name: "val_for", Type: TypeInt64},
		{Name: "val_dod", Type: TypeInt64},
		{Name: "val_nulls", Type: TypeInt64},
	}
	var wb WideBatch
	wb.ResetSchema(spec...)
	nw := NullWords(n)
	for i := range wb.Cols {
		wb.Cols[i].Nulls = make([]uint64, nw)
		wb.Cols[i].Rows = n
		if spec[i].Type == TypeBytes {
			wb.Cols[i].Refs = make([]uint64, n)
		} else {
			wb.Cols[i].I64 = make([]int64, n)
		}
	}
	wb.Rows = n
	regs := []string{"eu-west", "eu-central", "us-east", "ap-south"}
	statuses := []string{"paid", "settled", "pending", "refunded"}
	setStr := func(ci, r int, s string) {
		off := len(wb.Cols[ci].Arena)
		wb.Cols[ci].Arena = append(wb.Cols[ci].Arena, s...)
		wb.Cols[ci].Refs[r] = PackRef(off, len(s))
	}
	dodVal := int64(1_000_000_000)
	for r := range n {
		setStr(0, r, regs[int((uint64(r)*2654435761)%uint64(len(regs)))])
		setStr(1, r, statuses[(r/64)%len(statuses)])
		setStr(2, r, regs[r%len(regs)])
		if r%11 == 0 {
			wb.Cols[2].SetNull(r)
		}
		setStr(3, r, statuses[(r/32)%len(statuses)])
		if r%17 == 0 {
			wb.Cols[3].SetNull(r)
		}
		wb.Cols[4].I64[r] = 100 + int64((uint64(r)*2654435761)%500)
		dodVal += 10_000_000 + int64(r%3)
		if r == 200 || r == 1000 {
			dodVal += 1_000_000_000_000
		}
		wb.Cols[5].I64[r] = dodVal
		wb.Cols[6].I64[r] = int64((r/16)%7 - 3)
		if r%13 == 0 {
			wb.Cols[6].SetNull(r)
		}
	}
	_, vs := encodeTestWideStripe(t, &wb)

	var sc CompressedOpScratch
	var slots []FusedWeightedGroupSlot
	var touched []uint32

	sels := []struct {
		name   string
		sel    []uint32
		hasSel bool
	}{
		{"all", nil, false},
		{"sparse", []uint32{0, 11, 17, 63, 64, 128, 333, 1024, 2047}, true},
		{"empty", []uint32{}, true},
	}

	g0Cols := []int{0, 2}
	g1Cols := []int{1, 3}
	valCols := []int{-1, 4, 5, 6}

	for _, g0 := range g0Cols {
		for _, g1 := range g1Cols {
			for _, vc := range valCols {
				for _, scase := range sels {
					var gView0, gView1 DictLikeView
					var hn0, hn1, ov, ok bool
					var ns0, ns1, stride1 uint32
					var err error
					slots, touched, gView0, gView1, hn0, hn1, ns0, ns1, stride1, _, ov, ok, err = vs.FusedEncodedDict2ColGroupAggInt64(
						g0, g1, vc, scase.sel, scase.hasSel, true, true, true, slots, touched, &sc,
					)
					if err != nil || !ok || ov {
						t.Fatalf("g0=%d g1=%d vc=%d sel=%s err=%v ok=%v ov=%v", g0, g1, vc, scase.name, err, ok, ov)
					}

					type pairKey struct{ k0, k1 string }
					ref := make(map[pairKey]*refGroupSlot)
					addRef := func(r int) {
						k0 := "<NULL>"
						if !wb.Cols[g0].IsNull(r) {
							off, ln := UnpackRef(wb.Cols[g0].Refs[r])
							k0 = string(wb.Cols[g0].Arena[off : off+ln])
						}
						k1 := "<NULL>"
						if !wb.Cols[g1].IsNull(r) {
							off, ln := UnpackRef(wb.Cols[g1].Refs[r])
							k1 = string(wb.Cols[g1].Arena[off : off+ln])
						}
						pk := pairKey{k0, k1}
						st := ref[pk]
						if st == nil {
							st = &refGroupSlot{}
							ref[pk] = st
						}
						st.rowCount++
						if vc < 0 || wb.Cols[vc].IsNull(r) {
							return
						}
						v := wb.Cols[vc].I64[r]
						st.valCount++
						st.sum += v
						if !st.hasVal {
							st.minVal, st.maxVal, st.hasVal = v, v, true
						} else {
							st.minVal = min(st.minVal, v)
							st.maxVal = max(st.maxVal, v)
						}
					}
					if scase.hasSel {
						for _, pr := range scase.sel {
							addRef(int(pr))
						}
					} else {
						for r := range n {
							addRef(r)
						}
					}
					if len(touched) != len(ref) {
						t.Fatalf("g0=%d g1=%d vc=%d sel=%s groups=%d want=%d", g0, g1, vc, scase.name, len(touched), len(ref))
					}
					for _, sl := range touched {
						c0, c1 := sl/stride1, sl%stride1
						k0 := "<NULL>"
						if !(hn0 && c0 == ns0) {
							k0 = string(gView0.BytesAt(c0))
						}
						k1 := "<NULL>"
						if !(hn1 && c1 == ns1) {
							k1 = string(gView1.BytesAt(c1))
						}
						want := ref[pairKey{k0, k1}]
						got := slots[sl]
						if want == nil || got.RowCount != want.rowCount {
							t.Fatalf("g0=%d g1=%d vc=%d sel=%s key=(%s,%s) got=%+v want=%+v", g0, g1, vc, scase.name, k0, k1, got, want)
						}
						if vc >= 0 && (got.ValCount != want.valCount || got.Sum != want.sum || got.HasVal != want.hasVal || (want.hasVal && (got.Min != want.minVal || got.Max != want.maxVal))) {
							t.Fatalf("g0=%d g1=%d vc=%d sel=%s key=(%s,%s) got=%+v want=%+v", g0, g1, vc, scase.name, k0, k1, got, *want)
						}
					}
				}
			}
		}
	}
}

func TestFusedEncodedDict2ColGroupAggInt64OverflowAndZeroAlloc(t *testing.T) {
	const n = 1024
	spec := []ColSpec{
		{Name: "g0", Type: TypeBytes},
		{Name: "g1", Type: TypeBytes},
		{Name: "val", Type: TypeInt64},
	}
	var wb WideBatch
	wb.ResetSchema(spec...)
	nw := NullWords(n)
	for i := range wb.Cols {
		wb.Cols[i].Nulls = make([]uint64, nw)
		wb.Cols[i].Rows = n
		if spec[i].Type == TypeBytes {
			wb.Cols[i].Refs = make([]uint64, n)
		} else {
			wb.Cols[i].I64 = make([]int64, n)
		}
	}
	wb.Rows = n
	g0s := []string{"eu", "us", "ap", "sa"}
	g1s := []string{"paid", "settled", "pending", "refunded"}
	for r := range n {
		s0 := g0s[int((uint64(r)*2654435761)%4)]
		off0 := len(wb.Cols[0].Arena)
		wb.Cols[0].Arena = append(wb.Cols[0].Arena, s0...)
		wb.Cols[0].Refs[r] = PackRef(off0, len(s0))
		s1 := g1s[int((uint64(r)*40503)%4)]
		off1 := len(wb.Cols[1].Arena)
		wb.Cols[1].Arena = append(wb.Cols[1].Arena, s1...)
		wb.Cols[1].Refs[r] = PackRef(off1, len(s1))
		wb.Cols[2].I64[r] = math.MaxInt64 / 4
	}
	_, vs := encodeTestWideStripe(t, &wb)
	var sc CompressedOpScratch
	var slots []FusedWeightedGroupSlot
	var touched []uint32
	_, _, _, _, _, _, _, _, _, _, ov, ok, err := vs.FusedEncodedDict2ColGroupAggInt64(0, 1, 2, nil, false, true, false, false, slots, touched, &sc)
	if err != nil || !ok || !ov {
		t.Fatalf("expected overflow=true ok=true err=nil, got ov=%v ok=%v err=%v", ov, ok, err)
	}

	for r := range n {
		wb.Cols[2].I64[r] = 100 + int64((uint64(r)*2654435761)%400)
	}
	_, vs2 := encodeTestWideStripe(t, &wb)
	allocs := testing.AllocsPerRun(50, func() {
		var ok2, ov2 bool
		var e2 error
		slots, touched, _, _, _, _, _, _, _, _, ov2, ok2, e2 = vs2.FusedEncodedDict2ColGroupAggInt64(0, 1, 2, nil, false, true, true, true, slots, touched, &sc)
		if e2 != nil || !ok2 || ov2 {
			t.Fatalf("unexpected err=%v ok=%v ov=%v", e2, ok2, ov2)
		}
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs/op warm, got %v", allocs)
	}
}

func BenchmarkFusedEncodedDict2ColGroupAggInt64(b *testing.B) {
	const n = 16384
	spec := []ColSpec{
		{Name: "g0", Type: TypeBytes},
		{Name: "g1", Type: TypeBytes},
		{Name: "val", Type: TypeInt64},
	}
	var wb WideBatch
	wb.ResetSchema(spec...)
	nw := NullWords(n)
	for i := range wb.Cols {
		wb.Cols[i].Nulls = make([]uint64, nw)
		wb.Cols[i].Rows = n
		if spec[i].Type == TypeBytes {
			wb.Cols[i].Refs = make([]uint64, n)
		} else {
			wb.Cols[i].I64 = make([]int64, n)
		}
	}
	wb.Rows = n
	g0s := []string{"eu", "us", "ap", "sa"}
	g1s := []string{"paid", "settled", "pending", "refunded"}
	for r := range n {
		s0 := g0s[int((uint64(r)*2654435761)%4)]
		off0 := len(wb.Cols[0].Arena)
		wb.Cols[0].Arena = append(wb.Cols[0].Arena, s0...)
		wb.Cols[0].Refs[r] = PackRef(off0, len(s0))
		s1 := g1s[int((uint64(r)*40503)%4)]
		off1 := len(wb.Cols[1].Arena)
		wb.Cols[1].Arena = append(wb.Cols[1].Arena, s1...)
		wb.Cols[1].Refs[r] = PackRef(off1, len(s1))
		wb.Cols[2].I64[r] = 100 + int64((uint64(r)*2654435761)%500)
	}
	var buf []byte
	buf, err := EncodeWideStripe(buf, &wb)
	if err != nil {
		b.Fatal(err)
	}
	var vs VerifiedStripe
	if err := OpenVerifiedStripe(buf, &vs); err != nil {
		b.Fatal(err)
	}
	var sc CompressedOpScratch
	var slots []FusedWeightedGroupSlot
	var touched []uint32
	b.ReportAllocs()
	for b.Loop() {
		var ok, ov bool
		slots, touched, _, _, _, _, _, _, _, _, ov, ok, err = vs.FusedEncodedDict2ColGroupAggInt64(0, 1, 2, nil, false, true, true, true, slots, touched, &sc)
		if err != nil || !ok || ov {
			b.Fatalf("err=%v ok=%v ov=%v", err, ok, ov)
		}
	}
}
