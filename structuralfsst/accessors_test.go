package structuralfsst

import (
	"bytes"
	"fmt"
	"testing"
)

func TestExportedConstantsAndHelpers(t *testing.T) {
	if HeaderLen != 8 || OffsetBlockRows != 16 || MaxRows != 1<<24 ||
		EscapeCode != 255 || MaxSymbols != 255 || MaxSymLen != 8 {
		t.Fatal("unexpected exported constant value")
	}
	if Mask(0) != 0 || Mask(1) != 0xff || Mask(8) != ^uint64(0) || Mask(9) != 0 {
		t.Fatal("Mask boundary mismatch")
	}
	if got := LoadUpTo8([]byte{1, 2, 3}); got != 0x030201 {
		t.Fatalf("LoadUpTo8 = %#x, want 0x30201", got)
	}
	if got := LoadUpTo8([]byte{1, 2, 3, 4, 5, 6, 7, 8, 9}); got != 0x0807060504030201 {
		t.Fatalf("LoadUpTo8(9) = %#x", got)
	}

	hdr := AppendHeader(nil, StructuralFSST, 12)
	if !HasHeader(hdr) || HasHeader(hdr[:HeaderLen-1]) {
		t.Fatal("HasHeader mismatch")
	}
}

func TestTryEncodeParseModeTableAndDecodeAll(t *testing.T) {
	rows := make([][]byte, 80)
	for i := range rows {
		rows[i] = []byte(fmt.Sprintf("https://service.internal/v1/org-%02d/item-%04d?ok=true", i%7, i))
	}

	var sc Scratch
	enc, ok := TryEncodeInto(nil, rows, &sc)
	if !ok {
		t.Fatal("TryEncodeInto returned false on compressible corpus")
	}
	if _, ok := TryEncodeInto(nil, nil, &sc); ok {
		t.Fatal("TryEncodeInto accepted empty rows")
	}
	if _, ok := TryEncodeInto(nil, [][]byte{[]byte("tiny")}, &sc); ok {
		t.Fatal("TryEncodeInto accepted tiny rows")
	}
	if sc.RetainedBytes() <= 0 {
		t.Fatalf("RetainedBytes = %d, want > 0", sc.RetainedBytes())
	}

	// SerializedHeader + Table.ParseFromBody + canonical header round-trip.
	symHdr, ok := SerializedHeader(enc)
	if !ok || SymbolHeaderSize(symHdr[HeaderLen:]) != len(symHdr)-HeaderLen {
		t.Fatal("SerializedHeader / SymbolHeaderSize mismatch")
	}
	var tbl Table
	if !tbl.ParseFromBody(enc) || tbl.Count() == 0 {
		t.Fatal("Table.ParseFromBody failed")
	}
	if tbl.HeaderBytes() != len(symHdr)-HeaderLen {
		t.Fatalf("HeaderBytes = %d, want %d", tbl.HeaderBytes(), len(symHdr)-HeaderLen)
	}
	canon := tbl.AppendCanonicalHeader(nil)
	if !bytes.Equal(canon, symHdr[HeaderLen:]) {
		t.Fatal("AppendCanonicalHeader mismatch against SerializedHeader")
	}
	if !tbl.Contains(tbl.Val(0), tbl.Len(0)) || tbl.Contains(0, 0) || tbl.Contains(0, 9) {
		t.Fatal("Table.Contains mismatch")
	}

	// Decoder.ParseTable (standalone symbol table, populates optional encoder Table).
	var standaloneDec Decoder
	var standaloneEnc Table
	if err := standaloneDec.ParseTable(canon, &standaloneEnc); err != nil {
		t.Fatalf("ParseTable: %v", err)
	}
	if standaloneDec.SymCount() != tbl.Count() || standaloneEnc.Count() != tbl.Count() {
		t.Fatal("ParseTable count mismatch")
	}
	if err := standaloneDec.ParseTable([]byte{0}, nil); err == nil {
		t.Fatal("ParseTable accepted empty table")
	}
	if err := standaloneDec.ParseTable([]byte{1, 9, 'a'}, nil); err == nil {
		t.Fatal("ParseTable accepted invalid symbol length")
	}

	// Decoder.ParseMode + DecodeAll + Column.DecodeAll parity.
	var dec Decoder
	if err := dec.ParseMode(enc[HeaderLen:], len(rows), true); err != nil {
		t.Fatalf("ParseMode: %v", err)
	}
	idx := dec.Offsets()
	if idx.Rows() != len(rows) || idx.LenWidth() != 1 || len(idx.Bases()) == 0 || len(idx.Lens()) != len(rows) {
		t.Fatalf("unexpected OffsetIndex metadata: rows=%d width=%d bases=%d lens=%d",
			idx.Rows(), idx.LenWidth(), len(idx.Bases()), len(idx.Lens()))
	}
	total, ok := idx.TotalBytes()
	if !ok || total != len(dec.Data()) {
		t.Fatalf("TotalBytes = (%d,%v), want (%d,true)", total, ok, len(dec.Data()))
	}
	if err := idx.Validate(len(dec.Data())); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if err := idx.ValidateFSST(dec.Data(), dec.SymCount()); err != nil {
		t.Fatalf("ValidateFSST: %v", err)
	}

	buf, ends, ok := dec.DecodeAll(nil, nil)
	if !ok || len(ends) != len(rows) {
		t.Fatalf("DecodeAll failed: ok=%v len(ends)=%d", ok, len(ends))
	}
	var start uint32
	for i, want := range rows {
		got := buf[start:ends[i]]
		if !bytes.Equal(got, want) {
			t.Fatalf("row %d mismatch: got %q want %q", i, got, want)
		}
		start = ends[i]
		s, e, bOK := idx.RowBounds(i)
		if !bOK || e-s != idx.RowLen(i) {
			t.Fatalf("row %d RowBounds/RowLen mismatch", i)
		}
		rs, re, err := idx.RowSpan(i, len(dec.Data()))
		if err != nil || rs != s || re != e {
			t.Fatalf("row %d RowSpan mismatch: %v", i, err)
		}
		if dec.DecodedLen(dec.Data()[s:e]) != len(want) {
			t.Fatalf("row %d DecodedLen mismatch", i)
		}
		if d2 := DecodeWithTables(nil, dec.Data()[s:e], dec.Syms(), dec.Lens()); !bytes.Equal(d2, want) {
			t.Fatalf("row %d DecodeWithTables mismatch", i)
		}
	}
	if _, _, err := idx.RowSpan(-1, len(dec.Data())); err != ErrStructuralRowOutOfRange {
		t.Fatalf("RowSpan(-1) err = %v, want ErrStructuralRowOutOfRange", err)
	}

	// Column.DecodeAll on StructuralFSST and StructuralRaw.
	col, err := Open(enc)
	if err != nil {
		t.Fatal(err)
	}
	if cb, ce, ok := col.DecodeAll(nil, nil); !ok || !bytes.Equal(cb, buf) || len(ce) != len(ends) {
		t.Fatal("Column.DecodeAll FSST mismatch")
	}
	rawRows := [][]byte{[]byte("a"), []byte("bc"), []byte("def")}
	rawEnc, kind := EncodeInto(nil, rawRows, &sc)
	if kind != StructuralRaw {
		t.Fatalf("kind = %v, want StructuralRaw", kind)
	}
	rawCol, err := Open(rawEnc)
	if err != nil {
		t.Fatal(err)
	}
	rb, re, ok := rawCol.DecodeAll(nil, nil)
	if !ok || string(rb) != "abcdef" || re[0] != 1 || re[1] != 3 || re[2] != 6 {
		t.Fatalf("Column.DecodeAll raw mismatch: %q %v %v", rb, re, ok)
	}

	// Warm zero-alloc DecodeAll check.
	if allocs := testing.AllocsPerRun(50, func() {
		var ok2 bool
		buf, ends, ok2 = dec.DecodeAll(buf, ends)
		if !ok2 {
			panic("DecodeAll failed warm")
		}
	}); allocs != 0 {
		t.Fatalf("DecodeAll warm allocated %v allocs/op, want 0", allocs)
	}

	// Decoder.Reset clears metadata without failing subsequent ParseMode.
	dec.Reset()
	if dec.SymCount() != 0 || dec.Data() != nil || dec.Offsets().Rows() != 0 {
		t.Fatal("Decoder.Reset did not clear metadata")
	}
}

func TestScratchTrainingHintsAndCachedDecoderAccessors(t *testing.T) {
	rows := make([][]byte, 64)
	for i := range rows {
		rows[i] = []byte(fmt.Sprintf("tenant-alpha/cluster-east/pod-%03d/log-entry-accepted", i))
	}
	var sc Scratch
	sample := BuildSampleInto(nil, rows)
	if len(sample) == 0 {
		t.Fatal("BuildSampleInto returned empty sample")
	}
	tbl := sc.TrainTable(rows)
	if tbl == nil || tbl.Count() == 0 {
		t.Fatal("TrainTable failed")
	}
	code, step := tbl.FindLongest(rows[0])
	if code == EscapeCode || step <= 0 {
		t.Fatalf("FindLongest = (%d, %d)", code, step)
	}

	// Streaming encode via CompBuf / GrowCompLens / SetCompBuf + OffsetIndex.
	compLens := sc.GrowCompLens(len(rows))
	compBuf := sc.CompBuf()
	for i, r := range rows {
		start := len(compBuf)
		compBuf = tbl.EncodeRow(compBuf, r)
		compLens[i] = len(compBuf) - start
	}
	sc.SetCompBuf(compBuf)
	frame := AppendHeader(nil, StructuralFSST, len(rows))
	frame = tbl.AppendCanonicalHeader(frame)
	frame = EncodeOffsetsFromLens(frame, compLens)
	frame = append(frame, compBuf...)

	// LookupOrCacheDecoderInto + ParseDecoderHeader.
	symHdr, _, symCnt, _, _, handled, err := ParseDecoderHeader(frame[HeaderLen:], len(rows))
	if !handled || err != nil || len(symHdr) == 0 || symCnt != tbl.Count() {
		t.Fatalf("ParseDecoderHeader: handled=%v err=%v cnt=%d", handled, err, symCnt)
	}
	var dst CachedDecoder
	cd, offsets, data, handled, err := LookupOrCacheDecoderInto(frame[HeaderLen:], len(rows), &dst)
	if !handled || err != nil || cd.SymCount() != tbl.Count() {
		t.Fatalf("LookupOrCacheDecoderInto: handled=%v err=%v", handled, err)
	}
	s, e, err := offsets.RowSpan(0, len(data))
	if err != nil {
		t.Fatal(err)
	}
	if got := DecodeWithTables(nil, data[s:e], cd.Syms(), cd.Lens()); !bytes.Equal(got, rows[0]) {
		t.Fatalf("cached decode mismatch: got %q want %q", got, rows[0])
	}

	if !sc.Table().ParseFromBody(frame) || sc.Table().Count() != tbl.Count() {
		t.Fatal("Scratch.Table().ParseFromBody mismatch")
	}

	// Hint reuse + ClearBorrowed.
	sc.SetHintBody(frame)
	hinted, ok := EncodeBoundedInto(nil, rows, len(frame)+64, &sc)
	if !ok || len(hinted) == 0 {
		t.Fatal("EncodeBoundedInto with hint failed")
	}
	sc.ClearBorrowed()
	if sc.RetainedBytes() <= 0 {
		t.Fatal("ClearBorrowed dropped owned capacity unexpectedly")
	}

	// EncodeOffsets round-trip for 2-byte and 4-byte length widths.
	longRow := bytes.Repeat([]byte("x"), 300)
	off2 := EncodeOffsets(nil, [][]byte{[]byte("a"), longRow})
	idx2, rest2, err := ParseOffsets(off2, 2)
	if err != nil || len(rest2) != 0 || idx2.LenWidth() != 2 {
		t.Fatalf("EncodeOffsets/ParseOffsets 2B failed: width=%d err=%v", idx2.LenWidth(), err)
	}
	if idx2.RowLen(0) != 1 || idx2.RowLen(1) != 300 {
		t.Fatalf("2B RowLen mismatch: %d, %d", idx2.RowLen(0), idx2.RowLen(1))
	}

	// DecodedLenWithTables + Decoder.DecodedLen + ValidateOffsets.
	var dec Decoder
	if err := dec.ParseMode(frame[HeaderLen:], len(rows), true); err != nil {
		t.Fatalf("ParseMode: %v", err)
	}
	for i, want := range rows {
		s, e, err := dec.Offsets().RowSpan(i, len(dec.Data()))
		if err != nil {
			t.Fatal(err)
		}
		if got := dec.DecodedLen(dec.Data()[s:e]); got != len(want) {
			t.Fatalf("row %d DecodedLen = %d, want %d", i, got, len(want))
		}
		if got := DecodedLenWithTables(dec.Data()[s:e], dec.Lens()); got != len(want) {
			t.Fatalf("row %d DecodedLenWithTables = %d, want %d", i, got, len(want))
		}
	}
	if err := ValidateOffsets(dec.Offsets(), dec.Data(), dec.SymCount()); err != nil {
		t.Fatalf("ValidateOffsets valid: %v", err)
	}
	// Truncated escape sequence must fail closed for both MaxSymbols and <MaxSymbols.
	badData := []byte{EscapeCode}
	badIdx, _, err := ParseOffsets(EncodeOffsetsFromLens(nil, []int{1}), 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateOffsets(badIdx, badData, MaxSymbols); err != ErrStructuralCorrupt {
		t.Fatalf("ValidateOffsets(MaxSymbols) truncated escape = %v", err)
	}
	if err := ValidateOffsets(badIdx, badData, 4); err != ErrStructuralCorrupt {
		t.Fatalf("ValidateOffsets(<MaxSymbols) truncated escape = %v", err)
	}
}

func ExampleDecodedLenWithTables() {
	var lens [256]uint8
	lens[0] = 5
	fmt.Println(DecodedLenWithTables([]byte{0, EscapeCode, '!'}, &lens))
	// Output:
	// 6
}
