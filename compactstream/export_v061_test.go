package compactstream_test

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/thesyncim/vibecodec/compactstream"
)

type testRankLayout struct {
	shapes [][]int // shape -> physical ranks
	rowShp []int   // rank -> shape
}

func (l testRankLayout) Rows() int          { return len(l.rowShp) }
func (l testRankLayout) ShapeCount() int    { return len(l.shapes) }
func (l testRankLayout) RowShape(r int) int { return l.rowShp[r] }
func (l testRankLayout) ShapeRows(shape int) (int, bool) {
	if shape < 0 || shape >= len(l.shapes) {
		return 0, false
	}
	return len(l.shapes[shape]), true
}
func (l testRankLayout) ShapeOrdinal(end, shape int) int {
	n := 0
	for r := 0; r < end && r < len(l.rowShp); r++ {
		if l.rowShp[r] == shape {
			n++
		}
	}
	return n
}

func TestExportV061ViewAndEncodingConstructors(t *testing.T) {
	values := [][]byte{[]byte("100"), []byte("101"), []byte("102"), []byte("103")}
	var sc compactstream.Scratch
	enc := sc.EncodeFOR(0, []int64{100, 101, 102, 103})
	raw, err := enc.AppendBinary(nil)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := compactstream.Open(raw)
	if err != nil {
		t.Fatal(err)
	}

	rebuilt := compactstream.NewView(
		opened.Kind(), opened.Width(), opened.Count(), opened.DictCount(),
		opened.DictDir(), opened.DictData(), opened.Data(), opened.Encoded(), opened.Dict(),
	)
	if err := rebuilt.Validate(); err != nil {
		t.Fatalf("NewView Validate: %v", err)
	}
	for i, want := range values {
		got, ok := rebuilt.AppendValue(nil, i)
		if !ok || !bytes.Equal(got, want) {
			t.Fatalf("NewView row %d = (%q, %v), want %q", i, got, ok, want)
		}
	}

	// Encoding constructor & accessors.
	cloned := compactstream.NewEncoding(enc.Kind(), enc.Width(), enc.Count(), enc.Data(), enc.Dict())
	if cloned.Kind() != enc.Kind() || cloned.Width() != enc.Width() || cloned.Count() != enc.Count() ||
		!bytes.Equal(cloned.Data(), enc.Data()) || cloned.Stored() != nil {
		t.Fatalf("NewEncoding mismatch")
	}
	aliased := rebuilt.Encoding()
	if aliased.Stored() == nil || aliased.EncodedBytes() != len(raw) {
		t.Fatalf("View.Encoding mismatch: stored=%v bytes=%d want %d", aliased.Stored(), aliased.EncodedBytes(), len(raw))
	}
}

func TestExportV061ScratchAndSeqState(t *testing.T) {
	var sc compactstream.Scratch

	// Dictionary measure/limit/finish + CountDictionaryEqual + DecodeStreamDictIDsInto.
	dictVals := [][]byte{[]byte(`"alpha"`), []byte(`"beta"`), []byte(`"alpha"`), []byte(`"gamma"`)}
	if sz := sc.MeasureDictionary(dictVals); sz <= compactstream.HeaderBytes {
		t.Fatalf("MeasureDictionary = %d", sz)
	}
	dictEnc := sc.FinishDictionary(dictVals)
	ids := make([]uint32, len(dictVals))
	if !compactstream.DecodeStreamDictIDsInto(ids, dictEnc) {
		t.Fatal("DecodeStreamDictIDsInto failed")
	}
	dictWire, err := dictEnc.AppendBinary(nil)
	if err != nil {
		t.Fatal(err)
	}
	dictView, err := compactstream.Open(dictWire)
	if err != nil {
		t.Fatal(err)
	}
	if n, ok := dictView.CountDictionaryEqual([]byte(`"alpha"`)); !ok || n != 2 {
		t.Fatalf("CountDictionaryEqual = (%d, %v), want (2, true)", n, ok)
	}
	if sz := sc.MeasureDictionaryWithLimit(makeHighCardStrings(40), 10); sz <= 10 {
		t.Fatalf("MeasureDictionaryWithLimit expected abort > 10, got %d", sz)
	}

	// SeqState AppendDictionary, Next/SetNext, PreviousLen, SkipAlphabet, CanonicalDecimalPairs.
	if len(compactstream.CanonicalDecimalPairs) != 200 || compactstream.CanonicalDecimalPairs[84:86] != "42" {
		t.Fatalf("CanonicalDecimalPairs mismatch")
	}
	var seq compactstream.SeqState
	seq.SetNext(7)
	if seq.Next() != 7 || seq.PreviousLen() != 0 {
		t.Fatalf("SeqState Next/PreviousLen mismatch: next=%d prevLen=%d", seq.Next(), seq.PreviousLen())
	}
	dictBounds := make([]uint16, dictView.DictCount()+1)
	copy(dictBounds[1:], make([]uint16, dictView.DictCount()))
	for i := range dictView.DictCount() {
		entry, ok := dictView.DictionaryEntry(i)
		if !ok {
			t.Fatalf("DictionaryEntry(%d) failed", i)
		}
		dictBounds[i+1] = dictBounds[i] + uint16(len(entry))
	}
	seq = compactstream.SeqState{}
	seq.Seek(&dictView, 0)
	for i, want := range dictVals {
		got, ok := seq.AppendDictionary(nil, &dictView, i, dictBounds)
		if !ok || !bytes.Equal(got, want) {
			t.Fatalf("AppendDictionary(%d) = (%q,%v), want %q", i, got, ok, want)
		}
	}
	seqAlphaVals := [][]byte{[]byte("item-0001"), []byte("item-0002"), []byte("item-0003"), []byte("item-0004")}
	seqAlphaWire, err := sc.EncodeKeysInto(seqAlphaVals).AppendBinary(nil)
	if err != nil {
		t.Fatal(err)
	}
	seqAlphaView, err := compactstream.Open(seqAlphaWire)
	if err != nil {
		t.Fatal(err)
	}
	if seqAlphaView.Kind() == compactstream.KindAlphabet {
		seq = compactstream.SeqState{}
		seq.Seek(&seqAlphaView, 0)
		if !seq.SkipAlphabet(&seqAlphaView, 0) {
			t.Fatal("SkipAlphabet(0) failed")
		}
		got, ok := seq.AppendValue(nil, &seqAlphaView, 1)
		if !ok || !bytes.Equal(got, seqAlphaVals[1]) {
			t.Fatalf("after SkipAlphabet got (%q,%v), want %q", got, ok, seqAlphaVals[1])
		}
	}

	// Front + SeqState.Seek + AppendFrontKey.
	frontVals := [][]byte{
		[]byte(`"prefix_0001"`), []byte(`"prefix_0002"`), []byte(`"prefix_0003"`), []byte(`"prefix_0004"`),
	}
	frontEnc := sc.EncodeFront(1, frontVals)
	frontWire, _ := frontEnc.AppendBinary(nil)
	frontView, err := compactstream.Open(frontWire)
	if err != nil {
		t.Fatal(err)
	}
	var st compactstream.SeqState
	st.Seek(&frontView, 0)
	var prev, buf []byte
	for i, want := range frontVals {
		var ok bool
		buf, ok = st.AppendFrontKey(buf[:0], &frontView, i, prev)
		if !ok || !bytes.Equal(buf, want) {
			t.Fatalf("AppendFrontKey row %d = (%q, %v), want %q", i, buf, ok, want)
		}
		prev = append(prev[:0], buf...)
	}

	// Alphabet + AlphabetParts + AlphabetBlock + SeqState.AppendAlphabet + ScanAlphabetSIMD + SpreadAlphabet5.
	alphaVals := make([][]byte, 24)
	const alphaChars = "ACGT"
	for i := range alphaVals {
		b := make([]byte, 18)
		b[0], b[len(b)-1] = '"', '"'
		for j := 1; j < len(b)-1; j++ {
			b[j] = alphaChars[(i*7+j*3)%len(alphaChars)]
		}
		alphaVals[i] = b
	}
	alphaEnc, ok := sc.EncodeAlphabet(2, alphaVals, 1<<20)
	if !ok {
		t.Fatal("EncodeAlphabet failed")
	}
	alphaWire, _ := alphaEnc.AppendBinary(nil)
	alphaView, err := compactstream.Open(alphaWire)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := alphaView.AlphabetParts(); !ok {
		t.Fatal("AlphabetParts returned !ok")
	}
	if _, _, _, rows, _ := alphaView.AlphabetBlock(0); rows != len(alphaVals) {
		t.Fatalf("AlphabetBlock rows = %d, want %d", rows, len(alphaVals))
	}
	var ast compactstream.SeqState
	ast.Seek(&alphaView, 0)
	for i, want := range alphaVals {
		got, ok := ast.AppendAlphabet(nil, &alphaView, i)
		if !ok || !bytes.Equal(got, want) {
			t.Fatalf("AppendAlphabet row %d = (%q, %v), want %q", i, got, ok, want)
		}
	}
	if n, ok := compactstream.ScanAlphabetSIMD(make([]byte, 32), make([]byte, 32), 0, 5, 32, 'a'); !ok || n < 0 {
		t.Fatalf("ScanAlphabetSIMD = (%d, %v)", n, ok)
	}
	if got := compactstream.SpreadAlphabet5(0x01 | (0x02 << 5) | (0x1f << 35)); got&0xff != 1 || (got>>8)&0xff != 2 || (got>>56)&0xff != 0x1f {
		t.Fatalf("SpreadAlphabet5 unexpected result: %#x", got)
	}

	// Delta / DeltaPack / FOR / Date + DecodeStreamIntValuesInto.
	ints := []int64{10, 12, 15, 19, 24, 30}
	for name, e := range map[string]compactstream.Encoding{
		"for":       sc.EncodeFOR(3, ints),
		"delta":     sc.EncodeDelta(4, ints),
		"deltapack": sc.EncodeDeltaPack(5, ints),
	} {
		out := make([]int64, len(ints))
		if !compactstream.DecodeStreamIntValuesInto(out, e) {
			t.Fatalf("DecodeStreamIntValuesInto(%s) failed", name)
		}
		for i, want := range ints {
			if out[i] != want {
				t.Fatalf("%s[%d] = %d, want %d", name, i, out[i], want)
			}
		}
	}
	dateEnc := sc.EncodeDate(6, []int32{19000, 19001, 19005})
	dateWire, _ := dateEnc.AppendBinary(nil)
	dateView, err := compactstream.Open(dateWire)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := dateView.AppendValue(nil, 0); !ok || !bytes.Equal(got, compactstream.AppendCompactDateArithmetic(nil, 19000)) {
		t.Fatalf("Date mismatch: %q vs %q", got, compactstream.AppendCompactDateArithmetic(nil, 19000))
	}

	// PrefixIntShape + AppendPrefixInteger + FindPrefixInteger + AppendArithmeticPrefixKey + PrefixIntOrder.
	pfxVals := [][]byte{[]byte(`"k-010"`), []byte(`"k-011"`), []byte(`"k-012"`), []byte(`"k-013"`)}
	pfxEnc, ok := sc.EncodePrefixIntShape(7, pfxVals, nil, 0)
	if !ok {
		t.Fatal("EncodePrefixIntShape failed")
	}
	pfxWire, _ := pfxEnc.AppendBinary(nil)
	pfxView, err := compactstream.Open(pfxWire)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := pfxView.AppendPrefixInteger(nil, 12); !ok || string(got) != `"k-012"` {
		t.Fatalf("AppendPrefixInteger = (%q, %v)", got, ok)
	}
	if row, ok := pfxView.FindPrefixInteger([]byte(`"k-012"`)); !ok || row != 2 {
		t.Fatalf("FindPrefixInteger = (%d, %v), want (2, true)", row, ok)
	}
	var pst compactstream.SeqState
	pst.Seek(&pfxView, 0)
	if got, ok := pst.AppendArithmeticPrefixKey(nil, &pfxView, 0); !ok || string(got) != `"k-010"` {
		t.Fatalf("AppendArithmeticPrefixKey = (%q, %v)", got, ok)
	}
	order := compactstream.NewPrefixIntOrder(13, 2, true, true)
	if order.Compare(1) != -1 || order.Compare(12) != -1 || order.Compare(13) != 0 || order.Compare(2) != 1 || order.Compare(20) != 1 {
		t.Fatalf("PrefixIntOrder.Compare failed")
	}

	// EncodeShapeWithRankContext + RankContext + RankAffineShapeSpelling + AppendRankAffine.
	layout := testRankLayout{
		shapes: [][]int{{0, 2, 4}, {1, 3}},
		rowShp: []int{0, 1, 0, 1, 0},
	}
	rc := compactstream.NewRankContext(0, 3, make([]uint16, 3))
	rc.Resolve(layout)
	if len(rc.Ranks()) != 3 {
		t.Fatalf("RankContext.Ranks len = %d, want 3", len(rc.Ranks()))
	}
	shapeVals := [][]byte{[]byte(`"r0"`), []byte(`"r2"`), []byte(`"r4"`)}
	raEnc := sc.EncodeShapeWithRankContext(shapeVals, rc.Ranks(), layout.Rows(), &rc, layout)
	raWire, _ := raEnc.AppendBinary(nil)
	raView, err := compactstream.Open(raWire)
	if err != nil {
		t.Fatal(err)
	}
	if raView.Kind() == compactstream.KindRankAffine {
		var rst compactstream.SeqState
		if got, ok := rst.AppendRankAffine(nil, &raView, 2); !ok || string(got) != `"r2"` {
			t.Fatalf("AppendRankAffine = (%q, %v)", got, ok)
		}
		if cnt := compactstream.RankAffineShapeSpelling(layout, raView, 0, []byte(`"r2"`)); cnt != 1 {
			t.Fatalf("RankAffineShapeSpelling = %d, want 1", cnt)
		}
		if r, ok := raView.RankAffineFindSpelling([]byte(`"r2"`)); !ok || r != 2 {
			t.Fatalf("RankAffineFindSpelling = (%d,%v), want (2,true)", r, ok)
		}
	}

	// TryEncodeStructural on repeated UUID-like strings.
	uuids := make([][]byte, 32)
	for i := range uuids {
		uuids[i] = []byte(`"550e8400-e29b-41d4-a716-446655440000"`)
	}
	if stEnc, ok := sc.TryEncodeStructural(uuids, 1024); ok && stEnc.Kind() != compactstream.KindStructural {
		t.Fatalf("TryEncodeStructural returned kind %d", stEnc.Kind())
	}
}

func TestRankAffineNoEscapeHelpers(t *testing.T) {
	// Ascending bare numeric rank-affine stream: 100, 110, 120, 130, 140, 150.
	var data [18]byte
	data[0] = 2 // bare canonical integer
	data[1] = 0
	binary.LittleEndian.PutUint64(data[2:], 100)
	binary.LittleEndian.PutUint64(data[10:], 10)
	raView := compactstream.NewView(
		compactstream.KindRankAffine, 0, 6, 2,
		[]byte{0, 0, 0, 0}, nil, data[:], 0, nil,
	)

	first, step, ok := raView.RankAffineParams()
	if !ok || first != 100 || step != 10 {
		t.Fatalf("RankAffineParams = (%d,%d,%v), want (100,10,true)", first, step, ok)
	}
	if r, found := raView.RankAffineFindInteger(130); !found || r != 3 {
		t.Fatalf("RankAffineFindInteger(130) = (%d,%v), want (3,true)", r, found)
	}
	if _, found := raView.RankAffineFindInteger(125); found {
		t.Fatalf("RankAffineFindInteger(125) unexpectedly found")
	}

	cases := []struct {
		needle int64
		op     compactstream.UnifiedIntegerOrder
		wantLo int
		wantHi int
	}{
		{100, compactstream.UnifiedIntegerLess, 0, 0},
		{120, compactstream.UnifiedIntegerLess, 0, 2},
		{120, compactstream.UnifiedIntegerLessEqual, 0, 3},
		{120, compactstream.UnifiedIntegerGreater, 3, 6},
		{120, compactstream.UnifiedIntegerGreaterEqual, 2, 6},
		{200, compactstream.UnifiedIntegerLess, 0, 6},
		{50, compactstream.UnifiedIntegerGreaterEqual, 0, 6},
	}
	for _, tc := range cases {
		lo, hi, ok := raView.RankAffineOrderedRange(6, tc.needle, tc.op)
		if !ok || lo != tc.wantLo || hi != tc.wantHi {
			t.Fatalf("OrderedRange(%d,%v) = (%d,%d,%v), want (%d,%d,true)",
				tc.needle, tc.op, lo, hi, ok, tc.wantLo, tc.wantHi)
		}
	}

	// Descending bare numeric rank-affine stream: 150, 140, 130, 120, 110, 100.
	descData := data
	binary.LittleEndian.PutUint64(descData[2:], 150)
	binary.LittleEndian.PutUint64(descData[10:], ^uint64(9)) // -10
	descView := compactstream.NewView(
		compactstream.KindRankAffine, 0, 6, 2,
		[]byte{0, 0, 0, 0}, nil, descData[:], 0, nil,
	)
	if lo, hi, ok := descView.RankAffineOrderedRange(6, 130, compactstream.UnifiedIntegerGreaterEqual); !ok || lo != 0 || hi != 3 {
		t.Fatalf("desc OrderedRange(>=130) = (%d,%d,%v), want (0,3,true)", lo, hi, ok)
	}
	if lo, hi, ok := descView.RankAffineOrderedRange(6, 130, compactstream.UnifiedIntegerLess); !ok || lo != 3 || hi != 6 {
		t.Fatalf("desc OrderedRange(<130) = (%d,%d,%v), want (3,6,true)", lo, hi, ok)
	}

	if allocs := testing.AllocsPerRun(50, func() {
		lo, hi, ok := raView.RankAffineOrderedRange(6, 120, compactstream.UnifiedIntegerGreaterEqual)
		if !ok || lo != 2 || hi != 6 {
			t.Fatal("unexpected range")
		}
		if r, found := raView.RankAffineFindInteger(130); !found || r != 3 {
			t.Fatal("unexpected rank")
		}
		if _, _, ok := raView.RankAffineParams(); !ok {
			t.Fatal("unexpected params")
		}
	}); allocs != 0 {
		t.Fatalf("RankAffine no-escape warm allocs = %v, want 0", allocs)
	}
}

func TestExportV061PrimitivesVCC1AndCanonical(t *testing.T) {
	if got := compactstream.CompactCommonPrefix([]byte("abcdef"), []byte("abcxyz")); got != 3 {
		t.Fatalf("CompactCommonPrefix = %d, want 3", got)
	}
	if got := compactstream.CompactDecimalDigits(12345); got != 5 {
		t.Fatalf("CompactDecimalDigits = %d, want 5", got)
	}
	if got := compactstream.CompactUvarintLen(300); got != 2 {
		t.Fatalf("CompactUvarintLen = %d, want 2", got)
	}
	var ubuf [10]byte
	if n := compactstream.PutCompactUvarint(ubuf[:], 300); n != 2 {
		t.Fatalf("PutCompactUvarint = %d, want 2", n)
	}
	var bitsBuf [8]byte
	compactstream.CompactPutBits(bitsBuf[:], 0, 7, 5)
	compactstream.CompactPutBits(bitsBuf[:], 7, 7, 9)
	if mn, mx, found, ok := compactstream.CountCompactPackedExtrema(bitsBuf[:2], 2, 7); !ok || !found || mn != 5 || mx != 9 {
		t.Fatalf("CountCompactPackedExtrema = (%d, %d, %v, %v)", mn, mx, found, ok)
	}
	var deltaBuf [4]byte
	compactstream.CompactPutBits(deltaBuf[:], 0, 4, 2) // zigzag(1) = 2
	compactstream.CompactPutBits(deltaBuf[:], 4, 4, 4) // zigzag(2) = 4
	if got := compactstream.DecodePackedDeltaSteps(10, deltaBuf[:], 4, 2); got != 13 {
		t.Fatalf("DecodePackedDeltaSteps = %d, want 13", got)
	}

	if !compactstream.ValidUnifiedIntegerOrder(compactstream.UnifiedIntegerLess) ||
		compactstream.ValidUnifiedIntegerOrder(compactstream.UnifiedIntegerOrder(99)) {
		t.Fatal("ValidUnifiedIntegerOrder mismatch")
	}

	if got := string(compactstream.AppendCanonicalUint6(nil, 42)); got != "42" {
		t.Fatalf("AppendCanonicalUint6 = %q, want 42", got)
	}
	if got := string(compactstream.AppendFixedUint8(nil, 1234)); got != "00001234" {
		t.Fatalf("AppendFixedUint8 = %q, want 00001234", got)
	}
	if v, ok := compactstream.ExactDecimalInt64Value([]byte("42.00")); !ok || v != 42 {
		t.Fatalf("ExactDecimalInt64Value = (%d, %v), want (42, true)", v, ok)
	}
	if _, ok := compactstream.ExactDecimalInt64Value([]byte("42.5")); ok {
		t.Fatal("ExactDecimalInt64Value unexpectedly accepted 42.5")
	}

	// VCC1 syntax validators reject zero/empty views fail-closed.
	var empty compactstream.View
	if empty.ValidateCrossDeltaSyntax() || empty.ValidateCrossFDSyntax() {
		t.Fatal("empty view unexpectedly passed VCC1 syntax validation")
	}
}

func makeHighCardStrings(n int) [][]byte {
	out := make([][]byte, n)
	for i := range out {
		out[i] = []byte{byte('a' + i%26), byte('A' + (i/26)%26), byte('0' + i%10)}
	}
	return out
}

func FuzzOpenAndDecode(f *testing.F) {
	var sc compactstream.Scratch
	if wire, err := sc.EncodeFOR(0, []int64{1, 2, 3, 4}).AppendBinary(nil); err == nil {
		f.Add(wire)
	}
	f.Add([]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0})
	f.Fuzz(func(t *testing.T, data []byte) {
		v, err := compactstream.Open(data)
		if err != nil {
			return
		}
		if v.Count() > 0 {
			_, _ = v.AppendValue(nil, 0)
		}
	})
}
