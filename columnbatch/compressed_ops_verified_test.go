package columnbatch

import (
	"slices"
	"testing"
)

func TestVerifiedStripeReuseParityAndZeroAlloc(t *testing.T) {
	const rows = 512
	b := GetBatch()
	defer PutBatch(b)
	b.ResetSchema(
		ColSpec{Name: "id", Type: TypeInt64},
		ColSpec{Name: "svc", Type: TypeBytes},
	)
	svcs := []string{"auth", "billing", "orders", "search"}
	for r := range rows {
		b.Cols[0].AppendInt64(int64(r * 3))
		if r%17 == 0 {
			b.Cols[1].AppendNull()
		} else {
			b.Cols[1].AppendBytes([]byte(svcs[r%len(svcs)]))
		}
	}
	b.Rows = rows

	stripe, err := EncodeBatch(nil, b)
	if err != nil {
		t.Fatalf("EncodeBatch: %v", err)
	}

	var vs VerifiedStripe
	if err := OpenVerifiedStripe(stripe, &vs); err != nil {
		t.Fatalf("OpenVerifiedStripe: %v", err)
	}
	if vs.Rows() != rows || vs.NumCols() != 2 || len(vs.SourceBytes()) != len(stripe) {
		t.Fatalf("unexpected VerifiedStripe metadata")
	}

	// Corrupt CRC must fail OpenVerifiedStripe with ErrBadCRC.
	bad := append([]byte(nil), stripe...)
	bad[len(bad)-1] ^= 0xff
	var badVS VerifiedStripe
	if err := OpenVerifiedStripe(bad, &badVS); err != ErrBadCRC {
		t.Fatalf("corrupt OpenVerifiedStripe err=%v want ErrBadCRC", err)
	}

	// DecodeWideChunkWithScratchInto parity.
	var sc CompressedOpScratch
	ref := GetBatch()
	got := GetBatch()
	defer PutBatch(ref)
	defer PutBatch(got)
	if err := DecodeWideStripeChunkWithScratchInto(ref, stripe, 0, 256, []int{0, 1}, &sc); err != nil {
		t.Fatalf("ref DecodeWideStripeChunkWithScratchInto: %v", err)
	}
	if err := vs.DecodeWideChunkWithScratchInto(got, 0, 256, []int{0, 1}, &sc); err != nil {
		t.Fatalf("vs.DecodeWideChunkWithScratchInto: %v", err)
	}
	if !slices.Equal(ref.Cols[0].I64, got.Cols[0].I64) {
		t.Fatalf("chunk int64 mismatch")
	}

	// DecodeSelectedRowsInto parity.
	sel := []uint32{0, 17, 64, 127, 255, 511}
	if err := DecodeSelectedRowsInto(ref, stripe, sel, []int{0, 1}, &sc); err != nil {
		t.Fatalf("ref DecodeSelectedRowsInto: %v", err)
	}
	if err := vs.DecodeSelectedRowsInto(got, sel, []int{0, 1}, &sc); err != nil {
		t.Fatalf("vs.DecodeSelectedRowsInto: %v", err)
	}
	if !slices.Equal(ref.Cols[0].I64, got.Cols[0].I64) {
		t.Fatalf("selected int64 mismatch")
	}

	// BuildEncodedDictCodeMap + JoinEncodedDict + ProbeEncodedDictSelected parity.
	var cmRef, cmGot EncodedDictCodeMap
	okR, err := BuildEncodedDictCodeMap(stripe, 1, stripe, 1, &cmRef, &sc)
	if err != nil || !okR {
		t.Fatalf("ref code map: ok=%v err=%v", okR, err)
	}
	okG, err := vs.BuildEncodedDictCodeMap(1, &vs, 1, &cmGot, &sc)
	if err != nil || !okG {
		t.Fatalf("vs code map: ok=%v err=%v", okG, err)
	}
	var pairsRef, pairsGot []JoinPair
	pairsRef, okR, err = JoinEncodedDictStripes(stripe, 1, stripe, 1, JoinSemi, &cmRef, pairsRef, &sc)
	if err != nil || !okR {
		t.Fatalf("ref join: ok=%v err=%v", okR, err)
	}
	pairsGot, okG, err = vs.JoinEncodedDict(1, &vs, 1, JoinSemi, &cmGot, pairsGot, &sc)
	if err != nil || !okG {
		t.Fatalf("vs join: ok=%v err=%v", okG, err)
	}
	if !slices.Equal(pairsRef, pairsGot) {
		t.Fatalf("JoinEncodedDict mismatch")
	}
	pairsRef, okR, err = ProbeEncodedDictSelected(stripe, 1, stripe, 1, sel, &cmRef, pairsRef, &sc)
	if err != nil || !okR {
		t.Fatalf("ref probe selected: ok=%v err=%v", okR, err)
	}
	pairsGot, okG, err = vs.ProbeEncodedDictSelected(1, &vs, 1, sel, &cmGot, pairsGot, &sc)
	if err != nil || !okG {
		t.Fatalf("vs probe selected: ok=%v err=%v", okG, err)
	}
	if !slices.Equal(pairsRef, pairsGot) {
		t.Fatalf("ProbeEncodedDictSelected mismatch")
	}

	// Warm 0-alloc check.
	if allocs := testing.AllocsPerRun(100, func() {
		_ = OpenVerifiedStripe(stripe, &vs)
		_, _ = vs.BuildEncodedDictCodeMap(1, &vs, 1, &cmGot, &sc)
		pairsGot, _, _ = vs.ProbeEncodedDictSelected(1, &vs, 1, sel, &cmGot, pairsGot, &sc)
	}); allocs != 0 {
		t.Fatalf("warm VerifiedStripe bind+probe allocs=%.2f want 0", allocs)
	}

	// Warm 0-alloc checks for AccumulateDictCodeFreq and SumTranslatedDictFreq.
	var fv DictFreqView
	if ok, err := vs.AccumulateDictCodeFreq(1, sel, true, &fv, &sc); err != nil || !ok {
		t.Fatalf("AccumulateDictCodeFreq warmup: ok=%v err=%v", ok, err)
	}
	codeFreq := make([]uint64, fv.DictCount())
	for _, code := range fv.Touched {
		codeFreq[code] = fv.Counts[code]
	}
	if _, ov, ok, err := vs.SumTranslatedDictFreq(1, sel, true, codeFreq, &sc); err != nil || !ok || ov {
		t.Fatalf("SumTranslatedDictFreq warmup: ok=%v ov=%v err=%v", ok, ov, err)
	}
	if allocs := testing.AllocsPerRun(100, func() {
		ok, e := vs.AccumulateDictCodeFreq(1, sel, true, &fv, &sc)
		if e != nil || !ok {
			t.Fatalf("AccumulateDictCodeFreq: ok=%v err=%v", ok, e)
		}
		_, ov, ok, e := vs.SumTranslatedDictFreq(1, sel, true, codeFreq, &sc)
		if e != nil || !ok || ov {
			t.Fatalf("SumTranslatedDictFreq: ok=%v ov=%v err=%v", ok, ov, e)
		}
	}); allocs != 0 {
		t.Fatalf("warm freq join helpers allocs=%.2f want 0", allocs)
	}
}

func FuzzVerifiedStripeFreqJoin(f *testing.F) {
	f.Add([]byte{0, 1, 2, 1, 0, 3, 2, 0}, []byte{0x10}, []byte{0x5b}, uint8(0))
	f.Add([]byte{7, 7, 7, 7, 7, 7, 7, 7}, []byte{0x01}, []byte{0xff}, uint8(1))
	f.Add([]byte{0, 0, 1, 1, 1, 2, 2, 2, 3, 3}, []byte{0x84, 0x01}, []byte{0xaa, 0x03}, uint8(2))
	f.Add([]byte{}, []byte{}, []byte{}, uint8(0))
	f.Fuzz(func(t *testing.T, keys []byte, nullMask []byte, selMask []byte, mode uint8) {
		if len(keys) > 256 {
			keys = keys[:256]
		}
		rows := len(keys)
		b := GetBatch()
		defer PutBatch(b)
		b.ResetSchema(ColSpec{Name: "k", Type: TypeBytes})
		vals := make([]string, rows)
		isNull := make([]bool, rows)
		dict := []string{"alpha", "beta", "gamma", "delta", "eps", "zeta", "eta", "theta"}
		for r := range rows {
			if len(nullMask) > 0 && (nullMask[r%len(nullMask)]>>uint(r&7))&1 != 0 {
				b.Cols[0].AppendNull()
				isNull[r] = true
				continue
			}
			var s string
			switch mode % 3 {
			case 0: // EncConst-friendly / low-card
				s = dict[int(keys[r])%2]
			case 1: // EncRLE-friendly
				s = dict[int(keys[r/4])%4]
			default: // EncDict-friendly
				s = dict[int(keys[r])%len(dict)]
			}
			b.Cols[0].AppendBytes([]byte(s))
			vals[r] = s
		}
		b.Rows = rows
		stripe, err := EncodeBatch(nil, b)
		if err != nil {
			t.Fatalf("EncodeBatch: %v", err)
		}
		var vs VerifiedStripe
		if err := OpenVerifiedStripe(stripe, &vs); err != nil {
			t.Fatalf("OpenVerifiedStripe: %v", err)
		}
		hasSel := mode >= 3
		var sel []uint32
		if hasSel {
			for r := range rows {
				if len(selMask) > 0 && (selMask[r%len(selMask)]>>uint(r&7))&1 != 0 {
					sel = append(sel, uint32(r))
				}
			}
		}
		var fv DictFreqView
		var sc CompressedOpScratch
		ok, err := vs.AccumulateDictCodeFreq(0, sel, hasSel, &fv, &sc)
		if err != nil {
			t.Fatalf("AccumulateDictCodeFreq: %v", err)
		}
		if !ok {
			return
		}
		want := make(map[string]uint64)
		if hasSel {
			for _, r := range sel {
				if !isNull[r] {
					want[vals[r]]++
				}
			}
		} else {
			for r := range rows {
				if !isNull[r] {
					want[vals[r]]++
				}
			}
		}
		got := make(map[string]uint64, len(fv.Touched))
		for _, code := range fv.Touched {
			got[string(fv.BytesAt(code))] += fv.Counts[code]
		}
		if len(got) != len(want) {
			t.Fatalf("freq keys got=%v want=%v (rows=%d hasSel=%v mode=%d)", got, want, rows, hasSel, mode)
		}
		for k, wc := range want {
			if got[k] != wc {
				t.Fatalf("freq[%q] got=%d want=%d", k, got[k], wc)
			}
		}
		// Check SumTranslatedDictFreq against scalar weighted sum.
		if fv.DictCount() > 0 {
			weights := make([]uint64, fv.DictCount())
			var wantSum uint64
			for _, code := range fv.Touched {
				w := uint64(code*3 + 1)
				weights[code] = w
				wantSum += fv.Counts[code] * w
			}
			gotSum, ov, okS, errS := vs.SumTranslatedDictFreq(0, sel, hasSel, weights, &sc)
			if errS != nil || !okS || ov || gotSum != wantSum {
				t.Fatalf("SumTranslatedDictFreq got=%d ov=%v ok=%v err=%v want=%d", gotSum, ov, okS, errS, wantSum)
			}
		}
	})
}

func BenchmarkStripeBind(b *testing.B) {
	const rows = 4096
	batch := GetBatch()
	defer PutBatch(batch)
	batch.ResetSchema(
		ColSpec{Name: "id", Type: TypeInt64},
		ColSpec{Name: "status", Type: TypeInt64},
		ColSpec{Name: "svc", Type: TypeBytes},
	)
	svcs := []string{"auth", "billing", "orders", "search"}
	for r := range rows {
		batch.Cols[0].AppendInt64(int64(r))
		batch.Cols[1].AppendInt64(int64(200 + (r % 5)))
		batch.Cols[2].AppendBytes([]byte(svcs[r%len(svcs)]))
	}
	batch.Rows = rows
	stripe, err := EncodeBatch(nil, batch)
	if err != nil {
		b.Fatal(err)
	}
	var vs VerifiedStripe
	var sc CompressedOpScratch
	var dst []uint32

	b.Run("PerPredCRC_Raw", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			dst, _, _ = FilterEncodedInt64Range(stripe, 0, 100, 3000, true, true, dst[:0], &sc)
			dst, _, _ = FilterEncodedInt64Range(stripe, 1, 200, 202, true, true, dst[:0], &sc)
			dst, _, _ = FilterEncodedDictEq(stripe, 2, []byte("auth"), dst[:0], &sc)
		}
	})
	b.Run("OpenOnce_Verified", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if err := OpenVerifiedStripe(stripe, &vs); err != nil {
				b.Fatal(err)
			}
			dst, _, _ = vs.FilterInt64Range(0, 100, 3000, true, true, dst[:0], &sc)
			dst, _, _ = vs.FilterInt64Range(1, 200, 202, true, true, dst[:0], &sc)
			dst, _, _ = vs.FilterDictEq(2, []byte("auth"), dst[:0], &sc)
		}
	})
	_ = dst
}
