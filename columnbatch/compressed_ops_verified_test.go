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
