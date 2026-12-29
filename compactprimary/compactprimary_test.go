package compactprimary

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
	"testing"

	"github.com/thesyncim/vibecodec/compactstream"
)

func TestCanonicalInt64AndArithmetic(t *testing.T) {
	cases := []struct {
		in   string
		want int64
		ok   bool
	}{
		{"0", 0, true},
		{"-0", 0, false},
		{"00", 0, false},
		{"01", 0, false},
		{"+1", 0, false},
		{"", 0, false},
		{"1234567890123456789", 1234567890123456789, true},
		{"9223372036854775807", math.MaxInt64, true},
		{"9223372036854775808", 0, false},
		{"-9223372036854775808", math.MinInt64, true},
		{"-9223372036854775809", 0, false},
		{"12.3", 0, false},
		{" 1", 0, false},
	}
	for _, tc := range cases {
		got, ok := CanonicalInt64Value([]byte(tc.in))
		if ok != tc.ok || (ok && got != tc.want) {
			t.Fatalf("CanonicalInt64Value(%q) = (%d,%v), want (%d,%v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}

	if _, ok := CheckedIntegerAdd(math.MaxInt64, 1); ok {
		t.Fatal("expected overflow on MaxInt64+1")
	}
	if _, ok := CheckedIntegerAdd(math.MinInt64, -1); ok {
		t.Fatal("expected overflow on MinInt64-1")
	}
	if v, ok := CheckedIntegerAdd(-10, 25); !ok || v != 15 {
		t.Fatalf("CheckedIntegerAdd(-10,25) = (%d,%v)", v, ok)
	}
	for _, x := range []int64{0, 1, -1, 42, -42, math.MaxInt64, math.MinInt64} {
		u := uint64(x<<1) ^ uint64(x>>63)
		if got := ZigzagDecode(u); got != x {
			t.Fatalf("ZigzagDecode roundtrip failed for %d: got %d", x, got)
		}
	}
}

func TestPackedUnpackSIMDParity(t *testing.T) {
	// 4-bit packed max below + unpack 4x32
	var src16 [16]uint8
	for i := range src16 {
		src16[i] = byte((i%12)<<4 | ((i + 3) % 12))
	}
	data64 := append(append([]byte{}, src16[:]...), src16[:]...)
	data64 = append(data64, src16[:]...)
	data64 = append(data64, src16[:]...)
	for limit := 0; limit <= 17; limit++ {
		want := packed4MaxBelowScalar(data64, len(data64)*2, limit)
		got := Packed4MaxBelow(data64, len(data64)*2, limit)
		if got != want {
			t.Fatalf("Packed4MaxBelow(limit=%d) = %v, want %v", limit, got, want)
		}
	}
	var u4Got, u4Want [32]uint8
	UnpackPacked4x32(&u4Got, &src16)
	unpackPacked4x32Scalar(&u4Want, &src16)
	if u4Got != u4Want {
		t.Fatalf("UnpackPacked4x32 mismatch: %v != %v", u4Got, u4Want)
	}

	// 7-bit packed 7x16
	var p7 [16]uint8
	for i := range p7 {
		p7[i] = byte(i*17 + 3)
	}
	var u7Got, u7Want [16]uint16
	UnpackPacked7x16(&u7Got, &p7)
	unpackPacked7x16Scalar(&u7Want, &p7)
	if u7Got != u7Want {
		t.Fatalf("UnpackPacked7x16 mismatch: %v != %v", u7Got, u7Want)
	}

	// 10-bit packed 10x32
	var p10 [40]uint8
	for i := range p10 {
		p10[i] = byte(i*29 + 7)
	}
	var u10Got, u10Want [32]uint16
	UnpackPacked10x32(&u10Got, &p10)
	unpackPacked10x32Scalar(&u10Want, &p10)
	if u10Got != u10Want {
		t.Fatalf("UnpackPacked10x32 mismatch: %v != %v", u10Got, u10Want)
	}

	// FOR 4/8/10/16 x 32
	const base = int64(-1000)
	var fGot, fWant [32]int64
	UnpackFOR4x32(&fGot, &src16, base)
	unpackFOR4x32Scalar(&fWant, &src16, base)
	if fGot != fWant {
		t.Fatal("UnpackFOR4x32 mismatch")
	}
	var src32 [32]uint8
	for i := range src32 {
		src32[i] = byte(i * 7)
	}
	UnpackFOR8x32(&fGot, &src32, base)
	unpackFOR8x32Scalar(&fWant, &src32, base)
	if fGot != fWant {
		t.Fatal("UnpackFOR8x32 mismatch")
	}
	UnpackFOR10x32(&fGot, &p10, base)
	unpackFOR10x32Scalar(&fWant, &p10, base)
	if fGot != fWant {
		t.Fatal("UnpackFOR10x32 mismatch")
	}
	var src64 [64]uint8
	for i := range src64 {
		src64[i] = byte(i*13 + 1)
	}
	UnpackFOR16x32(&fGot, &src64, base)
	unpackFOR16x32Scalar(&fWant, &src64, base)
	if fGot != fWant {
		t.Fatal("UnpackFOR16x32 mismatch")
	}
}

func TestIntegerStreamFastDecoderAllEncodings(t *testing.T) {
	const n = 135 // spans 2 full 64-row restart blocks + partial tail
	var sc compactstream.Scratch

	makeView := func(enc compactstream.Encoding) compactstream.View {
		t.Helper()
		raw, err := enc.AppendBinary(nil)
		if err != nil {
			t.Fatalf("AppendBinary: %v", err)
		}
		v, err := compactstream.Open(raw)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		return v
	}

	verify := func(name string, v compactstream.View, want []int64) {
		t.Helper()
		if !Exact(v) {
			t.Fatalf("%s: Exact returned false", name)
		}
		var dec IntegerStreamFastDecoder
		if !dec.Prepare(v) {
			t.Fatalf("%s: Prepare returned false", name)
		}
		var batch [32]int64
		for row := 0; row < len(want); row += 32 {
			cnt := min(32, len(want)-row)
			if !dec.DecodeBatch(row, cnt, &batch) {
				t.Fatalf("%s: DecodeBatch(%d,%d) failed", name, row, cnt)
			}
			for i := range cnt {
				if batch[i] != want[row+i] {
					t.Fatalf("%s row %d: got %d want %d", name, row+i, batch[i], want[row+i])
				}
				sv, ok := IntegerStreamValue(v, row+i)
				if !ok || sv != want[row+i] {
					t.Fatalf("%s IntegerStreamValue(%d) = (%d,%v), want %d", name, row+i, sv, ok, want[row+i])
				}
			}
		}
	}

	// FOR with multiple widths (4, 7, 8, 10, 16, 32)
	for _, maxV := range []int64{10, 90, 200, 900, 40000, 100000} {
		vals := make([]int64, n)
		for i := range vals {
			vals[i] = -50 + int64(i*17)%maxV
		}
		verify(fmt.Sprintf("FOR_%d", maxV), makeView(sc.EncodeFOR(0, vals)), vals)
	}

	// Delta & DeltaPack
	deltaVals := make([]int64, n)
	cur := int64(1000)
	for i := range deltaVals {
		cur += int64((i%11)-5) * 3
		deltaVals[i] = cur
	}
	verify("Delta", makeView(sc.EncodeDelta(1, deltaVals)), deltaVals)
	verify("DeltaPack", makeView(sc.EncodeDeltaPack(2, deltaVals)), deltaVals)

	// Dictionary
	dictVals := make([]int64, n)
	dictRaw := make([][]byte, n)
	for i := range dictVals {
		dictVals[i] = int64((i % 7) * 100)
		dictRaw[i] = []byte(strconv.FormatInt(dictVals[i], 10))
	}
	sc.MeasureDictionary(dictRaw)
	verify("Dict", makeView(sc.FinishDictionary(dictRaw)), dictVals)

	// Front
	frontVals := make([]int64, n)
	frontRaw := make([][]byte, n)
	for i := range frontVals {
		frontVals[i] = int64(100000 + i*3)
		frontRaw[i] = []byte(strconv.FormatInt(frontVals[i], 10))
	}
	verify("Front", makeView(sc.EncodeFront(0, frontRaw)), frontVals)

	// Non-integer dictionary must be rejected by Exact/Prepare
	strRaw := make([][]byte, 16)
	for i := range strRaw {
		strRaw[i] = []byte(`"abc"`)
	}
	sc.MeasureDictionary(strRaw)
	sv := makeView(sc.FinishDictionary(strRaw))
	if Exact(sv) {
		t.Fatal("expected Exact=false for string dictionary")
	}
	var dec IntegerStreamFastDecoder
	if dec.Prepare(sv) {
		t.Fatal("expected Prepare=false for string dictionary")
	}
}

func TestStampsDirectAndDictionary(t *testing.T) {
	// Constant single stamp -> direct mode, 0 delta bits
	constStamps := make([]RowStamp, 32)
	for i := range constStamps {
		constStamps[i] = RowStamp{Wall: 1700000000, Logical: 7}
	}
	sec, entries, err := AppendStampSection(nil, constStamps, nil)
	if err != nil {
		t.Fatalf("AppendStampSection const: %v", err)
	}
	if len(sec) != StampHeaderBytes {
		t.Fatalf("const stamp section len = %d, want %d", len(sec), StampHeaderBytes)
	}
	sv, ok := OpenStamps(sec, len(constStamps))
	if !ok || sv.Entries() != 0 {
		t.Fatalf("OpenStamps const failed: ok=%v entries=%d", ok, sv.Entries())
	}
	if got := sv.At(15); got != constStamps[15] {
		t.Fatalf("At(15) = %+v, want %+v", got, constStamps[15])
	}

	// Many rows sharing 3 distinct widely-spaced stamps -> dictionary mode
	dictStamps := make([]RowStamp, 256)
	palette := []RowStamp{
		{Wall: 1000, Logical: 1},
		{Wall: 9_000_000_000, Logical: 5},
		{Wall: 19_000_000_000, Logical: 9},
	}
	for i := range dictStamps {
		dictStamps[i] = palette[i%len(palette)]
	}
	sec, entries, err = AppendStampSection(nil, dictStamps, entries)
	if err != nil {
		t.Fatalf("AppendStampSection dict: %v", err)
	}
	if len(sec) > StampSectionCeiling(len(dictStamps)) {
		t.Fatalf("section %d exceeded ceiling %d", len(sec), StampSectionCeiling(len(dictStamps)))
	}
	sv, ok = OpenStamps(sec, len(dictStamps))
	if !ok || sv.Entries() != 3 || !sv.ValidateEntries() {
		t.Fatalf("OpenStamps dict failed: ok=%v entries=%d", ok, sv.Entries())
	}
	for i, want := range dictStamps {
		if got := sv.At(i); got != want {
			t.Fatalf("At(%d) = %+v, want %+v", i, got, want)
		}
	}
	sz, ok := StampSectionBytes(sec, len(dictStamps), true, 0)
	if !ok || sz != len(sec) {
		t.Fatalf("StampSectionBytes = (%d,%v), want (%d,true)", sz, ok, len(sec))
	}
	if sz, ok := StampSectionBytes(nil, len(dictStamps), false, 0); !ok || sz != 0 {
		t.Fatalf("StampSectionBytes(unstamped) = (%d,%v)", sz, ok)
	}

	// Corrupt cases
	if _, _, err := AppendStampSection(nil, []RowStamp{{}}, nil); err == nil {
		t.Fatal("expected error for zero stamp")
	}
	if _, ok := OpenStamps(sec[:len(sec)-1], len(dictStamps)); ok {
		t.Fatal("expected OpenStamps failure on truncated input")
	}
}

func TestScanBlitAndAlphabetSIMD(t *testing.T) {
	sizes := []int{0, 1, 2, 3, 4, 7, 8, 12, 16, 20, 32, 48, 64, 96, 120, 128, 200, 256, 300}
	for _, n := range sizes {
		src := make([]byte, n)
		for i := range src {
			src[i] = byte(i*31 + 5)
		}
		dst := make([]byte, n)
		if got := ScanBlitSmall(dst, src); got != n || !bytes.Equal(dst, src) {
			t.Fatalf("ScanBlitSmall(n=%d) mismatch", n)
		}
		clear(dst)
		if got := ScanBlitLarge(dst, src); got != n || !bytes.Equal(dst, src) {
			t.Fatalf("ScanBlitLarge(n=%d) mismatch", n)
		}
	}

	var buf [32]byte
	ScanWriteFixedUint8(buf[:8], 42)
	if string(buf[:8]) != "00000042" {
		t.Fatalf("ScanWriteFixedUint8 = %q", buf[:8])
	}
	n := ScanWriteCanonicalUint6(buf[:], 123456)
	if string(buf[:n]) != "123456" {
		t.Fatalf("ScanWriteCanonicalUint6 = %q", buf[:n])
	}
	n = ScanWriteCanonicalInt(buf[:], -987654)
	if string(buf[:n]) != "-987654" {
		t.Fatalf("ScanWriteCanonicalInt = %q", buf[:n])
	}
	ScanWriteCompactDate12(buf[:12], 0)
	if string(buf[:12]) != `"0000-01-01"` {
		t.Fatalf("ScanWriteCompactDate12 = %q", buf[:12])
	}

	// ScanReadBitsAt
	bitsSrc := []byte{0b10110100, 0b01011101}
	if v, ok := ScanReadBitsAt(bitsSrc, 2, 5); !ok || v != 0b01101 {
		t.Fatalf("ScanReadBitsAt = (%b,%v), want 01101", v, ok)
	}
	if _, ok := ScanReadBitsAt(bitsSrc, 12, 8); ok {
		t.Fatal("expected out-of-bounds false")
	}

	// ScanAlphabetSIMD: if implemented (arm64+simd), verify exact decoded output;
	// otherwise verify scalar fallback returns (0, true).
	for width := 1; width <= 6; width++ {
		card := 1 << width
		packed := make([]byte, 64)
		for i := range 32 {
			compactstream.CompactPutBits(packed, i*width, width, uint64(i%card))
		}
		out := make([]byte, 32)
		decoded, ok := ScanAlphabetSIMD(out, packed, 0, width, card, 'a')
		if !ok {
			t.Fatalf("ScanAlphabetSIMD width=%d unexpectedly rejected", width)
		}
		for i := range decoded {
			want := byte('a' + i%card)
			if out[i] != want {
				t.Fatalf("ScanAlphabetSIMD width=%d i=%d got %q want %q", width, i, out[i], want)
			}
		}
	}
}

func TestUnionRoundTripAndValidation(t *testing.T) {
	// Include always-present col ("a"), variable cols ("b", "c"), and 4 singleton
	// cols ("s1".."s4") to engage KV bag folding as well as dict/raw masks.
	docs := [][]byte{
		[]byte(`{"a":1,"b":"x","s1":10}`),
		[]byte(`{"a":2,"b":"x","c":true}`),
		[]byte(`{"a":3,"c":false,"s2":20}`),
		[]byte(`{"a":4,"b":"y","s3":30}`),
		[]byte(`{"a":5,"b":"x","c":true,"s4":40}`),
		[]byte(`{"a":6,"b":"x","c":true}`),
		[]byte(`{"a":7,"c":false}`),
		[]byte(`{"a":8,"b":"y"}`),
	}
	var us UnionScratch
	raw, flags, err := us.EncodeUnionObjects(nil, docs, nil)
	if err != nil {
		t.Fatalf("EncodeUnionObjects: %v", err)
	}
	if flags&FlagHasUnion == 0 {
		t.Fatalf("expected FlagHasUnion in flags=%#x", flags)
	}
	if err := ValidateUnionShape(raw, len(docs), flags, nil); err != nil {
		t.Fatalf("ValidateUnionShape: %v", err)
	}
	u, ok := OpenUnionShape(raw, nil, false)
	if !ok || !u.HasKV {
		t.Fatalf("OpenUnionShape failed or HasKV=false: ok=%v hasKV=%v", ok, u.HasKV)
	}
	var dst []byte
	for i, want := range docs {
		var ok bool
		dst, ok = u.AppendValue(dst[:0], i, nil)
		if !ok {
			t.Fatalf("AppendValue(%d) failed", i)
		}
		if !bytes.Equal(dst, want) {
			t.Fatalf("row %d: got %s, want %s", i, dst, want)
		}
		vl, ok := u.ValueLength(i, nil)
		if !ok || vl != len(want) {
			t.Fatalf("row %d ValueLength = (%d,%v), want %d", i, vl, ok, len(want))
		}
	}

	// All-present mode (identical schema)
	allDocs := [][]byte{
		[]byte(`{"a":1,"b":"x"}`),
		[]byte(`{"a":2,"b":"y"}`),
		[]byte(`{"a":3,"b":"z"}`),
	}
	raw2, flags2, err := us.EncodeUnionObjects(nil, allDocs, nil)
	if err != nil {
		t.Fatalf("EncodeUnionObjects all-present: %v", err)
	}
	if err := ValidateUnionShape(raw2, len(allDocs), flags2, nil); err != nil {
		t.Fatalf("ValidateUnionShape all-present: %v", err)
	}
	u2, ok := OpenUnionShape(raw2, nil, false)
	if !ok || u2.MaskMode != UnionMaskAllPresent {
		t.Fatalf("expected UnionMaskAllPresent, got mode=%d ok=%v", u2.MaskMode, ok)
	}

	// Reject corrupted header
	bad := bytes.Clone(raw)
	bad[6] = 99
	if err := ValidateUnionShape(bad, len(docs), flags, nil); err == nil {
		t.Fatal("expected error for corrupt shape kind")
	}
	// Reject unsorted keys on encode
	if _, _, err := us.EncodeUnionObjects(nil, [][]byte{[]byte(`{"b":1,"a":2}`)}, nil); err == nil {
		t.Fatal("expected error for unsorted keys")
	}
}

func TestTypedIngestEncoderAndFitLeaf(t *testing.T) {
	// Verify AppendFastShortFloat matches strconv 'g' formatting byte-for-byte.
	var fbuf [32]byte
	for _, v := range []float64{0, -0.0, 1, -1, 42.5, -12.125, 0.375, 999999.875} {
		out, ok := AppendFastShortFloat(fbuf[:0], v)
		if !ok {
			t.Fatalf("AppendFastShortFloat(%v) returned false", v)
		}
		if v == 0 {
			v = 0
		}
		want := strconv.FormatFloat(v, 'g', -1, 64)
		if string(out) != want {
			t.Fatalf("AppendFastShortFloat(%v) = %q, want %q", v, out, want)
		}
	}
	if _, ok := AppendFastShortFloat(fbuf[:0], 1e6); ok {
		t.Fatal("expected false for >= 1e6")
	}

	const rows = 200
	ints := make([]int64, rows)
	floats := make([]float64, rows)
	bools := make([]bool, rows)
	var strData []byte
	strOffs := make([]uint32, rows+1)
	nulls := make([]uint64, (rows+63)/64)
	for i := range rows {
		ints[i] = int64(i * 10)
		floats[i] = float64(i) * 0.25
		bools[i] = i%2 == 0
		s := fmt.Sprintf("user-region-us-east-1-node-%04d", i)
		strData = append(strData, s...)
		strOffs[i+1] = uint32(len(strData))
		if i%17 == 0 {
			nulls[i>>6] |= uint64(1) << uint(i&63)
		}
	}
	cols := []TypedIngestColumn{
		{Kind: TypedIngestInt64, Ints: ints},
		{Kind: TypedIngestFloat64, Floats: floats},
		{Kind: TypedIngestBool, Bools: bools, Nulls: nulls, NullCount: 12},
		{Kind: TypedIngestBytes, Data: strData, Offsets: strOffs},
	}

	var enc TypedIngestEncoder
	if err := enc.Reset([]string{`"id":`, `"score":`, `"active":`, `"tag":`}); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	keyAt := func(dst []byte, i int) []byte {
		return AppendOrderedInt64Key(dst, int64(i))
	}
	count, payload, extent, err := enc.FitLeaf(keyAt, cols, 0, rows, rows)
	if err != nil {
		t.Fatalf("FitLeaf: %v", err)
	}
	if count != rows {
		t.Fatalf("FitLeaf count = %d, want %d", count, rows)
	}
	if string(payload[:4]) != StripeMagic {
		t.Fatalf("bad magic %q", payload[:4])
	}
	if extent <= 0 || extent > DefaultMaxExtentBytes {
		t.Fatalf("bad extent %d", extent)
	}

	// Custom FloatFormatter hook
	customCalled := false
	enc.SetFloatFormatter(func(dst []byte, v float64) []byte {
		customCalled = true
		return strconv.AppendFloat(dst, v, 'g', -1, 64)
	})
	floats[0] = 3.141592653589793
	if _, _, _, err := enc.FitLeaf(keyAt, cols, 0, rows, rows); err != nil {
		t.Fatalf("FitLeaf custom float formatter: %v", err)
	}
	if !customCalled {
		t.Fatal("expected custom FloatFormatter to be called")
	}

	// NaN must be rejected
	floats[1] = math.NaN()
	if _, _, _, err := enc.FitLeaf(keyAt, cols, 0, rows, rows); err == nil {
		t.Fatal("expected error for NaN float")
	}
}

func TestPointLookupFrontAndAlphabet(t *testing.T) {
	const n = 300
	keys := make([][]byte, n)
	for i := range n {
		keys[i] = []byte(fmt.Sprintf("tenant/acme/item/%06d", i*2))
	}
	var sc compactstream.Scratch
	raw, err := sc.EncodeFront(0, keys).AppendBinary(nil)
	if err != nil {
		t.Fatalf("AppendBinary front: %v", err)
	}
	view, err := compactstream.Open(raw)
	if err != nil {
		t.Fatalf("Open front: %v", err)
	}
	ki := KeyIndex{Key: view, Rows: n}
	var lsc PointLookupScratch
	for i, k := range keys {
		rank, found := ki.FindKeyPointScratch(k, &lsc)
		if !found || rank != i {
			t.Fatalf("front lookup %q = (%d,%v), want (%d,true)", k, rank, found, i)
		}
		if sr, sf := ki.SeekKey(k); !sf || sr != i {
			t.Fatalf("front seek %q = (%d,%v), want (%d,true)", k, sr, sf, i)
		}
	}
	// Misses between keys and out-of-bounds
	miss := []byte("tenant/acme/item/000003")
	if rank, found := ki.SeekKey(miss); found || rank != 2 {
		t.Fatalf("SeekKey(%q) = (%d,%v), want (2,false)", miss, rank, found)
	}
	if rank, found := ki.FindKeyPointScratch([]byte("tenant/acme/item/000003"), &lsc); found || rank != 2 {
		t.Fatalf("FindKeyPointScratch(miss) = (%d,%v), want (2,false)", rank, found)
	}
	if rank, found := ki.FindKeyPointScratch([]byte("zzzz"), &lsc); found || rank != n {
		t.Fatalf("FindKeyPointScratch(after-end) = (%d,%v), want (%d,false)", rank, found, n)
	}

	// Alphabet keys
	alphaRaw, err := sc.EncodeKeysInto(keys).AppendBinary(nil)
	if err != nil {
		t.Fatalf("AppendBinary keys: %v", err)
	}
	alphaView, err := compactstream.Open(alphaRaw)
	if err != nil {
		t.Fatalf("Open keys: %v", err)
	}
	kiAlpha := KeyIndex{Key: alphaView, Rows: n}
	lsc.Reset()
	for i, k := range keys {
		rank, found := kiAlpha.FindKeyPointScratch(k, &lsc)
		if !found || rank != i {
			t.Fatalf("alpha lookup %q = (%d,%v), want (%d,true)", k, rank, found, i)
		}
	}
	if _, found := kiAlpha.FindKeyPointScratch(miss, &lsc); found {
		t.Fatalf("expected miss for %q", miss)
	}
}

func TestMaskTemplateParserAndSubfieldResolver(t *testing.T) {
	// Template representing: {"a":<h0>,"meta":{"env":"prod","tier":<h1},"z":99}
	s0 := `{"a":`
	s1 := `,"meta":{"env":"prod","tier":`
	s2 := `},"z":99}`
	static := []byte(s0 + s1 + s2)
	ends := make([]byte, 3*4)
	binary.LittleEndian.PutUint32(ends[0:], uint32(len(s0)))
	binary.LittleEndian.PutUint32(ends[4:], uint32(len(s0)+len(s1)))
	binary.LittleEndian.PutUint32(ends[8:], uint32(len(static)))
	tpl := TemplateView{Holes: 2, Ends: ends, Static: static}

	var cache [2]MaskShapeTemplate
	next := 0
	idx := LookupMaskTemplateCache(cache[:], &next, &tpl)
	if idx != 0 || !cache[idx].Valid || cache[idx].MemberCount != 3 {
		t.Fatalf("LookupMaskTemplateCache failed: idx=%d valid=%v members=%d", idx, cache[idx].Valid, cache[idx].MemberCount)
	}
	// Cache hit
	if idx2 := LookupMaskTemplateCache(cache[:], &next, &tpl); idx2 != idx {
		t.Fatalf("expected cache hit idx=%d, got %d", idx, idx2)
	}

	meta := &cache[idx].Members[1]
	if k, cv, _ := ResolveTemplateSubfield(static, ends, meta, "env"); k != MaskSubConst || string(cv.Text) != "prod" {
		t.Fatalf("ResolveTemplateSubfield(env) = (%d,%+v)", k, cv)
	}
	if k, _, h := ResolveTemplateSubfield(static, ends, meta, "tier"); k != MaskSubDirectHole || h != 1 {
		t.Fatalf("ResolveTemplateSubfield(tier) = (%d,h=%d)", k, h)
	}
	if k, _, _ := ResolveTemplateSubfield(static, ends, meta, "missing"); k != MaskSubMissing {
		t.Fatalf("ResolveTemplateSubfield(missing) = %d, want MaskSubMissing", k)
	}

	// Duplicate keys rejected
	dupStatic := []byte(`{"a":1,"a":2}`)
	dupEnds := make([]byte, 4)
	binary.LittleEndian.PutUint32(dupEnds, uint32(len(dupStatic)))
	var dup MaskShapeTemplate
	if dup.Parse(&TemplateView{Holes: 0, Ends: dupEnds, Static: dupStatic}) {
		t.Fatal("expected Parse to reject duplicate top-level keys")
	}
}

func TestVCC1HoleHelpers(t *testing.T) {
	var sc compactstream.Scratch
	var vcc compactstream.VCCShapeScratch
	col0Vals := make([]int64, 64)
	col1Vals := make([]int64, 64)
	for i := range 64 {
		col0Vals[i] = int64(1000 + i*10)
		col1Vals[i] = col0Vals[i] + 5 // exact constant offset -> CrossDelta
	}
	e0 := sc.EncodeFOR(0, col0Vals)
	vcc.Reset()
	_, _ = vcc.MaybeEncodeShapeVCC1(0, e0)
	e1Raw := sc.EncodeFOR(1, col1Vals)
	e1, used := vcc.MaybeEncodeShapeVCC1(1, e1Raw)
	if !used || e1.Kind() != compactstream.KindCrossDelta {
		t.Fatalf("expected CrossDelta stream, used=%v kind=%d", used, e1.Kind())
	}

	b0, err := e0.AppendBinary(nil)
	if err != nil {
		t.Fatalf("AppendBinary e0: %v", err)
	}
	b1, err := e1.AppendBinary(nil)
	if err != nil {
		t.Fatalf("AppendBinary e1: %v", err)
	}
	v0, err := compactstream.Open(b0)
	if err != nil {
		t.Fatalf("Open b0: %v", err)
	}
	v1, err := compactstream.Open(b1)
	if err != nil {
		t.Fatalf("Open b1: %v", err)
	}

	tplBytes, _, err := BuildTypedTemplate([]string{`"a":`, `"b":`})
	if err != nil {
		t.Fatalf("BuildTypedTemplate: %v", err)
	}
	entry := ShapeView{
		Rows: 64,
		Template: TemplateView{
			Raw:    tplBytes,
			Holes:  2,
			Ends:   tplBytes[8 : 8+3*4],
			Static: tplBytes[8+3*4:],
		},
		StreamRaw: append(append([]byte{}, b0...), b1...),
	}
	row, ok := AppendValueOrdinalVCC1(nil, entry, 7, 7)
	want := fmt.Sprintf(`{"a":%d,"b":%d}`, col0Vals[7], col1Vals[7])
	if !ok || string(row) != want {
		t.Fatalf("AppendValueOrdinalVCC1 = (%q,%v), want %q", row, ok, want)
	}

	var refs [compactstream.VCCMaxRefHoles]compactstream.View
	refs[0] = v0
	var vbuf []byte
	pv, ok := DecodeVCC1PointCell(v1, 1, 12, 12, &refs, &vbuf, true)
	if !ok || pv.Kind != PointInt64 || pv.IntVal != col1Vals[12] {
		t.Fatalf("DecodeVCC1PointCell = (%+v,%v), want %d", pv, ok, col1Vals[12])
	}
	var refInt [compactstream.VCCMaxRefHoles]int64
	var refDict [compactstream.VCCMaxRefHoles]uint32
	var refIntMask, refDictMask uint16
	if l0, ok := VCC1HoleLength(v0, 0, 12, 12, &refInt, &refDict, &refIntMask, &refDictMask); !ok || l0 != len(strconv.FormatInt(col0Vals[12], 10)) {
		t.Fatalf("VCC1HoleLength(v0) = (%d,%v)", l0, ok)
	}
	if l1, ok := VCC1HoleLength(v1, 1, 12, 12, &refInt, &refDict, &refIntMask, &refDictMask); !ok || l1 != len(strconv.FormatInt(col1Vals[12], 10)) {
		t.Fatalf("VCC1HoleLength(v1) = (%d,%v)", l1, ok)
	}
	out, ok := AppendStreamHoleWithOldRefs(nil, v1, 1, 12, &refs)
	if !ok || string(out) != strconv.FormatInt(col1Vals[12], 10) {
		t.Fatalf("AppendStreamHoleWithOldRefs = (%q,%v)", out, ok)
	}
}
