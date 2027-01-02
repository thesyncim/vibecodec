package columnbatch

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"testing"
)

func buildURLTemplateBatch(t *testing.T, rows int, withNulls, withResidual bool) (*Batch, []byte) {
	t.Helper()
	var b Batch
	b.ResetSchema(
		ColSpec{Name: "url", Type: TypeBytes},
		ColSpec{Name: "val", Type: TypeInt64},
	)
	// Make cardinality exceed maxDictEntries (2048) while keeping duplicates so
	// COUNT(DISTINCT) and GROUP BY are meaningfully exercised on EncTemplate.
	for i := range rows {
		if withNulls && i%19 == 3 {
			b.Cols[0].AppendNull()
			b.Cols[1].AppendInt64(int64(i))
			continue
		}
		if withResidual && i%37 == 7 {
			// Pure alphabetic non-matching strings so they stay in residual.
			b.Cols[0].AppendBytes([]byte{
				'r', 'e', 's', '_',
				'a' + byte(i%26),
				'a' + byte((i/3)%26),
				'a' + byte((i/7)%26),
				'a' + byte((i/11)%26),
				'a' + byte((i/17)%26),
			})
			b.Cols[1].AppendInt64(int64(i))
			continue
		}
		id := int64(100000 + (i%2600)*7)
		if i%3 == 0 {
			b.Cols[0].AppendBytes([]byte(fmt.Sprintf("https://api.example.com/v2/items/%d/detail?env=prod", id)))
		} else {
			b.Cols[0].AppendBytes([]byte(fmt.Sprintf("https://cdn.example.com/v1/assets/%d/thumb.webp", id*3+1)))
		}
		b.Cols[1].AppendInt64(int64(i))
	}
	b.Rows = rows
	stripe, err := EncodeBatch(nil, &b)
	if err != nil {
		t.Fatalf("EncodeBatch: %v", err)
	}
	var vs VerifiedStripe
	if err := OpenVerifiedStripe(stripe, &vs); err != nil {
		t.Fatalf("OpenVerifiedStripe: %v", err)
	}
	enc, _, _, _, _, ok := vs.ColLayout(0)
	if !ok || enc != EncTemplate {
		t.Fatalf("expected EncTemplate, got enc=%v ok=%v", enc, ok)
	}
	return &b, stripe
}

func TestOpenTemplateInt64ViewAndFormat(t *testing.T) {
	for _, tc := range []struct {
		name         string
		withNulls    bool
		withResidual bool
	}{
		{"dense", false, false},
		{"nulls", true, false},
		{"residual", false, true},
		{"nulls_and_residual", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orig, stripe := buildURLTemplateBatch(t, 4096, tc.withNulls, tc.withResidual)
			var vs VerifiedStripe
			if err := OpenVerifiedStripe(stripe, &vs); err != nil {
				t.Fatalf("OpenVerifiedStripe: %v", err)
			}
			var tv TemplateView
			var sc CompressedOpScratch
			ok, err := vs.OpenTemplateInt64View(0, &tv, &sc)
			if err != nil || !ok {
				t.Fatalf("OpenTemplateInt64View: ok=%v err=%v", ok, err)
			}
			if !tv.IsSingleInt64 || tv.NumTemplates != 2 {
				t.Fatalf("unexpected template meta: isSingle=%v numTpl=%d", tv.IsSingleInt64, tv.NumTemplates)
			}
			if tc.withResidual && tv.ResidualRows == 0 {
				t.Fatal("expected residual rows")
			}

			var resCol Column
			if err := tv.DecodeResidualInto(&resCol, &sc); err != nil {
				t.Fatalf("DecodeResidualInto: %v", err)
			}
			if resCol.Rows != tv.ResidualRows {
				t.Fatalf("residual rows mismatch: got %d want %d", resCol.Rows, tv.ResidualRows)
			}

			var cursors [tplMaxTemplates]int
			resCur := 0
			var buf []byte
			type tplKey struct {
				tpl uint32
				id  int64
			}
			distinctTpl := make(map[tplKey]int)
			distinctStr := make(map[string]int)

			for r := range orig.Rows {
				if orig.Cols[0].IsNull(r) {
					if !tv.IsNull(r) {
						t.Fatalf("row %d: expected null", r)
					}
					continue
				}
				if tv.IsNull(r) {
					t.Fatalf("row %d: unexpected null", r)
				}
				want := orig.Cols[0].Bytes(r)
				id := tv.IDs[r]
				buf = buf[:0]
				if int(id) < tv.NumTemplates {
					subIdx := cursors[id]
					cursors[id]++
					slotVal := tv.Slot0I64[id][subIdx]
					buf, err = tv.FormatTemplateRowInto(buf, int(id), slotVal)
					if err != nil {
						t.Fatalf("row %d FormatTemplateRowInto: %v", r, err)
					}
					distinctTpl[tplKey{id, slotVal}]++
				} else {
					if resCur >= tv.ResidualRows {
						t.Fatalf("row %d: residual overflow", r)
					}
					if !bytes.Equal(resCol.Bytes(resCur), want) {
						t.Fatalf("row %d residual col mismatch: got %q want %q", r, resCol.Bytes(resCur), want)
					}
					buf, err = tv.DecodeResidualRowInto(buf, resCur, &sc)
					if err != nil {
						t.Fatalf("row %d DecodeResidualRowInto: %v", r, err)
					}
					resCur++
				}
				if !bytes.Equal(buf, want) {
					t.Fatalf("row %d mismatch: got %q want %q", r, buf, want)
				}
				if int(id) < tv.NumTemplates {
					distinctStr[string(want)]++
				}
			}
			if len(distinctTpl) != len(distinctStr) {
				t.Fatalf("COUNT(DISTINCT) mismatch: tpl=%d str=%d", len(distinctTpl), len(distinctStr))
			}

			// Verify zero-alloc warm OpenTemplateView, OpenTemplateInt64View, and FormatTemplateRowInto.
			allocs := testing.AllocsPerRun(20, func() {
				ok, err := vs.OpenTemplateView(0, &tv, &sc)
				if err != nil || !ok {
					t.Fatalf("warm OpenTemplateView: ok=%v err=%v", ok, err)
				}
			})
			if allocs != 0 {
				t.Fatalf("OpenTemplateView warm allocs = %v, want 0", allocs)
			}
			allocs = testing.AllocsPerRun(20, func() {
				ok, err := vs.OpenTemplateInt64View(0, &tv, &sc)
				if err != nil || !ok {
					t.Fatalf("warm OpenTemplateInt64View: ok=%v err=%v", ok, err)
				}
			})
			if allocs != 0 {
				t.Fatalf("OpenTemplateInt64View warm allocs = %v, want 0", allocs)
			}
			fmtBuf := make([]byte, 0, 256)
			allocs = testing.AllocsPerRun(20, func() {
				var err error
				fmtBuf, err = tv.FormatTemplateRowInto(fmtBuf[:0], 0, tv.Slot0I64[0][0])
				if err != nil {
					t.Fatalf("warm FormatTemplateRowInto: %v", err)
				}
			})
			if allocs != 0 {
				t.Fatalf("FormatTemplateRowInto warm allocs = %v, want 0", allocs)
			}
		})
	}
}

func TestOpenTemplateViewGuardsAndCorruption(t *testing.T) {
	_, stripe := buildURLTemplateBatch(t, 4096, true, true)

	// Unverified column guard.
	var vsProj VerifiedStripe
	if err := OpenProjectedStripe(stripe, []int{1}, &vsProj); err != nil {
		t.Fatalf("OpenProjectedStripe: %v", err)
	}
	var tv TemplateView
	var sc CompressedOpScratch
	if _, err := vsProj.OpenTemplateView(0, &tv, &sc); err != ErrColUnverified {
		t.Fatalf("expected ErrColUnverified, got %v", err)
	}
	if _, err := vsProj.OpenTemplateInt64View(0, &tv, &sc); err != ErrColUnverified {
		t.Fatalf("expected ErrColUnverified, got %v", err)
	}

	// Non-template column returns (false, nil).
	if ok, err := vsProj.OpenTemplateView(1, &tv, &sc); err != nil || ok {
		t.Fatalf("non-template col: ok=%v err=%v", ok, err)
	}

	// Nil receiver / nil dst / out-of-range.
	var nilVS *VerifiedStripe
	if _, err := nilVS.OpenTemplateView(0, &tv, &sc); err != ErrInvalidBatch {
		t.Fatalf("nil vs: got %v", err)
	}
	if _, err := vsProj.OpenTemplateView(0, nil, &sc); err != ErrInvalidBatch {
		t.Fatalf("nil dst: got %v", err)
	}
	if _, err := vsProj.OpenTemplateView(99, &tv, &sc); err != ErrBoundsExceeded {
		t.Fatalf("oob col: got %v", err)
	}

	// Multi-slot template: OpenTemplateView ok=true, IsSingleInt64=false, OpenTemplateInt64View ok=false.
	var enc StripeEncoder
	var iCol Column
	iCol.Init(ColSpec{Name: "id", Type: TypeInt64})
	for i := range 4 {
		iCol.AppendInt64(int64(i))
	}
	idBytes, idEnc, err := enc.encodeInt64Column(nil, &iCol, 4)
	if err != nil {
		t.Fatal(err)
	}
	var sCol Column
	sCol.Init(ColSpec{Name: "svc", Type: TypeBytes})
	for i := range 4 {
		sCol.AppendBytes([]byte(fmt.Sprintf("svc-%d", i)))
	}
	sBytes, sEnc, err := enc.encodeBytesSubStripe(nil, &sCol, 4)
	if err != nil {
		t.Fatal(err)
	}
	mStripe := craftTemplateStripe(t, 4, []uint32{0, 0, 0, 0}, nil,
		[]craftedTplSpec{{
			parts: [][]byte{[]byte("service="), []byte(" status="), []byte("")},
			slots: []tplSlotMeta{
				{colType: TypeBytes, enc: sEnc, data: sBytes},
				{colType: TypeInt64, enc: idEnc, data: idBytes},
			},
		}},
		[]int{4}, nil)
	var mvs VerifiedStripe
	if err := OpenVerifiedStripe(mStripe, &mvs); err != nil {
		t.Fatalf("OpenVerifiedStripe multi-slot: %v", err)
	}
	if ok, err := mvs.OpenTemplateView(0, &tv, &sc); err != nil || !ok {
		t.Fatalf("OpenTemplateView multi-slot: ok=%v err=%v", ok, err)
	}
	if tv.IsSingleInt64 {
		t.Fatal("expected IsSingleInt64=false for multi-slot template")
	}
	var bc Column
	if err := tv.DecodeSlotBytesInto(0, 0, &bc, &sc); err != nil || bc.Rows != 4 {
		t.Fatalf("DecodeSlotBytesInto slot 0: rows=%d err=%v", bc.Rows, err)
	}
	for i := range 4 {
		if !bytes.Equal(bc.Bytes(i), sCol.Bytes(i)) {
			t.Fatalf("slot 0 row %d mismatch: got %q want %q", i, bc.Bytes(i), sCol.Bytes(i))
		}
	}
	vals, err := tv.DecodeSlotInt64Into(0, 1, nil, &sc)
	if err != nil || len(vals) != 4 {
		t.Fatalf("DecodeSlotInt64Into slot 1: len=%d err=%v", len(vals), err)
	}
	for i := range 4 {
		if vals[i] != int64(i) {
			t.Fatalf("slot 1 row %d mismatch: got %d want %d", i, vals[i], i)
		}
	}
	if ok, err := mvs.OpenTemplateInt64View(0, &tv, &sc); err != nil || ok {
		t.Fatalf("OpenTemplateInt64View should decline multi-slot: ok=%v err=%v", ok, err)
	}

	// Corrupt: tampered template ID count mismatch.
	rowIDs := []uint32{0, 0, 0, 0}
	// Crafted with negative int64 slot!
	var negCol Column
	negCol.Init(ColSpec{Name: "id", Type: TypeInt64})
	negCol.AppendInt64(-5)
	negCol.AppendInt64(1)
	negCol.AppendInt64(2)
	negCol.AppendInt64(3)
	negBytes, negEnc, err := enc.encodeInt64Column(nil, &negCol, 4)
	if err != nil {
		t.Fatal(err)
	}
	negStripe := craftTemplateStripe(t, 4, rowIDs, nil,
		[]craftedTplSpec{{parts: [][]byte{[]byte("p/"), []byte("/s")}, slots: []tplSlotMeta{{colType: TypeInt64, enc: negEnc, data: negBytes}}}},
		[]int{4}, nil)
	var nvs VerifiedStripe
	if err := OpenVerifiedStripe(negStripe, &nvs); err != nil {
		t.Fatal(err)
	}
	if _, err := nvs.OpenTemplateInt64View(0, &tv, &sc); err != ErrCorruptStream {
		t.Fatalf("expected ErrCorruptStream for negative int64 slot, got %v", err)
	}
	// Crafted with mismatched row count (tpl claims 3 rows, rowIDs has 4 of template 0).
	badCountStripe := craftTemplateStripe(t, 4, []uint32{0, 0, 0, 0}, nil,
		[]craftedTplSpec{{parts: [][]byte{[]byte("p/"), []byte("/s")}, slots: []tplSlotMeta{{colType: TypeInt64, enc: idEnc, data: idBytes}}}},
		[]int{3}, [][]byte{[]byte("r")})
	var bvs VerifiedStripe
	if err := OpenVerifiedStripe(badCountStripe, &bvs); err != nil {
		t.Fatal(err)
	}
	if _, err := bvs.OpenTemplateView(0, &tv, &sc); err != ErrCorruptStream {
		t.Fatalf("expected ErrCorruptStream for count mismatch, got %v", err)
	}

	// All-null EncTemplate stripe.
	// Remove unused anb; test all-null EncTemplate stripe directly.
	anStripe := craftOneColNulls(16, TypeBytes, EncTemplate, colFlagAllNull, nil)
	var anvs VerifiedStripe
	if err := OpenVerifiedStripe(anStripe, &anvs); err != nil {
		t.Fatal(err)
	}
	if ok, err := anvs.OpenTemplateInt64View(0, &tv, &sc); err != nil || !ok || !tv.AllNull || tv.NonNull != 0 {
		t.Fatalf("all-null template: ok=%v err=%v allNull=%v nonNull=%d", ok, err, tv.AllNull, tv.NonNull)
	}
}

func TestOpenUUIDViewAndFormat(t *testing.T) {
	for _, tc := range []struct {
		name  string
		upper bool
		mixed bool
		nulls bool
	}{
		{"lower", false, false, false},
		{"upper", true, false, false},
		{"mixed", false, true, false},
		{"lower_nulls", false, false, true},
		{"mixed_nulls", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const rows = 256
			col := buildBenchUUIDCol(rows, tc.upper, tc.mixed)
			if tc.nulls {
				var nc Column
				nc.Init(ColSpec{Name: "id", Type: TypeBytes})
				for i := range rows {
					if i%11 == 2 {
						nc.AppendNull()
					} else {
						nc.AppendBytes(col.Bytes(i))
					}
				}
				col = nc
			}
			var b Batch
			b.Cols = []Column{col, {Name: "x", Type: TypeInt64, I64: make([]int64, rows), Rows: rows}}
			b.Rows = rows
			stripe, err := EncodeBatch(nil, &b)
			if err != nil {
				t.Fatalf("EncodeBatch: %v", err)
			}
			var vs VerifiedStripe
			if err := OpenVerifiedStripe(stripe, &vs); err != nil {
				t.Fatalf("OpenVerifiedStripe: %v", err)
			}
			var uv UUIDView
			ok, err := vs.OpenUUIDView(0, &uv)
			if err != nil || !ok {
				t.Fatalf("OpenUUIDView: ok=%v err=%v", ok, err)
			}
			k := 0
			var buf []byte
			type uuidKey struct{ hi, lo uint64 }
			seen := make(map[uuidKey]struct{})
			for r := range rows {
				if col.IsNull(r) {
					if !uv.IsNull(r) {
						t.Fatalf("row %d: expected null", r)
					}
					continue
				}
				if uv.IsNull(r) {
					t.Fatalf("row %d: unexpected null", r)
				}
				hi, lo := uv.UUIDAt(k)
				seen[uuidKey{hi, lo}] = struct{}{}
				buf, err = uv.FormatUUIDAtInto(buf[:0], k)
				if err != nil {
					t.Fatalf("row %d FormatUUIDAtInto: %v", r, err)
				}
				want := col.Bytes(r)
				if !bytes.Equal(buf, want) {
					t.Fatalf("row %d mismatch: got %q want %q", r, buf, want)
				}
				k++
			}
			if k != uv.NonNull {
				t.Fatalf("nonNull count mismatch: k=%d uv.NonNull=%d", k, uv.NonNull)
			}
			if len(seen) != uv.NonNull {
				t.Fatalf("distinct uuid mismatch: got %d want %d", len(seen), uv.NonNull)
			}

			// Out-of-bounds FormatUUIDAtInto.
			if _, err := uv.FormatUUIDAtInto(nil, -1); err != ErrBoundsExceeded {
				t.Fatalf("neg idx: got %v", err)
			}
			if _, err := uv.FormatUUIDAtInto(nil, uv.NonNull); err != ErrBoundsExceeded {
				t.Fatalf("oob idx: got %v", err)
			}

			// Zero-alloc warm checks.
			allocs := testing.AllocsPerRun(20, func() {
				ok, err := vs.OpenUUIDView(0, &uv)
				if err != nil || !ok {
					t.Fatalf("warm OpenUUIDView: ok=%v err=%v", ok, err)
				}
			})
			if allocs != 0 {
				t.Fatalf("OpenUUIDView warm allocs = %v, want 0", allocs)
			}
			fmtBuf := make([]byte, 0, uuidTextLen)
			allocs = testing.AllocsPerRun(20, func() {
				var err error
				fmtBuf, err = uv.FormatUUIDAtInto(fmtBuf[:0], 0)
				if err != nil {
					t.Fatalf("warm FormatUUIDAtInto: %v", err)
				}
			})
			if allocs != 0 {
				t.Fatalf("FormatUUIDAtInto warm allocs = %v, want 0", allocs)
			}

			// Verify unverified guard.
			var vsProj VerifiedStripe
			if err := OpenProjectedStripe(stripe, []int{1}, &vsProj); err != nil {
				t.Fatal(err)
			}
			if _, err := vsProj.OpenUUIDView(0, &uv); err != ErrColUnverified {
				t.Fatalf("expected ErrColUnverified, got %v", err)
			}
			if ok, err := vsProj.OpenUUIDView(1, &uv); err != nil || ok {
				t.Fatalf("non-uuid col: ok=%v err=%v", ok, err)
			}
		})
	}

	// Corrupt UUID payload: bad tail bits in mixed-case mask and truncated payload.
	badMask := make([]byte, 1+1+2*uuidRawLen)
	badMask[0] = uuidFlagMixedCase
	badMask[1] = 0x04 // bit 2 set, only 2 non-null rows!
	badStripe := craftOneColNulls(2, TypeBytes, EncUUID, colFlagAllValid, badMask)
	var vs VerifiedStripe
	if err := OpenVerifiedStripe(badStripe, &vs); err != nil {
		t.Fatal(err)
	}
	var uv UUIDView
	if _, err := vs.OpenUUIDView(0, &uv); err != ErrCorruptStream {
		t.Fatalf("bad mask tail bits: got %v", err)
	}
	truncStripe := craftOneColNulls(2, TypeBytes, EncUUID, colFlagAllValid, badMask[:10])
	if err := OpenVerifiedStripe(truncStripe, &vs); err != nil {
		t.Fatal(err)
	}
	if _, err := vs.OpenUUIDView(0, &uv); err != ErrCorruptStream {
		t.Fatalf("truncated uuid payload: got %v", err)
	}
}

func TestParseUUIDCanonicalEdgeCases(t *testing.T) {
	// Every valid ASCII byte at position 0.
	base := []byte("550e8400-e29b-41d4-a716-446655440000")
	for b := range 256 {
		cand := slices.Clone(base)
		cand[0] = byte(b)
		_, _, hl, hu, ok := parseUUIDCanonical(cand)
		isDigit := b >= '0' && b <= '9'
		isLower := b >= 'a' && b <= 'f'
		// base has lowercase letters already, so uppercase at [0] makes row mixed-case -> reject!
		wantOK := isDigit || isLower
		if ok != wantOK {
			t.Fatalf("byte %d (%q): ok=%v want=%v hl=%v hu=%v", b, byte(b), ok, wantOK, hl, hu)
		}
	}
	// Digits-only UUID matches both lower and upper flags false.
	digits := []byte("01234567-8901-2345-6789-012345678901")
	hi, lo, hl, hu, ok := parseUUIDCanonical(digits)
	if !ok || hl || hu {
		t.Fatalf("digits-only: ok=%v hl=%v hu=%v", ok, hl, hu)
	}
	var out [36]byte
	formatUUIDCanonical(out[:], hi, lo, false)
	if !bytes.Equal(out[:], digits) {
		t.Fatalf("digits roundtrip: got %q want %q", out[:], digits)
	}
	// Uppercase roundtrip.
	upper := []byte("550E8400-E29B-41D4-A716-446655440000")
	hi, lo, hl, hu, ok = parseUUIDCanonical(upper)
	if !ok || hl || !hu {
		t.Fatalf("upper: ok=%v hl=%v hu=%v", ok, hl, hu)
	}
	formatUUIDCanonical(out[:], hi, lo, true)
	if !bytes.Equal(out[:], upper) {
		t.Fatalf("upper roundtrip: got %q want %q", out[:], upper)
	}
	// Wrong dash position / wrong length.
	for _, bad := range []string{
		"550e8400e29b-41d4-a716-446655440000",
		"550e8400-e29b-41d4-a716-44665544000",
		"550e8400-e29b-41d4-a716-4466554400000",
		"550e8400-e29b-41d4-a716-44665544000G",
		"550e8400-e29b-41d4-a716-44665544000A",
	} {
		if _, _, _, _, ok := parseUUIDCanonical([]byte(bad)); ok {
			t.Fatalf("expected reject for %q", bad)
		}
	}
}

func TestSpliceStripeColumnsInto(t *testing.T) {
	const rows = 256
	var orig Batch
	orig.ResetSchema(
		ColSpec{Name: "ts", Type: TypeInt64},
		ColSpec{Name: "uuid", Type: TypeBytes},
		ColSpec{Name: "price", Type: TypeDecimal, Scale: 2},
		ColSpec{Name: "url", Type: TypeBytes},
		ColSpec{Name: "score", Type: TypeFloat64},
		ColSpec{Name: "flag", Type: TypeBool},
	)
	uuidCol := buildBenchUUIDCol(rows, false, true)
	for i := range rows {
		orig.Cols[0].AppendInt64(1700000000 + int64(i)*1000)
		orig.Cols[1].AppendBytes(uuidCol.Bytes(i))
		orig.Cols[2].AppendInt64(int64(100 + i*7))
		orig.Cols[3].AppendBytes([]byte(fmt.Sprintf("https://api.example.com/v2/items/%d/detail", 5000+i)))
		orig.Cols[4].AppendFloat64(float64(i) * 0.25)
		orig.Cols[5].AppendBool(i%3 == 0)
	}
	orig.Rows = rows
	src, err := EncodeBatch(nil, &orig)
	if err != nil {
		t.Fatalf("EncodeBatch: %v", err)
	}

	// Build replacement columns for col 0 (ts) and col 2 (price, unnamed to test preservation).
	var newTS Column
	newTS.Init(ColSpec{Name: "ts", Type: TypeInt64})
	var newPrice Column
	newPrice.Init(ColSpec{Name: "", Type: TypeDecimal, Scale: 2})
	for i := range rows {
		newTS.AppendInt64(1800000000 + int64(i)*500)
		newPrice.AppendInt64(int64(9000 + i*11))
	}
	reps := []ColumnReplacement{
		{ColIdx: 2, Col: &newPrice},
		{ColIdx: 0, Col: &newTS},
	}
	var enc StripeEncoder
	spliced, err := enc.SpliceStripeColumnsInto(nil, src, reps)
	if err != nil {
		t.Fatalf("SpliceStripeColumnsInto: %v", err)
	}

	// Verify untouched column spans are byte-for-byte identical to src.
	for _, untouched := range []int{1, 3, 4, 5} {
		spOld := stripeSpan(src, untouched)
		spNew := stripeSpan(spliced, untouched)
		if spOld.enc != spNew.enc || spOld.colFlags != spNew.colFlags || spOld.colType != spNew.colType || spOld.scale != spNew.scale {
			t.Fatalf("col %d meta changed: old=%+v new=%+v", untouched, spOld, spNew)
		}
		if !bytes.Equal(src[spOld.nameStart:spOld.payloadEnd], spliced[spNew.nameStart:spNew.payloadEnd]) {
			t.Fatalf("col %d raw span bytes changed", untouched)
		}
	}

	// Validate & decode full spliced stripe.
	var got Batch
	if err := DecodeBatchInto(&got, spliced); err != nil {
		t.Fatalf("DecodeBatchInto spliced: %v", err)
	}
	if got.Cols[2].Name != "price" {
		t.Fatalf("unnamed replacement did not preserve name: got %q", got.Cols[2].Name)
	}
	for i := range rows {
		if got.Cols[0].I64[i] != newTS.I64[i] {
			t.Fatalf("row %d ts mismatch", i)
		}
		if !bytes.Equal(got.Cols[1].Bytes(i), orig.Cols[1].Bytes(i)) {
			t.Fatalf("row %d uuid mismatch", i)
		}
		if got.Cols[2].I64[i] != newPrice.I64[i] {
			t.Fatalf("row %d price mismatch", i)
		}
		if !bytes.Equal(got.Cols[3].Bytes(i), orig.Cols[3].Bytes(i)) {
			t.Fatalf("row %d url mismatch", i)
		}
		if math.Float64bits(got.Cols[4].F64[i]) != math.Float64bits(orig.Cols[4].F64[i]) {
			t.Fatalf("row %d score mismatch", i)
		}
		if got.Cols[5].Bool(i) != orig.Cols[5].Bool(i) {
			t.Fatalf("row %d flag mismatch", i)
		}
	}

	// 0-column splice yields byte-for-byte identical stripe.
	same, err := SpliceStripeColumnsInto(nil, src, nil)
	if err != nil || !bytes.Equal(same, src) {
		t.Fatalf("identity splice mismatch: err=%v len=%d/%d", err, len(same), len(src))
	}

	// Zero-alloc warm check.
	dst := make([]byte, 0, len(spliced)+1024)
	if _, err := enc.SpliceStripeColumnsInto(dst[:0], src, reps); err != nil {
		t.Fatal(err)
	}
	allocs := testing.AllocsPerRun(20, func() {
		var err error
		dst, err = enc.SpliceStripeColumnsInto(dst[:0], src, reps)
		if err != nil {
			t.Fatalf("warm splice: %v", err)
		}
	})
	if allocs != 0 {
		t.Fatalf("SpliceStripeColumnsInto warm allocs = %v, want 0", allocs)
	}

	// Fail-closed checks.
	if _, err := enc.SpliceStripeColumnsInto(nil, src, []ColumnReplacement{{ColIdx: -1, Col: &newTS}}); err != ErrBoundsExceeded {
		t.Fatalf("neg colIdx: got %v", err)
	}
	if _, err := enc.SpliceStripeColumnsInto(nil, src, []ColumnReplacement{{ColIdx: 6, Col: &newTS}}); err != ErrBoundsExceeded {
		t.Fatalf("oob colIdx: got %v", err)
	}
	if _, err := enc.SpliceStripeColumnsInto(nil, src, []ColumnReplacement{{ColIdx: 0, Col: &newTS}, {ColIdx: 0, Col: &newTS}}); err != ErrInvalidColumn {
		t.Fatalf("dup colIdx: got %v", err)
	}
	if _, err := enc.SpliceStripeColumnsInto(nil, src, []ColumnReplacement{{ColIdx: 0, Col: nil}}); err != ErrInvalidColumn {
		t.Fatalf("nil col: got %v", err)
	}
	var shortCol Column
	shortCol.Init(ColSpec{Name: "ts", Type: TypeInt64})
	shortCol.AppendInt64(1)
	if _, err := enc.SpliceStripeColumnsInto(nil, src, []ColumnReplacement{{ColIdx: 0, Col: &shortCol}}); err != ErrInvalidColumn {
		t.Fatalf("row mismatch: got %v", err)
	}
	var wrongType Column
	wrongType.Init(ColSpec{Name: "ts", Type: TypeFloat64})
	for range rows {
		wrongType.AppendFloat64(1.0)
	}
	if _, err := enc.SpliceStripeColumnsInto(nil, src, []ColumnReplacement{{ColIdx: 0, Col: &wrongType}}); err != ErrInvalidColumn {
		t.Fatalf("type mismatch: got %v", err)
	}
	var wrongScale Column
	wrongScale.Init(ColSpec{Name: "price", Type: TypeDecimal, Scale: 4})
	for range rows {
		wrongScale.AppendInt64(1)
	}
	if _, err := enc.SpliceStripeColumnsInto(nil, src, []ColumnReplacement{{ColIdx: 2, Col: &wrongScale}}); err != ErrInvalidColumn {
		t.Fatalf("scale mismatch: got %v", err)
	}
	var wrongName Column
	wrongName.Init(ColSpec{Name: "other", Type: TypeInt64})
	for range rows {
		wrongName.AppendInt64(1)
	}
	if _, err := enc.SpliceStripeColumnsInto(nil, src, []ColumnReplacement{{ColIdx: 0, Col: &wrongName}}); err != ErrInvalidColumn {
		t.Fatalf("name mismatch: got %v", err)
	}
	// Corrupt src: flip bit in untouched col payload.
	corrupt := slices.Clone(src)
	corrupt[len(corrupt)-1] ^= 0x01
	if _, err := enc.SpliceStripeColumnsInto(nil, corrupt, reps); err != ErrBadCRC {
		t.Fatalf("corrupt src payload: got %v", err)
	}
	// Corrupt src: bad magic.
	badMagic := slices.Clone(src)
	badMagic[0] = 'X'
	if _, err := enc.SpliceStripeColumnsInto(nil, badMagic, reps); err != ErrBadMagic {
		t.Fatalf("bad magic: got %v", err)
	}
	// Truncated src.
	if _, err := enc.SpliceStripeColumnsInto(nil, src[:10], reps); err != ErrCorruptStream {
		t.Fatalf("truncated src: got %v", err)
	}
}

func TestSpliceWideStripe(t *testing.T) {
	const rows = 5000
	var wb WideBatch
	wb.Cols = make([]Column, 2)
	wb.Cols[0] = Column{
		Name:  "a",
		Type:  TypeInt64,
		Rows:  rows,
		I64:   make([]int64, rows),
		Nulls: make([]uint64, NullWords(rows)),
	}
	wb.Cols[1] = Column{
		Name:  "b",
		Type:  TypeBytes,
		Rows:  rows,
		Refs:  make([]uint64, rows),
		Nulls: make([]uint64, NullWords(rows)),
	}
	for i := range rows {
		wb.Cols[0].I64[i] = int64(i * 3)
		s := fmt.Sprintf("row-%06d-payload", i)
		off := len(wb.Cols[1].Arena)
		wb.Cols[1].Arena = append(wb.Cols[1].Arena, s...)
		wb.Cols[1].Refs[i] = PackRef(off, len(s))
	}
	wb.Rows = rows
	src, err := EncodeWideStripe(nil, &wb)
	if err != nil {
		t.Fatalf("EncodeWideStripe: %v", err)
	}
	repA := Column{
		Name:  "a",
		Type:  TypeInt64,
		Rows:  rows,
		I64:   make([]int64, rows),
		Nulls: make([]uint64, NullWords(rows)),
	}
	for i := range rows {
		repA.I64[i] = int64(100000 + i)
	}
	spliced, err := SpliceStripeColumnsInto(nil, src, []ColumnReplacement{{ColIdx: 0, Col: &repA}})
	if err != nil {
		t.Fatalf("SpliceStripeColumnsInto wide: %v", err)
	}
	nCols, nRows, err := ValidateWideStripe(spliced)
	if err != nil || nCols != 2 || nRows != rows {
		t.Fatalf("ValidateWideStripe: cols=%d rows=%d err=%v", nCols, nRows, err)
	}
	// Untouched col 1 must be byte-identical.
	spOld, spNew := stripeSpan(src, 1), stripeSpan(spliced, 1)
	if !bytes.Equal(src[spOld.nameStart:spOld.payloadEnd], spliced[spNew.nameStart:spNew.payloadEnd]) {
		t.Fatal("wide untouched col bytes changed")
	}
}

func TestFSSTEncodeDecodeRoundTripAfterSpeedup(t *testing.T) {
	col := buildBenchFSSTCol(512)
	// Add nulls and short tail strings (< 8 bytes).
	col.SetNull(7)
	col.SetNull(128)
	col.Refs[0] = PackRef(len(col.Arena), 0) // empty
	col.Arena = append(col.Arena, "abc"...)
	col.Refs[1] = PackRef(len(col.Arena)-3, 3)
	col.Arena = append(col.Arena, "1234567"...)
	col.Refs[2] = PackRef(len(col.Arena)-7, 7)

	var enc StripeEncoder
	payload, ok := enc.tryEncodeFSST(&col, col.Rows, len(col.Arena)+col.Rows*4)
	if !ok {
		t.Fatal("expected FSST encode to succeed")
	}
	var out Column
	out.Type = TypeBytes
	out.Rows = col.Rows
	out.resizeNulls(col.Rows)
	copy(out.Nulls, col.Nulls)
	out.hasNulls = col.hasNulls
	if err := out.decodeFSST(col.Rows, payload); err != nil {
		t.Fatalf("decodeFSST: %v", err)
	}
	for i := range col.Rows {
		if col.IsNull(i) {
			if !out.IsNull(i) {
				t.Fatalf("row %d expected null", i)
			}
			continue
		}
		if !bytes.Equal(col.Bytes(i), out.Bytes(i)) {
			t.Fatalf("row %d mismatch: got %q want %q", i, out.Bytes(i), col.Bytes(i))
		}
	}
	// Verify binary.LittleEndian safety on decode (cross-check single-row).
	v, err := parseFSSTMeta(payload, col.Rows)
	if err != nil {
		t.Fatalf("parseFSSTMeta: %v", err)
	}
	var rowBuf []byte
	for _, r := range []int{0, 1, 2, 10, 511} {
		rowBuf, err = v.decodeRowInto(rowBuf[:0], r)
		if err != nil {
			t.Fatalf("decodeRowInto %d: %v", r, err)
		}
		if !bytes.Equal(rowBuf, col.Bytes(r)) {
			t.Fatalf("row %d single mismatch: got %q want %q", r, rowBuf, col.Bytes(r))
		}
	}
	_ = binary.LittleEndian
}
