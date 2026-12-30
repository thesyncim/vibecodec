package columnbatch

import (
	"math"
	"testing"
)

func encodeTestWideStripe(t *testing.T, wb *WideBatch) ([]byte, VerifiedStripe) {
	t.Helper()
	var buf []byte
	buf, err := EncodeWideStripe(buf, wb)
	if err != nil {
		t.Fatalf("EncodeWideStripe: %v", err)
	}
	var vs VerifiedStripe
	if err := OpenVerifiedStripe(buf, &vs); err != nil {
		t.Fatalf("OpenVerifiedStripe: %v", err)
	}
	return buf, vs
}

type refGroupSlot struct {
	rowCount uint64
	valCount uint64
	sum      int64
	minVal   int64
	maxVal   int64
	hasVal   bool
}

func TestFusedEncodedDictGroupAggInt64Parity(t *testing.T) {
	const n = 2048
	spec := []ColSpec{
		{Name: "grp_rle", Type: TypeBytes},
		{Name: "grp_dict", Type: TypeBytes},
		{Name: "grp_const", Type: TypeBytes},
		{Name: "val_rle", Type: TypeInt64},
		{Name: "val_for", Type: TypeInt64},
		{Name: "val_dod", Type: TypeInt64},
		{Name: "val_const", Type: TypeInt64},
		{Name: "val_nulls", Type: TypeInt64},
		{Name: "grp_nulls", Type: TypeBytes},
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
	regs := []string{"eu-west", "eu-central", "us-east", "ap-south", "sa-east", "af-south"}
	setStr := func(ci, r int, s string) {
		off := len(wb.Cols[ci].Arena)
		wb.Cols[ci].Arena = append(wb.Cols[ci].Arena, s...)
		wb.Cols[ci].Refs[r] = PackRef(off, len(s))
	}
	setNull := func(ci, r int) {
		wb.Cols[ci].SetNull(r)
	}
	dodVal := int64(1_000_000_000)
	for r := range n {
		setStr(0, r, regs[(r/64)%4])
		setStr(1, r, regs[int((uint64(r)*2654435761)%uint64(len(regs)))])
		setStr(2, r, "only")
		wb.Cols[3].I64[r] = int64((r/96)%7+1) * 100
		wb.Cols[4].I64[r] = 500 + int64((uint64(r)*2654435761)%500)
		dodVal += 10_000_000 + int64(r%3)
		if r == 200 || r == 1000 {
			dodVal += 1_000_000_000_000
		}
		wb.Cols[5].I64[r] = dodVal
		wb.Cols[6].I64[r] = 42
		wb.Cols[7].I64[r] = int64((r/32)%5 - 2)
		if r%7 == 0 {
			setNull(7, r)
		}
		setStr(8, r, regs[(r/32)%3])
		if r%11 == 0 {
			setNull(8, r)
		}
	}

	_, vs := encodeTestWideStripe(t, &wb)
	if vs.ColEncoding(0) != EncRLE || vs.ColEncoding(1) != EncDict || vs.ColEncoding(2) != EncConst {
		t.Fatalf("unexpected group encodings: %v %v %v", vs.ColEncoding(0), vs.ColEncoding(1), vs.ColEncoding(2))
	}
	if vs.ColEncoding(3) != EncRLE || vs.ColEncoding(4) != EncDeltaFOR || vs.ColEncoding(5) != EncDoD || vs.ColEncoding(6) != EncConst {
		t.Fatalf("unexpected val encodings: %v %v %v %v", vs.ColEncoding(3), vs.ColEncoding(4), vs.ColEncoding(5), vs.ColEncoding(6))
	}

	var sc CompressedOpScratch
	var dstSlots []FusedWeightedGroupSlot
	var dstTouched []uint32

	sels := []struct {
		name   string
		sel    []uint32
		hasSel bool
	}{
		{"all", nil, false},
		{"sparse", []uint32{0, 7, 11, 63, 64, 128, 333, 1024, 2047}, true},
		{"empty", []uint32{}, true},
	}

	grpCols := []int{0, 1, 2, 8}
	valCols := []int{-1, 3, 4, 5, 6, 7}

	for _, gc := range grpCols {
		for _, vc := range valCols {
			for _, scase := range sels {
				slots, touched, gView, hasNull, nullSlot, _, overflow, ok, err := vs.FusedEncodedDictGroupAggInt64(
					gc, vc, scase.sel, scase.hasSel, true, true, true, dstSlots, dstTouched, &sc,
				)
				dstSlots, dstTouched = slots, touched
				if err != nil {
					t.Fatalf("gc=%d vc=%d sel=%s err=%v", gc, vc, scase.name, err)
				}
				if !ok || overflow {
					t.Fatalf("gc=%d vc=%d sel=%s ok=%v overflow=%v", gc, vc, scase.name, ok, overflow)
				}

				ref := make(map[string]*refGroupSlot)
				addRef := func(r int) {
					key := "<NULL>"
					if (wb.Cols[gc].Nulls[r>>6]>>uint(r&63))&1 == 0 {
						refB := wb.Cols[gc].Refs[r]
						off, ln := UnpackRef(refB)
						key = string(wb.Cols[gc].Arena[off : off+ln])
					}
					st := ref[key]
					if st == nil {
						st = &refGroupSlot{}
						ref[key] = st
					}
					st.rowCount++
					if vc < 0 {
						return
					}
					if (wb.Cols[vc].Nulls[r>>6]>>uint(r&63))&1 != 0 {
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
					t.Fatalf("gc=%d vc=%d sel=%s groups=%d want=%d", gc, vc, scase.name, len(touched), len(ref))
				}
				for _, sl := range touched {
					key := "<NULL>"
					if !(hasNull && sl == nullSlot) {
						key = string(gView.BytesAt(sl))
					}
					want := ref[key]
					got := slots[sl]
					if want == nil {
						t.Fatalf("gc=%d vc=%d sel=%s unexpected group %q", gc, vc, scase.name, key)
					}
					if got.RowCount != want.rowCount {
						t.Fatalf("gc=%d vc=%d sel=%s key=%q rowCount=%d want=%d", gc, vc, scase.name, key, got.RowCount, want.rowCount)
					}
					if vc >= 0 {
						if got.ValCount != want.valCount || got.Sum != want.sum || got.HasVal != want.hasVal {
							t.Fatalf("gc=%d vc=%d sel=%s key=%q got=%+v want=%+v", gc, vc, scase.name, key, got, *want)
						}
						if want.hasVal && (got.Min != want.minVal || got.Max != want.maxVal) {
							t.Fatalf("gc=%d vc=%d sel=%s key=%q minmax got=(%d,%d) want=(%d,%d)", gc, vc, scase.name, key, got.Min, got.Max, want.minVal, want.maxVal)
						}
					}
				}
			}
		}
	}
}

func TestFusedEncodedDictGroupAggInt64OverflowAndZeroAlloc(t *testing.T) {
	const n = 512
	spec := []ColSpec{
		{Name: "grp", Type: TypeBytes},
		{Name: "val", Type: TypeInt64},
	}
	var wb WideBatch
	wb.ResetSchema(spec...)
	nw := NullWords(n)
	wb.Cols[0].Nulls = make([]uint64, nw)
	wb.Cols[0].Refs = make([]uint64, n)
	wb.Cols[0].Rows = n
	wb.Cols[1].Nulls = make([]uint64, nw)
	wb.Cols[1].I64 = make([]int64, n)
	wb.Cols[1].Rows = n
	wb.Rows = n
	for r := range n {
		s := "a"
		if r%2 == 1 {
			s = "b"
		}
		off := len(wb.Cols[0].Arena)
		wb.Cols[0].Arena = append(wb.Cols[0].Arena, s...)
		wb.Cols[0].Refs[r] = PackRef(off, len(s))
		wb.Cols[1].I64[r] = math.MaxInt64 / 4
	}
	_, vs := encodeTestWideStripe(t, &wb)
	var sc CompressedOpScratch
	var slots []FusedWeightedGroupSlot
	var touched []uint32
	_, _, _, _, _, _, overflow, ok, err := vs.FusedEncodedDictGroupAggInt64(0, 1, nil, false, true, false, false, slots, touched, &sc)
	if err != nil || !ok || !overflow {
		t.Fatalf("expected overflow=true ok=true err=nil, got overflow=%v ok=%v err=%v", overflow, ok, err)
	}

	// Verify 0 allocs/op warm.
	for r := range n {
		wb.Cols[1].I64[r] = 500 + int64((uint64(r)*2654435761)%200)
	}
	_, vs2 := encodeTestWideStripe(t, &wb)
	allocs := testing.AllocsPerRun(50, func() {
		var ok2, ov2 bool
		var e2 error
		slots, touched, _, _, _, _, ov2, ok2, e2 = vs2.FusedEncodedDictGroupAggInt64(0, 1, nil, false, true, true, true, slots, touched, &sc)
		if e2 != nil || !ok2 || ov2 {
			t.Fatalf("unexpected err=%v ok=%v ov=%v", e2, ok2, ov2)
		}
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs/op warm, got %v", allocs)
	}
}

func BenchmarkFusedEncodedDictGroupAggInt64(b *testing.B) {
	const n = 16384
	spec := []ColSpec{
		{Name: "grp_rle", Type: TypeBytes},
		{Name: "val_rle", Type: TypeInt64},
		{Name: "grp_dict", Type: TypeBytes},
		{Name: "val_for", Type: TypeInt64},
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
	for r := range n {
		reg := regs[(r/64)%len(regs)]
		off := len(wb.Cols[0].Arena)
		wb.Cols[0].Arena = append(wb.Cols[0].Arena, reg...)
		wb.Cols[0].Refs[r] = PackRef(off, len(reg))
		wb.Cols[1].I64[r] = int64((r/128)%8+1) * 100
		dreg := regs[int((uint64(r)*2654435761)%uint64(len(regs)))]
		off2 := len(wb.Cols[2].Arena)
		wb.Cols[2].Arena = append(wb.Cols[2].Arena, dreg...)
		wb.Cols[2].Refs[r] = PackRef(off2, len(dreg))
		wb.Cols[3].I64[r] = 100 + int64((uint64(r)*2654435761)%500)
	}
	var buf []byte
	var err error
	buf, err = EncodeWideStripe(buf, &wb)
	if err != nil {
		b.Fatal(err)
	}
	var vs VerifiedStripe
	if err := OpenVerifiedStripe(buf, &vs); err != nil {
		b.Fatal(err)
	}
	b.Run("RLExRLE_16384", func(b *testing.B) {
		var sc CompressedOpScratch
		var slots []FusedWeightedGroupSlot
		var touched []uint32
		b.ReportAllocs()
		for b.Loop() {
			var ok, ov bool
			slots, touched, _, _, _, _, ov, ok, err = vs.FusedEncodedDictGroupAggInt64(0, 1, nil, false, true, true, true, slots, touched, &sc)
			if err != nil || !ok || ov {
				b.Fatalf("err=%v ok=%v ov=%v", err, ok, ov)
			}
		}
	})
	b.Run("DictxDeltaFOR_16384", func(b *testing.B) {
		var sc CompressedOpScratch
		var slots []FusedWeightedGroupSlot
		var touched []uint32
		b.ReportAllocs()
		for b.Loop() {
			var ok, ov bool
			slots, touched, _, _, _, _, ov, ok, err = vs.FusedEncodedDictGroupAggInt64(2, 3, nil, false, true, true, true, slots, touched, &sc)
			if err != nil || !ok || ov {
				b.Fatalf("err=%v ok=%v ov=%v", err, ok, ov)
			}
		}
	})
}
