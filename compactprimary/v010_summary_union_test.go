package compactprimary

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"strconv"
	"testing"

	"github.com/thesyncim/vibecodec/compactstream"
	"github.com/thesyncim/vibejson"
	"github.com/thesyncim/vibejson/document"
	"github.com/thesyncim/vibekit/orderedkey"
)

func testSummaryCodec() SummaryTermCodec {
	return SummaryTermCodec{
		Append: func(dst []byte, raw vibejson.RawValue) ([]byte, bool) {
			switch raw.Kind() {
			case document.Null:
				return orderedkey.AppendNull(dst, orderedkey.Ascending)
			case document.Bool:
				return orderedkey.AppendBool(dst, bytes.Equal(raw.Bytes(), []byte("true")), orderedkey.Ascending)
			case document.Number:
				return orderedkey.AppendNumber(dst, raw.Bytes(), orderedkey.Ascending)
			case document.String:
				return orderedkey.AppendJSONString(dst, raw.Bytes(), orderedkey.Ascending)
			default:
				return dst, false
			}
		},
		Valid: func(term []byte) bool {
			return len(term) > 0 && len(term) <= SummaryMaxKeyBytes
		},
	}
}

func TestSummaryLifecycleAndWiden(t *testing.T) {
	codec := testSummaryCodec()
	pAge, err := vibejson.CompilePointer("/age")
	if err != nil {
		t.Fatal(err)
	}
	pName, err := vibejson.CompilePointer("/name")
	if err != nil {
		t.Fatal(err)
	}
	ptrs := []vibejson.CompiledPointer{pAge, pName}

	var st SummaryState
	st.Resize(len(ptrs))
	st.Reset()

	rows := [][]byte{
		[]byte(`{"age":20,"name":"bob"}`),
		[]byte(`{"age":10,"name":"alice"}`),
		[]byte(`{"age":50,"name":"carol"}`),
	}
	for _, r := range rows {
		if err := st.AddRow(ptrs, r, codec); err != nil {
			t.Fatalf("AddRow: %v", err)
		}
	}
	raw := AppendPreparedSummaries(nil, &st, len(ptrs), len(rows))
	if err := ValidateSummaries(raw, len(ptrs), codec.Valid); err != nil {
		t.Fatalf("ValidateSummaries: %v", err)
	}
	minAge, maxAge, ok := SummaryAt(raw, 0)
	if !ok || bytes.Compare(minAge, maxAge) >= 0 {
		t.Fatalf("unexpected age summary: ok=%v", ok)
	}
	if _, _, ok := SummaryAt(raw, 2); ok {
		t.Fatal("out-of-range summary must fail")
	}
	if _, _, ok := SummaryAt(raw, -1); ok {
		t.Fatal("negative summary index must fail")
	}

	// In-place widen that fits within original entry size.
	widenBuf := append([]byte(nil), raw...)
	okWiden, err := PrepareSummaryWiden(widenBuf, len(ptrs), &st, ptrs, [][]byte{
		[]byte(`{"age":5,"name":"dave"}`),
	}, codec)
	if err != nil || !okWiden {
		t.Fatalf("PrepareSummaryWiden failed: ok=%v err=%v", okWiden, err)
	}
	if !RewriteSummaries(widenBuf, len(ptrs), &st) {
		t.Fatal("RewriteSummaries failed")
	}
	if err := ValidateSummaries(widenBuf, len(ptrs), codec.Valid); err != nil {
		t.Fatalf("ValidateSummaries after widen: %v", err)
	}
	newMin, _, ok := SummaryAt(widenBuf, 0)
	if !ok || bytes.Compare(newMin, minAge) >= 0 {
		t.Fatal("expected widened minimum to be strictly smaller than original")
	}

	// Corrupt summary cases.
	bad := append([]byte(nil), raw...)
	bad[1] = 1
	if !errors.Is(ValidateSummaries(bad, len(ptrs), codec.Valid), ErrCorrupt) {
		t.Fatal("nonzero reserved byte must fail")
	}
	if !errors.Is(ValidateSummaries(append(append([]byte(nil), raw...), 0), len(ptrs), codec.Valid), ErrCorrupt) {
		t.Fatal("trailing garbage must fail")
	}
	if !errors.Is(ValidateSummaries(raw[:4], len(ptrs), codec.Valid), ErrCorrupt) {
		t.Fatal("truncated header must fail")
	}
	// Disabled entry with nonzero body rejected.
	disabled := make([]byte, SummaryHeaderBytes+2)
	binary.LittleEndian.PutUint16(disabled[2:], uint16(len(disabled)))
	disabled[SummaryHeaderBytes] = 1
	if !errors.Is(ValidateSummaries(disabled, 1, codec.Valid), ErrCorrupt) {
		t.Fatal("disabled entry with nonzero body must fail")
	}
	// Empty rowCount disables entries cleanly.
	empty := AppendPreparedSummaries(nil, &st, 2, 0)
	if err := ValidateSummaries(empty, 2, codec.Valid); err != nil {
		t.Fatalf("empty rowCount summaries must validate: %v", err)
	}
	if _, _, valid := SummaryAt(empty, 0); valid {
		t.Fatal("empty rowCount summary must be disabled")
	}
	// Oversized string disables only that slot.
	st.Reset()
	longDoc := []byte(`{"age":1,"name":"` + string(bytes.Repeat([]byte("z"), SummaryMaxSourceBytes+10)) + `"}`)
	if err := st.AddRow(ptrs, longDoc, codec); err != nil {
		t.Fatalf("AddRow long: %v", err)
	}
	if !st.Valid[0] || st.Valid[1] {
		t.Fatalf("expected age valid and oversized name disabled, got %v", st.Valid)
	}
	// Container disables slot.
	st.Reset()
	if err := st.AddRow(ptrs, []byte(`{"age":[1,2],"name":"a"}`), codec); err != nil {
		t.Fatalf("AddRow container: %v", err)
	}
	if st.Valid[0] || !st.Valid[1] {
		t.Fatalf("expected array age disabled and name valid, got %v", st.Valid)
	}
	st.Invalidate()
	if st.Valid[0] || st.Valid[1] {
		t.Fatal("Invalidate did not clear valid flags")
	}
}

func TestBatchBoundAndValidation(t *testing.T) {
	var sc compactstream.Scratch
	forView, _ := compactstream.Admitted(encodeTestStream(t, sc.EncodeFOR(0, []int64{1, 2, 3, 4})))
	if !IsCompactIntegerStream(forView) {
		t.Fatal("FOR must be compact integer stream")
	}
	intDictView, _ := compactstream.Admitted(encodeTestStream(t, sc.EncodeInto([][]byte{[]byte("1"), []byte("2")})))
	if !IsCompactIntegerStream(intDictView) {
		t.Fatal("integer dictionary must be compact integer stream")
	}
	strDictView, _ := compactstream.Admitted(encodeTestStream(t, sc.EncodeInto([][]byte{[]byte(`"1"`), []byte(`"2"`)})))
	if IsCompactIntegerStream(strDictView) {
		t.Fatal("string dictionary must NOT be compact integer stream")
	}
	dateView, _ := compactstream.Admitted(encodeTestStream(t, sc.EncodeDate(0, []int32{738000, 738001})))
	if IsCompactIntegerStream(dateView) {
		t.Fatal("date stream must NOT be compact integer stream")
	}

	b, ok := ConservativeIntegerStreamBytes(100)
	if !ok || b <= 800 {
		t.Fatalf("ConservativeIntegerStreamBytes(100) = (%d, %v)", b, ok)
	}
	if _, ok := ConservativeIntegerStreamBytes(-1); ok {
		t.Fatal("negative rows must fail")
	}
	if _, ok := ConservativeIntegerStreamBytes(math.MaxInt); ok {
		t.Fatal("MaxInt rows must fail")
	}

	got, ok := ConservativeScalarReplacementPayload(
		1000,
		[]ChangedStream{{Shape: 0, Hole: 1, Rows: 100, Encoded: 50}},
		2, 64,
		true, 32, 100,
	)
	if !ok || got <= 1000+(SummaryMaxBytes-64) {
		t.Fatalf("ConservativeScalarReplacementPayload = (%d, %v)", got, ok)
	}
	if _, ok := ConservativeScalarReplacementPayload(-1, nil, 0, 0, false, 0, 0); ok {
		t.Fatal("negative base payload must fail")
	}
	if _, ok := ConservativeScalarReplacementPayload(100, []ChangedStream{{Rows: 10, Encoded: 10000}}, 0, 0, false, 0, 10); ok {
		t.Fatal("encoded > bound must fail")
	}

	raw := buildTestShapeEntry(t, 4, []string{`"a"`}, encodeTestStream(t, sc.EncodeFOR(0, []int64{1, 2, 3, 4})), nil, 0, false)
	entry, _ := OpenShapeEntry(raw, nil, false)
	if _, ok := ValidateScalarReplacementHole(entry, nil, 0); !ok {
		t.Fatal("ValidateScalarReplacementHole(0) failed")
	}
	if _, ok := ValidateScalarReplacementHole(entry, nil, 1); ok {
		t.Fatal("ValidateScalarReplacementHole(1) must fail")
	}
}

func TestUnionProjectionAndCanonicalObject(t *testing.T) {
	// FindCanonicalObjectMember (zero-alloc).
	obj := []byte(`{"a":1,"b":"hello","c":{"x":42}}`)
	allocs := testing.AllocsPerRun(50, func() {
		v, found, valid := FindCanonicalObjectMember(obj, []byte("b"))
		if !valid || !found || string(v) != `"hello"` {
			t.Fatalf("FindCanonicalObjectMember = (%q, %v, %v)", v, found, valid)
		}
		if _, f, ok := FindCanonicalObjectMember(obj, []byte("missing")); !ok || f {
			t.Fatalf("missing key mismatch: found=%v ok=%v", f, ok)
		}
	})
	if allocs != 0 {
		t.Fatalf("FindCanonicalObjectMember allocated %v times", allocs)
	}

	// Build a sparse union shape with always column "id", variable "opt", and KV bag "rare*".
	docs := [][]byte{
		[]byte(`{"id":1,"opt":"a","rare0":10}`),
		[]byte(`{"id":2,"rare1":20}`),
		[]byte(`{"id":3,"opt":"b","rare2":30}`),
		[]byte(`{"id":4,"rare3":40}`),
		[]byte(`{"id":5,"opt":"c","rare4":50}`),
		[]byte(`{"id":6,"opt":"d"}`),
	}
	var us UnionScratch
	var cs compactstream.Scratch
	uRaw, _, err := us.EncodeUnionObjects(nil, docs, nil)
	if err != nil {
		t.Fatalf("EncodeUnionObjects failed: %v", err)
	}
	uv, ok := OpenUnionShape(uRaw, nil, false)
	if !ok {
		t.Fatal("OpenUnionShape failed")
	}

	var kScratch [256]byte
	// Always-present column "id".
	locID, ks, ok := LocateUnionColumn(&uv, nil, []byte("id"), kScratch[:0])
	if !ok || !locID.Found || !locID.Always {
		t.Fatalf("LocateUnionColumn(id) = %+v ok=%v", locID, ok)
	}
	data, spans, nulls, count, missing, ok := ProjectUnionColumnDense(&uv, &locID, 1, 5, nil, nil, nil)
	if !ok || missing || count != 4 || nulls != nil {
		t.Fatalf("ProjectUnionColumnDense(id) failed: ok=%v missing=%v count=%d nulls=%v", ok, missing, count, nulls)
	}
	for i, want := range []string{"2", "3", "4", "5"} {
		if got := string(data[spans[i].Start:spans[i].End]); got != want {
			t.Fatalf("id[%d] = %q, want %q", i, got, want)
		}
	}

	// Variable column "opt".
	locOpt, ks, ok := LocateUnionColumn(&uv, nil, []byte("opt"), ks[:0])
	if !ok || !locOpt.Found || locOpt.Always {
		t.Fatalf("LocateUnionColumn(opt) = %+v ok=%v", locOpt, ok)
	}
	data, spans, nulls, count, missing, ok = ProjectUnionColumnDense(&uv, &locOpt, 0, len(docs), nil, nil, nil)
	if !ok || missing || count != 4 {
		t.Fatalf("ProjectUnionColumnDense(opt) failed: ok=%v missing=%v count=%d", ok, missing, count)
	}
	if nulls[0] != (1<<1 | 1<<3) {
		t.Fatalf("opt nulls = %b, want %b", nulls[0], 1<<1|1<<3)
	}
	for i, want := range []string{`"a"`, `"b"`, `"c"`, `"d"`} {
		if got := string(data[spans[i].Start:spans[i].End]); got != want {
			t.Fatalf("opt[%d] = %q, want %q", i, got, want)
		}
	}

	// Missing column falls through to KV bag if present.
	locRare, ks, ok := LocateUnionColumn(&uv, nil, []byte("rare2"), ks[:0])
	if !ok || locRare.Found {
		t.Fatalf("expected rare2 not in fixed/var header: %+v ok=%v", locRare, ok)
	}
	if uv.HasKV {
		kv, kvOK := OpenUnionKVWithDict(locRare.AfterStreamsRaw, uv.Rows, nil)
		if !kvOK {
			t.Fatal("OpenUnionKVWithDict failed")
		}
		kvData, kvSpans, kvNulls, _, kvCnt, kvMiss, kvProjOK := ProjectUnionKVColumn(
			&kv, uv.Rows, 0, uv.Rows, []byte("rare2"), ks[:0], nil, nil, nil,
		)
		if !kvProjOK || kvMiss || kvCnt != 1 || string(kvData[kvSpans[0].Start:kvSpans[0].End]) != "30" {
			t.Fatalf("ProjectUnionKVColumn(rare2) failed: ok=%v miss=%v cnt=%d", kvProjOK, kvMiss, kvCnt)
		}
		if kvNulls[0]&(1<<2) != 0 || kvNulls[0]&(1<<0) == 0 {
			t.Fatalf("unexpected kvNulls: %b", kvNulls[0])
		}
	}

	// PrepareUnionProjectionColumns.
	specs := make([]UnionProjectionFieldSpec, 3)
	_, ok = PrepareUnionProjectionColumns(&uv, nil, [][]byte{[]byte("id"), []byte("opt"), []byte("rare2")}, specs, ks[:0])
	if !ok {
		t.Fatal("PrepareUnionProjectionColumns failed")
	}
	if specs[0].Hole != 0 || specs[1].Hole != 1 {
		t.Fatalf("unexpected holes: %d %d", specs[0].Hole, specs[1].Hole)
	}
	if uv.HasKV && specs[2].Hole != HoleContainer {
		t.Fatalf("expected HoleContainer for KV fallback, got %d", specs[2].Hole)
	}

	// ProjectCanonicalObjectField.
	objStream, _ := compactstream.Admitted(encodeTestStream(t, cs.EncodeInto([][]byte{
		[]byte(`{"user":{"id":7,"name":"neo"}}`),
		[]byte(`{"user":{"id":8}}`),
		[]byte(`42`),
	})))
	var valBuf [64]byte
	_, val, miss, ok := ProjectCanonicalObjectField(&objStream, 0, [][]byte{[]byte("user"), []byte("name")}, 0, valBuf[:0])
	if !ok || miss || string(val) != `"neo"` {
		t.Fatalf("ProjectCanonicalObjectField(0) = (%q, %v, %v)", val, miss, ok)
	}
	_, _, miss, ok = ProjectCanonicalObjectField(&objStream, 1, [][]byte{[]byte("user"), []byte("name")}, 0, valBuf[:0])
	if !ok || !miss {
		t.Fatalf("ProjectCanonicalObjectField(1) expected missing, got (%v, %v)", miss, ok)
	}
	_, _, miss, ok = ProjectCanonicalObjectField(&objStream, 2, [][]byte{[]byte("user"), []byte("name")}, 0, valBuf[:0])
	if !ok || !miss {
		t.Fatalf("ProjectCanonicalObjectField(2) expected missing, got (%v, %v)", miss, ok)
	}
	// Tiny scratch buffer rejects overflow without reallocating.
	var tiny [2]byte
	if _, _, _, ok := ProjectCanonicalObjectField(&objStream, 0, [][]byte{[]byte("user"), []byte("name")}, 0, tiny[:0]); ok {
		t.Fatal("expected insufficient valueScratch rejection")
	}
}

func TestScanFmtKernels(t *testing.T) {
	// ContiguousAlphabetBase.
	if got := ContiguousAlphabetBase([]byte("abcd")); got != uint16('a')+1 {
		t.Fatalf("ContiguousAlphabetBase = %d", got)
	}
	if got := ContiguousAlphabetBase([]byte("abce")); got != 0 {
		t.Fatalf("non-contiguous must return 0, got %d", got)
	}
	if got := ContiguousAlphabetBase(nil); got != 0 {
		t.Fatal("empty must return 0")
	}

	// Dates: verify WriteCompactDate12Fast matches compactstream.AppendCompactDate across wide range.
	var fastBuf [12]byte
	var refBuf [16]byte
	for _, ord := range []int32{0, 59, 60, 365, 694019, 694020, 719528, 730119, 738885, 767008, 767009, 800000} {
		WriteCompactDate12Fast(fastBuf[:], ord)
		ref := compactstream.AppendCompactDate(refBuf[:0], ord)
		if !bytes.Equal(fastBuf[:], ref) {
			t.Fatalf("date(%d): fast=%q ref=%q", ord, fastBuf[:], ref)
		}
	}

	// Integers: uint6, uint9, int fast/slow, fixed uint8/uint9.
	var numBuf [32]byte
	for _, v := range []uint64{0, 1, 9, 10, 99, 100, 999, 1000, 12345, 999999} {
		n := WriteCanonicalUint6Fast(numBuf[:], v)
		if got, want := string(numBuf[:n]), strconv.FormatUint(v, 10); got != want {
			t.Fatalf("uint6(%d) = %q, want %q", v, got, want)
		}
	}
	for _, v := range []uint64{0, 999999, 1_000_000, 12_345_678, 999_999_999} {
		n := WriteCanonicalUint9Fast(numBuf[:], v)
		if got, want := string(numBuf[:n]), strconv.FormatUint(v, 10); got != want {
			t.Fatalf("uint9(%d) = %q, want %q", v, got, want)
		}
	}
	for _, v := range []int64{math.MinInt64, -1_000_000_000, -1234567, -42, -1, 0, 42, 1234567, 1_000_000_000, math.MaxInt64} {
		n := WriteCanonicalIntFast(numBuf[:], v)
		if got, want := string(numBuf[:n]), strconv.FormatInt(v, 10); got != want {
			t.Fatalf("int(%d) = %q, want %q", v, got, want)
		}
	}
	WriteFixedUint8Fast(numBuf[:], 42)
	if string(numBuf[:8]) != "00000042" {
		t.Fatalf("fixed8 = %q", numBuf[:8])
	}
	WriteFixedUint9Fast(numBuf[:], 123456789)
	if string(numBuf[:9]) != "123456789" {
		t.Fatalf("fixed9 = %q", numBuf[:9])
	}
	WriteFixedUint9Fast(numBuf[:], 7)
	if string(numBuf[:9]) != "000000007" {
		t.Fatalf("fixed9(7) = %q", numBuf[:9])
	}

	// AffineNoPad, SafeBitOrdinalLimit, ScanAppendPaddedUint.
	if !AffineNoPad(1, 4, 1000, 9999) || AffineNoPad(1, 4, 999, 1000) {
		t.Fatal("AffineNoPad mismatch")
	}
	if got := SafeBitOrdinalLimit(16, 8); got != 9 {
		t.Fatalf("SafeBitOrdinalLimit = %d, want 9", got)
	}
	p, ok := ScanAppendPaddedUint(numBuf[:], 0, 42, 1, 5)
	if !ok || string(numBuf[:p]) != "00042" {
		t.Fatalf("ScanAppendPaddedUint = (%q, %v)", numBuf[:p], ok)
	}
	if _, ok := ScanAppendPaddedUint(numBuf[:], 0, 123456, 1, 5); ok {
		t.Fatal("overflow width must fail")
	}

	// ScanBinarySearchExc16.
	exc := make([]byte, 3*4)
	binary.LittleEndian.PutUint16(exc[0:], 2)
	binary.LittleEndian.PutUint16(exc[4:], 10)
	binary.LittleEndian.PutUint16(exc[8:], 25)
	if off, found := ScanBinarySearchExc16(exc, 4, 3, 10); !found || off != 4 {
		t.Fatalf("ScanBinarySearchExc16 = (%d, %v)", off, found)
	}
	if _, found := ScanBinarySearchExc16(exc, 4, 3, 11); found {
		t.Fatal("unexpected hit")
	}

	// ScanExtDeltaState on varint Delta and packed DeltaPack streams.
	var sc compactstream.Scratch
	vals := make([]int64, 70)
	for i := range vals {
		vals[i] = int64(i*7 - 15)
	}
	for _, packed := range []bool{false, true} {
		var enc compactstream.Encoding
		if packed {
			enc = sc.EncodeDeltaPack(0, vals)
		} else {
			enc = sc.EncodeDelta(0, vals)
		}
		var st ScanExtDeltaState
		for i, want := range vals {
			if !st.DecodeRestartStep(enc.Data(), 0, i, packed) {
				t.Fatalf("DecodeRestartStep(packed=%v, i=%d) failed", packed, i)
			}
			if st.Value != want {
				t.Fatalf("DecodeRestartStep(packed=%v, i=%d) = %d, want %d", packed, i, st.Value, want)
			}
		}
	}

	// DecodeAlphabet8 & ReadAlphabetCode.
	var alphaOut [8]byte
	packed5 := uint64(0)
	for k := range 8 {
		packed5 |= uint64(k) << uint(k*5)
	}
	if !DecodeAlphabet8(alphaOut[:], packed5, 5, 31, 26, 'a', nil) || string(alphaOut[:]) != "abcdefgh" {
		t.Fatalf("DecodeAlphabet8(base) = %q", alphaOut[:])
	}
	if DecodeAlphabet8(alphaOut[:], packed5, 5, 31, 5, 'a', nil) {
		t.Fatal("DecodeAlphabet8 must reject out-of-range code")
	}
	var alphaBytes [16]byte
	binary.LittleEndian.PutUint64(alphaBytes[:], packed5)
	if c, ok := ReadAlphabetCode(alphaBytes[:], 10, 5, 31, 26); !ok || c != 2 {
		t.Fatalf("ReadAlphabetCode = (%d, %v)", c, ok)
	}

	// PackCrossFDTable.
	var skel [256]byte
	dDir := make([]byte, 4)
	binary.LittleEndian.PutUint16(dDir[0:], 2)
	binary.LittleEndian.PutUint16(dDir[2:], 5)
	pad, off, next := PackCrossFDTable(skel[:], 10, 10, []byte("pre:"), dDir, []byte("abxyz"), 2, 10)
	if pad != 1 || off != 10 || next != 10+2*16 {
		t.Fatalf("PackCrossFDTable = (%d, %d, %d)", pad, off, next)
	}
	if skel[10] != 6 || string(skel[11:17]) != "pre:ab" {
		t.Fatalf("slot 0 = %q", skel[10:17])
	}
	if skel[26] != 7 || string(skel[27:34]) != "pre:xyz" {
		t.Fatalf("slot 1 = %q", skel[26:34])
	}

	// Zero-alloc check on hot formatters.
	fmtAllocs := testing.AllocsPerRun(100, func() {
		WriteCompactDate12Fast(fastBuf[:], 738885)
		WriteCanonicalUint6Fast(numBuf[:], 123456)
		WriteFixedUint8Fast(numBuf[:], 87654321)
		DecodeAlphabet8(alphaOut[:], packed5, 5, 31, 26, 'a', nil)
	})
	if fmtAllocs != 0 {
		t.Fatalf("scan_fmt hot formatters allocated %v times", fmtAllocs)
	}
}
