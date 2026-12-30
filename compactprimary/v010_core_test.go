package compactprimary

import (
	"bytes"
	"encoding/binary"
	"strconv"
	"testing"

	"github.com/thesyncim/vibecodec/compactstream"
	"github.com/thesyncim/vibecodec/structuralfsst"
	"github.com/thesyncim/vibecodec/tabledict"
)

func buildTestShapeEntry(t *testing.T, rows int, quotedKeys []string, streamBytes []byte, dict *tabledict.TableDict, dictTplID uint16, useDictTpl bool) []byte {
	t.Helper()
	tpl, _, err := BuildTypedTemplate(quotedKeys)
	if err != nil {
		t.Fatalf("BuildTypedTemplate: %v", err)
	}
	holes := len(quotedKeys)
	var raw []byte
	var hdr [ShapeHeaderBytes]byte
	binary.LittleEndian.PutUint32(hdr[0:], uint32(rows))
	binary.LittleEndian.PutUint16(hdr[4:], uint16(holes))
	if useDictTpl {
		hdr[6] = ShapeDictTpl
		binary.LittleEndian.PutUint32(hdr[8:], 2)
		binary.LittleEndian.PutUint32(hdr[12:], uint32(len(streamBytes)))
		raw = append(raw, hdr[:]...)
		var idBuf [2]byte
		binary.LittleEndian.PutUint16(idBuf[:], dictTplID)
		raw = append(raw, idBuf[:]...)
	} else {
		hdr[6] = ShapeStandard
		binary.LittleEndian.PutUint32(hdr[8:], uint32(len(tpl)))
		binary.LittleEndian.PutUint32(hdr[12:], uint32(len(streamBytes)))
		raw = append(raw, hdr[:]...)
		raw = append(raw, tpl...)
	}
	raw = append(raw, streamBytes...)
	return raw
}

func encodeTestStream(t *testing.T, enc compactstream.Encoding) []byte {
	t.Helper()
	out, err := enc.AppendBinary(nil)
	if err != nil {
		t.Fatalf("AppendBinary: %v", err)
	}
	return out
}

func TestStripeGeometryAndShapeEntry(t *testing.T) {
	if !AllZero(nil) || !AllZero(make([]byte, 16)) || AllZero([]byte{0, 0, 1}) {
		t.Fatal("AllZero mismatch")
	}

	var sc compactstream.Scratch
	gEnc := sc.EncodeFOR(0, []int64{10, 20, 30, 40})
	sRaw := encodeTestStream(t, gEnc)
	raw := buildTestShapeEntry(t, 4, []string{`"a"`}, sRaw, nil, 0, false)

	entry, ok := OpenShapeEntry(raw, nil, false)
	if !ok || entry.Rows != 4 || entry.Template.Holes != 1 {
		t.Fatalf("OpenShapeEntry failed: ok=%v rows=%d holes=%d", ok, entry.Rows, entry.Template.Holes)
	}

	// StreamAtHole valid and out-of-range.
	sv, ok := StreamAtHole(entry.StreamRaw, nil, 0)
	if !ok || sv.Kind() != compactstream.KindFOR || sv.Count() != 4 {
		t.Fatalf("StreamAtHole(0) failed: ok=%v", ok)
	}
	if _, ok := StreamAtHole(entry.StreamRaw, nil, -1); ok {
		t.Fatal("StreamAtHole(-1) must fail")
	}
	if _, ok := StreamAtHole(entry.StreamRaw, nil, 1); ok {
		t.Fatal("StreamAtHole(1) must fail")
	}

	// Corrupt template ends rejected.
	if ValidateTemplateEnds(1, []byte{0, 0, 0, 0, 5, 0, 0, 0}, []byte("abc")) {
		t.Fatal("ValidateTemplateEnds accepted out-of-bounds end")
	}
	if ValidateTemplateEnds(1, []byte{2, 0, 0, 0, 1, 0, 0, 0}, []byte("abc")) {
		t.Fatal("ValidateTemplateEnds accepted non-monotonic end")
	}
	if ValidateTemplateEnds(1, []byte{0, 0, 0, 0, 2, 0, 0, 0}, []byte("abc")) {
		t.Fatal("ValidateTemplateEnds accepted short final end")
	}
	if ValidateTemplateEnds(-1, nil, nil) {
		t.Fatal("ValidateTemplateEnds accepted negative holes")
	}

	// Corrupt shape headers rejected.
	if _, ok := OpenShapeEntry(raw[:8], nil, false); ok {
		t.Fatal("truncated shape accepted")
	}
	bad := append([]byte(nil), raw...)
	bad[7] = 1
	if _, ok := OpenShapeEntry(bad, nil, false); ok {
		t.Fatal("nonzero reserved byte accepted")
	}
	dictBad := append([]byte(nil), raw...)
	dictBad[6] = ShapeDictTpl
	if _, ok := OpenShapeEntry(dictBad, nil, false); ok {
		t.Fatal("ShapeDictTpl without dict accepted")
	}

	// CountTwoBitShapePrefix over >32 rows (exercises 8-byte uint64 lane + tail).
	const totalRows = 70
	codes := make([]byte, (totalRows+3)/4)
	expected := [4]int{}
	for r := range totalRows {
		sh := (r * 3) & 3
		codes[r/4] |= byte(sh) << uint((r&3)*2)
	}
	for count := 0; count <= 64; count++ {
		for sh := range 4 {
			want := 0
			for r := range count {
				if (r*3)&3 == sh {
					want++
				}
			}
			if got := CountTwoBitShapePrefix(codes, 0, count, sh); got != want {
				t.Fatalf("CountTwoBitShapePrefix(count=%d, shape=%d) = %d, want %d", count, sh, got, want)
			}
		}
	}
	_ = expected

	// StripeShapeGeometry single-shape, overflow, and multi-shape.
	single := StripeShapeGeometry{Rows: 10, ShapeCount: 1}
	if single.RowShape(5) != 0 || single.ShapeOrdinal(5, 0) != 5 || single.RowShape(-1) != -1 || single.RowShape(10) != -1 {
		t.Fatal("single-shape geometry mismatch")
	}
	if single.HasOverflowRows() || single.IsOverflow(0) {
		t.Fatal("unexpected overflow on clean geometry")
	}
	withOver := StripeShapeGeometry{Rows: 10, ShapeCount: 1, Overflow: []byte{0b0000_0100, 0}}
	if !withOver.HasOverflowRows() || !withOver.IsOverflow(2) || withOver.IsOverflow(3) || withOver.IsOverflow(10) {
		t.Fatal("overflow bitmap check mismatch")
	}

	// Multi-shape with 2-bit codes and rank table.
	rankTable := make([]byte, 2*4*2) // 2 blocks * 4 shapes * uint16
	var seen [4]uint16
	for r := range totalRows {
		if r%compactstream.RestartRows == 0 {
			blk := r / compactstream.RestartRows
			for sh := range 4 {
				binary.LittleEndian.PutUint16(rankTable[(blk*4+sh)*2:], seen[sh])
			}
		}
		sh := (r * 3) & 3
		if got := (&StripeShapeGeometry{
			Rows: totalRows, ShapeCount: 4, ShapeWidth: 2, ShapeCodes: codes, RankTable: rankTable,
		}).ShapeOrdinal(r, sh); got != int(seen[sh]) {
			t.Fatalf("ShapeOrdinal(row=%d, shape=%d) = %d, want %d", r, sh, got, seen[sh])
		}
		seen[sh]++
	}
}

func TestIntegerGroupsSingleAndMultiShape(t *testing.T) {
	if got := IntegerGroupScratchBytes(0); got != 0 {
		t.Fatalf("IntegerGroupScratchBytes(0) = %d", got)
	}
	if got := IntegerGroupScratchBytes(-5); got != 0 {
		t.Fatalf("IntegerGroupScratchBytes(-5) = %d", got)
	}
	if got := IntegerGroupScratchBytes(8); got <= 0 {
		t.Fatalf("IntegerGroupScratchBytes(8) = %d", got)
	}
	if got := IntegerGroupScratchBytes(int(^uint(0) >> 1)); got != int64(^uint64(0)>>1) {
		t.Fatalf("overflow saturation mismatch: %d", got)
	}

	const n = 75
	groups := make([]int64, n)
	sums := make([]int64, n)
	for i := range n {
		groups[i] = int64(i % 7)
		sums[i] = int64(i*3 - 10)
	}
	var sc compactstream.Scratch
	streamBytes := append(encodeTestStream(t, sc.EncodeFOR(0, groups)), encodeTestStream(t, sc.EncodeDelta(1, sums))...)
	raw := buildTestShapeEntry(t, n, []string{`"g"`, `"s"`}, streamBytes, nil, 0, false)
	entry, ok := OpenShapeEntry(raw, nil, false)
	if !ok {
		t.Fatal("OpenShapeEntry failed")
	}
	if !SupportsSingleShapeIntegerGroups(entry, n, 0, 1, true) {
		t.Fatal("expected single-shape integer group support")
	}
	if SupportsSingleShapeIntegerGroups(entry, n, 2, 1, true) {
		t.Fatal("expected out-of-range group hole rejection")
	}
	if SupportsSingleShapeIntegerGroups(entry, n, 0, 2, true) {
		t.Fatal("expected out-of-range sum hole rejection")
	}

	var seen [1]int
	var gotGroups, gotSums []int64
	supported, err := VisitSingleShapeIntegerGroups(entry, n, 0, 1, true, seen[:], func(row int, g, s int64) error {
		if row != len(gotGroups) {
			t.Fatalf("row order mismatch: %d != %d", row, len(gotGroups))
		}
		gotGroups = append(gotGroups, g)
		gotSums = append(gotSums, s)
		return nil
	})
	if err != nil || !supported || seen[0] != n {
		t.Fatalf("VisitSingleShapeIntegerGroups: supported=%v err=%v seen=%d", supported, err, seen[0])
	}
	for i := range n {
		if gotGroups[i] != groups[i] || gotSums[i] != sums[i] {
			t.Fatalf("row %d: got (%d,%d), want (%d,%d)", i, gotGroups[i], gotSums[i], groups[i], sums[i])
		}
	}

	// Same column group & sum + batch + zero-alloc check.
	var batch IntegerGroupBatch
	allocs := testing.AllocsPerRun(50, func() {
		var s [1]int
		okRun, runErr := VisitSingleShapeIntegerGroupsBatch(entry, n, 0, 0, true, s[:], &batch, func(start int, gs, ss []int64) error {
			if len(gs) != len(ss) {
				t.Fatalf("same-col batch length mismatch")
			}
			for i := range gs {
				if gs[i] != ss[i] || gs[i] != groups[start+i] {
					t.Fatalf("batch mismatch at %d", start+i)
				}
			}
			return nil
		})
		if runErr != nil || !okRun || s[0] != n {
			t.Fatalf("batch run failed: ok=%v err=%v", okRun, runErr)
		}
	})
	if allocs != 0 {
		t.Fatalf("VisitSingleShapeIntegerGroupsBatch allocated %v times", allocs)
	}

	// Multi-shape interleaved order.
	g0 := []int64{10, 20, 30}
	s0 := []int64{1, 2, 3}
	g1 := []int64{100, 200}
	s1 := []int64{4, 5}
	raw0 := buildTestShapeEntry(t, 3, []string{`"g"`, `"s"`},
		append(encodeTestStream(t, sc.EncodeFOR(0, g0)), encodeTestStream(t, sc.EncodeFOR(1, s0))...), nil, 0, false)
	raw1 := buildTestShapeEntry(t, 2, []string{`"g"`, `"s"`},
		append(encodeTestStream(t, sc.EncodeDelta(0, g1)), encodeTestStream(t, sc.EncodeDeltaPack(1, s1))...), nil, 0, false)
	e0, _ := OpenShapeEntry(raw0, nil, false)
	e1, _ := OpenShapeEntry(raw1, nil, false)
	ws0, ok0 := ResolveMultiShapeIntegerStreams(e0, 5, 0, 1, true)
	ws1, ok1 := ResolveMultiShapeIntegerStreams(e1, 5, 0, 1, true)
	if !ok0 || !ok1 || ws0.Rows() != 3 || ws1.Rows() != 2 {
		t.Fatalf("ResolveMultiShapeIntegerStreams failed: %v %v", ok0, ok1)
	}
	// Pattern: 0, 1, 0, 1, 0 (1-bit shape codes: 0b01010 = 0x0a)
	geom := StripeShapeGeometry{
		Rows:       5,
		ShapeCount: 2,
		ShapeWidth: 1,
		ShapeCodes: []byte{0b01010},
		RankTable:  make([]byte, 4),
	}
	var msSeen [2]int
	work := []IntegerGroupShapeWorkspace{ws0, ws1}
	wantG := []int64{10, 100, 20, 200, 30}
	wantS := []int64{1, 4, 2, 5, 3}
	msAlloc := testing.AllocsPerRun(50, func() {
		idx := 0
		sup, rerr := VisitMultiShapeIntegerGroupsBatch(&geom, true, msSeen[:], work, &batch, func(start int, gs, ss []int64) error {
			for i := range gs {
				if gs[i] != wantG[start+i] || ss[i] != wantS[start+i] {
					t.Fatalf("multi mismatch at %d: (%d,%d)", start+i, gs[i], ss[i])
				}
				idx++
			}
			return nil
		})
		if rerr != nil || !sup || idx != 5 {
			t.Fatalf("VisitMultiShapeIntegerGroupsBatch failed: sup=%v err=%v idx=%d", sup, rerr, idx)
		}
	})
	if msAlloc != 0 {
		t.Fatalf("VisitMultiShapeIntegerGroupsBatch allocated %v times", msAlloc)
	}
	// Overflow declines multi-shape lane cleanly.
	geom.Overflow = []byte{1}
	if sup, _ := VisitMultiShapeIntegerGroups(&geom, true, msSeen[:], work, func(int, int64, int64) error { return nil }); sup {
		t.Fatal("expected overflow stripe rejection")
	}

	// Non-integer dictionary declines exact admission.
	strVals := [][]byte{[]byte(`"alpha"`), []byte(`"beta"`)}
	strStream := encodeTestStream(t, sc.EncodeInto(strVals))
	strRaw := buildTestShapeEntry(t, 2, []string{`"g"`}, strStream, nil, 0, false)
	strEntry, _ := OpenShapeEntry(strRaw, nil, false)
	if _, ok := ResolveMultiShapeIntegerStreams(strEntry, 2, 0, -1, false); ok {
		t.Fatal("expected non-integer dictionary rejection")
	}
}

func TestMergeColumnsKernels(t *testing.T) {
	if !ShouldKeepCodecs(true, false, 1, false, false, 64, 64, 1, 0) {
		t.Fatal("expected ShouldKeepCodecs true for eligible merge")
	}
	if ShouldKeepCodecs(true, false, 2, false, false, 64, 64, 1, 0) {
		t.Fatal("multi-shape must disable keep codecs")
	}
	if ShouldKeepCodecs(true, false, 1, false, false, 63, 64, 1, 0) {
		t.Fatal("small stripe must disable keep codecs")
	}
	if HasSparseSingletons(4, []int32{0, 1, 2, 3}) != true {
		t.Fatal("expected 4 singletons")
	}
	if HasSparseSingletons(4, []int32{0, 0, 1, 2, 3}) != false {
		t.Fatal("expected only 3 singletons")
	}
	if got := MergeScratchCapacityBytes(10, 16, 4, 4, 4, 4, 4, 4, 32); got != 160+64+16+32 {
		t.Fatalf("MergeScratchCapacityBytes = %d", got)
	}

	// OverwriteBits across widths and unaligned offsets.
	for _, w := range []int{1, 3, 5, 8, 12, 16, 24, 32, 48, 64} {
		buf := bytes.Repeat([]byte{0xFF}, 24)
		val := uint64(0x5A5A5A5A5A5A5A5A) & CompactBitMask(uint8(w))
		for _, off := range []int{0, 1, 3, 7, 13} {
			OverwriteBits(buf, off, w, val)
			got := compactstream.ReadBits(buf, off, w)
			if got != val {
				t.Fatalf("OverwriteBits(w=%d, off=%d) = %x, want %x", w, off, got, val)
			}
		}
	}

	var sc compactstream.Scratch
	// KeepIntegers (FOR, Delta, DeltaPack) in-place replace and insert/delete.
	ints := make([]int64, 16)
	for i := range ints {
		ints[i] = int64(i * 10)
	}
	for _, enc := range []compactstream.Encoding{
		sc.EncodeFOR(0, ints),
		sc.EncodeDelta(1, ints),
		sc.EncodeDeltaPack(2, ints),
	} {
		raw := encodeTestStream(t, enc)
		v, ok := compactstream.Admitted(raw)
		if !ok {
			t.Fatalf("admit kind %d failed", enc.Kind())
		}
		if !KeptCodecSuits(v, enc) {
			t.Fatalf("identical encoding must satisfy KeptCodecSuits")
		}
		source := make([]int32, 16)
		for i := range source {
			source[i] = int32(i)
		}
		source[5] = -1
		kept, dstI, srcI, ok := KeepIntegers(&sc, &v, source, true, nil, nil, func(at int) []byte {
			return []byte("999")
		})
		if !ok || kept.Count() != 16 || kept.Kind() != v.Kind() {
			t.Fatalf("KeepIntegers replace failed for kind %d", v.Kind())
		}
		keptRaw := encodeTestStream(t, kept)
		kv, _ := compactstream.Admitted(keptRaw)
		var out [32]byte
		got, _ := kv.AppendValue(out[:0], 5)
		if string(got) != "999" {
			t.Fatalf("replaced value = %q, want 999", got)
		}
		// Delete + insert.
		source2 := []int32{0, 1, -1, 4, 5, 6}
		kept2, _, _, ok2 := KeepIntegers(&sc, &v, source2, false, dstI, srcI, func(int) []byte {
			return []byte("42")
		})
		if !ok2 || kept2.Count() != 6 {
			t.Fatalf("KeepIntegers reshape failed for kind %d", v.Kind())
		}
		kv2, _ := compactstream.Admitted(encodeTestStream(t, kept2))
		got2, _ := kv2.AppendValue(out[:0], 2)
		if string(got2) != "42" {
			t.Fatalf("inserted value = %q, want 42", got2)
		}
	}

	// KeepDates.
	dates := make([]int32, 8)
	for i := range dates {
		dates[i] = 738000 + int32(i)
	}
	dv, _ := compactstream.Admitted(encodeTestStream(t, sc.EncodeDate(0, dates)))
	dSrc := []int32{0, -1, 2, 3}
	dEnc, _, dok := KeepDates(&sc, &dv, dSrc, nil, func(int) []byte { return []byte(`"2026-01-15"`) })
	if !dok || dEnc.Count() != 4 {
		t.Fatal("KeepDates failed")
	}
	dv2, _ := compactstream.Admitted(encodeTestStream(t, dEnc))
	var dBuf [32]byte
	if got, _ := dv2.AppendValue(dBuf[:0], 1); string(got) != `"2026-01-15"` {
		t.Fatalf("KeepDates row 1 = %q", got)
	}

	// KeepDictionary + FindDictionaryID (>16 entries binary search) + SpellDictionary.
	dictVals := make([][]byte, 24)
	for i := range dictVals {
		dictVals[i] = []byte(`"item_` + strconv.Itoa(10+i) + `"`)
	}
	dictEnc, dictOK := EncodeStreamAs(&sc, compactstream.KindDictionary, dictVals, nil, len(dictVals))
	if !dictOK {
		t.Fatal("EncodeStreamAs dictionary failed")
	}
	dictRaw := encodeTestStream(t, dictEnc)
	dictView, ok := compactstream.Admitted(dictRaw)
	if !ok {
		t.Fatal("dict admit failed")
	}
	if id, found := FindDictionaryID(&dictView, []byte(`"item_25"`)); !found || id != 15 {
		t.Fatalf("FindDictionaryID = (%d, %v), want (15, true)", id, found)
	}
	dSource := make([]int32, 24)
	for i := range dSource {
		dSource[i] = int32(i)
	}
	dSource[3] = -1
	kDict, _, _, _, ok := KeepDictionary(&dictView, dSource, true, nil, nil, nil, func(int) []byte {
		return []byte(`"item_10"`)
	})
	if !ok || kDict.Count() != 24 {
		t.Fatal("KeepDictionary failed")
	}
	kDictView, _ := compactstream.Admitted(encodeTestStream(t, kDict))
	if got, _ := kDictView.AppendValue(dBuf[:0], 3); string(got) != `"item_10"` {
		t.Fatalf("KeepDictionary row 3 = %q", got)
	}
	// Missing dictionary entry returns ok=false.
	if _, _, _, _, ok := KeepDictionary(&dictView, dSource, true, nil, nil, nil, func(int) []byte {
		return []byte(`"not_present"`)
	}); ok {
		t.Fatal("KeepDictionary must reject unknown value")
	}
	// SpellDictionary.
	spans := make([]TokenSpan, dictView.Count()*2)
	heap, _, spOK := SpellDictionary(nil, &dictView, 1, 2, spans, nil)
	if !spOK {
		t.Fatal("SpellDictionary failed")
	}
	for r := range dictView.Count() {
		sp := spans[r*2+1]
		if !bytes.Equal(heap[sp.Start:sp.End], dictVals[r]) {
			t.Fatalf("SpellDictionary row %d = %q, want %q", r, heap[sp.Start:sp.End], dictVals[r])
		}
	}

	// KeepFSST.
	fsstRows := make([][]byte, 32)
	for i := range fsstRows {
		fsstRows[i] = []byte("https://example.com/service/api/v1/resource/" + strconv.Itoa(1000+i))
	}
	var fsstSc structuralfsst.Scratch
	fsstBody, ok := structuralfsst.TryEncodeInto(nil, fsstRows, &fsstSc)
	if !ok {
		t.Fatal("TryEncodeInto failed")
	}
	fsstView := compactstream.NewView(compactstream.KindStructural, 0, len(fsstRows), 0, nil, nil, fsstBody, len(fsstBody), nil)
	fSrc := []int32{0, 1, -1, 5, 6}
	kFSST, _, fok := KeepFSST(nil, &fsstSc, &fsstView, fSrc, func(int) []byte {
		return []byte(`"https://example.com/service/api/v1/resource/9999"`)
	})
	if !fok || kFSST.Count() != 5 {
		t.Fatal("KeepFSST failed")
	}
	// Decode the kept FSST frame and verify every row.
	var dec structuralfsst.Decoder
	if err := dec.ParseMode(kFSST.Data()[structuralfsst.HeaderLen:], 5, true); err != nil {
		t.Fatalf("ParseMode kept FSST: %v", err)
	}
	wantRows := []string{
		string(fsstRows[0]),
		string(fsstRows[1]),
		"https://example.com/service/api/v1/resource/9999",
		string(fsstRows[5]),
		string(fsstRows[6]),
	}
	for r, want := range wantRows {
		s, e, err := dec.Offsets().RowSpan(r, len(dec.Data()))
		if err != nil {
			t.Fatalf("RowSpan(%d): %v", r, err)
		}
		got := string(dec.Decode(nil, dec.Data()[s:e]))
		if got != want {
			t.Fatalf("KeepFSST row %d = %q, want %q", r, got, want)
		}
	}

	// DecodeMergeColumn on RankAffine and regular stream.
	geom := StripeShapeGeometry{Rows: 4, ShapeCount: 1}
	regEnc := sc.EncodeFOR(0, []int64{5, 6, 7, 8})
	regView, _ := compactstream.Admitted(encodeTestStream(t, regEnc))
	mSpans := make([]TokenSpan, 8)
	mHeap, err := DecodeMergeColumn(nil, &geom, nil, nil, &regView, 0, 1, 4, 2, mSpans[1:])
	if err != nil {
		t.Fatalf("DecodeMergeColumn: %v", err)
	}
	if string(mHeap[mSpans[1].Start:mSpans[1].End]) != "5" || string(mHeap[mSpans[7].Start:mSpans[7].End]) != "8" {
		t.Fatal("DecodeMergeColumn output mismatch")
	}
	// KeepsColumn.
	kSrc := []int32{0, -1, 2, 3}
	if _, keep := KeepsColumn(&regView, kSrc, true, nil, func(int) []byte { return []byte("6") }); !keep {
		t.Fatal("expected KeepsColumn true")
	}
	if _, keep := KeepsColumn(&regView, kSrc, true, nil, func(int) []byte { return []byte("99") }); keep {
		t.Fatal("expected KeepsColumn false")
	}

	// EncodeStreamAs.
	for _, kind := range []uint8{compactstream.KindDictionary, compactstream.KindFront, compactstream.KindAlphabet} {
		vals := [][]byte{[]byte(`"aa"`), []byte(`"ab"`), []byte(`"ac"`), []byte(`"ad"`)}
		if e, ok := EncodeStreamAs(&sc, kind, vals, nil, 4); ok && e.Count() != 4 {
			t.Fatalf("EncodeStreamAs(%d) bad count %d", kind, e.Count())
		}
	}
	if _, ok := EncodeStreamAs(&sc, compactstream.KindFOR, nil, nil, 0); ok {
		t.Fatal("EncodeStreamAs must decline FOR")
	}
}
