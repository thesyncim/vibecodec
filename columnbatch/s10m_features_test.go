package columnbatch

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"math/rand"
	"slices"
	"testing"
)

func makeTestBatch(specs []ColSpec) *Batch {
	b := &Batch{}
	b.ResetSchema(specs...)
	return b
}

func craftOneColNulls(rows int, typ ColType, enc Encoding, colFlags uint8, payload []byte) []byte {
	hdr := make([]byte, StripeHeaderSize+StripeEntrySize)
	copy(hdr[0:4], StripeMagic[:])
	binary.LittleEndian.PutUint32(hdr[4:8], 1)
	binary.LittleEndian.PutUint32(hdr[8:12], uint32(rows))
	span := append([]byte("r"), payload...)
	out := append(hdr, span...)
	putStripeEntry(out[StripeHeaderSize:], len(out), typ, enc, colFlags, 0, span, 1)
	binary.LittleEndian.PutUint32(out[12:16], directoryCRC(out[:StripeHeaderSize+StripeEntrySize]))
	return out
}

func decodeAllBytes(t *testing.T, stripe []byte, col int) (vals [][]byte, nulls []bool) {
	t.Helper()
	var b Batch
	if err := DecodeBatchWideOrStd(&b, stripe); err != nil {
		t.Fatalf("decode stripe: %v", err)
	}
	c := &b.Cols[col]
	vals = make([][]byte, b.Rows)
	nulls = make([]bool, b.Rows)
	for i := 0; i < b.Rows; i++ {
		if c.IsNull(i) {
			nulls[i] = true
			continue
		}
		vals[i] = slices.Clone(c.Bytes(i))
	}
	return vals, nulls
}

func DecodeBatchWideOrStd(dst *Batch, src []byte) error {
	var vs VerifiedStripe
	if err := OpenVerifiedStripe(src, &vs); err != nil {
		return err
	}
	if vs.Rows() <= MaxBatchRows {
		return DecodeBatchInto(dst, src)
	}
	// Caller only uses this helper for <= MaxBatchRows test stripes.
	return ErrBoundsExceeded
}

func refFilterBytesRange(vals [][]byte, nulls []bool, lo, hi []byte, hasLo, hasHi, strictLo, strictHi bool) []uint32 {
	var out []uint32
	for i, v := range vals {
		if nulls[i] {
			continue
		}
		if hasLo {
			c := bytes.Compare(v, lo)
			if c < 0 || (strictLo && c == 0) {
				continue
			}
		}
		if hasHi {
			c := bytes.Compare(v, hi)
			if c > 0 || (strictHi && c == 0) {
				continue
			}
		}
		out = append(out, uint32(i))
	}
	return out
}

func refMinMaxBytes(vals [][]byte, nulls []bool) (minV, maxV []byte, found bool) {
	for i, v := range vals {
		if nulls[i] {
			continue
		}
		if !found {
			minV, maxV, found = v, v, true
		} else {
			if bytes.Compare(v, minV) < 0 {
				minV = v
			}
			if bytes.Compare(v, maxV) > 0 {
				maxV = v
			}
		}
	}
	return minV, maxV, found
}

func refLikeBytes(vals [][]byte, nulls []bool, pat string, ci bool, rowLo, rowHi int) []uint32 {
	var out []uint32
	rowLo = max(rowLo, 0)
	rowHi = min(rowHi, len(vals))
	for i := rowLo; i < rowHi; i++ {
		if nulls[i] {
			continue
		}
		if matchLikeBytes(vals[i], pat, ci) {
			out = append(out, uint32(i))
		}
	}
	return out
}

// ---------- 1. Per-column verified stripe opening ----------

func TestOpenProjectedStripeAndMask(t *testing.T) {
	const rows = 128
	b := makeTestBatch([]ColSpec{
		{Name: "id", Type: TypeInt64},
		{Name: "val", Type: TypeFloat64},
		{Name: "tag", Type: TypeBytes},
		{Name: "flag", Type: TypeBool},
	})
	for i := range rows {
		b.Cols[0].AppendInt64(int64((i * 17) % 1000))
		b.Cols[1].AppendFloat64(float64(i) * 1.5)
		b.Cols[2].AppendBytes([]byte(fmt.Sprintf("tag-%d", i%5)))
		b.Cols[3].AppendBool(i%2 == 0)
	}
	b.Rows = rows
	raw, err := EncodeBatch(nil, b)
	if err != nil {
		t.Fatalf("EncodeBatch: %v", err)
	}

	// Corrupt column 1 payload ONLY; opening cols {0, 2} must succeed!
	corrupt := slices.Clone(raw)
	sp1 := stripeSpan(corrupt, 1)
	corrupt[sp1.payloadEnd-1] ^= 0xAA

	var vs VerifiedStripe
	if err := OpenProjectedStripe(corrupt, []int{0, 2}, &vs); err != nil {
		t.Fatalf("OpenProjectedStripe(0,2) with corrupt col 1 failed: %v", err)
	}

	// Selected columns work normally.
	var sc CompressedOpScratch
	got, ok, err := vs.FilterInt64Range(0, 0, 70, true, true, nil, &sc)
	if err != nil || !ok || len(got) == 0 {
		t.Fatalf("FilterInt64Range(0): got=%v ok=%v err=%v", got, ok, err)
	}
	for _, r := range got {
		if v := int64((int(r) * 17) % 1000); v < 0 || v > 70 {
			t.Fatalf("row %d val %d out of [0,70]", r, v)
		}
	}
	if _, _, _, _, _, ok := vs.ColLayout(0); !ok {
		t.Fatal("ColLayout(0) expected ok=true")
	}

	// Unverified column 1 and 3 MUST fail closed across entrypoints!
	if _, _, err := vs.FilterFloat64Range(1, 0, 10, true, true, nil, &sc); err != ErrColUnverified {
		t.Fatalf("FilterFloat64Range(1) err=%v want ErrColUnverified", err)
	}
	if _, _, err := vs.FilterBoolEq(3, true, nil, &sc); err != ErrColUnverified {
		t.Fatalf("FilterBoolEq(3) err=%v want ErrColUnverified", err)
	}
	if _, _, err := vs.FilterIsNull(3, nil, &sc); err != ErrColUnverified {
		t.Fatalf("FilterIsNull(3) err=%v want ErrColUnverified", err)
	}
	if _, _, err := vs.FilterIsNotNull(3, nil, &sc); err != ErrColUnverified {
		t.Fatalf("FilterIsNotNull(3) err=%v want ErrColUnverified", err)
	}
	if _, _, err := vs.MatchTextEq(1, []byte("x"), nil, &sc); err != ErrColUnverified {
		t.Fatalf("MatchTextEq(1) err=%v want ErrColUnverified", err)
	}
	if _, _, err := vs.MatchTextLikeRange(1, "%", false, 0, rows, nil, &sc); err != ErrColUnverified {
		t.Fatalf("MatchTextLikeRange(1) err=%v want ErrColUnverified", err)
	}
	if _, _, _, _, err := vs.MinMaxEncodedBytes(3, nil, nil, &sc); err != ErrColUnverified {
		t.Fatalf("MinMaxEncodedBytes(3) err=%v want ErrColUnverified", err)
	}
	if _, _, err := FilterEncodedBytesRangeStrict(&vs, 3, nil, nil, false, false, false, false, nil, &sc); err != ErrColUnverified {
		t.Fatalf("FilterEncodedBytesRangeStrict(3) err=%v want ErrColUnverified", err)
	}
	if _, _, _, err := vs.DecodeInt64RangeInto(1, 0, 10, nil, nil, &sc); err != ErrColUnverified {
		t.Fatalf("DecodeInt64RangeInto(1) err=%v want ErrColUnverified", err)
	}
	var out Batch
	if err := vs.DecodeSelectedRowsInto(&out, []uint32{0, 1}, []int{0, 1}, &sc); err != ErrColUnverified {
		t.Fatalf("DecodeSelectedRowsInto(0,1) err=%v want ErrColUnverified", err)
	}
	if err := vs.DecodeSelectedRowsInto(&out, []uint32{0, 1}, nil, &sc); err != ErrColUnverified {
		t.Fatalf("DecodeSelectedRowsInto(nil) err=%v want ErrColUnverified", err)
	}
	if err := vs.DecodeWideChunkWithScratchInto(&out, 0, 8, []int{3}, &sc); err != ErrColUnverified {
		t.Fatalf("DecodeWideChunkWithScratchInto(3) err=%v want ErrColUnverified", err)
	}
	if _, _, err := vs.AggEncodedInt64(1, nil, false, true, &sc); err != ErrColUnverified {
		t.Fatalf("AggEncodedInt64(1) err=%v want ErrColUnverified", err)
	}
	if _, _, err := vs.AggEncodedFloat64(1, nil, false, true, &sc); err != ErrColUnverified {
		t.Fatalf("AggEncodedFloat64(1) err=%v want ErrColUnverified", err)
	}
	if _, _, _, _, _, _, err := vs.GroupByEncodedDict(3, 0, DictAggCount, nil, false, nil, &sc); err != ErrColUnverified {
		t.Fatalf("GroupByEncodedDict(3) err=%v want ErrColUnverified", err)
	}
	if _, _, _, _, _, ok := vs.ColLayout(1); ok {
		t.Fatal("ColLayout(1) expected ok=false on unverified col")
	}
	if _, ok := vs.RawFORCol(1); ok {
		t.Fatal("RawFORCol(1) expected ok=false")
	}
	if _, ok := vs.RawALPCol(1); ok {
		t.Fatal("RawALPCol(1) expected ok=false")
	}
	if _, ok := vs.RawDoDCol(1); ok {
		t.Fatal("RawDoDCol(1) expected ok=false")
	}
	if _, _, err := vs.FilterDictEq(3, []byte("x"), nil, &sc); err != ErrColUnverified {
		t.Fatalf("FilterDictEq(3) err=%v want ErrColUnverified", err)
	}
	if _, _, err := vs.FilterDictRange(3, nil, nil, false, false, nil, &sc); err != ErrColUnverified {
		t.Fatalf("FilterDictRange(3) err=%v want ErrColUnverified", err)
	}
	if _, _, err := vs.FilterDictInBytes(3, [][]byte{[]byte("x")}, nil, &sc); err != ErrColUnverified {
		t.Fatalf("FilterDictInBytes(3) err=%v want ErrColUnverified", err)
	}
	if _, _, err := vs.FilterDictNotInBytes(3, [][]byte{[]byte("x")}, nil, &sc); err != ErrColUnverified {
		t.Fatalf("FilterDictNotInBytes(3) err=%v want ErrColUnverified", err)
	}
	if _, _, err := vs.FilterInt64In(1, []int64{1}, nil, &sc); err != ErrColUnverified {
		t.Fatalf("FilterInt64In(1) err=%v want ErrColUnverified", err)
	}
	if _, _, err := vs.FilterInt64NotIn(1, []int64{1}, nil, &sc); err != ErrColUnverified {
		t.Fatalf("FilterInt64NotIn(1) err=%v want ErrColUnverified", err)
	}
	if _, _, _, err := vs.TopKEncodedInt64Into(1, nil, false, 4, false, false, false, false, 0, nil, &sc); err != ErrColUnverified {
		t.Fatalf("TopKEncodedInt64Into(1) err=%v want ErrColUnverified", err)
	}
	if _, _, _, err := vs.TopKEncodedFloat64Into(1, nil, false, 4, false, false, false, false, 0, nil, &sc); err != ErrColUnverified {
		t.Fatalf("TopKEncodedFloat64Into(1) err=%v want ErrColUnverified", err)
	}
	if _, _, _, err := vs.TopKEncodedDictBytesInto(3, nil, false, 4, false, false, false, false, nil, nil, &sc); err != ErrColUnverified {
		t.Fatalf("TopKEncodedDictBytesInto(3) err=%v want ErrColUnverified", err)
	}

	// EnsureColVerified on corrupt col 1 fails with ErrBadCRC; on clean col 3 succeeds!
	if err := vs.EnsureColVerified(1); err != ErrBadCRC {
		t.Fatalf("EnsureColVerified(1) err=%v want ErrBadCRC", err)
	}
	if err := vs.EnsureColVerified(3); err != nil {
		t.Fatalf("EnsureColVerified(3) err=%v", err)
	}
	if _, ok, err := vs.FilterBoolEq(3, true, nil, &sc); err != nil || !ok {
		t.Fatalf("FilterBoolEq(3) after EnsureColVerified: ok=%v err=%v", ok, err)
	}

	// Opening corrupted selected col must fail closed and clear dst.
	if err := OpenProjectedStripe(corrupt, []int{1}, &vs); err != ErrBadCRC {
		t.Fatalf("OpenProjectedStripe(1) corrupt err=%v want ErrBadCRC", err)
	}
	if vs.NumCols() != 0 {
		t.Fatalf("expected cleared VerifiedStripe after error, got cols=%d", vs.NumCols())
	}

	// OpenProjectedStripeMask: skip corrupt col 1, verify cols 0 & 2.
	if err := OpenProjectedStripeMask(corrupt, (1<<0)|(1<<2), &vs); err != nil {
		t.Fatalf("OpenProjectedStripeMask failed: %v", err)
	}
	if _, _, _, err := vs.DecodeInt64RangeInto(0, 0, 4, nil, nil, &sc); err != nil {
		t.Fatalf("DecodeInt64RangeInto(0) failed: %v", err)
	}
	if _, _, err := vs.FilterFloat64Range(1, 0, 10, true, true, nil, &sc); err != ErrColUnverified {
		t.Fatalf("FilterFloat64Range(1) on mask handle err=%v want ErrColUnverified", err)
	}
	// Out-of-range mask bit fails closed.
	if err := OpenProjectedStripeMask(raw, 1<<10, &vs); err != ErrBoundsExceeded {
		t.Fatalf("OpenProjectedStripeMask out-of-range bit err=%v want ErrBoundsExceeded", err)
	}
	// Warm OpenProjectedStripeMask must allocate 0 B/op.
	allocs := testing.AllocsPerRun(50, func() {
		if err := OpenProjectedStripeMask(raw, (1<<0)|(1<<2)|(1<<3), &vs); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("warm OpenProjectedStripeMask allocs=%.2f want 0", allocs)
	}

	// >64 columns fallback bitmap test.
	const wideCols = 72
	specs := make([]ColSpec, wideCols)
	for i := range wideCols {
		specs[i] = ColSpec{Name: fmt.Sprintf("c%d", i), Type: TypeInt64}
	}
	wb := makeTestBatch(specs)
	for r := range 16 {
		for c := range wideCols {
			wb.Cols[c].AppendInt64(int64((r*17 + c) % 100))
		}
	}
	wb.Rows = 16
	wideRaw, err := EncodeBatch(nil, wb)
	if err != nil {
		t.Fatalf("EncodeBatch(72 cols): %v", err)
	}
	if err := OpenProjectedStripeMask(wideRaw, 1, &vs); err != ErrBoundsExceeded {
		t.Fatalf("OpenProjectedStripeMask(72 cols) err=%v want ErrBoundsExceeded", err)
	}
	if err := OpenProjectedStripe(wideRaw, []int{0, 65, 71}, &vs); err != nil {
		t.Fatalf("OpenProjectedStripe(72 cols): %v", err)
	}
	if _, _, err := vs.FilterInt64Range(71, 71, 1000, true, true, nil, &sc); err != ErrColUnverified && err != nil {
		t.Fatalf("FilterInt64Range(71): %v", err)
	}
	if _, _, err := vs.FilterInt64Range(70, 0, 1000, true, true, nil, &sc); err != ErrColUnverified {
		t.Fatalf("FilterInt64Range(70) err=%v want ErrColUnverified", err)
	}
	if err := vs.EnsureColVerified(70); err != nil {
		t.Fatalf("EnsureColVerified(70): %v", err)
	}
	if _, ok, err := vs.FilterInt64Range(70, 0, 1000, true, true, nil, &sc); err != nil || !ok {
		t.Fatalf("FilterInt64Range(70) after verify: ok=%v err=%v", ok, err)
	}
	// Empty non-nil projection verifies directory only.
	if err := OpenProjectedStripe(corrupt, []int{}, &vs); err != nil {
		t.Fatalf("OpenProjectedStripe(empty): %v", err)
	}
	if _, _, err := vs.FilterInt64Range(0, 0, 10, true, true, nil, &sc); err != ErrColUnverified {
		t.Fatalf("empty projection should leave col 0 unverified, got %v", err)
	}
}

// ---------- 2. Binary EncUUID encoding ----------

func makeRandUUID(rng *rand.Rand, upper bool) []byte {
	var raw [16]byte
	binary.BigEndian.PutUint64(raw[0:8], rng.Uint64())
	binary.BigEndian.PutUint64(raw[8:16], rng.Uint64())
	buf := make([]byte, uuidTextLen)
	formatUUIDFromRaw(buf, raw[:], upper)
	return buf
}

func TestEncUUIDRoundTripOpsAndZeroAlloc(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	const rows = 512

	cases := []struct {
		name  string
		build func(i int) ([]byte, bool)
	}{
		{"all_lower", func(i int) ([]byte, bool) { return makeRandUUID(rng, false), false }},
		{"all_upper", func(i int) ([]byte, bool) { return makeRandUUID(rng, true), false }},
		{"mixed_rows_with_nulls_and_digits", func(i int) ([]byte, bool) {
			if i == 0 || i == 63 || i == 64 || i == rows-1 || i%11 == 0 {
				return nil, true
			}
			if i == 1 {
				return []byte("12345678-1234-1234-1234-123456789012"), false
			}
			return makeRandUUID(rng, i%2 == 0), false
		}},
		{"all_digits_only", func(i int) ([]byte, bool) {
			var buf [36]byte
			for p := range buf {
				if p == 8 || p == 13 || p == 18 || p == 23 {
					buf[p] = '-'
				} else {
					buf[p] = byte('0' + rng.Intn(10))
				}
			}
			return buf[:], false
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := makeTestBatch([]ColSpec{{Name: "u", Type: TypeBytes}})
			wantVals := make([][]byte, rows)
			wantNulls := make([]bool, rows)
			for i := range rows {
				v, isNull := tc.build(i)
				if isNull {
					b.Cols[0].AppendNull()
					wantNulls[i] = true
				} else {
					b.Cols[0].AppendBytes(v)
					wantVals[i] = v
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
			if gotEnc := vs.ColEncoding(0); gotEnc != EncUUID {
				t.Fatalf("expected EncUUID, got %s (size=%d)", gotEnc, len(stripe))
			}

			// Full decode round-trip.
			var dec Batch
			if err := DecodeBatchInto(&dec, stripe); err != nil {
				t.Fatalf("DecodeBatchInto: %v", err)
			}
			for i := range rows {
				if dec.Cols[0].IsNull(i) != wantNulls[i] {
					t.Fatalf("row %d null mismatch", i)
				}
				if !wantNulls[i] && !bytes.Equal(dec.Cols[0].Bytes(i), wantVals[i]) {
					t.Fatalf("row %d mismatch: got %q want %q", i, dec.Cols[0].Bytes(i), wantVals[i])
				}
			}

			// Single-row decode round-trip.
			for _, ri := range []int{0, 1, 2, 63, 64, 127, rows - 1} {
				if err := DecodeRowProjectedInto(&dec, stripe, ri, []int{0}); err != nil {
					t.Fatalf("DecodeRowProjectedInto(%d): %v", ri, err)
				}
				if dec.Cols[0].IsNull(0) != wantNulls[ri] {
					t.Fatalf("row decode %d null mismatch", ri)
				}
				if !wantNulls[ri] && !bytes.Equal(dec.Cols[0].Bytes(0), wantVals[ri]) {
					t.Fatalf("row decode %d value mismatch", ri)
				}
			}

			// Selected-rows decode round-trip.
			sel := []uint32{0, 1, 2, 5, 11, 63, 64, 100, rows - 1}
			var sc CompressedOpScratch
			if err := vs.DecodeSelectedRowsInto(&dec, sel, []int{0}, &sc); err != nil {
				t.Fatalf("DecodeSelectedRowsInto: %v", err)
			}
			for i, r := range sel {
				if dec.Cols[0].IsNull(i) != wantNulls[r] {
					t.Fatalf("sel row %d null mismatch", r)
				}
				if !wantNulls[r] && !bytes.Equal(dec.Cols[0].Bytes(i), wantVals[r]) {
					t.Fatalf("sel row %d mismatch", r)
				}
			}

			// MatchTextEq parity.
			var target []byte
			for i := range rows {
				if !wantNulls[i] {
					target = wantVals[i]
					break
				}
			}
			eqGot, ok, err := vs.MatchTextEq(0, target, nil, &sc)
			if err != nil || !ok {
				t.Fatalf("MatchTextEq: ok=%v err=%v", ok, err)
			}
			eqWant := refFilterBytesRange(wantVals, wantNulls, target, target, true, true, false, false)
			if !slices.Equal(eqGot, eqWant) {
				t.Fatalf("MatchTextEq mismatch: got=%v want=%v", eqGot, eqWant)
			}
			// Invalid / mixed-case-within-row targets return 0 matches.
			for _, bad := range [][]byte{
				[]byte("not-a-uuid"),
				[]byte("aBcDeF01-2345-6789-abcd-ef0123456789"),
			} {
				g, ok, err := vs.MatchTextEq(0, bad, nil, &sc)
				if err != nil || !ok || len(g) != 0 {
					t.Fatalf("MatchTextEq(%q): got=%v ok=%v err=%v", bad, g, ok, err)
				}
			}

			// MinMax parity.
			gotMin, gotMax, found, ok, err := vs.MinMaxEncodedBytes(0, nil, nil, &sc)
			wantMin, wantMax, wantFound := refMinMaxBytes(wantVals, wantNulls)
			if err != nil || !ok || found != wantFound || !bytes.Equal(gotMin, wantMin) || !bytes.Equal(gotMax, wantMax) {
				t.Fatalf("MinMax mismatch: got=(%q,%q,%v,%v,%v) want=(%q,%q,%v)", gotMin, gotMax, found, ok, err, wantMin, wantMax, wantFound)
			}

			// Strict range parity across tricky bounds.
			bounds := [][]byte{
				{},
				[]byte("0"),
				[]byte("00000000"),
				[]byte("12345678-0"),
				[]byte("12345678-1234-1234-1234-123456789012"),
				[]byte("A"),
				[]byte("G"),
				[]byte("`"),
				[]byte("a"),
				[]byte("z"),
				[]byte("ffffffff-ffff-ffff-ffff-ffffffffffff-extra"),
				wantMin,
				wantMax,
				target,
			}
			var rDst []uint32
			for _, lo := range bounds {
				for _, hi := range bounds {
					for _, flags := range [][4]bool{
						{true, true, false, false},
						{true, true, true, false},
						{true, true, false, true},
						{true, true, true, true},
						{true, false, false, false},
						{true, false, true, false},
						{false, true, false, false},
						{false, true, false, true},
					} {
						rGot, ok, err := FilterEncodedBytesRangeStrict(&vs, 0, lo, hi, flags[0], flags[1], flags[2], flags[3], rDst[:0], &sc)
						if err != nil || !ok {
							t.Fatalf("range strict err=%v ok=%v", err, ok)
						}
						rDst = rGot
						rWant := refFilterBytesRange(wantVals, wantNulls, lo, hi, flags[0], flags[1], flags[2], flags[3])
						if !slices.Equal(rGot, rWant) {
							t.Fatalf("UUID range mismatch lo=%q hi=%q flags=%v got=%v want=%v", lo, hi, flags, rGot, rWant)
						}
					}
				}
			}

			// Zero allocs/op warm checks.
			eqDst := make([]uint32, 0, rows)
			minBuf := make([]byte, 0, 64)
			maxBuf := make([]byte, 0, 64)
			allocs := testing.AllocsPerRun(50, func() {
				eqDst, _, _ = vs.MatchTextEq(0, target, eqDst[:0], &sc)
				eqDst, _, _ = FilterEncodedBytesRangeStrict(&vs, 0, wantMin, wantMax, true, true, true, true, eqDst[:0], &sc)
				minBuf, maxBuf, _, _, _ = vs.MinMaxEncodedBytes(0, minBuf[:0], maxBuf[:0], &sc)
			})
			if allocs != 0 {
				t.Fatalf("warm EncUUID ops allocated %.2f allocs/op, want 0", allocs)
			}
		})
	}
}

func TestEncUUIDDeclinesMixedInRowAndFailsClosedOnCorrupt(t *testing.T) {
	const rows = 64
	b := makeTestBatch([]ColSpec{{Name: "u", Type: TypeBytes}})
	rng := rand.New(rand.NewSource(99))
	for i := range rows {
		u := makeRandUUID(rng, false)
		if i == 17 {
			// Force mixed case within row 17.
			u[0] = 'A'
			u[1] = 'b'
		}
		b.Cols[0].AppendBytes(u)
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
	if vs.ColEncoding(0) == EncUUID {
		t.Fatal("expected encoder to decline EncUUID on mixed-case-in-row UUID")
	}
	var dec Batch
	if err := DecodeBatchInto(&dec, stripe); err != nil {
		t.Fatalf("DecodeBatchInto: %v", err)
	}
	if !bytes.Equal(dec.Cols[0].Bytes(17), b.Cols[0].Bytes(17)) {
		t.Fatalf("mixed-case row corrupted: got %q want %q", dec.Cols[0].Bytes(17), b.Cols[0].Bytes(17))
	}

	// Corrupt EncUUID framing tests.
	goodPayload := make([]byte, 1+1+3*16)
	goodPayload[0] = uuidFlagMixedCase
	goodPayload[1] = 0x80 // illegal tail bit when nonNull=3
	badFlag := []byte{3, 0, 0, 0}
	shortPay := []byte{uuidFlagAllLower, 1, 2, 3}
	for _, tc := range []struct {
		name string
		data []byte
		nn   int
	}{
		{"bad_flag", badFlag, 1},
		{"short", shortPay, 1},
		{"nonzero_tail_bit", goodPayload, 3},
	} {
		if _, err := parseUUIDMeta(tc.data, tc.nn); err == nil {
			t.Fatalf("%s: expected error", tc.name)
		}
	}
}

// ---------- 3. Zero-rebuild EncTemplate LIKE ----------

func TestEncTemplateLikeZeroRebuildParityAndZeroAlloc(t *testing.T) {
	const rows = 512
	b := makeTestBatch([]ColSpec{{Name: "url", Type: TypeBytes}})
	specialIDs := []int64{0, 1, 9, 10, 42, 99, 100, 420, 429, 999, 1000, 922337203685477580, math.MaxInt64}
	for i := range rows {
		if i%23 == 0 {
			b.Cols[0].AppendNull()
			continue
		}
		if i%19 == 0 {
			b.Cols[0].AppendBytes([]byte(fmt.Sprintf("residual-entry-widget-%d/x", i)))
			continue
		}
		if i < len(specialIDs) {
			b.Cols[0].AppendBytes([]byte(fmt.Sprintf("https://cdn.example.net/assets/widget-%d/img.webp", specialIDs[i])))
			continue
		}
		id := int64(100000 + i*137)
		if i%17 == 0 {
			id = 42
		}
		b.Cols[0].AppendBytes([]byte(fmt.Sprintf("https://cdn.example.net/assets/widget-%d/img.webp", id)))
	}
	b.Rows = rows
	var enc StripeEncoder
	tplPay, ok, err := enc.tryEncodeTemplate(&b.Cols[0], rows, 1<<20)
	if err != nil || !ok {
		t.Fatalf("tryEncodeTemplate: ok=%v err=%v", ok, err)
	}
	nullBytes := uint64sToBytes(b.Cols[0].Nulls)
	stripe := craftOneColNulls(rows, TypeBytes, EncTemplate, 0, append(nullBytes, tplPay...))
	var vs VerifiedStripe
	if err := OpenVerifiedStripe(stripe, &vs); err != nil {
		t.Fatalf("OpenVerifiedStripe: %v", err)
	}
	if vs.ColEncoding(0) != EncTemplate {
		t.Fatalf("expected EncTemplate, got %s", vs.ColEncoding(0))
	}
	vals, nulls := decodeAllBytes(t, stripe, 0)

	patterns := []string{
		"https://cdn.example.net/assets/widget-%",
		"https://cdn.example.net/assets/widget-0%",
		"https://cdn.example.net/assets/widget-01%",
		"https://cdn.example.net/assets/widget-0/%",
		"https://cdn.example.net/assets/widget-9%",
		"https://cdn.example.net/assets/widget-1%",
		"https://cdn.example.net/assets/widget-10%",
		"https://cdn.example.net/assets/widget-100%",
		"https://cdn.example.net/assets/widget-42%",
		"https://cdn.example.net/assets/widget-42/%",
		"https://cdn.example.net/assets/widget-42/img%",
		"https://cdn.example.net/assets/widget-42/nomatch%",
		"https://cdn.example.net/assets/widget-922337203685477580%",
		"https://cdn.example.net/assets/widget-9223372036854775807%",
		"https://cdn.example.net/assets/widget-9223372036854775808%",
		"https://cdn.example.net/assets/widget-x%",
		"https://other%",
		"%widget-42%",
		"%widget-42/%",
		"%widget-0%",
		"%widget-0/%",
		"%widget-01%",
		"%widget-9223372036854775808%",
		"%cdn.example.net%",
		"%residual-entry%",
		"%nomatch%",
		"%",
	}

	var sc CompressedOpScratch
	var dst []uint32
	for _, pat := range patterns {
		for _, span := range [][2]int{{0, rows}, {0, 128}, {64, 300}, {400, rows}} {
			got, ok, err := vs.MatchTextLikeRange(0, pat, false, span[0], span[1], dst[:0], &sc)
			if err != nil || !ok {
				t.Fatalf("MatchTextLikeRange(%q, %v): ok=%v err=%v", pat, span, ok, err)
			}
			dst = got
			want := refLikeBytes(vals, nulls, pat, false, span[0], span[1])
			if !slices.Equal(got, want) {
				t.Fatalf("LIKE mismatch pat=%q span=%v: got=%v want=%v", pat, span, got, want)
			}
		}
	}

	// Zero allocs/op warm for prefix and contains LIKE.
	dst = make([]uint32, 0, rows)
	allocs := testing.AllocsPerRun(50, func() {
		dst, _, _ = vs.MatchTextLikeRange(0, "https://cdn.example.net/assets/widget-42%", false, 0, rows, dst[:0], &sc)
		dst, _, _ = vs.MatchTextLikeRange(0, "%widget-42/%", false, 0, rows, dst[:0], &sc)
	})
	if allocs != 0 {
		t.Fatalf("warm EncTemplate LIKE allocated %.2f allocs/op, want 0", allocs)
	}
}

// ---------- 4 & 5. EncTemplate MinMax & Strict Bytes Range ----------

func TestEncTemplateMinMaxAndStrictRangeParityAndZeroAlloc(t *testing.T) {
	const rows = 512
	for _, sep := range []string{"/", "_", ""} {
		t.Run("sep_"+sep, func(t *testing.T) {
			b := makeTestBatch([]ColSpec{{Name: "k", Type: TypeBytes}})
			ids := []int64{0, 1, 9, 10, 11, 99, 100, 1000, 99999, math.MaxInt64}
			for i := range rows {
				if i%29 == 0 {
					b.Cols[0].AppendNull()
					continue
				}
				if i%31 == 0 {
					b.Cols[0].AppendBytes([]byte(fmt.Sprintf("item-%d-zzz", i)))
					continue
				}
				if i < len(ids) {
					id := ids[i]
					if sep == "" {
						b.Cols[0].AppendBytes([]byte(fmt.Sprintf("item-%d-%s", id, []string{"alpha", "beta", "gamma"}[i%3])))
					} else {
						b.Cols[0].AppendBytes([]byte(fmt.Sprintf("item-%d%s%s", id, sep, []string{"alpha", "beta", "gamma"}[i%3])))
					}
					continue
				}
				id := int64(100000 + i*97)
				if i == len(ids)+5 || i == len(ids)+6 {
					id = 10 // force duplicate winning slot[0] to exercise tie-breaking
				}
				if i == len(ids)+7 {
					id = 0
				}
				if sep == "" {
					b.Cols[0].AppendBytes([]byte(fmt.Sprintf("item-%d-%s", id, []string{"alpha", "beta", "gamma"}[i%3])))
				} else {
					b.Cols[0].AppendBytes([]byte(fmt.Sprintf("item-%d%s%s", id, sep, []string{"alpha", "beta", "gamma"}[i%3])))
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
			if vs.ColEncoding(0) != EncTemplate {
				t.Fatalf("expected EncTemplate, got %s", vs.ColEncoding(0))
			}
			vals, nulls := decodeAllBytes(t, stripe, 0)

			var sc CompressedOpScratch
			gotMin, gotMax, found, ok, err := vs.MinMaxEncodedBytes(0, nil, nil, &sc)
			wantMin, wantMax, wantFound := refMinMaxBytes(vals, nulls)
			if err != nil || !ok || found != wantFound || !bytes.Equal(gotMin, wantMin) || !bytes.Equal(gotMax, wantMax) {
				t.Fatalf("MinMax mismatch: got=(%q,%q,%v,%v,%v) want=(%q,%q,%v)", gotMin, gotMax, found, ok, err, wantMin, wantMax, wantFound)
			}

			bounds := [][]byte{
				[]byte("item-0"),
				[]byte("item-10"),
				[]byte("item-10" + sep + "beta"),
				[]byte("item-100"),
				[]byte("item-9"),
				[]byte("item-9" + sep + "alpha"),
				[]byte("item-99999"),
				wantMin,
				wantMax,
				[]byte("z"),
			}
			var rDst []uint32
			for _, lo := range bounds {
				for _, hi := range bounds {
					for _, flags := range [][4]bool{
						{true, true, false, false},
						{true, true, true, false},
						{true, true, false, true},
						{true, true, true, true},
						{true, false, true, false},
						{false, true, false, true},
					} {
						got, ok, err := FilterEncodedBytesRangeStrict(&vs, 0, lo, hi, flags[0], flags[1], flags[2], flags[3], rDst[:0], &sc)
						if err != nil || !ok {
							t.Fatalf("range strict err=%v ok=%v", err, ok)
						}
						rDst = got
						want := refFilterBytesRange(vals, nulls, lo, hi, flags[0], flags[1], flags[2], flags[3])
						if !slices.Equal(got, want) {
							t.Fatalf("tpl range mismatch lo=%q hi=%q flags=%v got=%v want=%v", lo, hi, flags, got, want)
						}
					}
				}
			}

			minBuf := make([]byte, 0, 64)
			maxBuf := make([]byte, 0, 64)
			rDst = make([]uint32, 0, rows)
			allocs := testing.AllocsPerRun(50, func() {
				minBuf, maxBuf, _, _, _ = vs.MinMaxEncodedBytes(0, minBuf[:0], maxBuf[:0], &sc)
				rDst, _, _ = FilterEncodedBytesRangeStrict(&vs, 0, wantMin, wantMax, true, true, true, true, rDst[:0], &sc)
			})
			if allocs != 0 {
				t.Fatalf("warm EncTemplate MinMax+Range allocated %.2f allocs/op, want 0", allocs)
			}
		})
	}
}

func TestBytesRangeStrictAndMinMaxAllEncodings(t *testing.T) {
	const rows = 128
	build := func(name string, fill func(i int) ([]byte, bool), wantEnc Encoding) {
		t.Run(name, func(t *testing.T) {
			b := makeTestBatch([]ColSpec{{Name: "s", Type: TypeBytes}})
			for i := range rows {
				v, isNull := fill(i)
				if isNull {
					b.Cols[0].AppendNull()
				} else {
					b.Cols[0].AppendBytes(v)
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
			if wantEnc != 0 && vs.ColEncoding(0) != wantEnc {
				t.Fatalf("got enc %s want %s", vs.ColEncoding(0), wantEnc)
			}
			vals, nulls := decodeAllBytes(t, stripe, 0)
			var sc CompressedOpScratch
			gotMin, gotMax, found, ok, err := vs.MinMaxEncodedBytes(0, nil, nil, &sc)
			wantMin, wantMax, wantFound := refMinMaxBytes(vals, nulls)
			if err != nil || !ok || found != wantFound || !bytes.Equal(gotMin, wantMin) || !bytes.Equal(gotMax, wantMax) {
				t.Fatalf("MinMax mismatch: got=(%q,%q,%v,%v,%v) want=(%q,%q,%v)", gotMin, gotMax, found, ok, err, wantMin, wantMax, wantFound)
			}
			for _, lo := range [][]byte{wantMin, []byte("b"), []byte("m")} {
				for _, hi := range [][]byte{wantMax, []byte("d"), []byte("z")} {
					for _, sLo := range []bool{false, true} {
						for _, sHi := range []bool{false, true} {
							got, ok, err := FilterEncodedBytesRangeStrict(&vs, 0, lo, hi, true, true, sLo, sHi, nil, &sc)
							if err != nil || !ok {
								t.Fatalf("range err=%v ok=%v", err, ok)
							}
							want := refFilterBytesRange(vals, nulls, lo, hi, true, true, sLo, sHi)
							if !slices.Equal(got, want) {
								t.Fatalf("range mismatch lo=%q hi=%q sLo=%v sHi=%v got=%v want=%v", lo, hi, sLo, sHi, got, want)
							}
						}
					}
				}
			}
		})
	}

	build("dict", func(i int) ([]byte, bool) {
		if i%9 == 0 {
			return nil, true
		}
		return []byte([]string{"alpha", "beta", "gamma", "delta"}[i%4]), false
	}, EncDict)
	build("rle", func(i int) ([]byte, bool) {
		return []byte([]string{"alpha", "beta", "gamma", "delta"}[i/32]), false
	}, EncRLE)
	build("const", func(i int) ([]byte, bool) {
		if i == 0 {
			return nil, true
		}
		return []byte("mid"), false
	}, EncConst)
	build("all_null", func(i int) ([]byte, bool) {
		return nil, true
	}, EncAllNull)
	// Force EncRaw directly.
	rng := rand.New(rand.NewSource(7))
	b := makeTestBatch([]ColSpec{{Name: "r", Type: TypeBytes}})
	for i := range 32 {
		if i%7 == 0 {
			b.Cols[0].AppendNull()
			continue
		}
		buf := make([]byte, 8)
		for j := range buf {
			buf[j] = byte('a' + rng.Intn(26))
		}
		b.Cols[0].AppendBytes(buf)
	}
	b.Rows = 32
	var enc StripeEncoder
	rawPay := enc.rawScratch[:0]
	var total uint32
	for i := range 32 {
		if !b.Cols[0].IsNull(i) {
			total += uint32(len(b.Cols[0].Bytes(i)))
		}
	}
	rawPay = binary.LittleEndian.AppendUint32(rawPay, total)
	for i := range 32 {
		if b.Cols[0].IsNull(i) {
			rawPay = binary.LittleEndian.AppendUint32(rawPay, 0)
		} else {
			rawPay = binary.LittleEndian.AppendUint32(rawPay, uint32(len(b.Cols[0].Bytes(i))))
		}
	}
	for i := range 32 {
		if !b.Cols[0].IsNull(i) {
			rawPay = append(rawPay, b.Cols[0].Bytes(i)...)
		}
	}
	nullBytes := make([]byte, NullWords(32)*8)
	copy(nullBytes, uint64sToBytes(b.Cols[0].Nulls))
	rawStripe := craftOneColNulls(32, TypeBytes, EncRaw, 0, append(nullBytes, rawPay...))
	var vs VerifiedStripe
	if err := OpenVerifiedStripe(rawStripe, &vs); err != nil {
		t.Fatalf("OpenVerifiedStripe raw: %v", err)
	}
	vals, nulls := decodeAllBytes(t, rawStripe, 0)
	var sc CompressedOpScratch
	gotMin, gotMax, found, ok, err := vs.MinMaxEncodedBytes(0, nil, nil, &sc)
	wantMin, wantMax, wantFound := refMinMaxBytes(vals, nulls)
	if err != nil || !ok || found != wantFound || !bytes.Equal(gotMin, wantMin) || !bytes.Equal(gotMax, wantMax) {
		t.Fatalf("EncRaw MinMax mismatch")
	}
	got, ok, err := FilterEncodedBytesRangeStrict(&vs, 0, wantMin, wantMax, true, true, true, true, nil, &sc)
	want := refFilterBytesRange(vals, nulls, wantMin, wantMax, true, true, true, true)
	if err != nil || !ok || !slices.Equal(got, want) {
		t.Fatalf("EncRaw strict range mismatch: got=%v want=%v err=%v ok=%v", got, want, err, ok)
	}
}

func uint64sToBytes(ws []uint64) []byte {
	out := make([]byte, len(ws)*8)
	for i, w := range ws {
		binary.LittleEndian.PutUint64(out[i*8:], w)
	}
	return out
}

func TestEncTemplateMultiTemplateAndRandomizedParity(t *testing.T) {
	rng := rand.New(rand.NewSource(2027))
	const rows = 512
	b := makeTestBatch([]ColSpec{{Name: "msg", Type: TypeBytes}})
	tags := []string{"eu", "us", "ap", "sa"}
	for i := range rows {
		if i%37 == 0 {
			b.Cols[0].AppendNull()
			continue
		}
		switch {
		case i%17 == 0:
			// Residual values both smaller ("00-res") and larger ("zz-res") than templates.
			if i%34 == 0 {
				b.Cols[0].AppendBytes([]byte(fmt.Sprintf("00-res-%d", i)))
			} else {
				b.Cols[0].AppendBytes([]byte(fmt.Sprintf("zz-res-%d", i)))
			}
		case i%3 == 0:
			// Overlapping prefix template "a/" with int64 slot 0 and bytes slot 1.
			n := int64(rng.Intn(2000))
			if i%6 == 0 {
				n = []int64{0, 1, 9, 10, 99, 100, 999, 1000, math.MaxInt64}[rng.Intn(9)]
			}
			b.Cols[0].AppendBytes([]byte(fmt.Sprintf("a/%d/r-%d", n, i%4)))
		case i%3 == 1:
			// Overlapping prefix template "ab/" with int64 slot 0.
			b.Cols[0].AppendBytes([]byte(fmt.Sprintf("ab/%d/ok", i*11)))
		default:
			// Template with TypeBytes slot 0 (alphanumeric region+num token).
			b.Cols[0].AppendBytes([]byte(fmt.Sprintf("svc/%s%d/req-%d", tags[i%len(tags)], i%7, i*13)))
		}
	}
	b.Rows = rows
	var enc StripeEncoder
	tplPay, ok, err := enc.tryEncodeTemplate(&b.Cols[0], rows, 1<<20)
	if err != nil || !ok {
		t.Fatalf("tryEncodeTemplate: ok=%v err=%v", ok, err)
	}
	nullBytes := uint64sToBytes(b.Cols[0].Nulls)
	stripe := craftOneColNulls(rows, TypeBytes, EncTemplate, 0, append(nullBytes, tplPay...))
	var vs VerifiedStripe
	if err := OpenVerifiedStripe(stripe, &vs); err != nil {
		t.Fatalf("OpenVerifiedStripe: %v", err)
	}
	if vs.ColEncoding(0) != EncTemplate {
		t.Fatalf("expected EncTemplate, got %s", vs.ColEncoding(0))
	}
	vals, nulls := decodeAllBytes(t, stripe, 0)
	var sc CompressedOpScratch

	// MinMax parity.
	gotMin, gotMax, found, ok, err := vs.MinMaxEncodedBytes(0, nil, nil, &sc)
	wantMin, wantMax, wantFound := refMinMaxBytes(vals, nulls)
	if err != nil || !ok || found != wantFound || !bytes.Equal(gotMin, wantMin) || !bytes.Equal(gotMax, wantMax) {
		t.Fatalf("MinMax mismatch: got=(%q,%q,%v,%v,%v) want=(%q,%q,%v)", gotMin, gotMax, found, ok, err, wantMin, wantMax, wantFound)
	}

	// LIKE parity (prefix & contains including TypeBytes slot 0 & overlapping templates).
	pats := []string{
		"a/%", "a/0%", "a/01%", "a/1%", "a/10%", "a/9%", "a/9/r-1%",
		"ab/%", "ab/1%", "svc/%", "svc/e%", "svc/eu%", "svc/eu0/%", "svc/us2/req-1%",
		"svc/xx%", "%/r-1%", "%/10/%", "%/10%", "%/ok%", "%-res-%", "%00-res%",
		"00-%", "zz-%",
	}
	for _, pat := range pats {
		got, ok, err := vs.MatchTextLikeRange(0, pat, false, 0, rows, nil, &sc)
		if err != nil || !ok {
			t.Fatalf("LIKE(%q): ok=%v err=%v", pat, ok, err)
		}
		want := refLikeBytes(vals, nulls, pat, false, 0, rows)
		if !slices.Equal(got, want) {
			t.Fatalf("LIKE(%q) mismatch: got=%v want=%v", pat, got, want)
		}
	}

	// Strict range parity across 150 randomized bound pairs + edge cases.
	alphabet := []string{"", "0", "00-res", "a", "a/", "a/0", "a/10", "a/10/", "a/100", "a/9", "a/9/", "a/9/r-us", "ab", "ab/", "ab/1", "svc/", "svc/eu", "svc/z", "zz", "zz-res-999"}
	for i := 0; i < 150; i++ {
		lo := []byte(alphabet[rng.Intn(len(alphabet))])
		hi := []byte(alphabet[rng.Intn(len(alphabet))])
		hasLo := rng.Intn(4) != 0
		hasHi := rng.Intn(4) != 0
		sLo := rng.Intn(2) == 0
		sHi := rng.Intn(2) == 0
		got, ok, err := FilterEncodedBytesRangeStrict(&vs, 0, lo, hi, hasLo, hasHi, sLo, sHi, nil, &sc)
		if err != nil || !ok {
			t.Fatalf("range strict err=%v ok=%v", err, ok)
		}
		want := refFilterBytesRange(vals, nulls, lo, hi, hasLo, hasHi, sLo, sHi)
		if !slices.Equal(got, want) {
			t.Fatalf("range mismatch lo=%q hi=%q has=(%v,%v) strict=(%v,%v) got=%v want=%v", lo, hi, hasLo, hasHi, sLo, sHi, got, want)
		}
	}
}
