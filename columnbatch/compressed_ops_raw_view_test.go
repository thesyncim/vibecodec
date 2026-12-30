package columnbatch

import (
	"math"
	"testing"
)

func TestVerifiedStripeRawFORView(t *testing.T) {
	for _, bw := range []int{2, 4, 8, 16, 32} {
		for _, nullable := range []bool{false, true} {
			const rows = 257
			col := Column{Name: "v", Type: TypeInt64, Rows: rows, I64: make([]int64, rows)}
			if nullable {
				col.Nulls = make([]uint64, NullWords(rows))
			}
			maxOff := int64(1) << (bw - 1)
			for i := range rows {
				if nullable && i%11 == 0 {
					col.Nulls[i>>6] |= 1 << uint(i&63)
					col.hasNulls = true
					continue
				}
				h := uint64(i*2654435761) ^ uint64(i>>2)
				off := int64(h & uint64(maxOff-1))
				if bw == 2 {
					off = int64((i * 3) & 3)
				}
				col.I64[i] = 1000 + off
			}
			wb := &WideBatch{Cols: []Column{col}, Rows: rows}
			var enc StripeEncoder
			stripe, err := enc.EncodeWideStripe(nil, wb)
			if err != nil {
				t.Fatalf("EncodeWideStripe bw=%d nullable=%v: %v", bw, nullable, err)
			}
			var vs VerifiedStripe
			if err := OpenVerifiedStripe(stripe, &vs); err != nil {
				t.Fatalf("OpenVerifiedStripe bw=%d: %v", bw, err)
			}
			if vs.Rows() != rows || vs.ColType(0) != TypeInt64 {
				t.Fatalf("metadata mismatch: rows=%d type=%v", vs.Rows(), vs.ColType(0))
			}
			rv, ok := vs.RawFORCol(0)
			if !ok {
				if vs.ColEncoding(0) == EncDeltaFOR {
					t.Skipf("bw=%d nullable=%v chose DeltaFOR mode 1", bw, nullable)
				}
				t.Fatalf("expected RawFORCol ok for bw=%d enc=%v", bw, vs.ColEncoding(0))
			}
			if rv.HasNulls != nullable || rv.Rows != rows {
				t.Fatalf("RawFORView flags mismatch: %+v", rv)
			}
			unpacked := make([]int64, rows)
			UnpackFORInt64(unpacked, rv.Packed, rv.Base, int(rv.BitWidth))
			var nullWords []uint64
			if rv.HasNulls {
				nullWords = DecodeNullWordsInto(nullWords, rv.NullData, rows)
			}
			for i := range rows {
				isNull := rv.HasNulls && (nullWords[i>>6]>>(uint(i)&63))&1 != 0
				wantNull := nullable && i%11 == 0
				if isNull != wantNull {
					t.Fatalf("bw=%d row=%d null=%v want=%v", bw, i, isNull, wantNull)
				}
				if !isNull && unpacked[i] != col.I64[i] {
					t.Fatalf("bw=%d row=%d val=%d want=%d", bw, i, unpacked[i], col.I64[i])
				}
			}
			if rv.HasNulls {
				if allocs := testing.AllocsPerRun(50, func() {
					nullWords = DecodeNullWordsInto(nullWords, rv.NullData, rows)
				}); allocs != 0 {
					t.Fatalf("DecodeNullWordsInto allocs=%.2f, want 0", allocs)
				}
			}
		}
	}

	// Verify all-null column is cleanly rejected by RawFORCol.
	colNull := Column{Name: "v", Type: TypeInt64, Rows: 64, I64: make([]int64, 64), Nulls: []uint64{^uint64(0)}, hasNulls: true}
	var enc StripeEncoder
	sNull, err := enc.EncodeWideStripe(nil, &WideBatch{Cols: []Column{colNull}, Rows: 64})
	if err != nil {
		t.Fatal(err)
	}
	var vsNull VerifiedStripe
	if err := OpenVerifiedStripe(sNull, &vsNull); err != nil {
		t.Fatal(err)
	}
	if _, ok := vsNull.RawFORCol(0); ok {
		t.Fatal("expected RawFORCol to reject all-null column")
	}
}

func TestVerifiedStripeRawALPView(t *testing.T) {
	const rows = 2048
	for _, tc := range []struct {
		name     string
		exp0     bool
		withExc  bool
		nullable bool
	}{
		{"Exp0_NoExc_NonNull", true, false, false},
		{"Exp0_NoExc_Nullable", true, false, true},
		{"Exp2_NoExc_NonNull", false, false, false},
		{"Exp2_WithExc_Nullable", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			col := Column{Name: "p", Type: TypeFloat64, Rows: rows, F64: make([]float64, rows)}
			if tc.nullable {
				col.Nulls = make([]uint64, NullWords(rows))
			}
			for i := range rows {
				if tc.nullable && i%17 == 0 {
					col.Nulls[i>>6] |= 1 << uint(i&63)
					col.hasNulls = true
					continue
				}
				if tc.withExc && i%64 == 5 {
					col.F64[i] = math.Pi * float64(i+1)
					continue
				}
				// >256 distinct values with non-monotone spread so EncALP is chosen over EncDict/EncDeltaFOR.
				h := (i*73 + 19) % 1000
				if tc.exp0 {
					col.F64[i] = float64(100 + h)
				} else {
					col.F64[i] = float64(1000+h) / 100.0
				}
			}
			var enc StripeEncoder
			stripe, err := enc.EncodeWideStripe(nil, &WideBatch{Cols: []Column{col}, Rows: rows})
			if err != nil {
				t.Fatalf("EncodeWideStripe: %v", err)
			}
			var vs VerifiedStripe
			if err := OpenVerifiedStripe(stripe, &vs); err != nil {
				t.Fatalf("OpenVerifiedStripe: %v", err)
			}
			av, ok := vs.RawALPCol(0)
			if !ok {
				if tc.exp0 && vs.ColEncoding(0) == EncDeltaFOR {
					t.Skipf("integer-valued float64 stripe chose enc=%v", vs.ColEncoding(0))
				}
				t.Fatalf("expected RawALPCol ok, enc=%v", vs.ColEncoding(0))
			}
			if av.HasNulls != tc.nullable || av.Rows != rows {
				t.Fatalf("RawALPView mismatch: %+v", av)
			}
			if tc.exp0 && (av.Exp != 0 || av.ExcCount != 0) {
				t.Fatalf("expected exp=0 exc=0, got exp=%d exc=%d", av.Exp, av.ExcCount)
			}
			if tc.withExc && av.ExcCount == 0 {
				t.Fatalf("expected exceptions > 0, got 0")
			}
			if !tc.withExc {
				unpacked := make([]int64, rows)
				UnpackFORInt64(unpacked, av.Packed, av.Base, int(av.BitWidth))
				var nw []uint64
				if av.HasNulls {
					nw = DecodeNullWordsInto(nw, av.NullData, rows)
				}
				for i := range rows {
					if av.HasNulls && (nw[i>>6]>>(uint(i)&63))&1 != 0 {
						continue
					}
					got := alpDequantize(unpacked[i], av.Exp, av.Fac)
					if av.Exp == 0 {
						got = float64(unpacked[i]) * av.Scale
					}
					if math.Float64bits(got) != math.Float64bits(col.F64[i]) {
						t.Fatalf("row=%d got=%v (%x) want=%v (%x)", i, got, math.Float64bits(got), col.F64[i], math.Float64bits(col.F64[i]))
					}
				}
			}
		})
	}
}

func TestVerifiedStripeRawDoDViewAndRangeDecode(t *testing.T) {
	const rows = 10_000
	col := Column{Name: "k", Type: TypeInt64, Rows: rows, I64: make([]int64, rows), Nulls: make([]uint64, NullWords(rows))}
	for i := range rows {
		// Mini-block 2 (rows 128..191) is all NULL.
		if (i >= 128 && i < 192) || i%41 == 0 {
			col.Nulls[i>>6] |= 1 << uint(i&63)
			col.hasNulls = true
			continue
		}
		if i%100 == 0 {
			col.I64[i] = int64((i % 1024) * 100)
		} else {
			col.I64[i] = 409_600 + int64(i)*100 + 1
		}
	}
	var enc StripeEncoder
	stripe, err := enc.EncodeWideStripe(nil, &WideBatch{Cols: []Column{col}, Rows: rows})
	if err != nil {
		t.Fatalf("EncodeWideStripe: %v", err)
	}
	var vs VerifiedStripe
	if err := OpenVerifiedStripe(stripe, &vs); err != nil {
		t.Fatalf("OpenVerifiedStripe: %v", err)
	}
	dv, ok := vs.RawDoDCol(0)
	if !ok {
		t.Fatalf("expected RawDoDCol ok, got enc=%v", vs.ColEncoding(0))
	}
	if dv.NumBlocks != (rows+63)>>6 || !dv.HasNulls {
		t.Fatalf("unexpected RawDoDView metadata: %+v", dv)
	}
	var blk [64]int64
	for b := range dv.NumBlocks {
		rs, br, minV, maxV, allNull, err := dv.BlockHeader(b)
		if err != nil {
			t.Fatalf("BlockHeader(%d): %v", b, err)
		}
		if b == 2 && !allNull {
			t.Fatal("expected mini-block 2 allNull=true")
		}
		if allNull {
			continue
		}
		if err := dv.DecodeBlockInto(b, blk[:br]); err != nil {
			t.Fatalf("DecodeBlockInto(%d): %v", b, err)
		}
		nw := dv.BlockNullWord(b)
		for k := range br {
			if (nw>>uint(k))&1 != 0 {
				continue
			}
			v := blk[k]
			if v != col.I64[rs+k] {
				t.Fatalf("block %d row %d: got %d want %d", b, rs+k, v, col.I64[rs+k])
			}
			if v < minV || v > maxV {
				t.Fatalf("block %d row %d val %d outside [%d,%d]", b, rs+k, v, minV, maxV)
			}
		}
	}

	// Verify DecodeInt64RangeInto + DecodeWideStripeChunkWithScratchInto parity & 0 allocs warm.
	var sc CompressedOpScratch
	vals := make([]int64, MaxBatchRows)
	nulls := make([]uint64, NullWords(MaxBatchRows))
	dst := GetBatch()
	defer PutBatch(dst)
	for _, r := range [][2]int{{0, 4096}, {4096, 4096}, {8192, rows - 8192}, {13, 300}, {64, 128}} {
		gotV, gotN, hasN, err := vs.DecodeInt64RangeInto(0, r[0], r[1], vals, nulls, &sc)
		if err != nil {
			t.Fatalf("DecodeInt64RangeInto(%d,%d): %v", r[0], r[1], err)
		}
		if err := DecodeWideStripeChunkWithScratchInto(dst, stripe, r[0], r[1], []int{0}, &sc); err != nil {
			t.Fatalf("DecodeWideStripeChunkWithScratchInto(%d,%d): %v", r[0], r[1], err)
		}
		for i := range r[1] {
			wantNull := (col.Nulls[(r[0]+i)>>6] >> uint((r[0]+i)&63)) & 1
			gNull := uint64(0)
			if hasN {
				gNull = (gotN[i>>6] >> uint(i&63)) & 1
			}
			cNull := uint64(0)
			if dst.Cols[0].hasNulls {
				cNull = (dst.Cols[0].Nulls[i>>6] >> uint(i&63)) & 1
			}
			if gNull != wantNull || cNull != wantNull {
				t.Fatalf("range(%d,%d) i=%d null got=%d chunk=%d want=%d", r[0], r[1], i, gNull, cNull, wantNull)
			}
			if wantNull == 0 && (gotV[i] != col.I64[r[0]+i] || dst.Cols[0].I64[i] != col.I64[r[0]+i]) {
				t.Fatalf("range(%d,%d) i=%d val got=%d chunk=%d want=%d", r[0], r[1], i, gotV[i], dst.Cols[0].I64[i], col.I64[r[0]+i])
			}
		}
	}
	if allocs := testing.AllocsPerRun(50, func() {
		if _, _, _, err := vs.DecodeInt64RangeInto(0, 0, 4096, vals, nulls, &sc); err != nil {
			t.Fatal(err)
		}
	}); allocs != 0 {
		t.Fatalf("DecodeInt64RangeInto warm allocs=%.2f, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(50, func() {
		if err := DecodeWideStripeChunkWithScratchInto(dst, stripe, 0, 4096, []int{0}, &sc); err != nil {
			t.Fatal(err)
		}
	}); allocs != 0 {
		t.Fatalf("DecodeWideStripeChunkWithScratchInto warm allocs=%.2f, want 0", allocs)
	}
}

func TestDecodeInt64RangeAllEncodings(t *testing.T) {
	const rows = 513
	cases := []struct {
		name  string
		build func(i int) (int64, bool)
	}{
		{"Const", func(i int) (int64, bool) { return 777, false }},
		{"AllNull", func(i int) (int64, bool) { return 0, true }},
		{"FOR_Nullable", func(i int) (int64, bool) { return 1000 + int64((i*7)%15), i%19 == 0 }},
		{"DeltaFOR_Or_RLE", func(i int) (int64, bool) { return int64((i / 64) * 50), false }},
		{"Dict", func(i int) (int64, bool) { return int64([]int64{10, 100000000, -500000, 999}[i%4]), i%11 == 0 }},
		{"RawOrLZ4", func(i int) (int64, bool) {
			h := uint64(i)*6364136223846793005 + 1442695040888963407
			return int64(h), false
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			col := Column{Name: "x", Type: TypeInt64, Rows: rows, I64: make([]int64, rows), Nulls: make([]uint64, NullWords(rows))}
			for i := range rows {
				v, isNull := tc.build(i)
				if isNull {
					col.Nulls[i>>6] |= 1 << uint(i&63)
					col.hasNulls = true
				} else {
					col.I64[i] = v
				}
			}
			var enc StripeEncoder
			stripe, err := enc.EncodeWideStripe(nil, &WideBatch{Cols: []Column{col}, Rows: rows})
			if err != nil {
				t.Fatal(err)
			}
			var vs VerifiedStripe
			if err := OpenVerifiedStripe(stripe, &vs); err != nil {
				t.Fatal(err)
			}
			var sc CompressedOpScratch
			vals := make([]int64, rows)
			nulls := make([]uint64, NullWords(rows))
			for _, r := range [][2]int{{0, rows}, {8, 128}, {13, 199}, {400, rows - 400}} {
				gotV, gotN, hasN, err := vs.DecodeInt64RangeInto(0, r[0], r[1], vals, nulls, &sc)
				if err != nil {
					t.Fatalf("enc=%v range(%d,%d): %v", vs.ColEncoding(0), r[0], r[1], err)
				}
				for i := range r[1] {
					wantNull := (col.Nulls[(r[0]+i)>>6] >> uint((r[0]+i)&63)) & 1
					gNull := uint64(0)
					if hasN {
						gNull = (gotN[i>>6] >> uint(i&63)) & 1
					}
					if gNull != wantNull {
						t.Fatalf("enc=%v range(%d,%d) i=%d null=%d want=%d", vs.ColEncoding(0), r[0], r[1], i, gNull, wantNull)
					}
					if wantNull == 0 && gotV[i] != col.I64[r[0]+i] {
						t.Fatalf("enc=%v range(%d,%d) i=%d val=%d want=%d", vs.ColEncoding(0), r[0], r[1], i, gotV[i], col.I64[r[0]+i])
					}
				}
			}
		})
	}
}
