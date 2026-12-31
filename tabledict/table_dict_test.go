package tabledict

import (
	"bytes"
	"fmt"
	"testing"
)

func TestTableDictRoundTripAndFilterParity(t *testing.T) {
	var b TableDictBuilder
	b.Reset(11)
	var sc TableDictScratch
	tpl1, err := b.AddTemplate([]byte(`{"id":null,"region":null,"url":null}`))
	if err != nil {
		t.Fatalf("AddTemplate: %v", err)
	}
	tpl2, err := b.AddTemplate([]byte(`{"id":null,"region":null,"url":null}`))
	if err != nil || tpl2 != tpl1 {
		t.Fatalf("expected deduped template id %d, got (%d,%v)", tpl1, tpl2, err)
	}
	rows := make([][]byte, 256)
	for i := range rows {
		rows[i] = []byte(fmt.Sprintf("https://cdn.example.com/assets/v2/bucket-%02d/file-%04d.json", i%4, i))
	}
	fsstID, err := b.TrainAndAddFSST(rows, &sc)
	if err != nil {
		t.Fatalf("TrainAndAddFSST: %v", err)
	}
	encoded := b.AppendEncoded(nil)
	d, err := DecodeTableDict(encoded, true)
	if err != nil {
		t.Fatalf("DecodeTableDict: %v", err)
	}
	if d.Generation() != 11 || d.TemplateCount() != 1 || d.FSSTCount() != 1 {
		t.Fatalf("unexpected metadata: gen=%d tpl=%d fsst=%d", d.Generation(), d.TemplateCount(), d.FSSTCount())
	}
	colBytes, err := d.EncodeFSSTColumnInto(nil, fsstID, rows, &sc)
	if err != nil {
		t.Fatalf("EncodeFSSTColumnInto: %v", err)
	}
	var col TableDictFSSTColumn
	if err := d.OpenFSSTColumn(colBytes, &col); err != nil {
		t.Fatalf("OpenFSSTColumn: %v", err)
	}
	var buf []byte
	for i, want := range rows {
		buf, err = col.DecodeRowInto(buf[:0], i)
		if err != nil || !bytes.Equal(buf, want) {
			t.Fatalf("row %d: err=%v got=%q want=%q", i, err, buf, want)
		}
	}
	// Exact compressed-domain CountEqual
	var fsc FSSTFilterScratch
	target := rows[42]
	got, err := col.CountEqual(target, d, &fsc)
	if err != nil || got != 1 {
		t.Fatalf("CountEqual got (%d,%v) want (1,nil)", got, err)
	}
	// SIMD vs scalar parity on 16-row block-length mask scanners
	lens := make([]byte, 16)
	for i := range lens {
		lens[i] = byte((i * 5) % 40)
	}
	for _, tgt := range []uint8{0, 5, 15, 25, 39, 99} {
		if a, b := fsstBlockLenEqMaskImpl(lens, tgt), fsstBlockLenEqMaskScalar(lens, tgt); a != b {
			t.Fatalf("EqMask(%d): impl=%08x scalar=%08x", tgt, a, b)
		}
		if a, b := fsstBlockLenGeMaskImpl(lens, tgt), fsstBlockLenGeMaskScalar(lens, tgt); a != b {
			t.Fatalf("GeMask(%d): impl=%08x scalar=%08x", tgt, a, b)
		}
		if a, b := fsstBlockLenRangeMaskImpl(lens, tgt, tgt+7), fsstBlockLenRangeMaskScalar(lens, tgt, tgt+7); a != b {
			t.Fatalf("RangeMask(%d,%d): impl=%08x scalar=%08x", tgt, tgt+7, a, b)
		}
	}
	// Template key Bloom filter check
	if !d.TemplateMayHaveKey(tpl1, []byte("region")) {
		t.Fatalf("expected region key hit")
	}

	// Parity exports: constants, Decoder/Offsets/Data/DecodedLen, OpenFSSTColumnAdmitted.
	if FSSTColMagic != "VFD1" || FSSTColCanonicalMagic != "VFC1" || FSSTColHeaderBytes != 10 {
		t.Fatalf("unexpected FSSTCol constants: %q %q %d", FSSTColMagic, FSSTColCanonicalMagic, FSSTColHeaderBytes)
	}
	var adm TableDictFSSTColumn
	if err := d.OpenFSSTColumnAdmitted(colBytes, &adm); err != nil {
		t.Fatalf("OpenFSSTColumnAdmitted: %v", err)
	}
	if adm.Decoder() == nil || adm.Offsets().Rows() != len(rows) || len(adm.Data()) == 0 {
		t.Fatal("TableDictFSSTColumn accessor mismatch")
	}
	for i, want := range rows {
		gotLen, ok := adm.DecodedLen(i)
		if !ok || gotLen != len(want) {
			t.Fatalf("row %d DecodedLen = (%d, %v), want (%d, true)", i, gotLen, ok, len(want))
		}
	}
	s, e, err := adm.Offsets().RowSpan(0, len(adm.Data()))
	if err != nil {
		t.Fatal(err)
	}
	if got := adm.Decoder().DecodedLen(adm.Data()[s:e]); got != len(rows[0]) {
		t.Fatalf("FSSTDecoder.DecodedLen = %d, want %d", got, len(rows[0]))
	}
}

func ExampleTableDictFSSTColumn_DecodedLen() {
	var b TableDictBuilder
	b.Reset(1)
	var sc TableDictScratch
	rows := make([][]byte, 64)
	for i := range rows {
		rows[i] = []byte(fmt.Sprintf("https://cdn.example.com/item-%03d", i))
	}
	id, _ := b.TrainAndAddFSST(rows, &sc)
	d, _ := DecodeTableDict(b.AppendEncoded(nil), true)
	raw, _ := d.EncodeFSSTColumnInto(nil, id, rows, &sc)
	var col TableDictFSSTColumn
	_ = d.OpenFSSTColumn(raw, &col)
	n, _ := col.DecodedLen(0)
	fmt.Println(n == len(rows[0]))
	// Output:
	// true
}

func TestTableDictFailClosed(t *testing.T) {
	var b TableDictBuilder
	b.Reset(1)
	if _, err := b.AddTemplate([]byte(`{"a":1}`)); err != nil {
		t.Fatal(err)
	}
	encoded := b.AppendEncoded(nil)
	if _, err := DecodeTableDict(encoded[:len(encoded)-1], false); err != ErrTableDictCorrupt {
		t.Fatalf("truncated: got %v want ErrTableDictCorrupt", err)
	}
	bad := append([]byte(nil), encoded...)
	bad[len(bad)/2] ^= 0x40
	if _, err := DecodeTableDict(bad, false); err != ErrTableDictCorrupt {
		t.Fatalf("corrupt: got %v want ErrTableDictCorrupt", err)
	}
	var d TableDict
	if err := d.Decode(encoded, false); err != nil {
		t.Fatal(err)
	}
	if !d.TemplateMayHaveKey(0, []byte("a")) {
		t.Fatal("expected template key hit before failed decode")
	}
	if err := d.Decode(bad, false); err != ErrTableDictCorrupt {
		t.Fatalf("corrupt reuse: got %v want ErrTableDictCorrupt", err)
	}
	if len(d.keys.bloom) != 0 || len(d.keys.exact) != 0 || len(d.keys.span) != 0 || len(d.keys.ends) != 0 || len(d.keys.data) != 0 {
		t.Fatalf("failed Decode left stale key index: %+v", d.keys)
	}
}

func TestTableDictZeroAllocsWarm(t *testing.T) {
	var b TableDictBuilder
	b.Reset(2)
	var sc TableDictScratch
	rows := make([][]byte, 128)
	for i := range rows {
		rows[i] = []byte(fmt.Sprintf("service/region/us-east-%d/instance-%04d", i%4, i))
	}
	fid, err := b.TrainAndAddFSST(rows, &sc)
	if err != nil {
		t.Fatal(err)
	}
	d, err := DecodeTableDict(b.AppendEncoded(nil), true)
	if err != nil {
		t.Fatal(err)
	}
	colBytes, err := d.EncodeFSSTColumnInto(nil, fid, rows, &sc)
	if err != nil {
		t.Fatal(err)
	}
	var col TableDictFSSTColumn
	if err := d.OpenFSSTColumn(colBytes, &col); err != nil {
		t.Fatal(err)
	}
	var fsc FSSTFilterScratch
	var buf [128]byte
	target := rows[7]
	allocs := testing.AllocsPerRun(500, func() {
		if _, err := col.DecodeRowInto(buf[:0], 7); err != nil {
			t.Fatal(err)
		}
		got, err := col.CountEqual(target, d, &fsc)
		if err != nil || got != 1 {
			t.Fatalf("bad CountEqual: (%d,%v)", got, err)
		}
	})
	if allocs != 0 {
		t.Fatalf("tabledict warm allocs = %.2f, want 0", allocs)
	}
}

func FuzzDecodeTableDict(f *testing.F) {
	f.Add([]byte("VTD1"))
	f.Add(make([]byte, 48))
	f.Fuzz(func(t *testing.T, data []byte) {
		var d TableDict
		_ = d.Decode(data, false)
	})
}
