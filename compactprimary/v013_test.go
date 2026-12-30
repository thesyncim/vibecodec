package compactprimary

import (
	"bytes"
	"testing"

	"github.com/thesyncim/vibecodec/compactstream"
	"github.com/thesyncim/vibejson"
)

func TestStripeExtentClassAndShapePacking(t *testing.T) {
	cases := []struct {
		need int
		want int
	}{
		{0, 4 << 10},
		{4 << 10, 4 << 10},
		{(4 << 10) + 1, 8 << 10},
		{10 << 10, 12 << 10},
		{12 << 10, 12 << 10},
		{16 << 10, 16 << 10},
		{20 << 10, 24 << 10},
		{32 << 10, 32 << 10},
		{40 << 10, 48 << 10},
		{64 << 10, 64 << 10},
		{(64 << 10) + 1, 68 << 10},
	}
	for _, tc := range cases {
		if got := StripeExtentClass(tc.need); got != tc.want {
			t.Fatalf("StripeExtentClass(%d) = %d, want %d", tc.need, got, tc.want)
		}
	}

	if got := CompactShapeWidth(0, false); got != 0 {
		t.Fatalf("CompactShapeWidth(0,false)=%d", got)
	}
	if got := CompactShapeWidth(1, false); got != 0 {
		t.Fatalf("CompactShapeWidth(1,false)=%d", got)
	}
	if got := CompactShapeWidth(1, true); got != 1 {
		t.Fatalf("CompactShapeWidth(1,true)=%d", got)
	}
	if got := CompactShapeWidth(4, false); got != 2 {
		t.Fatalf("CompactShapeWidth(4,false)=%d", got)
	}

	rowShapes := []int{0, 1, -1, 0, 2, 1}
	counts, ends, order, codes := PackShapeCodesAndOrder(
		nil, nil, nil, nil,
		len(rowShapes), 3, CompactShapeWidth(3, true),
		func(r int) int { return rowShapes[r] },
	)
	if !bytes.Equal(bytes.Join([][]byte{{byte(ends[0]), byte(ends[1]), byte(ends[2])}}, nil), []byte{2, 4, 5}) {
		t.Fatalf("unexpected ends=%v order=%v", ends, order)
	}
	wantOrder := []uint16{0, 3, 1, 5, 4}
	for i, w := range wantOrder {
		if order[i] != w {
			t.Fatalf("order[%d]=%d want %d", i, order[i], w)
		}
	}
	rankTable := AppendShapeRankTable(nil, counts, codes, len(rowShapes), 3, 2, 1)
	if len(rankTable) != 6 {
		t.Fatalf("rankTable len=%d want 6", len(rankTable))
	}

	if VCCCrossMinHeader(compactstream.KindCrossFD) != compactstream.VCCCrossFDHeaderBytes {
		t.Fatal("unexpected CrossFD min header")
	}
	if VCCCrossMinHeader(compactstream.KindCrossDelta) != compactstream.VCCCrossDeltaHeaderBytes {
		t.Fatal("unexpected CrossDelta min header")
	}
	var hints [][]byte
	SetFSSTHint(&hints, 2, []byte("hdr"))
	if len(hints) != 3 || string(hints[2]) != "hdr" {
		t.Fatalf("SetFSSTHint failed: %v", hints)
	}
	cache := BulkShapeFSSTCache{Template: []byte("t"), SkipMask: 7, Hints: hints}
	cache.Clear()
	if len(cache.Template) != 0 || cache.SkipMask != 0 || len(cache.Hints[2]) != 0 {
		t.Fatalf("BulkShapeFSSTCache.Clear failed: %+v", cache)
	}
}

func TestStampViewAccessorsAndRoundTrip(t *testing.T) {
	stamps := make([]RowStamp, 16)
	for i := range stamps {
		stamps[i] = RowStamp{Wall: 1000 + int64(i%3), Logical: int32(i % 2)}
	}
	raw, _, err := AppendStampSection(nil, stamps, nil)
	if err != nil {
		t.Fatalf("AppendStampSection: %v", err)
	}
	view, ok := OpenStamps(raw, len(stamps))
	if !ok {
		t.Fatal("OpenStamps failed")
	}
	rebuilt := NewStampView(
		view.Base(),
		view.WallWidth(),
		view.LogicalWidth(),
		view.IndexWidth(),
		view.Entries(),
		view.Walls(),
		view.Logicals(),
		view.Indexes(),
	)
	for i, want := range stamps {
		if got := rebuilt.At(i); got != want {
			t.Fatalf("stamp[%d] = %+v, want %+v", i, got, want)
		}
	}
}

func TestProjectionCodecHelpers(t *testing.T) {
	fInt := ProjectionField{Integer: -42, Kind: ProjectionFieldInteger}
	if got := string(fInt.AppendJSON(nil)); got != "-42" || fInt.ScratchBytes() != 0 {
		t.Fatalf("fInt=%q scratch=%d", got, fInt.ScratchBytes())
	}
	fMiss := ProjectionField{Kind: ProjectionFieldMissing}
	if got := fMiss.AppendJSON(nil); len(got) != 0 || fMiss.ScratchBytes() != 0 {
		t.Fatalf("fMiss=%q", got)
	}
	fJSON := ProjectionField{JSON: []byte(`"hi"`), Kind: ProjectionFieldJSON}
	if got := string(fJSON.AppendJSON(nil)); got != `"hi"` || fJSON.ScratchBytes() != 4 {
		t.Fatalf("fJSON=%q scratch=%d", got, fJSON.ScratchBytes())
	}
	if got := CanonicalIntOrBorrowedField([]byte("123")); got.Kind != ProjectionFieldInteger || got.Integer != 123 {
		t.Fatalf("CanonicalIntOrBorrowedField(123)=%+v", got)
	}
	if got := CanonicalIntOrBorrowedField([]byte(`"abc"`)); got.Kind != ProjectionFieldBorrowedJSON || string(got.JSON) != `"abc"` {
		t.Fatalf("CanonicalIntOrBorrowedField(abc)=%+v", got)
	}

	// Encode FOR integer stream and verify native zero-alloc projection.
	var sc compactstream.Scratch
	vals := make([][]byte, 12)
	for i := range vals {
		vals[i] = []byte(string(rune('0' + i%10)))
	}
	vals = [][]byte{
		[]byte("10"), []byte("11"), []byte("12"), []byte("13"),
		[]byte("14"), []byte("15"), []byte("16"), []byte("17"),
	}
	enc := sc.EncodeInto(vals)
	raw, err := enc.AppendBinary(nil)
	if err != nil {
		t.Fatalf("AppendBinary: %v", err)
	}
	view, err := compactstream.Open(raw)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	var state ProjectionSequentialState
	var field ProjectionField
	buf := make([]byte, 0, 64)
	for i := range vals {
		buf, ok := ProjectionFieldAt(&view, i, buf[:0], &field, &state)
		if !ok {
			t.Fatalf("ProjectionFieldAt(%d) failed", i)
		}
		if field.Kind != ProjectionFieldInteger || field.Integer != int64(10+i) || len(buf) != 0 {
			t.Fatalf("row %d: field=%+v buf=%q", i, field, buf)
		}
	}
	allocs := testing.AllocsPerRun(100, func() {
		_, _ = ProjectionFieldAt(&view, 3, buf[:0], &field, &state)
	})
	if allocs != 0 {
		t.Fatalf("ProjectionFieldAt allocated %.2f allocs/op, want 0", allocs)
	}

	// Verify template index and key extraction.
	tpl := TemplateView{
		Holes:  1,
		Ends:   []byte{5, 0, 0, 0, 6, 0, 0, 0},
		Static: []byte(`{"a":}`),
	}
	var skel [64]byte
	var tape [16]vibejson.IndexEntry
	filled, idx, ok := CompactProjectionTemplateIndex(tpl, skel[:], tape[:])
	if !ok || string(filled) != `{"a":null}` || len(idx.Entries) < 3 {
		t.Fatalf("CompactProjectionTemplateIndex failed: ok=%v filled=%q", ok, filled)
	}
	var kScratch [32]byte
	keyBytes, ok := CompactProjectionKeyBytes(filled, &idx.Entries[1], kScratch[:])
	if !ok || string(keyBytes) != "a" {
		t.Fatalf("CompactProjectionKeyBytes got %q ok=%v", keyBytes, ok)
	}
}
