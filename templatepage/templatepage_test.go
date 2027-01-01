package templatepage

import (
	"bytes"
	"fmt"
	"math"
	"math/rand"
	"testing"
)

func assertRoundTrip(t *testing.T, rows [][]byte, nulls []uint64, pageBytes []byte) *Page {
	t.Helper()
	p, err := Open(pageBytes)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	if p.RowCount() != len(rows) {
		t.Fatalf("RowCount=%d, want %d", p.RowCount(), len(rows))
	}
	got, err := p.DecodeAll(nil)
	if err != nil {
		t.Fatalf("DecodeAll failed: %v", err)
	}
	for i := range rows {
		wantNull := isBitSet(nulls, i)
		if p.IsNull(i) != wantNull {
			t.Fatalf("row %d IsNull=%v, want %v", i, p.IsNull(i), wantNull)
		}
		if wantNull {
			if got[i] != nil {
				t.Fatalf("row %d expected nil for NULL, got %q", i, got[i])
			}
			continue
		}
		if !bytes.Equal(got[i], rows[i]) {
			t.Fatalf("row %d mismatch:\n got: %q\nwant: %q", i, got[i], rows[i])
		}
	}
	// Spot-check DecodeRow parity across start/middle/end.
	var rowBuf []byte
	for _, idx := range []int{0, len(rows) / 3, len(rows) / 2, len(rows) - 1} {
		if idx < 0 || idx >= len(rows) {
			continue
		}
		val, isNull, err := p.DecodeRow(idx, rowBuf)
		if err != nil {
			t.Fatalf("DecodeRow(%d): %v", idx, err)
		}
		rowBuf = val
		if isNull != isBitSet(nulls, idx) {
			t.Fatalf("DecodeRow(%d) isNull=%v, want %v", idx, isNull, isBitSet(nulls, idx))
		}
		if !isNull && !bytes.Equal(val, rows[idx]) {
			t.Fatalf("DecodeRow(%d): got %q, want %q", idx, val, rows[idx])
		}
	}
	return p
}

func TestSingleTemplateOmitsIDStream(t *testing.T) {
	rows := make([][]byte, 256)
	refs := []string{"mail", "ads", "social", "direct"}
	for i := range rows {
		rows[i] = fmt.Appendf(nil, "https://shop.example.com/product/%08d?ref=%s", i, refs[i%len(refs)])
	}
	enc, err := Encode(rows, nil, Options{})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	p := assertRoundTrip(t, rows, nil, enc)
	if p.TemplateCount() != 1 {
		t.Fatalf("TemplateCount=%d, want 1", p.TemplateCount())
	}
	if p.IDBitWidth() != 0 || len(p.idStream) != 0 {
		t.Fatalf("expected omitted ID stream, got bw=%d len=%d", p.IDBitWidth(), len(p.idStream))
	}
}

func TestLeadingZerosAndEdgeValues(t *testing.T) {
	rows := make([][]byte, 128)
	for i := range rows {
		switch i % 4 {
		case 0:
			rows[i] = fmt.Appendf(nil, "ID=%08d VAL=%d", i, i-64)
		case 1:
			rows[i] = fmt.Appendf(nil, "ID=%08d VAL=%d", 0, 0)
		case 2:
			rows[i] = fmt.Appendf(nil, "ID=%08d VAL=%d", 99999999, math.MinInt64)
		case 3:
			rows[i] = fmt.Appendf(nil, "ID=%08d VAL=%d", 42, math.MaxInt64)
		}
	}
	enc, err := Encode(rows, nil, Options{})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	assertRoundTrip(t, rows, nil, enc)
}

func TestNullsEmptyStringsAndUnicode(t *testing.T) {
	rows := make([][]byte, 256)
	nulls := make([]uint64, BitsetWords(len(rows)))
	regions := []string{"東京", "Zürich", "São-Paulo", "café"}
	for i := range rows {
		switch {
		case i%17 == 0:
			nulls[i>>6] |= 1 << (uint(i) & 63)
			rows[i] = nil
		case i%19 == 0:
			rows[i] = []byte{}
		default:
			rows[i] = fmt.Appendf(nil, "order=%06d region=%s note=✓", 100+i, regions[i%len(regions)])
		}
	}
	enc, err := Encode(rows, nulls, Options{})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	p := assertRoundTrip(t, rows, nulls, enc)
	if p.NullCount() == 0 {
		t.Fatal("expected non-zero NullCount")
	}
	if p.TemplateCount() < 2 {
		t.Fatalf("expected >=2 templates (data + empty), got %d", p.TemplateCount())
	}
}

func TestUpTo16Templates(t *testing.T) {
	// Generate 16 distinct structural template shapes.
	rows := make([][]byte, 320)
	for i := range rows {
		tid := i % 16
		var b bytes.Buffer
		fmt.Fprintf(&b, "t%02d:", tid)
		for k := range tid + 1 {
			fmt.Fprintf(&b, "/%d", (i*7+k)%97)
		}
		rows[i] = b.Bytes()
	}
	enc, err := Encode(rows, nil, Options{})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	p := assertRoundTrip(t, rows, nil, enc)
	if p.TemplateCount() != 16 {
		t.Fatalf("TemplateCount=%d, want 16", p.TemplateCount())
	}
	if p.IDBitWidth() != 4 {
		t.Fatalf("IDBitWidth=%d, want 4", p.IDBitWidth())
	}
}

func TestFastBailoutOnFreeText(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	words := []string{"the", "quick", "brown", "fox", "jumps", "over", "lazy", "dog", "alpha", "beta", "gamma", "delta", "report", "meeting", "notes", "summary", "action", "follow"}
	delims := []string{" ", ", ", "; ", " - ", ": ", ". "}
	rows := make([][]byte, 512)
	for i := range rows {
		nw := 5 + rng.Intn(18)
		var b bytes.Buffer
		for w := range nw {
			if w > 0 {
				b.WriteString(delims[rng.Intn(len(delims))])
			}
			b.WriteString(words[rng.Intn(len(words))])
		}
		rows[i] = b.Bytes()
	}
	if _, ok, err := EncodeIfSmaller(nil, rows, nil, defaultBaseline(rows, nil)); err != nil || ok {
		t.Fatalf("expected free-text bailout (ok=false, err=nil), got ok=%v err=%v", ok, err)
	}
}

func TestUUIDHexPacking(t *testing.T) {
	rng := rand.New(rand.NewSource(123))
	rows := make([][]byte, 1024)
	for i := range rows {
		var u [16]byte
		rng.Read(u[:])
		rows[i] = fmt.Appendf(nil, "%08x-%04x-%04x-%04x-%012x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
	}
	raw := defaultBaseline(rows, nil)
	enc, err := Encode(rows, nil, Options{BaselineBytes: raw})
	if err != nil {
		t.Fatalf("Encode UUIDs: %v", err)
	}
	p := assertRoundTrip(t, rows, nil, enc)
	if len(enc)*100 >= raw*50 {
		t.Fatalf("expected UUIDs <50%% of raw (%d B), got %d B", raw, len(enc))
	}
	tpl := p.TemplateAt(0)
	hexParts := 0
	for i := range tpl.NumParts {
		if tpl.Parts[i].Kind == PartHex {
			hexParts++
		}
	}
	if hexParts != 5 {
		t.Fatalf("expected 5 PartHex slots for UUIDs, got %d", hexParts)
	}

	// Uppercase UUIDs too.
	for i := range rows {
		rows[i] = bytes.ToUpper(rows[i])
	}
	encU, err := Encode(rows, nil, Options{BaselineBytes: raw})
	if err != nil {
		t.Fatalf("Encode upper UUIDs: %v", err)
	}
	assertRoundTrip(t, rows, nil, encU)
}

func TestCanonicalSingleWaySplitRejectsCollision(t *testing.T) {
	// If value contains the following literal separator, Split must return false.
	tpl := Template{
		RowCount: 2,
		NumParts: 2,
		Literals: [][]byte{[]byte("a="), []byte("&b="), nil},
		Parts: []PartDesc{
			{Kind: PartDict},
			{Kind: PartUint, Param: 4},
		},
	}
	var out [2][]byte
	if !tpl.Split([]byte("a=ok&b=0042"), out[:]) {
		t.Fatal("expected valid split")
	}
	if tpl.Split([]byte("a=x&b=y&b=0042"), out[:]) {
		t.Fatal("expected ambiguous split containing separator to be rejected")
	}
	// Fixed-width uint with wrong width or non-digits must be rejected.
	if tpl.Split([]byte("a=ok&b=42"), out[:]) {
		t.Fatal("expected wrong digit width to be rejected")
	}
}

func TestSizeGateStrictlyRejectsInflation(t *testing.T) {
	rows := make([][]byte, 64)
	for i := range rows {
		rows[i] = fmt.Appendf(nil, "https://shop.example.com/product/%08d?ref=mail", i)
	}
	enc, err := Encode(rows, nil, Options{})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	// Baseline equal to encoded size must reject (strictly smaller).
	if _, err := Encode(rows, nil, Options{BaselineBytes: len(enc)}); err != ErrNoTemplate {
		t.Fatalf("expected ErrNoTemplate when baseline == encoded size, got %v", err)
	}
	// Baseline smaller than encoded size must reject.
	if _, err := Encode(rows, nil, Options{BaselineBytes: len(enc) - 1}); err != ErrNoTemplate {
		t.Fatalf("expected ErrNoTemplate when baseline < encoded size, got %v", err)
	}
}

func TestEmptyAndAllNullPages(t *testing.T) {
	// Empty page with explicit larger baseline.
	enc, err := Encode(nil, nil, Options{BaselineBytes: 256})
	if err != nil {
		t.Fatalf("Encode empty: %v", err)
	}
	assertRoundTrip(t, nil, nil, enc)

	// All-null page.
	rows := make([][]byte, 64)
	nulls := make([]uint64, 1)
	nulls[0] = math.MaxUint64
	enc2, err := Encode(rows, nulls, Options{})
	if err != nil {
		t.Fatalf("Encode all-null: %v", err)
	}
	p := assertRoundTrip(t, rows, nulls, enc2)
	if p.NullCount() != 64 || p.NonNullCount() != 0 {
		t.Fatalf("NullCount=%d NonNullCount=%d, want 64/0", p.NullCount(), p.NonNullCount())
	}
}

func TestOpenIntoZeroAllocs(t *testing.T) {
	rows := make([][]byte, 512)
	for i := range rows {
		rows[i] = fmt.Appendf(nil, "https://shop.example.com/product/%08d?ref=mail", 1000+i)
	}
	enc, err := Encode(rows, nil, Options{})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	var p Page
	allocs := testing.AllocsPerRun(100, func() {
		if err := OpenInto(&p, enc); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("OpenInto allocs=%v, want 0", allocs)
	}
}

func TestDecodeAllIntoWarmZeroAllocs(t *testing.T) {
	rows := make([][]byte, 256)
	refs := []string{"mail", "ads", "social", "direct"}
	for i := range rows {
		rows[i] = fmt.Appendf(nil, "https://shop.example.com/product/%08d?ref=%s", 1000+i, refs[i%4])
	}
	enc, err := Encode(rows, nil, Options{})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	var p Page
	if err := OpenInto(&p, enc); err != nil {
		t.Fatal(err)
	}
	arena := make([]byte, 0, 32768)
	dst := make([][]byte, 0, len(rows))
	var err2 error
	arena, dst, err2 = p.DecodeAllInto(arena, dst)
	if err2 != nil {
		t.Fatal(err2)
	}
	allocs := testing.AllocsPerRun(100, func() {
		arena, dst, err2 = p.DecodeAllInto(arena, dst)
		if err2 != nil {
			t.Fatal(err2)
		}
	})
	if allocs != 0 {
		t.Fatalf("DecodeAllInto warm allocs=%v, want 0", allocs)
	}
}

func TestSignedInt64AndRawFallback(t *testing.T) {
	rows := make([][]byte, 128)
	for i := range rows {
		if i%32 == 0 {
			rows[i] = fmt.Appendf(nil, "special-outlier-%d", i)
		} else {
			rows[i] = fmt.Appendf(nil, "delta=%d status=ok", (i%200)-100)
		}
	}
	enc, err := Encode(rows, nil, Options{})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	assertRoundTrip(t, rows, nil, enc)
}
