package columnbatch

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"testing"
)

func craftRawBytesPayload(vals [][]byte) []byte {
	var total uint32
	for _, v := range vals {
		total += uint32(len(v))
	}
	out := make([]byte, 0, 4+4*len(vals)+int(total))
	out = binary.LittleEndian.AppendUint32(out, total)
	for _, v := range vals {
		out = binary.LittleEndian.AppendUint32(out, uint32(len(v)))
	}
	for _, v := range vals {
		out = append(out, v...)
	}
	return out
}

func craftConstBytesPayload(val []byte) []byte {
	out := make([]byte, 0, 4+len(val))
	out = binary.LittleEndian.AppendUint32(out, uint32(len(val)))
	out = append(out, val...)
	return out
}

type craftedTplSpec struct {
	parts [][]byte
	slots []tplSlotMeta
}

// craftTemplateStripe builds a single-column EncTemplate stripe directly from
// explicit template definitions (e.g., to test legacy unfolded EncConst slots
// and EncRaw byte slots) plus optional residual rows and nulls.
func craftTemplateStripe(t *testing.T, totalRows int, rowIDs []uint32, nulls []bool, tpls []craftedTplSpec, tplRowCounts []int, residual [][]byte) []byte {
	t.Helper()
	var enc StripeEncoder
	numTpl := len(tpls)
	maxID := numTpl - 1
	if len(residual) > 0 {
		maxID = numTpl
	}
	idBW := 0
	for (1 << idBW) <= maxID {
		idBW++
	}
	pay := make([]byte, 0, 256)
	pay = append(pay, uint8(numTpl))
	pay = binary.LittleEndian.AppendUint32(pay, uint32(len(residual)))
	pay = append(pay, uint8(idBW))
	pay = packUint32(pay, rowIDs, idBW)
	for ti, spec := range tpls {
		pay = binary.LittleEndian.AppendUint32(pay, uint32(tplRowCounts[ti]))
		pay = append(pay, uint8(len(spec.slots)))
		for _, p := range spec.parts {
			pay = binary.LittleEndian.AppendUint16(pay, uint16(len(p)))
		}
		for _, p := range spec.parts {
			pay = append(pay, p...)
		}
		for _, sm := range spec.slots {
			kind := tplSlotBytes
			if sm.colType == TypeInt64 {
				kind = tplSlotInt64
			}
			pay = append(pay, kind, uint8(sm.enc))
			pay = binary.LittleEndian.AppendUint32(pay, uint32(len(sm.data)))
			pay = append(pay, sm.data...)
		}
	}
	if len(residual) > 0 {
		var rCol Column
		rCol.Init(ColSpec{Name: "r", Type: TypeBytes})
		for _, r := range residual {
			rCol.AppendBytes(r)
		}
		rBytes, rEnc, err := enc.encodeBytesSubStripe(nil, &rCol, len(residual))
		if err != nil {
			t.Fatalf("encode residual: %v", err)
		}
		pay = append(pay, uint8(rEnc))
		pay = binary.LittleEndian.AppendUint32(pay, uint32(len(rBytes)))
		pay = append(pay, rBytes...)
	}
	colFlags := uint8(colFlagAllValid)
	var nullBytes []byte
	for _, n := range nulls {
		if n {
			colFlags = 0
			break
		}
	}
	if colFlags == 0 {
		nw := NullWords(totalRows)
		nullBytes = make([]byte, nw*8)
		for i, n := range nulls {
			if n {
				nullBytes[i>>3] |= 1 << uint(i&7)
			}
		}
	}
	return craftOneColNulls(totalRows, TypeBytes, EncTemplate, colFlags, append(nullBytes, pay...))
}

// TestEncTemplateMultiSlotPrefixWalker covers Fix #1:
// - legacy unfolded EncConst("v2") followed by TypeInt64 item ID ("001%" instant skip)
// - multiple consecutive EncConst slots (including empty EncConst(""))
// - trailing EncConst slot + non-empty parts[numSlots]
// - EncRaw bytes slot prefix (slot 0 and after EncConst) + ambiguous short-value fallback
// - mixed templates + residuals + nulls + row ranges + zero allocs.
func TestEncTemplateMultiSlotPrefixWalker(t *testing.T) {
	const t0Rows = 64
	const t1Rows = 32
	const t2Rows = 24
	const resRows = 16
	const totalRows = t0Rows + t1Rows + t2Rows + resRows + 8 // +8 nulls

	var enc StripeEncoder

	// Template 0: "https://api.example.com/" + EncConst("v2") + "/items/" + TypeInt64 + ""
	var idCol Column
	idCol.Init(ColSpec{Name: "id", Type: TypeInt64})
	specialIDs := []int64{0, 1, 9, 10, 12, 100, 123, 1234, 99999, math.MaxInt64}
	for i := range t0Rows {
		if i < len(specialIDs) {
			idCol.AppendInt64(specialIDs[i])
		} else {
			idCol.AppendInt64(int64(2000 + i*13))
		}
	}
	idBytes, idEnc, err := enc.encodeInt64Column(nil, &idCol, t0Rows)
	if err != nil {
		t.Fatalf("encode id slot: %v", err)
	}
	tpl0 := craftedTplSpec{
		parts: [][]byte{[]byte("https://api.example.com/"), []byte("/items/"), []byte("")},
		slots: []tplSlotMeta{
			{colType: TypeBytes, enc: EncConst, data: craftConstBytesPayload([]byte("v2"))},
			{colType: TypeInt64, enc: idEnc, data: idBytes},
		},
	}

	// Template 1: "https://api.example.com/" + EncConst("v3") + "/" + EncConst("") + EncConst("eu") + "/" + EncRaw(bytes) + "/ok"
	rawVals := make([][]byte, t1Rows)
	for i := range t1Rows {
		switch i {
		case 0:
			rawVals[i] = []byte("alpha")
		case 1:
			rawVals[i] = []byte("al") // short value that may cross into "/ok"
		case 2:
			rawVals[i] = []byte("alpha-2")
		case 3:
			rawVals[i] = []byte("beta")
		case 4:
			rawVals[i] = []byte("") // empty slot value
		default:
			rawVals[i] = []byte(fmt.Sprintf("item-%03d", i))
		}
	}
	tpl1 := craftedTplSpec{
		parts: [][]byte{[]byte("https://api.example.com/"), []byte("/"), []byte(""), []byte("/"), []byte("/ok")},
		slots: []tplSlotMeta{
			{colType: TypeBytes, enc: EncConst, data: craftConstBytesPayload([]byte("v3"))},
			{colType: TypeBytes, enc: EncConst, data: craftConstBytesPayload([]byte(""))},
			{colType: TypeBytes, enc: EncConst, data: craftConstBytesPayload([]byte("eu"))},
			{colType: TypeBytes, enc: EncRaw, data: craftRawBytesPayload(rawVals)},
		},
	}

	// Template 2: all EncConst slots + trailing parts[numSlots].
	tpl2 := craftedTplSpec{
		parts: [][]byte{[]byte("cfg/"), []byte("/"), []byte("/end")},
		slots: []tplSlotMeta{
			{colType: TypeBytes, enc: EncConst, data: craftConstBytesPayload([]byte("v2"))},
			{colType: TypeBytes, enc: EncConst, data: craftConstBytesPayload([]byte("prod"))},
		},
	}

	residual := make([][]byte, resRows)
	for i := range resRows {
		switch i {
		case 0:
			residual[i] = []byte("https://api.example.com/v2/items/001")
		case 1:
			residual[i] = []byte("https://api.example.com/v3/eu/alpha/ok")
		default:
			residual[i] = []byte(fmt.Sprintf("misc-res-%03d", i))
		}
	}

	// Interleave template 0, template 1, template 2, residuals, and nulls.
	rowIDs := make([]uint32, totalRows)
	nulls := make([]bool, totalRows)
	var c0, c1, c2, cr, cn int
	for i := range totalRows {
		switch {
		case cn < 8 && i%17 == 5:
			nulls[i] = true
			cn++
		case c0 < t0Rows && i%2 == 0:
			rowIDs[i] = 0
			c0++
		case c1 < t1Rows && i%3 == 0:
			rowIDs[i] = 1
			c1++
		case c2 < t2Rows && i%5 == 0:
			rowIDs[i] = 2
			c2++
		case cr < resRows:
			rowIDs[i] = 3
			cr++
		case c0 < t0Rows:
			rowIDs[i] = 0
			c0++
		case c1 < t1Rows:
			rowIDs[i] = 1
			c1++
		case c2 < t2Rows:
			rowIDs[i] = 2
			c2++
		default:
			nulls[i] = true
			cn++
		}
	}
	stripe := craftTemplateStripe(t, totalRows, rowIDs, nulls,
		[]craftedTplSpec{tpl0, tpl1, tpl2}, []int{t0Rows, t1Rows, t2Rows}, residual)

	var vs VerifiedStripe
	if err := OpenVerifiedStripe(stripe, &vs); err != nil {
		t.Fatalf("OpenVerifiedStripe: %v", err)
	}
	vals, gotNulls := decodeAllBytes(t, stripe, 0)

	patterns := []string{
		"%",
		"https://api.example.com/%",
		"https://api.example.com/v%",
		"https://api.example.com/v2%",
		"https://api.example.com/v2/%",
		"https://api.example.com/v2/items/%",
		"https://api.example.com/v2/items/0%",
		"https://api.example.com/v2/items/001%",
		"https://api.example.com/v2/items/001/x%",
		"https://api.example.com/v2/items/1%",
		"https://api.example.com/v2/items/12%",
		"https://api.example.com/v2/items/123%",
		"https://api.example.com/v2/items/123/x%",
		"https://api.example.com/v2/items/9223372036854775807%",
		"https://api.example.com/v2/items/9223372036854775808%",
		"https://api.example.com/v2/items/abc%",
		"https://api.example.com/v3%",
		"https://api.example.com/v3/e%",
		"https://api.example.com/v3/eu/%",
		"https://api.example.com/v3/eu/a%",
		"https://api.example.com/v3/eu/al%",
		"https://api.example.com/v3/eu/al/%",
		"https://api.example.com/v3/eu/al/o%",
		"https://api.example.com/v3/eu/al/ok%",
		"https://api.example.com/v3/eu/al/okx%",
		"https://api.example.com/v3/eu/alpha%",
		"https://api.example.com/v3/eu/alpha/%",
		"https://api.example.com/v3/eu/item-01%",
		"https://api.example.com/v3/eu//ok%",
		"https://api.example.com/v3/eu/z%",
		"https://api.example.com/v4%",
		"cfg/%",
		"cfg/v%",
		"cfg/v2%",
		"cfg/v2/p%",
		"cfg/v2/prod%",
		"cfg/v2/prod/%",
		"cfg/v2/prod/e%",
		"cfg/v2/prod/end%",
		"cfg/v2/prod/endx%",
		"cfg/v2/prod/x%",
		"cfg/v9%",
		"misc-res-00%",
	}

	var sc CompressedOpScratch
	var dst []uint32
	for _, pat := range patterns {
		for _, span := range [][2]int{{0, totalRows}, {0, 40}, {25, 110}, {90, totalRows}} {
			got, ok, err := vs.MatchTextLikeRange(0, pat, false, span[0], span[1], dst[:0], &sc)
			if err != nil || !ok {
				t.Fatalf("MatchTextLikeRange(%q, %v): ok=%v err=%v", pat, span, ok, err)
			}
			dst = got
			want := refLikeBytes(vals, gotNulls, pat, false, span[0], span[1])
			if !slices.Equal(got, want) {
				t.Fatalf("LIKE mismatch pat=%q span=%v: got=%v want=%v", pat, span, got, want)
			}
		}
	}

	// Corrupt EncRaw bytes slot length inside EncTemplate fails closed.
	corruptRaw := craftRawBytesPayload([][]byte{[]byte("ok")})
	binary.LittleEndian.PutUint32(corruptRaw[4:8], 999) // exceeds arenaLen
	badTpl := craftedTplSpec{
		parts: [][]byte{[]byte("p/"), []byte("")},
		slots: []tplSlotMeta{{colType: TypeBytes, enc: EncRaw, data: corruptRaw}},
	}
	badStripe := craftTemplateStripe(t, 1, []uint32{0}, nil, []craftedTplSpec{badTpl}, []int{1}, nil)
	var badVS VerifiedStripe
	if err := OpenVerifiedStripe(badStripe, &badVS); err == nil {
		if _, _, err := badVS.MatchTextLikeRange(0, "p/o%", false, 0, 1, nil, &sc); err == nil {
			t.Fatal("expected error on corrupt EncRaw bytes slot length")
		}
	}

	// Also verify zero-alloc warm execution on unfolded template without residuals.
	noResIDs := make([]uint32, t0Rows+t1Rows)
	for i := range t0Rows {
		noResIDs[i] = 0
	}
	for i := range t1Rows {
		noResIDs[t0Rows+i] = 1
	}
	noResStripe := craftTemplateStripe(t, t0Rows+t1Rows, noResIDs, nil, []craftedTplSpec{tpl0, tpl1}, []int{t0Rows, t1Rows}, nil)
	var vsNoRes VerifiedStripe
	if err := OpenVerifiedStripe(noResStripe, &vsNoRes); err != nil {
		t.Fatalf("OpenVerifiedStripe noRes: %v", err)
	}
	dst = make([]uint32, 0, t0Rows+t1Rows)
	allocs := testing.AllocsPerRun(50, func() {
		dst, _, _ = vsNoRes.MatchTextLikeRange(0, "https://api.example.com/v2/items/001%", false, 0, t0Rows+t1Rows, dst[:0], &sc)
		dst, _, _ = vsNoRes.MatchTextLikeRange(0, "https://api.example.com/v2/items/12%", false, 0, t0Rows+t1Rows, dst[:0], &sc)
		dst, _, _ = vsNoRes.MatchTextLikeRange(0, "https://api.example.com/v3/eu/alpha%", false, 0, t0Rows+t1Rows, dst[:0], &sc)
	})
	if allocs != 0 {
		t.Fatalf("warm multi-slot/EncRaw LIKE allocated %.2f allocs/op, want 0", allocs)
	}
}

// TestEncTemplateConstSlotFolding covers Fix #2: constant TypeBytes slots
// ("v2", "region-1") are folded into literal parts[] at encode time.
func TestEncTemplateConstSlotFolding(t *testing.T) {
	const rows = 256
	b := makeTestBatch([]ColSpec{{Name: "url", Type: TypeBytes}})
	for i := range rows {
		if i%31 == 0 {
			b.Cols[0].AppendNull()
			continue
		}
		b.Cols[0].AppendString(fmt.Sprintf("https://api.example.com/v2/beta1/items/%d", 1000+i))
	}
	b.Rows = rows

	var enc StripeEncoder
	pay, ok, err := enc.tryEncodeTemplate(&b.Cols[0], rows, 1<<20)
	if err != nil || !ok {
		t.Fatalf("tryEncodeTemplate: ok=%v err=%v", ok, err)
	}
	nonNull := uint64(0)
	for i := range rows {
		if !b.Cols[0].IsNull(i) {
			nonNull++
		}
	}
	v, err := parseTemplateMeta(pay, rows, nonNull)
	if err != nil {
		t.Fatalf("parseTemplateMeta: %v", err)
	}
	if v.numTemplates != 1 {
		t.Fatalf("numTemplates=%d want 1", v.numTemplates)
	}
	// Both "v2" and "beta1" must be folded into parts[0], leaving only the int64 slot.
	td := &v.tpls[0]
	if td.numSlots != 1 {
		t.Fatalf("expected constant slots folded so numSlots=1, got %d (parts[0]=%q)", td.numSlots, td.parts[0])
	}
	wantP0 := "https://api.example.com/v2/beta1/items/"
	if string(td.parts[0]) != wantP0 {
		t.Fatalf("parts[0]=%q want %q", td.parts[0], wantP0)
	}
	if td.slots[0].colType != TypeInt64 {
		t.Fatalf("slot[0].colType=%v want TypeInt64", td.slots[0].colType)
	}

	// Verify round-trip and zero-alloc LIKE (including leading-zero 001% allSkip).
	nullBytes := uint64sToBytes(b.Cols[0].Nulls)
	stripe := craftOneColNulls(rows, TypeBytes, EncTemplate, 0, append(nullBytes, pay...))
	vals, nulls := decodeAllBytes(t, stripe, 0)
	for i := range rows {
		if nulls[i] != b.Cols[0].IsNull(i) {
			t.Fatalf("null mismatch row %d", i)
		}
		if !nulls[i] && !bytes.Equal(vals[i], b.Cols[0].Bytes(i)) {
			t.Fatalf("row %d got %q want %q", i, vals[i], b.Cols[0].Bytes(i))
		}
	}
	var vs VerifiedStripe
	if err := OpenVerifiedStripe(stripe, &vs); err != nil {
		t.Fatalf("OpenVerifiedStripe: %v", err)
	}
	var sc CompressedOpScratch
	var dst []uint32
	for _, pat := range []string{
		"https://api.example.com/v2/beta1/items/001%",
		"https://api.example.com/v2/beta1/items/10%",
		"https://api.example.com/v2/beta1/items/12%",
		"https://api.example.com/v3/%",
	} {
		got, ok, err := vs.MatchTextLikeRange(0, pat, false, 0, rows, dst[:0], &sc)
		if err != nil || !ok {
			t.Fatalf("MatchTextLikeRange(%q): ok=%v err=%v", pat, ok, err)
		}
		dst = got
		want := refLikeBytes(vals, nulls, pat, false, 0, rows)
		if !slices.Equal(got, want) {
			t.Fatalf("pat=%q got=%v want=%v", pat, got, want)
		}
	}
	dst = make([]uint32, 0, rows)
	allocs := testing.AllocsPerRun(50, func() {
		dst, _, _ = vs.MatchTextLikeRange(0, "https://api.example.com/v2/beta1/items/001%", false, 0, rows, dst[:0], &sc)
	})
	if allocs != 0 {
		t.Fatalf("warm folded template LIKE allocated %.2f allocs/op, want 0", allocs)
	}

	// All slots constant -> folds down to numSlots == 0!
	bAllConst := makeTestBatch([]ColSpec{{Name: "c", Type: TypeBytes}})
	for range 32 {
		bAllConst.Cols[0].AppendString("https://api.example.com/v2/static")
	}
	bAllConst.Rows = 32
	pay2, ok, err := enc.tryEncodeTemplate(&bAllConst.Cols[0], 32, 1<<20)
	if err != nil || !ok {
		t.Fatalf("tryEncodeTemplate all-const: ok=%v err=%v", ok, err)
	}
	v2, err := parseTemplateMeta(pay2, 32, 32)
	if err != nil {
		t.Fatalf("parseTemplateMeta all-const: %v", err)
	}
	if v2.tpls[0].numSlots != 0 || string(v2.tpls[0].parts[0]) != "https://api.example.com/v2/static" {
		t.Fatalf("all-const fold got numSlots=%d part0=%q", v2.tpls[0].numSlots, v2.tpls[0].parts[0])
	}
}

// TestWSK1CanSkipLikePrefixBounds covers Fix #3:
// - prefix-range pruning WITHOUT VTT1
// - 0xFF trailing bytes & all-0xFF prefix boundaries
// - escaped \%, \_, \\, trailing \
// - case-insensitive & leading-wildcard fallback
// - maxTrunc soundness
// - all-null skip & zero-alloc check.
func TestWSK1CanSkipLikePrefixBounds(t *testing.T) {
	buildView := func(vals []string, nulls []bool) WideSkipView {
		var wb WideBatch
		wb.ResetSchema(ColSpec{Name: "s", Type: TypeBytes})
		for i, s := range vals {
			if len(nulls) > i && nulls[i] {
				wb.Cols[0].AppendNull()
			} else {
				wb.Cols[0].AppendString(s)
			}
		}
		wb.Rows = len(vals)
		var b WideSkipBuilder
		raw, err := b.BuildMetaInto(nil, &wb, nil) // NO VTT1!
		if err != nil {
			t.Fatalf("BuildMetaInto: %v", err)
		}
		v, err := OpenWideSkipView(raw, 1)
		if err != nil {
			t.Fatalf("OpenWideSkipView: %v", err)
		}
		_, _, _, allNull, _ := v.BytesMinMax(0)
		if !allNull && v.HasVTT1(0) {
			t.Fatal("expected no VTT1 in this test")
		}
		return v
	}

	v := buildView([]string{"items/100", "items/200", "items/999"}, nil)
	cases := []struct {
		pat  string
		ci   bool
		skip bool
	}{
		{"items/0%", false, true},  // hi="items/0"->"items/1" <= minB "items/100"
		{"items/1%", false, false}, // overlaps minB
		{"items/100%", false, false},
		{"items/2%", false, false},
		{"items/999%", false, false},
		{"items/9999%", false, true}, // maxB="items/999" < "items/9999"
		{"itels/%", false, true},     // hi="item" <= "items/100"
		{"itemt/%", false, true},     // pfx="itemt/" > maxB "items/999"
		{"a%", false, true},
		{"z%", false, true},
		{"items/0%", true, false},   // caseInsensitive does not prefix-prune
		{"%items/0%", false, false}, // leading wildcard
		{"_tems/0%", false, false},  // leading _
		{"%", false, false},
		{"items/100", false, false}, // exact present
		{"items/000", false, true},  // exact below min
		{"items/99a", false, true},  // exact above max
	}
	for _, tc := range cases {
		if got := v.CanSkipLike(0, []byte(tc.pat), tc.ci); got != tc.skip {
			t.Fatalf("CanSkipLike(%q, ci=%v) = %v, want %v", tc.pat, tc.ci, got, tc.skip)
		}
	}

	// Escaped characters: \%, \_, \\, trailing \.
	vEsc := buildView([]string{"a%b_1", "a%b_9"}, nil)
	if !vEsc.CanSkipLike(0, []byte(`a\%c%`), false) {
		t.Fatal("expected escaped literal-percent-c pattern to skip range")
	}
	if vEsc.CanSkipLike(0, []byte(`a\%b\_%`), false) {
		t.Fatal("false skip on escaped literal-percent-b-underscore pattern")
	}
	if !vEsc.CanSkipLike(0, []byte(`a\_%`), false) {
		t.Fatal("expected escaped literal-underscore pattern to skip range")
	}
	vSlash := buildView([]string{`c\d`, `c\z`}, nil)
	if vSlash.CanSkipLike(0, []byte(`c\\d%`), false) {
		t.Fatal("false skip on escaped backslash")
	}
	if !vSlash.CanSkipLike(0, []byte(`c\\a%`), false) {
		t.Fatal("expected escaped c\\\\a% to skip")
	}
	vTrail := buildView([]string{`x\`, `x]`}, nil)
	if vTrail.CanSkipLike(0, []byte(`x\`), false) {
		t.Fatal("false skip on trailing backslash")
	}

	// 0xFF boundary cases.
	vFF := buildView([]string{"a\xFF\x00", "b\x00"}, nil)
	// pfx = "a\xFF" -> hi = "b" <= minB? minB is "a\xFF\x00" < "b" -> NO skip!
	if vFF.CanSkipLike(0, []byte("a\xFF%"), false) {
		t.Fatal("false skip on a\\xFF%")
	}
	vFFHigh := buildView([]string{"b", "c"}, nil)
	// pfx = "a\xFF" -> hi = "b" <= minB "b" -> SKIP!
	if !vFFHigh.CanSkipLike(0, []byte("a\xFF%"), false) {
		t.Fatal("expected a\\xFF% to skip when minB='b'")
	}
	vAllFF := buildView([]string{"\xFF\xFE", "\xFF\xFF\x00"}, nil)
	// pfx = "\xFF\xFF" has hasHi=false; maxB="\xFF\xFF\x00" >= pfx -> NO skip!
	if vAllFF.CanSkipLike(0, []byte("\xFF\xFF%"), false) {
		t.Fatal("false skip on \\xFF\\xFF% when maxB='\\xFF\\xFF\\x00'")
	}
	vBelowFF := buildView([]string{"\xFE", "\xFF\xFE"}, nil)
	// pfx = "\xFF\xFF" > maxB "\xFF\xFE" -> SKIP via maxB!
	if !vBelowFF.CanSkipLike(0, []byte("\xFF\xFF%"), false) {
		t.Fatal("expected \\xFF\\xFF% to skip when maxB='\\xFF\\xFE'")
	}

	// maxTrunc=true soundness: long max string (>256B or whatever builder truncates to).
	longBase := string(bytes.Repeat([]byte("m"), 400))
	vTrunc := buildView([]string{longBase + "aaa", longBase + "zzz"}, nil)
	_, maxB, maxTrunc, _, ok := vTrunc.BytesMinMax(0)
	if !ok || !maxTrunc {
		t.Fatalf("expected truncated maxB, ok=%v maxTrunc=%v len=%d", ok, maxTrunc, len(maxB))
	}
	// Pattern extending beyond maxB with matching prefix MUST NOT skip!
	if vTrunc.CanSkipLike(0, []byte(longBase+"mmm%"), false) {
		t.Fatal("false skip under maxTrunc=true")
	}
	// Pattern strictly greater than truncated maxB prefix MUST skip!
	if !vTrunc.CanSkipLike(0, []byte("n%"), false) {
		t.Fatal("expected 'n%' to skip under maxTrunc=true")
	}

	// All-null column skips.
	vNull := buildView([]string{"", ""}, []bool{true, true})
	if !vNull.CanSkipLike(0, []byte("items/%"), false) {
		t.Fatal("expected all-null column to skip")
	}

	// Zero-alloc check.
	pat := []byte("items/0%")
	if allocs := testing.AllocsPerRun(100, func() {
		if !v.CanSkipLike(0, pat, false) {
			t.Fatal("unexpected false")
		}
	}); allocs != 0 {
		t.Fatalf("CanSkipLike allocs/run = %.2f, want 0", allocs)
	}
}

// TestMatchUUIDEqUnrolledParityAndZeroAlloc covers Fix #4 across all-lower,
// all-upper, mixed-case, digits-only, odd/even lengths, nulls, and zero allocs.
func TestMatchUUIDEqUnrolledParityAndZeroAlloc(t *testing.T) {
	digitsOnly := "00000000-0000-4000-8000-000000000000"
	makeUUID := func(i int, upper bool) string {
		if upper {
			return fmt.Sprintf("%08X-%04X-4%03X-8%03X-%012X", i, i*3, i&0xfff, (i*7)&0xfff, uint64(i)*0x1010101+0xabcdef)
		}
		return fmt.Sprintf("%08x-%04x-4%03x-8%03x-%012x", i, i*3, i&0xfff, (i*7)&0xfff, uint64(i)*0x1010101+0xabcdef)
	}

	for _, mode := range []string{"lower", "upper", "mixed"} {
		for _, withNulls := range []bool{false, true} {
			for _, rows := range []int{1, 2, 13, 127, 128} {
				name := fmt.Sprintf("%s_nulls=%v_rows=%d", mode, withNulls, rows)
				t.Run(name, func(t *testing.T) {
					b := makeTestBatch([]ColSpec{{Name: "u", Type: TypeBytes}})
					wantVals := make([][]byte, rows)
					wantNulls := make([]bool, rows)
					for i := range rows {
						if withNulls && i%5 == 0 {
							b.Cols[0].AppendNull()
							wantNulls[i] = true
							continue
						}
						var s string
						switch {
						case i == rows-1:
							s = digitsOnly
						case mode == "lower":
							s = makeUUID(i%7, false)
						case mode == "upper":
							s = makeUUID(i%7, true)
						default:
							s = makeUUID(i%7, i%2 == 1)
						}
						b.Cols[0].AppendString(s)
						wantVals[i] = []byte(s)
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
					if rows >= 4 && !withNulls {
						var uEnc StripeEncoder
						if uPay, ok := uEnc.tryEncodeUUID(&b.Cols[0], rows, math.MaxInt); ok {
							stripe = craftOneColNulls(rows, TypeBytes, EncUUID, colFlagAllValid, uPay)
							if err := OpenVerifiedStripe(stripe, &vs); err != nil {
								t.Fatalf("OpenVerifiedStripe EncUUID: %v", err)
							}
						}
					} else if rows >= 4 && withNulls {
						var uEnc StripeEncoder
						if uPay, ok := uEnc.tryEncodeUUID(&b.Cols[0], rows, math.MaxInt); ok {
							nullBytes := make([]byte, NullWords(rows)*8)
							for i, n := range wantNulls {
								if n {
									nullBytes[i>>3] |= 1 << uint(i&7)
								}
							}
							stripe = craftOneColNulls(rows, TypeBytes, EncUUID, 0, append(nullBytes, uPay...))
							if err := OpenVerifiedStripe(stripe, &vs); err != nil {
								t.Fatalf("OpenVerifiedStripe EncUUID nulls: %v", err)
							}
						}
					}
					probes := []string{
						digitsOnly,
						makeUUID(0, false),
						makeUUID(0, true),
						makeUUID(3, false),
						makeUUID(3, true),
						makeUUID(6, false),
						makeUUID(6, true),
						makeUUID(99, false),
						"not-a-uuid",
						"aBcDeF01-0000-4000-8000-000000000000", // mixed within row
					}
					var sc CompressedOpScratch
					var dst []uint32
					for _, p := range probes {
						pb := []byte(p)
						got, ok, err := vs.MatchTextEq(0, pb, dst[:0], &sc)
						if err != nil || !ok {
							t.Fatalf("MatchTextEq(%q): ok=%v err=%v", p, ok, err)
						}
						dst = got
						var want []uint32
						for i, v := range wantVals {
							if !wantNulls[i] && bytes.Equal(v, pb) {
								want = append(want, uint32(i))
							}
						}
						if !slices.Equal(got, want) {
							t.Fatalf("probe=%q got=%v want=%v (enc=%s)", p, got, want, vs.ColEncoding(0))
						}
					}
				})
			}
		}
	}

	// Explicit EncUUID zero-alloc check on 129 unique mixed-case UUIDs (odd count).
	b := makeTestBatch([]ColSpec{{Name: "u", Type: TypeBytes}})
	for i := range 129 {
		b.Cols[0].AppendString(makeUUID(100+i, i%2 == 1))
	}
	b.Rows = 129
	stripe, err := EncodeBatch(nil, b)
	if err != nil {
		t.Fatalf("EncodeBatch unique UUIDs: %v", err)
	}
	var vs VerifiedStripe
	if err := OpenVerifiedStripe(stripe, &vs); err != nil {
		t.Fatalf("OpenVerifiedStripe: %v", err)
	}
	if vs.ColEncoding(0) != EncUUID {
		t.Fatalf("expected EncUUID, got %s", vs.ColEncoding(0))
	}
	needle := []byte(makeUUID(228, false)) // row 128 (tail odd row)
	dst := make([]uint32, 0, 8)
	var sc CompressedOpScratch
	got, ok, err := vs.MatchTextEq(0, needle, dst[:0], &sc)
	if err != nil || !ok || !slices.Equal(got, []uint32{128}) {
		t.Fatalf("tail match got=%v ok=%v err=%v", got, ok, err)
	}
	if allocs := testing.AllocsPerRun(50, func() {
		dst, _, _ = vs.MatchTextEq(0, needle, dst[:0], &sc)
	}); allocs != 0 {
		t.Fatalf("warm matchUUIDEq allocated %.2f allocs/op, want 0", allocs)
	}
}
