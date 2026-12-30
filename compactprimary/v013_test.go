package compactprimary

import (
	"bytes"
	"encoding/binary"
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

func TestProjectionPrefixFieldFixedWidthIntegerPromotion(t *testing.T) {
	makeLinearView := func(kind uint8, flags, width uint8, start, step int64, count int, prefix, suffix string) compactstream.View {
		var data [18]byte
		data[0] = flags | 2 // arithmetic linear mode
		data[1] = width
		binary.LittleEndian.PutUint64(data[2:], uint64(start))
		binary.LittleEndian.PutUint64(data[10:], uint64(step))
		dictData := append([]byte(prefix), suffix...)
		var dictDir [4]byte
		binary.LittleEndian.PutUint16(dictDir[0:], uint16(len(prefix)))
		binary.LittleEndian.PutUint16(dictDir[2:], uint16(len(prefix)+len(suffix)))
		return compactstream.NewView(
			kind, 0, count, 2,
			dictDir[:], dictData, data[:], 0, nil,
		)
	}

	tests := []struct {
		name     string
		kind     uint8
		flags    uint8
		width    uint8
		start    int64
		step     int64
		prefix   string
		suffix   string
		row      int
		wantKind ProjectionFieldKind
		wantInt  int64
		wantJSON string
	}{
		{
			name:     "PrefixInt fixed-width bare 970 promotes to integer",
			kind:     compactstream.KindPrefixInt,
			flags:    1,
			width:    3,
			start:    968,
			step:     1,
			row:      2,
			wantKind: ProjectionFieldInteger,
			wantInt:  970,
		},
		{
			name:     "RankAffine fixed-width bare 970 promotes to integer",
			kind:     compactstream.KindRankAffine,
			flags:    1,
			width:    3,
			start:    968,
			step:     1,
			row:      2,
			wantKind: ProjectionFieldInteger,
			wantInt:  970,
		},
		{
			name:     "PrefixInt fixed-width bare 070 stays JSON",
			kind:     compactstream.KindPrefixInt,
			flags:    1,
			width:    3,
			start:    69,
			step:     1,
			row:      1,
			wantKind: ProjectionFieldJSON,
			wantJSON: "070",
		},
		{
			name:     "RankAffine fixed-width bare 070 stays JSON",
			kind:     compactstream.KindRankAffine,
			flags:    1,
			width:    3,
			start:    69,
			step:     1,
			row:      1,
			wantKind: ProjectionFieldJSON,
			wantJSON: "070",
		},
		{
			name:     "PrefixInt fixed-width bare 0 width=1 promotes to integer",
			kind:     compactstream.KindPrefixInt,
			flags:    1,
			width:    1,
			start:    0,
			step:     1,
			row:      0,
			wantKind: ProjectionFieldInteger,
			wantInt:  0,
		},
		{
			name:     "PrefixInt fixed-width bare 00 width=2 stays JSON",
			kind:     compactstream.KindPrefixInt,
			flags:    1,
			width:    2,
			start:    0,
			step:     1,
			row:      0,
			wantKind: ProjectionFieldJSON,
			wantJSON: "00",
		},
		{
			name:     "PrefixInt variable-width bare 970 promotes to integer",
			kind:     compactstream.KindPrefixInt,
			flags:    0,
			width:    0,
			start:    970,
			step:     1,
			row:      0,
			wantKind: ProjectionFieldInteger,
			wantInt:  970,
		},
		{
			name:     "PrefixInt fixed-width with prefix stays JSON",
			kind:     compactstream.KindPrefixInt,
			flags:    1,
			width:    3,
			start:    970,
			step:     1,
			prefix:   "id-",
			row:      0,
			wantKind: ProjectionFieldJSON,
			wantJSON: "id-970",
		},
	}

	var state ProjectionSequentialState
	var field ProjectionField
	scratch := make([]byte, 0, 64)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := makeLinearView(tc.kind, tc.flags, tc.width, tc.start, tc.step, 8, tc.prefix, tc.suffix)
			state = ProjectionSequentialState{}
			field = ProjectionField{}
			out, ok := ProjectionPrefixFieldAt(&v, tc.row, scratch[:0], &field, &state)
			if !ok {
				t.Fatalf("ProjectionPrefixFieldAt returned ok=false")
			}
			if field.Kind != tc.wantKind {
				t.Fatalf("field.Kind = %d, want %d (field=%+v)", field.Kind, tc.wantKind, field)
			}
			if tc.wantKind == ProjectionFieldInteger {
				if field.Integer != tc.wantInt || len(out) != 0 {
					t.Fatalf("field=%+v out=%q, want int %d with empty scratch", field, out, tc.wantInt)
				}
			} else {
				if string(field.JSON) != tc.wantJSON {
					t.Fatalf("field.JSON = %q, want %q", field.JSON, tc.wantJSON)
				}
			}
			allocs := testing.AllocsPerRun(50, func() {
				_, _ = ProjectionPrefixFieldAt(&v, tc.row, scratch[:0], &field, &state)
			})
			if allocs != 0 {
				t.Fatalf("ProjectionPrefixFieldAt allocated %.2f allocs/op, want 0", allocs)
			}
		})
	}

	// Verify signed handling in bareIntegerSpelling.
	if bareIntegerSpelling([]byte{1, 3}, -70, nil, nil) {
		t.Fatal("fixed-width negative value must not promote as bare integer")
	}
	if !bareIntegerSpelling([]byte{0, 0}, -70, nil, nil) {
		t.Fatal("variable-width bare negative value should match bare integer spelling")
	}
	if !bareIntegerSpelling([]byte{1, 3}, 970, nil, nil) {
		t.Fatal("fixed-width 3-digit 970 should match bare integer spelling")
	}
	if bareIntegerSpelling([]byte{1, 3}, 70, nil, nil) {
		t.Fatal("fixed-width 3-digit 70 (070) must not match bare integer spelling")
	}
}
