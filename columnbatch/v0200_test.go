package columnbatch

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"math"
	"math/rand"
	"strings"
	"testing"
)

func TestEncDeltaFORMode2ZigZagAndTemplateMulti(t *testing.T) {
	// 1. Standalone jittery deltas around 0: ZigZag-Delta (mode 2) drops the 8B minDelta header.
	const n = 256
	vals := make([]int64, n)
	cur := int64(5_000_000)
	for i := range n {
		switch i % 4 {
		case 0:
			cur += 1
		case 1:
			cur -= 1
		case 2:
			cur += 0
		case 3:
			cur += 1
		}
		vals[i] = cur
	}
	var wb WideBatch
	wb.ResetSchema(ColSpec{Name: "v", Type: TypeInt64})
	for _, v := range vals {
		wb.Cols[0].AppendInt64(v)
	}
	wb.Rows = n
	stripe, vs := encodeTestWideStripe(t, &wb)
	if got := vs.ColEncoding(0); got != EncDeltaFOR {
		t.Fatalf("expected EncDeltaFOR, got %s", got)
	}
	ci := vs.column(0)
	if len(ci.data) < 2 || ci.data[0] != 2 {
		t.Fatalf("expected EncDeltaFOR mode 2 (ZigZag-Delta-Bitpack), got mode=%d len=%d", ci.data[0], len(ci.data))
	}

	// Verify full decode, row decode, selected-row decode.
	dec := GetBatch()
	defer PutBatch(dec)
	if err := DecodeBatchInto(dec, stripe); err != nil {
		t.Fatalf("DecodeBatchInto: %v", err)
	}
	for i, w := range vals {
		if dec.Cols[0].I64[i] != w {
			t.Fatalf("row %d: got %d want %d", i, dec.Cols[0].I64[i], w)
		}
	}
	rowBatch := GetBatch()
	defer PutBatch(rowBatch)
	for _, r := range []int{0, 1, 7, 63, 64, 127, 255} {
		if err := DecodeRowProjectedInto(rowBatch, stripe, r, nil); err != nil {
			t.Fatalf("DecodeRowProjectedInto(%d): %v", r, err)
		}
		if rowBatch.Cols[0].I64[0] != vals[r] {
			t.Fatalf("row decode %d: got %d want %d", r, rowBatch.Cols[0].I64[0], vals[r])
		}
	}
	sel := []uint32{0, 5, 19, 64, 130, 255}
	var sc CompressedOpScratch
	selBatch := GetBatch()
	defer PutBatch(selBatch)
	if err := vs.DecodeSelectedRowsInto(selBatch, sel, []int{0}, &sc); err != nil {
		t.Fatalf("DecodeSelectedRowsInto: %v", err)
	}
	for i, r := range sel {
		if selBatch.Cols[0].I64[i] != vals[r] {
			t.Fatalf("selected row %d (idx %d): got %d want %d", r, i, selBatch.Cols[0].I64[i], vals[r])
		}
	}

	// 2. Multi-template URL column with disjoint monotonic int64 slot ranges:
	//    Template 0: /orders/5000001..5001600, Template 1: /users/0..199.
	var twb WideBatch
	twb.ResetSchema(ColSpec{Name: "url", Type: TypeBytes})
	const t0Rows = 1600
	const t1Rows = 200
	totalRows := t0Rows + t1Rows
	wantURLs := make([]string, 0, totalRows)
	i0, i1 := 0, 0
	for r := 0; r < totalRows; r++ {
		var s string
		if i1 < t1Rows && (r%9 == 4 || i0 >= t0Rows) {
			s = fmt.Sprintf("https://api.example.com/users/%d", i1)
			i1++
		} else {
			s = fmt.Sprintf("https://api.example.com/orders/%d", 5_000_001+i0)
			i0++
		}
		wantURLs = append(wantURLs, s)
		twb.Cols[0].AppendString(s)
	}
	twb.Rows = totalRows
	tStripe, tVS := encodeTestWideStripe(t, &twb)
	if enc := tVS.ColEncoding(0); enc != EncTemplate {
		t.Fatalf("expected EncTemplate for multi-template URLs, got %s", enc)
	}

	// Round-trip decode.
	tDec := GetBatch()
	defer PutBatch(tDec)
	if err := DecodeBatchInto(tDec, tStripe); err != nil {
		t.Fatalf("DecodeBatchInto(template): %v", err)
	}
	for r, w := range wantURLs {
		if got := string(tDec.Cols[0].Bytes(r)); got != w {
			t.Fatalf("template row %d: got %q want %q", r, got, w)
		}
	}

	// OpenTemplateView, OpenTemplateInt64View, MatchTextEq, MatchTextLikeRange — 0 allocs warm!
	var tv TemplateView
	ok, err := tVS.OpenTemplateInt64View(0, &tv, &sc)
	if err != nil || !ok || tv.NumTemplates != 2 || !tv.IsSingleInt64 {
		t.Fatalf("OpenTemplateInt64View: ok=%v err=%v numTpls=%d single=%v", ok, err, tv.NumTemplates, tv.IsSingleInt64)
	}
	var eqDst, likeDst []uint32
	target := []byte("https://api.example.com/orders/5000420")
	allocs := testing.AllocsPerRun(50, func() {
		var ok2 bool
		var e2 error
		ok2, e2 = tVS.OpenTemplateView(0, &tv, &sc)
		if !ok2 || e2 != nil {
			t.Fatal("OpenTemplateView failed")
		}
		ok2, e2 = tVS.OpenTemplateInt64View(0, &tv, &sc)
		if !ok2 || e2 != nil {
			t.Fatal("OpenTemplateInt64View failed")
		}
		eqDst, ok2, e2 = tVS.MatchTextEq(0, target, eqDst[:0], &sc)
		if !ok2 || e2 != nil || len(eqDst) != 1 {
			t.Fatalf("MatchTextEq failed: len=%d ok=%v err=%v", len(eqDst), ok2, e2)
		}
		likeDst, ok2, e2 = tVS.MatchTextLikeRange(0, "%/orders/500042%", false, 0, totalRows, likeDst[:0], &sc)
		if !ok2 || e2 != nil || len(likeDst) != 10 {
			t.Fatalf("MatchTextLikeRange failed: len=%d ok=%v err=%v", len(likeDst), ok2, e2)
		}
	})
	if allocs != 0 {
		t.Fatalf("warm multi-template ops allocated %v allocs/op, want 0", allocs)
	}
}

func TestEncDeltaFORMode2EdgeCasesAndCorruption(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	// Test extreme values (MinInt64/MaxInt64), NULLs, 1-row, 2-row, empty.
	cases := [][]struct {
		v    int64
		null bool
	}{
		{},
		{{v: math.MinInt64}},
		{{v: math.MaxInt64}, {v: math.MinInt64}},
		{{v: 0, null: true}, {v: 5}, {v: 4}, {v: 6}, {v: 5, null: true}, {v: 6}},
	}
	for ci, rows := range cases {
		var wb WideBatch
		wb.ResetSchema(ColSpec{Name: "x", Type: TypeInt64})
		for _, r := range rows {
			if r.null {
				wb.Cols[0].AppendNull()
			} else {
				wb.Cols[0].AppendInt64(r.v)
			}
		}
		wb.Rows = len(rows)
		stripe, _ := encodeTestWideStripe(t, &wb)
		dec := GetBatch()
		if err := DecodeBatchInto(dec, stripe); err != nil {
			PutBatch(dec)
			t.Fatalf("case %d DecodeBatchInto: %v", ci, err)
		}
		for i, r := range rows {
			if dec.Cols[0].IsNull(i) != r.null {
				t.Fatalf("case %d row %d null mismatch", ci, i)
			}
			if !r.null && dec.Cols[0].I64[i] != r.v {
				t.Fatalf("case %d row %d got %d want %d", ci, i, dec.Cols[0].I64[i], r.v)
			}
		}
		PutBatch(dec)
	}

	// Randomized round-trip with small signed deltas (triggers mode 2 frequently).
	mode2Hits := 0
	for trial := range 30 {
		n := 8 + rng.Intn(300)
		var wb WideBatch
		wb.ResetSchema(ColSpec{Name: "x", Type: TypeInt64})
		cur := rng.Int63n(10_000_000) - 5_000_000
		span := int64(1 + rng.Intn(128))
		for range n {
			if rng.Intn(10) == 0 {
				wb.Cols[0].AppendNull()
				continue
			}
			cur += rng.Int63n(span*2+1) - span
			wb.Cols[0].AppendInt64(cur)
		}
		wb.Rows = n
		stripe, vs := encodeTestWideStripe(t, &wb)
		if vs.ColEncoding(0) == EncDeltaFOR && len(vs.column(0).data) > 0 && vs.column(0).data[0] == 2 {
			mode2Hits++
		}
		dec := GetBatch()
		if err := DecodeBatchInto(dec, stripe); err != nil {
			PutBatch(dec)
			t.Fatalf("trial %d decode: %v", trial, err)
		}
		for i := range n {
			if dec.Cols[0].IsNull(i) != wb.Cols[0].IsNull(i) {
				t.Fatalf("trial %d row %d null mismatch", trial, i)
			}
			if !wb.Cols[0].IsNull(i) && dec.Cols[0].I64[i] != wb.Cols[0].I64[i] {
				t.Fatalf("trial %d row %d val mismatch: got %d want %d", trial, i, dec.Cols[0].I64[i], wb.Cols[0].I64[i])
			}
		}
		// Check selected decode parity.
		var sel []uint32
		for i := range n {
			if rng.Intn(4) == 0 {
				sel = append(sel, uint32(i))
			}
		}
		if len(sel) > 0 {
			var sc CompressedOpScratch
			selBatch := GetBatch()
			if err := vs.DecodeSelectedRowsInto(selBatch, sel, []int{0}, &sc); err != nil {
				PutBatch(selBatch)
				t.Fatalf("trial %d DecodeSelectedRowsInto: %v", trial, err)
			}
			for i, r := range sel {
				if selBatch.Cols[0].IsNull(i) != wb.Cols[0].IsNull(int(r)) {
					PutBatch(selBatch)
					t.Fatalf("trial %d sel row %d null mismatch", trial, r)
				}
				if !wb.Cols[0].IsNull(int(r)) && selBatch.Cols[0].I64[i] != wb.Cols[0].I64[int(r)] {
					PutBatch(selBatch)
					t.Fatalf("trial %d sel row %d val mismatch", trial, r)
				}
			}
			PutBatch(selBatch)
		}
		PutBatch(dec)
	}
	if mode2Hits == 0 {
		t.Fatal("expected at least one randomized trial to pick EncDeltaFOR mode 2")
	}

	// Corrupt mode-2 payload (truncated / bw>64 / unknown mode) must fail closed.
	for _, bad := range [][]byte{
		{2, 65, 0, 0, 0, 0, 0, 0, 0, 0},      // bw > 64
		{2, 8, 0, 0, 0, 0, 0, 0, 0, 0},       // truncated packed bytes for rows=4
		{2, 8, 0, 0, 0, 0, 0, 0, 0, 0, 1, 2}, // short packed bytes for rows=4
		{3, 8, 0, 0, 0, 0, 0, 0, 0, 0, 1, 2}, // unknown mode 3
	} {
		s := craftOneColNulls(4, TypeInt64, EncDeltaFOR, colFlagAllValid, bad)
		dec := GetBatch()
		err := DecodeBatchInto(dec, s)
		PutBatch(dec)
		if err == nil {
			t.Fatalf("expected error for corrupt EncDeltaFOR payload %x", bad)
		}
	}
}

func TestWSK1TemplateBoundsSoundnessAndEdgeCases(t *testing.T) {
	// 1. Multi-template canonical unpadded (2 templates) + VTT1 stripping preservation.
	var wb WideBatch
	wb.ResetSchema(ColSpec{Name: "url", Type: TypeBytes})
	rows := 200
	vals := make([]string, 0, rows)
	for i := range rows {
		var s string
		if i%5 == 0 {
			s = fmt.Sprintf("https://example.com/users/%d/profile", 100+i/5)
		} else {
			s = fmt.Sprintf("https://example.com/orders/%d", 5_000_001+i)
		}
		vals = append(vals, s)
		wb.Cols[0].AppendString(s)
	}
	wb.Rows = rows

	var b WideSkipBuilder
	raw, err := b.BuildMetaInto(nil, &wb, []int{0})
	if err != nil {
		t.Fatalf("BuildMetaInto: %v", err)
	}
	v, err := OpenWideSkipView(raw, 1)
	if err != nil {
		t.Fatalf("OpenWideSkipView: %v", err)
	}
	if !v.HasTemplateBounds(0) {
		t.Fatal("expected HasTemplateBounds(0) == true")
	}
	if !v.HasVTT1(0) {
		t.Fatal("expected HasVTT1(0) == true")
	}

	// Present rows MUST never be skipped.
	for _, s := range vals {
		bs := []byte(s)
		if v.CanSkipTemplateEq(0, bs) {
			t.Fatalf("FALSE SKIP Eq on present value %q", s)
		}
		for pLen := 1; pLen <= len(bs); pLen++ {
			if v.CanSkipTemplatePrefix(0, bs[:pLen]) {
				t.Fatalf("FALSE SKIP Prefix on present value %q prefix %q", s, bs[:pLen])
			}
		}
	}

	// Absent values MUST skip cleanly.
	skipEq := []string{
		"https://example.com/orders/4999999",
		"https://example.com/orders/5009999",
		"https://example.com/orders/005000005",               // leading zero on unpadded
		"https://example.com/orders/-5000005",                // negative
		"https://example.com/orders/99999999999999999999999", // overflow
		"https://example.com/users/99/profile",
		"https://example.com/users/500/profile",
		"https://example.com/users/100/settings",
		"https://other.com/orders/5000005",
	}
	for _, s := range skipEq {
		if !v.CanSkipTemplateEq(0, []byte(s)) {
			t.Fatalf("expected CanSkipTemplateEq(%q) == true", s)
		}
	}
	skipPfx := []string{
		"https://example.com/orders/4",
		"https://example.com/orders/5009",
		"https://example.com/orders/9",
		"https://example.com/orders/0",
		"https://example.com/users/99/",
		"https://example.com/users/100/settings",
		"https://example.com/items/",
	}
	for _, s := range skipPfx {
		if !v.CanSkipTemplatePrefix(0, []byte(s)) {
			t.Fatalf("expected CanSkipTemplatePrefix(%q) == true", s)
		}
	}

	// 0 allocs warm check.
	litMiss := []byte("https://example.com/orders/4999999")
	pfxMiss := []byte("https://example.com/orders/4")
	allocs := testing.AllocsPerRun(100, func() {
		if !v.CanSkipTemplateEq(0, litMiss) || !v.CanSkipTemplatePrefix(0, pfxMiss) {
			t.Fatal("skip failed")
		}
	})
	if allocs != 0 {
		t.Fatalf("WSK1 template skip allocated %v allocs/op, want 0", allocs)
	}

	// StripWideSkipVTT1Into removes VTT1 while preserving template bounds.
	stripped, err := StripWideSkipVTT1Into(nil, raw, 1)
	if err != nil {
		t.Fatalf("StripWideSkipVTT1Into: %v", err)
	}
	sv, err := OpenWideSkipView(stripped, 1)
	if err != nil {
		t.Fatalf("OpenWideSkipView(stripped): %v", err)
	}
	if sv.HasVTT1(0) || !sv.HasTemplateBounds(0) {
		t.Fatalf("strip mismatch: hasVTT1=%v hasTpl=%v", sv.HasVTT1(0), sv.HasTemplateBounds(0))
	}
	if !sv.CanSkipTemplateEq(0, litMiss) || !sv.CanSkipTemplatePrefix(0, pfxMiss) {
		t.Fatal("stripped WSK1 lost template skip bounds")
	}

	// 2. Fixed-width zero-padded template (padWidth = 5).
	var pwb WideBatch
	pwb.ResetSchema(ColSpec{Name: "code", Type: TypeBytes})
	for i := range 50 {
		pwb.Cols[0].AppendString(fmt.Sprintf("item-%05d", 100+i))
	}
	pwb.Rows = 50
	pRaw, err := b.BuildMetaInto(nil, &pwb, nil)
	if err != nil {
		t.Fatal(err)
	}
	pv, err := OpenWideSkipView(pRaw, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !pv.HasTemplateBounds(0) {
		t.Fatal("expected padded template bounds")
	}
	if pv.CanSkipTemplateEq(0, []byte("item-00125")) || pv.CanSkipTemplatePrefix(0, []byte("item-0012")) {
		t.Fatal("false skip on present padded value")
	}
	if !pv.CanSkipTemplateEq(0, []byte("item-125")) || !pv.CanSkipTemplateEq(0, []byte("item-00200")) {
		t.Fatal("expected skip on unpadded / out-of-range padded value")
	}
	if !pv.CanSkipTemplatePrefix(0, []byte("item-002")) || !pv.CanSkipTemplatePrefix(0, []byte("item-01")) {
		t.Fatal("expected skip on out-of-range padded prefix")
	}

	// 3. >4 templates -> fail open (HasTemplateBounds == false).
	var mwb WideBatch
	mwb.ResetSchema(ColSpec{Name: "u", Type: TypeBytes})
	for i := range 25 {
		mwb.Cols[0].AppendString(fmt.Sprintf("https://example.com/t%d/%d", i%5, i))
	}
	mwb.Rows = 25
	mRaw, err := b.BuildMetaInto(nil, &mwb, nil)
	if err != nil {
		t.Fatal(err)
	}
	mv, err := OpenWideSkipView(mRaw, 1)
	if err != nil {
		t.Fatal(err)
	}
	if mv.HasTemplateBounds(0) {
		t.Fatal("expected >4 templates to decline WideSkipFlagHasTemplateBounds")
	}
	if mv.CanSkipTemplateEq(0, []byte("anything")) || mv.CanSkipTemplatePrefix(0, []byte("any")) {
		t.Fatal("expected fail-open false when template bounds absent")
	}

	// 4. Mixed padding (leading zero + unpadded different widths) -> fail open.
	var xwb WideBatch
	xwb.ResetSchema(ColSpec{Name: "u", Type: TypeBytes})
	xwb.Cols[0].AppendString("item-00042")
	xwb.Cols[0].AppendString("item-42")
	xwb.Cols[0].AppendString("item-00043")
	xwb.Cols[0].AppendString("item-44")
	xwb.Rows = 4
	xRaw, err := b.BuildMetaInto(nil, &xwb, nil)
	if err != nil {
		t.Fatal(err)
	}
	xv, err := OpenWideSkipView(xRaw, 1)
	if err != nil {
		t.Fatal(err)
	}
	if xv.HasTemplateBounds(0) {
		t.Fatal("expected mixed padding to decline template bounds")
	}

	// 5. Hash-only fallback (prefix > 64 bytes, <= 256 bytes).
	longPfx := "https://example.com/" + strings.Repeat("segment/", 8) // 84 bytes
	var lwb WideBatch
	lwb.ResetSchema(ColSpec{Name: "u", Type: TypeBytes})
	for i := range 16 {
		lwb.Cols[0].AppendString(fmt.Sprintf("%s%d", longPfx, 1000+i))
	}
	lwb.Rows = 16
	lRaw, err := b.BuildMetaInto(nil, &lwb, nil)
	if err != nil {
		t.Fatal(err)
	}
	lv, err := OpenWideSkipView(lRaw, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !lv.HasTemplateBounds(0) {
		t.Fatal("expected hash-only template bounds for 84-byte prefix")
	}
	if !lv.CanSkipTemplateEq(0, []byte(longPfx+"999")) {
		t.Fatal("expected hash-only CanSkipTemplateEq to skip out-of-range int")
	}
	if lv.CanSkipTemplateEq(0, []byte(longPfx+"1005")) {
		t.Fatal("false skip on hash-only present row")
	}
	if lv.CanSkipTemplatePrefix(0, []byte("https://example.com/")) {
		t.Fatal("hash-only CanSkipTemplatePrefix must fail open when len(prefix) <= pLen")
	}

	// 6. Corrupt template bounds rejected by OpenWideSkipView.
	corrupt := append([]byte(nil), pRaw...)
	corrupt[len(corrupt)-1] ^= 0x55
	tbl := crc32.MakeTable(crc32.Castagnoli)
	binary.LittleEndian.PutUint32(corrupt[8:12], crc32.Checksum(corrupt[WideSkipHeaderBytes:], tbl))
	if _, err := OpenWideSkipView(corrupt, 1); err == nil {
		t.Fatal("expected OpenWideSkipView to reject tampered template bounds bytes")
	}
}

func TestCompactMonotonicKeyBlockAllWidthsAndErrors(t *testing.T) {
	for _, width := range []int{8, 9} {
		const n = 1024
		base := uint64(1_000_000)
		keys := make([][]byte, n)
		for i := range n {
			k := make([]byte, width)
			if width == 9 {
				k[0] = 0x20
				binary.BigEndian.PutUint64(k[1:9], base+uint64(i))
			} else {
				binary.BigEndian.PutUint64(k[0:8], base+uint64(i))
			}
			keys[i] = k
		}
		kb, err := EncodeKeyBlockInto(nil, keys)
		if err != nil {
			t.Fatalf("width=%d EncodeKeyBlockInto: %v", width, err)
		}
		wantLen := 17
		if width == 9 {
			wantLen = 18
		}
		if len(kb) != wantLen {
			t.Fatalf("width=%d got compact len %d, want %d", width, len(kb), wantLen)
		}
		if err := ValidateKeyBlock(kb, n); err != nil {
			t.Fatalf("width=%d ValidateKeyBlock: %v", width, err)
		}
		if err := CheckKeyBlockHeader(kb, n); err != nil {
			t.Fatalf("width=%d CheckKeyBlockHeader: %v", width, err)
		}
		if first, ok := FirstKeyInBlock(kb, n); !ok || !bytes.Equal(first, keys[0]) {
			t.Fatalf("width=%d FirstKeyInBlock mismatch", width)
		}

		for _, idx := range []int{0, 1, 15, 16, 511, n - 1} {
			r, found, ok := SeekKeyBlock(kb, n, keys[idx])
			if !ok || !found || r != idx {
				t.Fatalf("width=%d SeekKeyBlock(%d) = (%d,%v,%v)", width, idx, r, found, ok)
			}
			gotKey, ok := AppendKeyFromBlock(nil, kb, n, idx)
			if !ok || !bytes.Equal(gotKey, keys[idx]) {
				t.Fatalf("width=%d AppendKeyFromBlock(%d) mismatch", width, idx)
			}
		}

		var probes [][]byte
		for _, off := range []int64{-5, -1, 0, 1, 500, n - 1, n, n + 5} {
			v := int64(base) + off
			k := make([]byte, width)
			if width == 9 {
				k[0] = 0x20
				binary.BigEndian.PutUint64(k[1:9], uint64(v))
			} else {
				binary.BigEndian.PutUint64(k[0:8], uint64(v))
			}
			probes = append(probes, k)
			probes = append(probes, k[:width-1])
			probes = append(probes, append(k, 0x01))
		}
		if width == 9 {
			probes = append(probes, []byte{0x19, 0xff, 0xff}, []byte{0x21, 0x00, 0x00}, []byte{})
		} else {
			probes = append(probes, []byte{})
		}
		for _, p := range probes {
			wantRank := n
			wantFound := false
			for i, k := range keys {
				c := bytes.Compare(k, p)
				if c >= 0 {
					wantRank = i
					wantFound = c == 0
					break
				}
			}
			gotRank, gotFound, ok := SeekKeyBlock(kb, n, p)
			if !ok || gotRank != wantRank || gotFound != wantFound {
				t.Fatalf("width=%d probe %x: got (%d,%v,%v) want (%d,%v,true)", width, p, gotRank, gotFound, ok, wantRank, wantFound)
			}
		}

		decKeys, _, ok := DecodeKeyBlockInto(kb, n, nil, nil)
		if !ok || len(decKeys) != n {
			t.Fatalf("width=%d DecodeKeyBlockInto failed", width)
		}
		for i, k := range keys {
			if !bytes.Equal(decKeys[i], k) {
				t.Fatalf("width=%d DecodeKeyBlockInto[%d] mismatch", width, i)
			}
		}

		next := make([]byte, width)
		if width == 9 {
			next[0] = 0x20
			binary.BigEndian.PutUint64(next[1:9], base+n)
		} else {
			binary.BigEndian.PutUint64(next[0:8], base+n)
		}
		kbNext := AppendKeyToBlock(nil, kb, n, keys[n-1], next)
		if len(kbNext) != wantLen {
			t.Fatalf("width=%d AppendKeyToBlock(+1) len=%d want %d", width, len(kbNext), wantLen)
		}
		if err := ValidateKeyBlock(kbNext, n+1); err != nil {
			t.Fatalf("width=%d ValidateKeyBlock(kbNext): %v", width, err)
		}

		gap := make([]byte, width)
		if width == 9 {
			gap[0] = 0x20
			binary.BigEndian.PutUint64(gap[1:9], base+n+1)
		} else {
			binary.BigEndian.PutUint64(gap[0:8], base+n+1)
		}
		kbGap := AppendKeyToBlock(nil, kb, n, keys[n-1], gap)
		if err := ValidateKeyBlock(kbGap, n+1); err != nil {
			t.Fatalf("width=%d ValidateKeyBlock(kbGap): %v", width, err)
		}
		if r, found, ok := SeekKeyBlock(kbGap, n+1, gap); !ok || !found || r != n {
			t.Fatalf("width=%d SeekKeyBlock(gap) = (%d,%v,%v)", width, r, found, ok)
		}

		probe := keys[777]
		allocs := testing.AllocsPerRun(100, func() {
			if _, ok := FirstKeyInBlock(kb, n); !ok {
				t.Fatal("FirstKeyInBlock failed")
			}
			if r, f, ok := SeekKeyBlock(kb, n, probe); !ok || !f || r != 777 {
				t.Fatal("SeekKeyBlock failed")
			}
		})
		if allocs != 0 {
			t.Fatalf("width=%d SeekKeyBlock allocs=%v want 0", width, allocs)
		}

		badRows := append([]byte(nil), kb...)
		badRows[len(badRows)-1] ^= 1
		if err := ValidateKeyBlock(badRows, n); err == nil {
			t.Fatalf("width=%d expected error on mismatched row count", width)
		}
		if err := ValidateKeyBlock(kb[:len(kb)-1], n); err == nil {
			t.Fatalf("width=%d expected error on truncated header", width)
		}
		badWidth := append([]byte(nil), kb...)
		badWidth[4] = 7
		if err := ValidateKeyBlock(badWidth, n); err == nil {
			t.Fatalf("width=%d expected error on bad width", width)
		}
	}

	validMax := make([][]byte, 4)
	for i := range 4 {
		k := make([]byte, 8)
		binary.BigEndian.PutUint64(k, uint64(math.MaxUint64-3)+uint64(i))
		validMax[i] = k
	}
	kbMax := EncodeKeyBlock(nil, validMax)
	if len(kbMax) != 17 {
		t.Fatalf("expected compact len 17 for keys ending at MaxUint64, got %d", len(kbMax))
	}
	if err := ValidateKeyBlock(kbMax, 4); err != nil {
		t.Fatalf("ValidateKeyBlock(MaxUint64): %v", err)
	}
	ovCorrupt := append([]byte(nil), kbMax...)
	binary.BigEndian.PutUint64(ovCorrupt[5:13], math.MaxUint64-2)
	if err := ValidateKeyBlock(ovCorrupt, 4); err == nil {
		t.Fatal("expected overflow rejection in monotonic keyBlock")
	}
}

func TestEncTemplateLikeContainsFuzzParity(t *testing.T) {
	rng := rand.New(rand.NewSource(99))
	const rows = 400
	var wb WideBatch
	wb.ResetSchema(ColSpec{Name: "u", Type: TypeBytes})
	vals := make([]string, rows)
	for i := range rows {
		var s string
		switch i % 4 {
		case 0:
			s = fmt.Sprintf("https://cdn.example.com/orders/%d/items", 1000+rng.Intn(50))
		case 1:
			s = fmt.Sprintf("https://cdn.example.com/users/%d/profile", 200+rng.Intn(40))
		case 2:
			s = fmt.Sprintf("https://cdn.example.com/orders/%d/items", 90000+i)
		default:
			if i%8 == 3 {
				wb.Cols[0].AppendNull()
				vals[i] = ""
				continue
			}
			s = fmt.Sprintf("custom/residual/%d", i)
		}
		vals[i] = s
		wb.Cols[0].AppendString(s)
	}
	wb.Rows = rows
	_, vs := encodeTestWideStripe(t, &wb)
	if vs.ColEncoding(0) != EncTemplate {
		t.Fatalf("expected EncTemplate, got %s", vs.ColEncoding(0))
	}
	patterns := []string{
		"%/orders/101%",
		"%/orders/1015/items%",
		"%/users/20%",
		"%/orders/900%",
		"%items%",
		"%profile%",
		"%residual%",
		"%doesnotexist%",
		"%/orders/10_0/items%",
		"%%",
		"%",
	}
	var sc CompressedOpScratch
	var got []uint32
	for _, pat := range patterns {
		got, ok, err := vs.MatchTextLikeRange(0, pat, false, 0, rows, got[:0], &sc)
		if err != nil || !ok {
			t.Fatalf("pat %q: ok=%v err=%v", pat, ok, err)
		}
		var want []uint32
		for r := range rows {
			if wb.Cols[0].IsNull(r) {
				continue
			}
			if matchLikeBytes([]byte(vals[r]), pat, false) {
				want = append(want, uint32(r))
			}
		}
		if len(got) != len(want) {
			t.Fatalf("pat %q len mismatch: got %v want %v", pat, got, want)
		}
		for i := range got {
			if got[i] != want[i] {
				t.Fatalf("pat %q idx %d: got %d want %d", pat, i, got[i], want[i])
			}
		}
	}
}

func TestFilterEncodedBytesRangeStrictNonDigitBoundary(t *testing.T) {
	// Reproduces pow10I64[19] panic in computeTplBucketBound when w==18, i==0
	// and target starts with a non-digit byte (e.g. "/" < '0', "f" > '9') or is empty.
	const rows = 512
	var wb WideBatch
	wb.ResetSchema(ColSpec{Name: "url", Type: TypeBytes})
	vals := make([][]byte, rows)
	for i := range rows {
		s := fmt.Sprintf("https://big.io/id/%d/ok", i*13)
		if i == rows-1 {
			s = "https://big.io/id/9223372036854775807/ok" // 19-digit bucket w==18
		}
		vals[i] = []byte(s)
		wb.Cols[0].AppendBytes(vals[i])
	}
	wb.Rows = rows
	_, vs := encodeTestWideStripe(t, &wb)
	if vs.ColEncoding(0) != EncTemplate {
		t.Fatalf("expected EncTemplate, got %s", vs.ColEncoding(0))
	}

	bounds := []string{
		"https://big.io/id/",
		"https://big.io/id//",
		"https://big.io/id/foo",
		"https://big.io/id/0",
		"https://big.io/id/1/",
		"https://big.io/id/1z",
		"https://big.io/id/9",
		"https://big.io/id/922337203685477580a",
		"https://big.io/id/9999999999999999999",
		"https://big.io/id/130/ok",
		"https://big.io/id/130/oz",
	}
	var sc CompressedOpScratch
	var got []uint32
	for _, b := range bounds {
		bb := []byte(b)
		for _, strict := range []bool{false, true} {
			for _, isLo := range []bool{true, false} {
				var lo, hi []byte
				hasLo, hasHi, strictLo, strictHi := false, false, false, false
				if isLo {
					lo, hasLo, strictLo = bb, true, strict
				} else {
					hi, hasHi, strictHi = bb, true, strict
				}
				var ok bool
				var err error
				got, ok, err = FilterEncodedBytesRangeStrict(&vs, 0, lo, hi, hasLo, hasHi, strictLo, strictHi, got[:0], &sc)
				if err != nil || !ok {
					t.Fatalf("bound=%q isLo=%v strict=%v: ok=%v err=%v", b, isLo, strict, ok, err)
				}
				var want []uint32
				for r, v := range vals {
					if inBytesRangeStrict(v, lo, hi, hasLo, hasHi, strictLo, strictHi) {
						want = append(want, uint32(r))
					}
				}
				if len(got) != len(want) {
					t.Fatalf("bound=%q isLo=%v strict=%v: got %d want %d", b, isLo, strict, len(got), len(want))
				}
				for i := range got {
					if got[i] != want[i] {
						t.Fatalf("bound=%q isLo=%v strict=%v idx=%d: got %d want %d", b, isLo, strict, i, got[i], want[i])
					}
				}
			}
		}
	}
}

func TestMatchLikeBytesUTF8Regression(t *testing.T) {
	// Reproduces UTF-8 rune mismatch in case-sensitive LIKE:
	// "café" (4 runes, 5 UTF-8 bytes) LIKE 'caf_' must match.
	vocab := []string{"café", "cafe", "café!", "東京", "aébé", "café_x", `x\éy`}
	cases := []struct {
		pat  string
		want []uint32
	}{
		{"caf_", []uint32{0, 1}},
		{"caf__", []uint32{2}},
		{"__", []uint32{3}},
		{"___", nil},
		{"%é", []uint32{0, 4}},
		{"%b_", []uint32{4}},
		{`caf\é`, []uint32{0}},
		{`café\_x`, []uint32{5}},
		{`x\\\éy`, []uint32{6}},
		{"_é_é", []uint32{4}},
	}
	// Direct matchLikeBytes check.
	for _, tc := range cases {
		var got []uint32
		for i, s := range vocab {
			if matchLikeBytes([]byte(s), tc.pat, false) {
				got = append(got, uint32(i))
			}
		}
		if len(got) != len(tc.want) {
			t.Fatalf("matchLikeBytes pat=%q: got %v want %v", tc.pat, got, tc.want)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Fatalf("matchLikeBytes pat=%q idx=%d: got %d want %d", tc.pat, i, got[i], tc.want[i])
			}
		}
	}

	// Via VerifiedStripe.MatchTextLikeRange on EncDict (repeated vocab).
	const reps = 16
	rows := len(vocab) * reps
	var wb WideBatch
	wb.ResetSchema(ColSpec{Name: "s", Type: TypeBytes})
	for range reps {
		for _, s := range vocab {
			wb.Cols[0].AppendString(s)
		}
	}
	wb.Rows = rows
	_, vs := encodeTestWideStripe(t, &wb)
	if vs.ColEncoding(0) != EncDict {
		t.Fatalf("expected EncDict, got %s", vs.ColEncoding(0))
	}
	var sc CompressedOpScratch
	var got []uint32
	for _, tc := range cases {
		var ok bool
		var err error
		got, ok, err = vs.MatchTextLikeRange(0, tc.pat, false, 0, rows, got[:0], &sc)
		if err != nil || !ok {
			t.Fatalf("EncDict pat=%q: ok=%v err=%v", tc.pat, ok, err)
		}
		wantLen := len(tc.want) * reps
		if len(got) != wantLen {
			t.Fatalf("EncDict pat=%q: got %d rows want %d (%v)", tc.pat, len(got), wantLen, got)
		}
	}
	// Verify 0 allocs warm on UTF-8 LIKE.
	allocs := testing.AllocsPerRun(100, func() {
		var ok bool
		var err error
		got, ok, err = vs.MatchTextLikeRange(0, "caf_", false, 0, rows, got[:0], &sc)
		if !ok || err != nil || len(got) != 2*reps {
			t.Fatalf("alloc check failed: len=%d ok=%v err=%v", len(got), ok, err)
		}
	})
	if allocs != 0 {
		t.Fatalf("UTF-8 MatchTextLikeRange allocated %v allocs/op, want 0", allocs)
	}
}

func FuzzV0200Codecs(f *testing.F) {
	keys := make([][]byte, 8)
	for i := range keys {
		k := make([]byte, 8)
		binary.BigEndian.PutUint64(k, uint64(100+i))
		keys[i] = k
	}
	f.Add(EncodeKeyBlock(nil, keys))
	f.Add([]byte("\xffMK1\x08\x00\x00\x00\x00\x00\x00\x00\x00\x08\x00\x00\x00"))
	f.Add([]byte("\xffMK1\x09\x01\xff\xff\xff\xff\xff\xff\xff\xfe\x04\x00\x00\x00"))
	f.Fuzz(func(t *testing.T, data []byte) {
		_ = ValidateKeyBlock(data, 8)
		_ = CheckKeyBlockHeader(data, 8)
		_, _ = FirstKeyInBlock(data, 8)
		_, _, _ = SeekKeyBlock(data, 8, data)
		_, _ = AppendKeyFromBlock(nil, data, 8, 3)
		_, _, _ = DecodeKeyBlockInto(data, 8, nil, nil)
		_, _ = OpenWideSkipView(data, 1)
	})
}
