package templatepage

import (
	"bytes"
	"fmt"
	"testing"
)

func TestPartialUpdates1_8_100(t *testing.T) {
	const n = 512
	refs := []string{"mail", "ads", "organic", "direct"}
	rows := make([][]byte, n)
	for i := range rows {
		rows[i] = fmt.Appendf(nil, "https://shop.example.com/product/%08d?ref=%s", 10000+i, refs[i%4])
	}
	orig, err := Encode(rows, nil, Options{StreamSlackBytes: 32})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if err := Validate(orig); err != nil {
		t.Fatalf("Validate orig: %v", err)
	}

	// 1-row update modifying only the product ID part (ref unchanged!).
	u1 := []RowUpdate{
		{Row: 17, Value: []byte("https://shop.example.com/product/00010250?ref=ads")},
	}
	res1, err := UpdateRows(orig, u1)
	if err != nil {
		t.Fatalf("UpdateRows(1): %v", err)
	}
	if err := Validate(res1.Page); err != nil {
		t.Fatalf("Validate after 1-row update: %v", err)
	}
	if !res1.InPlace {
		t.Fatal("expected in-place update for 1 row within existing range")
	}
	if res1.ChangedParts != 1 || res1.ReusedParts != 1 {
		t.Fatalf("1-row update: ChangedParts=%d ReusedParts=%d, want 1/1", res1.ChangedParts, res1.ReusedParts)
	}
	if res1.NeedsReencode {
		t.Fatal("unexpected NeedsReencode on 1-row in-place update")
	}
	rows1 := cloneRows(rows)
	rows1[17] = u1[0].Value
	assertRoundTrip(t, rows1, nil, res1.Page)

	// 8-row update modifying only ref (existing dict entries).
	u8 := make([]RowUpdate, 8)
	rows8 := cloneRows(rows1)
	for i := range 8 {
		r := i * 53
		val := fmt.Appendf(nil, "https://shop.example.com/product/%08d?ref=%s", 10000+r, refs[(r+1)%4])
		u8[i] = RowUpdate{Row: r, Value: val}
		rows8[r] = val
	}
	res8, err := UpdateRows(res1.Page, u8)
	if err != nil {
		t.Fatalf("UpdateRows(8): %v", err)
	}
	if err := Validate(res8.Page); err != nil {
		t.Fatalf("Validate after 8-row update: %v", err)
	}
	if !res8.InPlace || res8.ChangedParts != 1 || res8.ReusedParts != 1 {
		t.Fatalf("8-row update: inPlace=%v changed=%d reused=%d", res8.InPlace, res8.ChangedParts, res8.ReusedParts)
	}
	assertRoundTrip(t, rows8, nil, res8.Page)

	// 100-row update changing both IDs (widening bit-width) and refs (adding new dict entry).
	u100 := make([]RowUpdate, 100)
	rows100 := cloneRows(rows8)
	for i := range 100 {
		r := i * 5
		newRef := refs[i%4]
		if i%10 == 0 {
			newRef = fmt.Sprintf("camp%02d", i)
		}
		val := fmt.Appendf(nil, "https://shop.example.com/product/%08d?ref=%s", 50000000+i, newRef)
		u100[i] = RowUpdate{Row: r, Value: val}
		rows100[r] = val
	}
	res100, err := UpdateRows(res8.Page, u100)
	if err != nil {
		t.Fatalf("UpdateRows(100): %v", err)
	}
	if err := Validate(res100.Page); err != nil {
		t.Fatalf("Validate after 100-row update: %v", err)
	}
	if res100.ChangedParts != 2 || res100.ReusedParts != 0 {
		t.Fatalf("100-row update: changed=%d reused=%d, want 2/0", res100.ChangedParts, res100.ReusedParts)
	}
	assertRoundTrip(t, rows100, nil, res100.Page)
}

func TestPartialUpdateMultiPatternAndUnchangedStreamsVerbatim(t *testing.T) {
	const n = 256
	rows := make([][]byte, n)
	for i := range rows {
		if i%2 == 0 {
			rows[i] = fmt.Appendf(nil, "GET /api/v1/users/%06d status=200", 100+i)
		} else {
			rows[i] = fmt.Appendf(nil, "POST /api/v2/orders/%06d item=%s", 500+i, []string{"book", "pen"}[i%2])
		}
	}
	orig, err := Encode(rows, nil, Options{})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	pOrig, err := Open(orig)
	if err != nil {
		t.Fatal(err)
	}
	if pOrig.TemplateCount() != 2 {
		t.Fatalf("TemplateCount=%d, want 2", pOrig.TemplateCount())
	}

	// Update ONLY a single GET row's user ID; all POST template streams must stay byte-identical.
	target := fmt.Appendf(nil, "GET /api/v1/users/%06d status=200", 100+4)
	res, err := UpdateRows(orig, []RowUpdate{{Row: 2, Value: target}})
	if err != nil {
		t.Fatalf("UpdateRows: %v", err)
	}
	if err := Validate(res.Page); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if res.ChangedParts != 1 {
		t.Fatalf("ChangedParts=%d, want 1", res.ChangedParts)
	}
	rows2 := cloneRows(rows)
	rows2[2] = target
	pNew := assertRoundTrip(t, rows2, nil, res.Page)
	for tIdx := range pOrig.TemplateCount() {
		tOld := pOrig.TemplateAt(tIdx)
		tNew := pNew.TemplateAt(tIdx)
		for pi := range tOld.NumParts {
			oldBytes := orig[tOld.Parts[pi].StreamOff : tOld.Parts[pi].StreamOff+tOld.Parts[pi].StreamLen]
			newBytes := res.Page[tNew.Parts[pi].StreamOff : tNew.Parts[pi].StreamOff+tNew.Parts[pi].StreamLen]
			if bytes.Equal(tOld.Literals[0], []byte("POST ")) {
				if !bytes.Equal(oldBytes, newBytes) {
					t.Fatalf("unchanged POST part %d stream bytes mutated", pi)
				}
			}
		}
	}
}

func TestPartialUpdateSlackAnd75PercentReencodeThreshold(t *testing.T) {
	// Test exact threshold helper math first.
	if needsReencode(10000, 6000, 9000) {
		t.Fatal("growth=3000 (exactly 75% of saved=4000) must NOT trigger NeedsReencode")
	}
	if !needsReencode(10000, 6000, 9001) {
		t.Fatal("growth=3001 (>75% of saved=4000) MUST trigger NeedsReencode")
	}

	// Real end-to-end growth test: start with tight encoded page using small raw baseline,
	// repeatedly insert distinct long values into a PartDict slot until growth > 75% of savings.
	const n = 256
	rows := make([][]byte, n)
	initKeys := []string{"a", "b"}
	for i := range rows {
		rows[i] = fmt.Appendf(nil, "https://shop.example.com/p/%06d?k=%s", i, initKeys[i%2])
	}
	baseline := defaultBaseline(rows, nil)
	cur, err := Encode(rows, nil, Options{BaselineBytes: baseline, StreamSlackBytes: 64})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	p0, err := Open(cur)
	if err != nil {
		t.Fatal(err)
	}
	saved := p0.SavingsBytes()
	if saved <= 0 {
		t.Fatalf("expected positive savings, got %d", saved)
	}

	sawTrigger := false
	for batch := range 20 {
		ups := make([]RowUpdate, 12)
		for j := range 12 {
			r := (batch*12 + j) % n
			// Unique long suffix forces dictionary growth beyond slack!
			suffix := fmt.Sprintf("campaign_%03d_%03d_%s", batch, j, bytes.Repeat([]byte("x"), 40))
			val := fmt.Appendf(nil, "https://shop.example.com/p/%06d?k=%s", r, suffix)
			ups[j] = RowUpdate{Row: r, Value: val}
			rows[r] = val
		}
		res, err := UpdateRows(cur, ups)
		if err != nil {
			t.Fatalf("UpdateRows batch %d: %v", batch, err)
		}
		if err := Validate(res.Page); err != nil {
			t.Fatalf("Validate batch %d: %v", batch, err)
		}
		assertRoundTrip(t, rows, nil, res.Page)
		cur = res.Page
		growth := int64(len(cur)) - int64(p0.InitEncodedBytes())
		wantNeed := growth*4 > saved*3
		if res.NeedsReencode != wantNeed {
			t.Fatalf("batch %d: growth=%d saved=%d NeedsReencode=%v, want %v",
				batch, growth, saved, res.NeedsReencode, wantNeed)
		}
		if res.NeedsReencode {
			sawTrigger = true
			break
		}
	}
	if !sawTrigger {
		t.Fatal("expected NeedsReencode threshold (>75% of savings) to trigger")
	}
}

func TestPartialUpdateDuplicateAndOutOfRange(t *testing.T) {
	rows := make([][]byte, 32)
	for i := range rows {
		rows[i] = fmt.Appendf(nil, "k=%04d", i)
	}
	enc, err := Encode(rows, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateRows(enc, []RowUpdate{{Row: -1, Value: []byte("k=0000")}}); err != ErrInvalidUpdate {
		t.Fatalf("expected ErrInvalidUpdate for -1, got %v", err)
	}
	if _, err := UpdateRows(enc, []RowUpdate{{Row: 32, Value: []byte("k=0000")}}); err != ErrInvalidUpdate {
		t.Fatalf("expected ErrInvalidUpdate for 32, got %v", err)
	}
	if _, err := UpdateRows(enc, []RowUpdate{
		{Row: 1, Value: []byte("k=0002")},
		{Row: 1, Value: []byte("k=0003")},
	}); err != ErrInvalidUpdate {
		t.Fatalf("expected ErrInvalidUpdate for duplicate row, got %v", err)
	}
}

func cloneRows(src [][]byte) [][]byte {
	out := make([][]byte, len(src))
	for i, r := range src {
		if r == nil {
			continue
		}
		cp := make([]byte, len(r))
		copy(cp, r)
		out[i] = cp
	}
	return out
}

func TestUpdateRowsIntoWarmZeroAllocs(t *testing.T) {
	const n = 4096
	rows := makeBenchURLRows(n)
	enc, err := Encode(rows, nil, Options{StreamSlackBytes: 64})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	makeInPlaceUpdates := func(count int) []RowUpdate {
		step := n / count
		ups := make([]RowUpdate, count)
		for i := range count {
			r := i * step
			ups[i] = RowUpdate{Row: r, Value: rows[(r+1)%n]}
		}
		return ups
	}
	makeRewriteUpdates := func(count int) []RowUpdate {
		step := n / count
		ups := make([]RowUpdate, count)
		for i := range count {
			r := i * step
			ref := fmt.Sprintf("newcamp%03d", i)
			ups[i] = RowUpdate{
				Row:   r,
				Value: fmt.Appendf(nil, "https://shop.example.com/product/%08d?ref=%s", 90000000+i, ref),
			}
		}
		return ups
	}

	cases := []struct {
		name        string
		updates     []RowUpdate
		wantInPlace bool
	}{
		{name: "8_rows_inplace", updates: makeInPlaceUpdates(8), wantInPlace: true},
		{name: "100_rows_inplace", updates: makeInPlaceUpdates(100), wantInPlace: true},
		{name: "8_rows_rewrite", updates: makeRewriteUpdates(8), wantInPlace: false},
		{name: "100_rows_rewrite", updates: makeRewriteUpdates(100), wantInPlace: false},
	}

	var sc UpdateScratch
	dst := make([]byte, 0, len(enc)*2)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want, err := UpdateRows(enc, tc.updates)
			if err != nil {
				t.Fatalf("UpdateRows: %v", err)
			}
			// Warmup call (retain grown dst if rewrite exceeded initial hint).
			res, err := UpdateRowsInto(dst[:0], enc, tc.updates, &sc)
			if err != nil {
				t.Fatalf("UpdateRowsInto warmup: %v", err)
			}
			dst = res.Page
			if res.InPlace != tc.wantInPlace {
				t.Fatalf("InPlace=%v, want %v", res.InPlace, tc.wantInPlace)
			}
			if res.ChangedParts != want.ChangedParts || res.ReusedParts != want.ReusedParts || res.NeedsReencode != want.NeedsReencode {
				t.Fatalf("metadata mismatch: got %+v want %+v", res, want)
			}
			if !bytes.Equal(res.Page, want.Page) {
				t.Fatalf("UpdateRowsInto page bytes differ from UpdateRows")
			}
			if err := Validate(res.Page); err != nil {
				t.Fatalf("Validate: %v", err)
			}
			allocs := testing.AllocsPerRun(20, func() {
				var e error
				res, e = UpdateRowsInto(dst[:0], enc, tc.updates, &sc)
				if e != nil {
					t.Fatal(e)
				}
				dst = res.Page
			})
			if allocs != 0 {
				t.Fatalf("%s UpdateRowsInto warm allocs=%v, want 0", tc.name, allocs)
			}
			// Verify scratch Reset leaves subsequent calls valid.
			sc.Reset()
			res, err = UpdateRowsInto(dst[:0], enc, tc.updates, &sc)
			if err != nil {
				t.Fatalf("UpdateRowsInto after Reset: %v", err)
			}
			if !bytes.Equal(res.Page, want.Page) {
				t.Fatalf("UpdateRowsInto mismatch after Reset")
			}
		})
	}
}
