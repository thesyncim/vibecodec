package structural

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"testing"
	"unsafe"

	"github.com/thesyncim/vibecodec/templatepage"
)

func makePatternedURLRows(n int) [][]byte {
	rows := make([][]byte, n)
	tenants := []string{"acme", "globex", "initech", "umbrella", "stark", "wayne", "cyberdyne", "soylent"}
	methods := []string{"GET", "POST", "PUT", "DELETE"}
	for i := range n {
		rows[i] = []byte(fmt.Sprintf(
			"https://api.%s.example.com/v2/%s/orders/%08d/items/%04d",
			tenants[i%len(tenants)],
			methods[i%len(methods)],
			10000000+i*7,
			i%250,
		))
	}
	return rows
}

func TestStructuralTemplateKindAndRoundTrip(t *testing.T) {
	if StructuralTemplate != StructuralVRT1+1 {
		t.Fatalf("StructuralTemplate = %d, want %d (right after StructuralVRT1)", StructuralTemplate, StructuralVRT1+1)
	}
	if got := StructuralTemplate.String(); got != "template" {
		t.Fatalf("StructuralTemplate.String() = %q, want %q", got, "template")
	}

	families := []struct {
		name string
		rows [][]byte
	}{
		{
			name: "urls",
			rows: makePatternedURLRows(256),
		},
		{
			name: "hosts",
			rows: func() [][]byte {
				out := make([][]byte, 256)
				regions := []string{"us-east-1", "us-west-2", "eu-central-1", "ap-northeast-1"}
				for i := range out {
					out[i] = []byte(fmt.Sprintf("svc-%02d.prod.%s.internal.example.net", i%16, regions[i%len(regions)]))
				}
				return out
			}(),
		},
		{
			name: "logs",
			rows: func() [][]byte {
				out := make([][]byte, 256)
				levels := []string{"INFO", "WARN", "ERROR"}
				for i := range out {
					out[i] = []byte(fmt.Sprintf("level=%s status=%d latency_ms=%d req_id=%08x", levels[i%len(levels)], 200+(i%5)*100, 10+i%90, i*2654435761))
				}
				return out
			}(),
		},
		{
			name: "paths",
			rows: func() [][]byte {
				out := make([][]byte, 256)
				for i := range out {
					out[i] = []byte(fmt.Sprintf("/var/log/cluster-%02d/pod-%04d/container.log", i%8, i))
				}
				return out
			}(),
		},
		{
			name: "arns",
			rows: func() [][]byte {
				out := make([][]byte, 256)
				regions := []string{"us-east-1", "us-west-2", "eu-west-1"}
				for i := range out {
					out[i] = []byte(fmt.Sprintf("arn:aws:s3:::%s-bucket-%03d/prefix/%06d.parquet", regions[i%len(regions)], i%20, i))
				}
				return out
			}(),
		},
		{
			name: "skus",
			rows: func() [][]byte {
				out := make([][]byte, 256)
				cats := []string{"ELC", "APP", "HOM", "TOY"}
				for i := range out {
					out[i] = []byte(fmt.Sprintf("SKU-%s-%04d-%02d", cats[i%len(cats)], 1000+i, i%32))
				}
				return out
			}(),
		},
		{
			name: "json_escapes_utf8_empty_leading_zeros",
			rows: func() [][]byte {
				out := make([][]byte, 128)
				for i := range out {
					switch i % 8 {
					case 0:
						out[i] = nil
					default:
						out[i] = []byte(fmt.Sprintf(`prefix=\"quoted\"\tpath\\dir\\café\nver=%04d`, i))
					}
				}
				return out
			}(),
		},
	}

	var sc StructuralScratch
	var rawBuf []byte
	for _, tc := range families {
		t.Run(tc.name, func(t *testing.T) {
			rawBuf = encodeRawStructural(rawBuf[:0], tc.rows)
			enc, ok := TryEncodeTemplate(nil, tc.rows, len(rawBuf), &sc)
			if !ok {
				t.Fatalf("expected TryEncodeTemplate to beat raw (%d bytes)", len(rawBuf))
			}
			if len(enc) >= len(rawBuf) {
				t.Fatalf("size gate violated: enc=%d raw=%d", len(enc), len(rawBuf))
			}

			var col StructuralColumn
			if err := DecodeStructuralColumnInto(&col, enc); err != nil {
				t.Fatalf("DecodeStructuralColumnInto: %v", err)
			}
			if col.Kind() != StructuralTemplate || col.Len() != len(tc.rows) {
				t.Fatalf("unexpected header: kind=%s len=%d", col.Kind(), col.Len())
			}
			pg, ok := col.TemplatePage()
			if !ok || pg == nil || pg.RowCount() != len(tc.rows) {
				t.Fatalf("TemplatePage() failed: ok=%v pg=%v", ok, pg)
			}

			// Verify DecodeRow appends (does not clobber prefix) and RowLen matches.
			var buf []byte
			for i, want := range tc.rows {
				n, ok := col.RowLen(i)
				if !ok || n != len(want) {
					t.Fatalf("RowLen(%d) = (%d, %v), want (%d, true)", i, n, ok, len(want))
				}
				buf = append(buf[:0], '"')
				var err error
				buf, err = col.DecodeRow(buf, i)
				if err != nil {
					t.Fatalf("DecodeRow(%d): %v", i, err)
				}
				buf = append(buf, '"')
				if len(buf) != len(want)+2 || buf[0] != '"' || buf[len(buf)-1] != '"' || !bytes.Equal(buf[1:len(buf)-1], want) {
					t.Fatalf("row %d mismatch: got %q want %q", i, buf, want)
				}
			}

			// Verify DecodeAllInto matches every row.
			_, all, err := col.DecodeAllInto(nil, nil, &sc)
			if err != nil {
				t.Fatalf("DecodeAllInto: %v", err)
			}
			if len(all) != len(tc.rows) {
				t.Fatalf("DecodeAllInto len=%d want=%d", len(all), len(tc.rows))
			}
			for i, want := range tc.rows {
				if !bytes.Equal(all[i], want) {
					t.Fatalf("DecodeAllInto row %d: got %q want %q", i, all[i], want)
				}
			}

			// Verify DecodeStructuralColumnAdmittedInto also succeeds and matches.
			var adm StructuralColumn
			if err := DecodeStructuralColumnAdmittedInto(&adm, enc); err != nil {
				t.Fatalf("DecodeStructuralColumnAdmittedInto: %v", err)
			}
			if pg2, ok := adm.TemplatePage(); !ok || pg2.RowCount() != len(tc.rows) {
				t.Fatalf("admitted TemplatePage mismatch")
			}

			// Non-template column returns (nil, false) for TemplatePage().
			rawCol, err := DecodeStructuralColumn(rawBuf)
			if err != nil {
				t.Fatalf("DecodeStructuralColumn(raw): %v", err)
			}
			if p, ok := rawCol.TemplatePage(); ok || p != nil {
				t.Fatalf("raw column unexpectedly returned TemplatePage")
			}
		})
	}
}

func TestStructuralTemplateLargeDecodeAll(t *testing.T) {
	rows := makePatternedURLRows(4200)
	var sc StructuralScratch
	raw := encodeRawStructural(nil, rows)
	enc, ok := TryEncodeTemplate(nil, rows, len(raw), &sc)
	if !ok {
		t.Fatal("expected template encoding for 4200 URL rows")
	}
	var col StructuralColumn
	if err := DecodeStructuralColumnInto(&col, enc); err != nil {
		t.Fatalf("DecodeStructuralColumnInto: %v", err)
	}
	_, all, err := col.DecodeAllInto(nil, nil, &sc)
	if err != nil {
		t.Fatalf("DecodeAllInto(>4096): %v", err)
	}
	for i, want := range rows {
		if !bytes.Equal(all[i], want) {
			t.Fatalf("row %d: got %q want %q", i, all[i], want)
		}
	}
}

func TestStructuralTemplateSizeGateAndFreeTextBailout(t *testing.T) {
	rows := makePatternedURLRows(128)
	var sc StructuralScratch
	raw := encodeRawStructural(nil, rows)
	enc, ok := TryEncodeTemplate(nil, rows, len(raw), &sc)
	if !ok {
		t.Fatal("expected template encoding to succeed")
	}
	// Exact size limit must be rejected (strictly smaller than limit).
	prefix := []byte("keep")
	dst := append([]byte(nil), prefix...)
	got, ok := TryEncodeTemplate(dst, rows, len(enc), &sc)
	if ok || !bytes.Equal(got, prefix) {
		t.Fatalf("expected reject at exact limit with prefix: ok=%v got=%q", ok, got)
	}
	got, ok = TryEncodeTemplate(nil, rows, len(enc), &sc)
	if ok || len(got) != 0 {
		t.Fatalf("expected reject at exact total limit %d: ok=%v len=%d", len(enc), ok, len(got))
	}
	// One byte above exact encoded size must succeed (baseline field in VTP1 header reflects new limit).
	got, ok = TryEncodeTemplate(nil, rows, len(enc)+1, &sc)
	if !ok || len(got) != len(enc) {
		t.Fatalf("expected accept at limit %d: ok=%v len=%d want=%d", len(enc)+1, ok, len(got), len(enc))
	}
	var col StructuralColumn
	if err := DecodeStructuralColumnInto(&col, got); err != nil {
		t.Fatalf("DecodeStructuralColumnInto(tight): %v", err)
	}
	if pg, ok := col.TemplatePage(); !ok || pg.OrigBaselineBytes() != len(enc)+1-structuralHdrLen {
		t.Fatalf("unexpected OrigBaselineBytes: ok=%v got=%d want=%d", ok, pg.OrigBaselineBytes(), len(enc)+1-structuralHdrLen)
	}

	// Unstructured free text with varying shapes must bail out cleanly.
	prose := [][]byte{
		[]byte("The quick brown fox jumped over the lazy dog."),
		[]byte("Yesterday we hiked up Mount Rainier, enjoying clear skies!"),
		[]byte("Please remember to buy milk, eggs, bread, and fresh berries."),
		[]byte("Quantum entanglement defies classical intuition."),
		[]byte("After a long meeting, Alice grabbed espresso and headed home."),
		[]byte("Could you review the draft proposal before Friday noon?"),
		[]byte("Heavy rain flooded downtown streets; trains ran late."),
		[]byte("Jazz musicians improvised freely through three shifting tempos."),
		[]byte("My cat refuses to sleep anywhere except on warm laptops."),
		[]byte("Solar panels generated record output across the southwest."),
		[]byte("Wait: did the baker forget the cinnamon rolls again?"),
		[]byte("Archaeologists uncovered pottery shards dating back millennia."),
		[]byte("Fog rolled silently beneath the suspension bridge at dawn."),
		[]byte("Cooking ramen from scratch takes patience and good broth."),
		[]byte("Books stacked neatly beside the oak desk smelled of cedar."),
		[]byte("Thunder echoed briefly; then the summer night grew calm."),
	}
	if _, ok := TryEncodeTemplate(nil, prose, 1<<20, &sc); ok {
		t.Fatal("expected free text to bail out")
	}
}

func TestStructuralTemplateFailClosedValidation(t *testing.T) {
	rows := makePatternedURLRows(64)
	var sc StructuralScratch
	raw := encodeRawStructural(nil, rows)
	enc, ok := TryEncodeTemplate(nil, rows, len(raw), &sc)
	if !ok {
		t.Fatal("expected template encoding")
	}

	// 1. Trailing garbage byte.
	trailing := append(bytes.Clone(enc), 0x00)
	var col StructuralColumn
	if err := DecodeStructuralColumnInto(&col, trailing); err == nil {
		t.Fatal("expected error for trailing garbage")
	}
	if err := DecodeStructuralColumnAdmittedInto(&col, trailing); err == nil {
		t.Fatal("expected admitted error for trailing garbage")
	}

	// 2. Truncated body.
	if err := DecodeStructuralColumnInto(&col, enc[:len(enc)-1]); err == nil {
		t.Fatal("expected error for truncated body")
	}
	if err := DecodeStructuralColumnInto(&col, enc[:structuralHdrLen+4]); err == nil {
		t.Fatal("expected error for truncated header")
	}

	// 3. Mismatched VS header row count vs VTP1 page row count.
	badRows := bytes.Clone(enc)
	binary.LittleEndian.PutUint32(badRows[4:8], uint32(len(rows)+1))
	if err := DecodeStructuralColumnInto(&col, badRows); err == nil {
		t.Fatal("expected error for row count mismatch")
	}
	if err := DecodeStructuralColumnAdmittedInto(&col, badRows); err == nil {
		t.Fatal("expected admitted error for row count mismatch")
	}

	// 4. Bit flip inside VTP1 payload (CRC failure).
	corrupt := bytes.Clone(enc)
	corrupt[len(corrupt)-1] ^= 0x01
	if err := DecodeStructuralColumnInto(&col, corrupt); err == nil {
		t.Fatal("expected error for bit flip")
	}

	// 5. VTP1 page with NULL rows must be rejected by StructuralColumn.
	nulls := make([]uint64, templatepage.BitsetWords(len(rows)))
	nulls[0] |= 1
	nullPage, err := templatepage.Encode(rows, nulls, templatepage.Options{BaselineBytes: len(raw) * 2})
	if err != nil {
		t.Fatalf("templatepage.Encode with null: %v", err)
	}
	nullFrame := appendStructuralHeader(nil, StructuralTemplate, len(rows))
	nullFrame = append(nullFrame, nullPage...)
	if err := DecodeStructuralColumnInto(&col, nullFrame); err == nil {
		t.Fatal("expected error for null-bearing VTP1 payload")
	}
}

func TestUpdateTemplateColumnInto(t *testing.T) {
	rows := makePatternedURLRows(128)
	var sc StructuralScratch
	raw := encodeRawStructural(nil, rows)
	enc, ok := TryEncodeTemplate(nil, rows, len(raw), &sc)
	if !ok {
		t.Fatal("expected template encoding")
	}
	origCopy := bytes.Clone(enc)

	// 1. In-place fixed-size update within existing bit-width / dictionary.
	var usc templatepage.UpdateScratch
	dst := make([]byte, 0, len(enc)+4096)
	want1 := []byte("https://api.globex.example.com/v2/POST/orders/10000042/items/0009")
	res1, err := UpdateTemplateColumnInto(dst, enc, []templatepage.RowUpdate{
		{Row: 0, Value: want1},
	}, &usc)
	if err != nil {
		t.Fatalf("UpdateTemplateColumnInto in-place: %v", err)
	}
	if !res1.InPlace || res1.NeedsReencode {
		t.Fatalf("expected in-place update without reencode: %+v", res1)
	}
	if !bytes.Equal(enc, origCopy) {
		t.Fatal("source buffer mutated")
	}
	var col StructuralColumn
	if err := DecodeStructuralColumnInto(&col, res1.Page); err != nil {
		t.Fatalf("decode updated page: %v", err)
	}
	got, err := col.DecodeRow(nil, 0)
	if err != nil || !bytes.Equal(got, want1) {
		t.Fatalf("row 0 after update: got %q err %v, want %q", got, err, want1)
	}
	// Spot-check untouched row.
	got1, err := col.DecodeRow(nil, 1)
	if err != nil || !bytes.Equal(got1, rows[1]) {
		t.Fatalf("row 1 changed unexpectedly: got %q want %q", got1, rows[1])
	}

	// 2. Growth triggering rewrite + NeedsReencode (>75% of original savings).
	updates := make([]templatepage.RowUpdate, 64)
	for i := range updates {
		updates[i] = templatepage.RowUpdate{
			Row:   i,
			Value: []byte(fmt.Sprintf("completely-different-long-payload-row-%04d-%s", i, bytes.Repeat([]byte("x"), 64))),
		}
	}
	res2, err := UpdateTemplateColumnInto(nil, enc, updates, &usc)
	if err != nil {
		t.Fatalf("UpdateTemplateColumnInto rewrite: %v", err)
	}
	if !res2.NeedsReencode {
		t.Fatalf("expected NeedsReencode after large growth: %+v", res2)
	}
	if err := DecodeStructuralColumnInto(&col, res2.Page); err != nil {
		t.Fatalf("decode rewritten page: %v", err)
	}
	for _, u := range updates {
		b, err := col.DecodeRow(nil, u.Row)
		if err != nil || !bytes.Equal(b, u.Value) {
			t.Fatalf("rewritten row %d mismatch: got %q err %v want %q", u.Row, b, err, u.Value)
		}
	}

	// 3. Error cases: null update, wrong kind, corrupt header, row count mismatch.
	if _, err := UpdateTemplateColumnInto(nil, enc, []templatepage.RowUpdate{{Row: 0, IsNull: true}}, &usc); err == nil {
		t.Fatal("expected error for null row update")
	}
	if _, err := UpdateTemplateColumnInto(nil, raw, nil, &usc); err != ErrStructuralWrongKind {
		t.Fatalf("wrong kind err = %v, want ErrStructuralWrongKind", err)
	}
	if _, err := UpdateTemplateColumnInto(nil, []byte("bad"), nil, &usc); err != ErrStructuralCorrupt {
		t.Fatalf("corrupt header err = %v, want ErrStructuralCorrupt", err)
	}
	badRows := bytes.Clone(enc)
	binary.LittleEndian.PutUint32(badRows[4:8], uint32(len(rows)+1))
	if _, err := UpdateTemplateColumnInto(nil, badRows, nil, &usc); err != ErrStructuralCorrupt {
		t.Fatalf("row count mismatch err = %v, want ErrStructuralCorrupt", err)
	}
}

func TestStructuralTemplateZeroAllocsWarm(t *testing.T) {
	rows := makePatternedURLRows(256)
	var sc StructuralScratch
	raw := encodeRawStructural(nil, rows)
	encBuf := make([]byte, 0, len(raw))
	enc, ok := TryEncodeTemplate(encBuf[:0], rows, len(raw), &sc)
	if !ok {
		t.Fatal("expected template encoding")
	}
	encCopy := bytes.Clone(enc)

	// 1. TryEncodeTemplate warm.
	if n := testing.AllocsPerRun(20, func() {
		out, ok := TryEncodeTemplate(encBuf[:0], rows, len(raw), &sc)
		if !ok || len(out) != len(encCopy) {
			t.Fatalf("TryEncodeTemplate failed: ok=%v len=%d", ok, len(out))
		}
	}); n != 0 {
		t.Fatalf("TryEncodeTemplate warm allocs = %g, want 0", n)
	}

	// 2. DecodeStructuralColumnInto & AdmittedInto warm.
	var col StructuralColumn
	if err := DecodeStructuralColumnInto(&col, encCopy); err != nil {
		t.Fatal(err)
	}
	if n := testing.AllocsPerRun(20, func() {
		if err := DecodeStructuralColumnInto(&col, encCopy); err != nil {
			t.Fatal(err)
		}
	}); n != 0 {
		t.Fatalf("DecodeStructuralColumnInto warm allocs = %g, want 0", n)
	}
	if n := testing.AllocsPerRun(20, func() {
		if err := DecodeStructuralColumnAdmittedInto(&col, encCopy); err != nil {
			t.Fatal(err)
		}
	}); n != 0 {
		t.Fatalf("DecodeStructuralColumnAdmittedInto warm allocs = %g, want 0", n)
	}

	// 3. DecodeRow & RowLen warm.
	rowBuf := make([]byte, 0, 256)
	if n := testing.AllocsPerRun(20, func() {
		l, ok := col.RowLen(17)
		if !ok || l != len(rows[17]) {
			t.Fatal("RowLen mismatch")
		}
		got, err := col.DecodeRow(rowBuf[:0], 17)
		if err != nil || len(got) != len(rows[17]) {
			t.Fatal("DecodeRow mismatch")
		}
	}); n != 0 {
		t.Fatalf("DecodeRow/RowLen warm allocs = %g, want 0", n)
	}

	// 4. DecodeAllInto warm.
	arena := make([]byte, 0, 64<<10)
	outSlices := make([][]byte, 0, len(rows))
	var err error
	arena, outSlices, err = col.DecodeAllInto(arena[:0], outSlices[:0], &sc)
	if err != nil {
		t.Fatal(err)
	}
	if n := testing.AllocsPerRun(20, func() {
		var err error
		arena, outSlices, err = col.DecodeAllInto(arena[:0], outSlices[:0], &sc)
		if err != nil || len(outSlices) != len(rows) {
			t.Fatal("DecodeAllInto failed")
		}
	}); n != 0 {
		t.Fatalf("DecodeAllInto warm allocs = %g, want 0", n)
	}

	// 5. TemplatePage().EvalPredicate warm.
	pg, ok := col.TemplatePage()
	if !ok {
		t.Fatal("missing TemplatePage")
	}
	pred := templatepage.Eq(rows[42])
	bits := make([]uint64, templatepage.BitsetWords(len(rows)))
	var fsc templatepage.FilterScratch
	if _, err := pg.EvalPredicate(pred, bits, &fsc); err != nil {
		t.Fatal(err)
	}
	if n := testing.AllocsPerRun(20, func() {
		if _, err := pg.EvalPredicate(pred, bits, &fsc); err != nil {
			t.Fatal(err)
		}
	}); n != 0 {
		t.Fatalf("TemplatePage.EvalPredicate warm allocs = %g, want 0", n)
	}

	// 6. UpdateTemplateColumnInto (in-place) warm.
	var usc templatepage.UpdateScratch
	updDst := make([]byte, 0, len(encCopy)+128)
	upd := []templatepage.RowUpdate{{Row: 0, Value: []byte("https://api.globex.example.com/v2/POST/orders/10000042/items/0009")}}
	if _, err := UpdateTemplateColumnInto(updDst, encCopy, upd, &usc); err != nil {
		t.Fatal(err)
	}
	if n := testing.AllocsPerRun(20, func() {
		res, err := UpdateTemplateColumnInto(updDst, encCopy, upd, &usc)
		if err != nil || !res.InPlace {
			t.Fatalf("UpdateTemplateColumnInto failed: err=%v res=%+v", err, res)
		}
	}); n != 0 {
		t.Fatalf("UpdateTemplateColumnInto warm allocs = %g, want 0", n)
	}

	// 7. ClearBorrowed clears input refs while retaining capacity.
	sc.ClearBorrowed()
	if sc.RetainedBytes() == 0 {
		t.Fatal("expected non-zero RetainedBytes after warm template encode")
	}
	if sc.Template() == nil {
		t.Fatal("Template() returned nil")
	}
}

func TestTryEncodeTemplateTinyDstSizeGateZeroAllocs(t *testing.T) {
	rows := makePatternedURLRows(256)
	raw := 0
	for _, r := range rows {
		raw += len(r)
	}
	var sc StructuralScratch
	full, ok := TryEncodeTemplate(nil, rows, raw, &sc)
	if !ok || len(full) <= structuralHdrLen+templatepage.HeaderSize {
		t.Fatalf("size probe failed: ok=%v len=%d", ok, len(full))
	}
	losingLimit := len(full)
	tinyDst := make([]byte, 0, 16)
	for _, tc := range []struct {
		name string
		dst  []byte
	}{
		{"nil_dst", nil},
		{"tiny_dst", tinyDst},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if out, ok := TryEncodeTemplate(tc.dst, rows, losingLimit, &sc); ok || len(out) != 0 {
				t.Fatalf("warmup: ok=%v len=%d", ok, len(out))
			}
			allocs := testing.AllocsPerRun(20, func() {
				out, ok := TryEncodeTemplate(tc.dst, rows, losingLimit, &sc)
				if ok || len(out) != 0 {
					t.Fatalf("ok=%v len=%d", ok, len(out))
				}
			})
			if allocs != 0 {
				t.Fatalf("%s TryEncodeTemplate losing size-gate warm allocs=%v, want 0", tc.name, allocs)
			}
		})
	}
}

func TestStructuralColumnSizeAndAppendAdmittedRow(t *testing.T) {
	sz := unsafe.Sizeof(StructuralColumn{})
	t.Logf("structural.StructuralColumn size = %d bytes", sz)
	if sz > 8192 {
		t.Fatalf("StructuralColumn grew to %d bytes (limit 8192 B)", sz)
	}

	var sc StructuralScratch
	cases := []struct {
		name string
		rows [][]byte
		enc  func() ([]byte, bool)
	}{
		{
			name: "template",
			rows: makePatternedURLRows(64),
			enc: func() ([]byte, bool) {
				r := makePatternedURLRows(64)
				return TryEncodeTemplate(nil, r, 1<<20, &sc)
			},
		},
		{
			name: "timestamp",
			rows: func() [][]byte {
				out := make([][]byte, 64)
				for i := range out {
					out[i] = fmt.Appendf(nil, "2026-03-14T%02d:%02d:%02dZ", (i/3600)%24, (i/60)%60, i%60)
				}
				return out
			}(),
			enc: func() ([]byte, bool) {
				out := make([][]byte, 64)
				for i := range out {
					out[i] = fmt.Appendf(nil, "2026-03-14T%02d:%02d:%02dZ", (i/3600)%24, (i/60)%60, i%60)
				}
				return TryEncodeTimestamps(nil, out, &sc)
			},
		},
		{
			name: "uuid",
			rows: func() [][]byte {
				out := make([][]byte, 64)
				for i := range out {
					out[i] = fmt.Appendf(nil, "550e8400-e29b-41d4-a716-%012x", i)
				}
				return out
			}(),
			enc: func() ([]byte, bool) {
				out := make([][]byte, 64)
				for i := range out {
					out[i] = fmt.Appendf(nil, "550e8400-e29b-41d4-a716-%012x", i)
				}
				return TryEncodeUUIDs(nil, out, &sc)
			},
		},
		{
			name: "ip4",
			rows: func() [][]byte {
				out := make([][]byte, 64)
				for i := range out {
					out[i] = fmt.Appendf(nil, "10.0.%d.%d", i/16, i%16)
				}
				return out
			}(),
			enc: func() ([]byte, bool) {
				out := make([][]byte, 64)
				for i := range out {
					out[i] = fmt.Appendf(nil, "10.0.%d.%d", i/16, i%16)
				}
				return TryEncodeIPs(nil, out, &sc)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			enc, ok := tc.enc()
			if !ok {
				t.Fatalf("encode %s failed", tc.name)
			}
			buf := make([]byte, 0, 128)
			for i, want := range tc.rows {
				var err error
				buf, err = AppendAdmittedRow(buf[:0], enc, i)
				if err != nil || !bytes.Equal(buf, want) {
					t.Fatalf("row %d: got %q err=%v want %q", i, buf, err, want)
				}
			}
			allocs := testing.AllocsPerRun(50, func() {
				var err error
				buf, err = AppendAdmittedRow(buf[:0], enc, 17)
				if err != nil {
					t.Fatal(err)
				}
			})
			if allocs != 0 {
				t.Fatalf("AppendAdmittedRow(%s) warm allocs=%v, want 0", tc.name, allocs)
			}
		})
	}
}
