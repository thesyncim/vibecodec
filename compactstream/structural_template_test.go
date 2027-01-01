package compactstream

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/thesyncim/vibecodec/structural"
	"github.com/thesyncim/vibecodec/structuralfsst"
	"github.com/thesyncim/vibecodec/tabledict"
)

func makeTemplateCorpus(n int) []struct {
	name string
	rows [][]byte
} {
	urls := make([][]byte, n)
	hosts := make([][]byte, n)
	logs := make([][]byte, n)
	paths := make([][]byte, n)
	arns := make([][]byte, n)
	skus := make([][]byte, n)
	escapes := make([][]byte, n)
	freetext := make([][]byte, n)
	tenants := []string{"acme", "globex", "initech", "umbrella", "stark", "wayne", "cyberdyne", "soylent"}
	methods := []string{"GET", "POST", "PUT", "DELETE"}
	regions := []string{"us-east-1", "us-west-2", "eu-central-1", "ap-northeast-1"}
	levels := []string{"INFO", "WARN", "ERROR"}
	cats := []string{"ELC", "APP", "HOM", "TOY"}
	for i := range n {
		urls[i] = []byte(fmt.Sprintf(`"https://api.%s.example.com/v2/%s/orders/%08d/items/%04d"`, tenants[i%len(tenants)], methods[i%len(methods)], 10000000+i*7, i%250))
		hosts[i] = []byte(fmt.Sprintf(`"svc-%02d.prod.%s.internal.example.net"`, i%16, regions[i%len(regions)]))
		logs[i] = []byte(fmt.Sprintf(`"level=%s status=%d latency_ms=%d req_id=%08x"`, levels[i%len(levels)], 200+(i%5)*100, 10+i%90, uint32(i)*2654435761))
		paths[i] = []byte(fmt.Sprintf(`"/var/log/cluster-%02d/pod-%04d/container.log"`, i%8, i))
		arns[i] = []byte(fmt.Sprintf(`"arn:aws:s3:::%s-bucket-%03d/prefix/%06d.parquet"`, regions[i%len(regions)], i%20, i))
		skus[i] = []byte(fmt.Sprintf(`"SKU-%s-%04d-%02d"`, cats[i%len(cats)], 1000+i, i%32))
		if i%8 == 0 {
			escapes[i] = []byte(`""`)
		} else {
			escapes[i] = []byte(fmt.Sprintf(`"prefix=\"quoted\"\tpath\\dir\\café\nver=%04d"`, i))
		}
		freetext[i] = []byte(fmt.Sprintf(`"%s"`, []string{
			"The quick brown fox jumped over the lazy dog.",
			"Yesterday we hiked up Mount Rainier, enjoying clear skies!",
			"Please remember to buy milk, eggs, bread, and fresh berries.",
			"Quantum entanglement defies classical intuition.",
			"After a long meeting, Alice grabbed espresso and headed home.",
			"Could you review the draft proposal before Friday noon?",
			"Heavy rain flooded downtown streets; trains ran late.",
			"Jazz musicians improvised freely through three shifting tempos.",
		}[i%8]))
	}
	return []struct {
		name string
		rows [][]byte
	}{
		{"urls", urls},
		{"hosts", hosts},
		{"logs", logs},
		{"paths", paths},
		{"arns", arns},
		{"skus", skus},
		{"escapes_utf8_empty_zeros", escapes},
		{"freetext", freetext},
	}
}

func TestCompactStreamStructuralTemplateSelectionAndRatios(t *testing.T) {
	corpus := makeTemplateCorpus(512)
	var sc Scratch
	var fsc structuralfsst.Scratch
	var rawBuf []byte
	for _, tc := range corpus {
		t.Run(tc.name, func(t *testing.T) {
			enc := sc.EncodeInto(tc.rows)
			rawBuf, err := enc.AppendBinary(rawBuf[:0])
			if err != nil {
				t.Fatalf("AppendBinary: %v", err)
			}
			sc.ClearBorrowed()

			// Validate and round-trip every row byte-identically.
			view, err := Open(rawBuf)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			adm, ok := Admitted(rawBuf)
			if !ok {
				t.Fatal("Admitted returned false")
			}
			var got []byte
			for i, want := range tc.rows {
				got, ok = view.AppendValue(got[:0], i)
				if !ok || !bytes.Equal(got, want) {
					t.Fatalf("view row %d: got %q ok=%v want %q", i, got, ok, want)
				}
				got, ok = adm.AppendValue(got[:0], i)
				if !ok || !bytes.Equal(got, want) {
					t.Fatalf("admitted row %d: got %q ok=%v want %q", i, got, ok, want)
				}
			}

			// Compare against StructuralFSST-only size (strictly 0 inflations!).
			inner := make([][]byte, len(tc.rows))
			rawBytes := 0
			for i, r := range tc.rows {
				inner[i] = r[1 : len(r)-1]
				rawBytes += len(r)
			}
			fsstEnc, fsstOK := structuralfsst.EncodeBoundedInto(nil, inner, 1<<20, &fsc)
			fsstStreamBytes := 0
			if fsstOK {
				fsstStreamBytes = compactStreamHeader + len(fsstEnc)
				if len(rawBuf) > fsstStreamBytes {
					t.Fatalf("inflation detected: compactstream=%d > fsst=%d", len(rawBuf), fsstStreamBytes)
				}
			}

			subKind := "-"
			if view.Kind() == KindStructural {
				var col structural.StructuralColumn
				if err := structural.DecodeStructuralColumnInto(&col, view.Data()); err != nil {
					t.Fatalf("decode structural payload: %v", err)
				}
				subKind = col.Kind().String()
			}
			t.Logf("%-24s raw=%5d  fsst=%5d  got=%5d  kind=%d/%s", tc.name, rawBytes, fsstStreamBytes, len(rawBuf), view.Kind(), subKind)
		})
	}
}

func TestCompactStreamStructuralTemplateSkipsFSSTAndDictCompete(t *testing.T) {
	corpus := makeTemplateCorpus(256)
	urls := corpus[0].rows

	// With skipFSST=true, TryEncodeTemplate is skipped (hint says non-structural won).
	var sc Scratch
	sc.SetSkipFSST(true)
	enc := sc.EncodeInto(urls)
	raw, err := enc.AppendBinary(nil)
	if err != nil {
		t.Fatal(err)
	}
	sc.ClearBorrowed()
	view, err := Open(raw)
	if err != nil {
		t.Fatal(err)
	}
	if view.Kind() == KindStructural {
		var col structural.StructuralColumn
		if err := structural.DecodeStructuralColumnInto(&col, view.Data()); err != nil {
			t.Fatal(err)
		}
		if col.Kind() == structural.StructuralTemplate {
			t.Fatalf("skipFSST=true must skip StructuralTemplate, got template")
		}
	}
	// Verify exact round-trip and warm 0 allocs with skipFSST=true.
	var got []byte
	for i, want := range urls {
		var ok bool
		got, ok = view.AppendValue(got[:0], i)
		if !ok || !bytes.Equal(got, want) {
			t.Fatalf("skipFSST row %d: got %q ok=%v want %q", i, got, ok, want)
		}
	}
	if n := testing.AllocsPerRun(20, func() {
		_, _ = sc.tryEncodeStructuralString(urls, 1<<16, false)
		sc.ClearBorrowed()
	}); n != 0 {
		t.Fatalf("skipFSST tryEncodeStructuralString warm allocs=%v, want 0", n)
	}

	// StructuralTimestamp skips TryEncodeTemplate and keeps typed timestamp encoding.
	ts := makeQuotedTimestamps(256)
	sc.SetSkipFSST(false)
	tsEnc := sc.EncodeInto(ts)
	tsRaw, err := tsEnc.AppendBinary(nil)
	if err != nil {
		t.Fatal(err)
	}
	sc.ClearBorrowed()
	tsView, err := Open(tsRaw)
	if err != nil {
		t.Fatal(err)
	}
	if tsView.Kind() != KindStructural {
		t.Fatalf("timestamp kind=%d, want KindStructural", tsView.Kind())
	}
	var tsCol structural.StructuralColumn
	if err := structural.DecodeStructuralColumnInto(&tsCol, tsView.Data()); err != nil {
		t.Fatal(err)
	}
	if tsCol.Kind() != structural.StructuralTimestamp {
		t.Fatalf("timestamp structural kind=%s, want timestamp", tsCol.Kind())
	}
	for i, want := range ts {
		var ok bool
		got, ok = tsView.AppendValue(got[:0], i)
		if !ok || !bytes.Equal(got, want) {
			t.Fatalf("timestamp row %d: got %q ok=%v want %q", i, got, ok, want)
		}
	}
	if n := testing.AllocsPerRun(20, func() {
		e, ok := sc.tryEncodeStructuralString(ts, 1<<16, false)
		if !ok || e.Kind() != KindStructural {
			t.Fatalf("timestamp tryEncodeStructuralString failed: ok=%v", ok)
		}
		sc.ClearBorrowed()
	}); n != 0 {
		t.Fatalf("timestamp tryEncodeStructuralString warm allocs=%v, want 0", n)
	}

	// UUIDv7 and private IPv4 still allow StructuralTemplate to beat binary size.
	uuidV7 := make([][]byte, 512)
	ip4Priv := make([][]byte, 512)
	for i := range 512 {
		uuidV7[i] = fmt.Appendf(nil, `"018f%04x-%04x-7%03x-8%03x-%012x"`, 0x1234+(i>>8), (i&0xff)<<4, i%0x1000, i%0x1000, uint64(i)*0x9e3779b97f4a&0xffffffffffff)
		ip4Priv[i] = fmt.Appendf(nil, `"10.0.%d.%d"`, i/256, i%256)
	}
	for _, tc := range []struct {
		name string
		rows [][]byte
	}{
		{"uuid_v7", uuidV7},
		{"ip4_priv", ip4Priv},
	} {
		e, ok := sc.tryEncodeStructuralString(tc.rows, 1<<16, false)
		if !ok {
			t.Fatalf("%s: expected structural winner", tc.name)
		}
		b, err := e.AppendBinary(nil)
		if err != nil {
			t.Fatal(err)
		}
		sc.ClearBorrowed()
		v, err := Open(b)
		if err != nil {
			t.Fatal(err)
		}
		var col structural.StructuralColumn
		if err := structural.DecodeStructuralColumnInto(&col, v.Data()); err != nil {
			t.Fatal(err)
		}
		if col.Kind() != structural.StructuralTemplate {
			t.Fatalf("%s: got %s, want template (strictly smaller than binary)", tc.name, col.Kind())
		}
		for i, want := range tc.rows {
			got, ok = v.AppendValue(got[:0], i)
			if !ok || !bytes.Equal(got, want) {
				t.Fatalf("%s row %d mismatch: got %q ok=%v want %q", tc.name, i, got, ok, want)
			}
		}
	}

	// Compete against TableDict DictFSST: whichever is strictly smaller wins.
	inner := make([][]byte, len(urls))
	for i, u := range urls {
		inner[i] = u[1 : len(u)-1]
	}
	var tdBuilder tabledict.TableDictBuilder
	var tdSc tabledict.TableDictScratch
	dictID, err := tdBuilder.TrainAndAddFSST(inner, &tdSc)
	if err != nil {
		t.Fatal(err)
	}
	td := tdBuilder.Build()
	dictEnc, err := td.EncodeFSSTColumnInto(nil, dictID, inner, &tdSc)
	if err != nil {
		t.Fatal(err)
	}
	sc.SetSkipFSST(false)
	sc.SetTableDict(td)
	winEnc, ok := sc.tryEncodeStructuralOrDictFSST(urls, 1<<20)
	if !ok {
		t.Fatal("expected winner from tryEncodeStructuralOrDictFSST")
	}
	sc.ClearBorrowed()
	if winEnc.EncodedBytes() > compactStreamHeader+len(dictEnc) {
		t.Fatalf("winner %d larger than dictFSST %d", winEnc.EncodedBytes(), compactStreamHeader+len(dictEnc))
	}
	t.Logf("dictFSST=%d winner=%d (kind=%d)", compactStreamHeader+len(dictEnc), winEnc.EncodedBytes(), winEnc.Kind())
}

func TestCompactStreamStructuralTemplateFailClosed(t *testing.T) {
	urls := makeTemplateCorpus(128)[0].rows
	var sc Scratch
	enc := sc.EncodeInto(urls)
	raw, err := enc.AppendBinary(nil)
	if err != nil {
		t.Fatal(err)
	}
	sc.ClearBorrowed()

	// Verify test payload is indeed StructuralTemplate.
	view, err := Open(raw)
	if err != nil {
		t.Fatal(err)
	}
	var col structural.StructuralColumn
	if err := structural.DecodeStructuralColumnInto(&col, view.Data()); err != nil {
		t.Fatal(err)
	}
	if col.Kind() != structural.StructuralTemplate {
		t.Fatalf("expected StructuralTemplate, got %s", col.Kind())
	}

	// Corrupt payload CRC byte.
	bad := bytes.Clone(raw)
	bad[len(bad)-1] ^= 0x40
	if _, err := Open(bad); err == nil {
		t.Fatal("expected Open to reject corrupted VTP1 payload")
	}
	// Trailing byte inside the framed VTP1 payload (bump header dataLen by 1).
	trailing := append(bytes.Clone(raw), 0x00)
	dataLen := uint16(trailing[10]) | uint16(trailing[11])<<8
	dataLen++
	trailing[10] = byte(dataLen)
	trailing[11] = byte(dataLen >> 8)
	if _, err := Open(trailing); err == nil {
		t.Fatal("expected Open to reject trailing byte inside VTP1 payload")
	}
	// Extra unconsumed byte after the self-delimiting stream is not consumed.
	if v, err := Open(append(bytes.Clone(raw), 0x00)); err != nil || v.Encoded() != len(raw) {
		t.Fatalf("unexpected self-delimiting parse: err=%v encoded=%d want=%d", err, v.Encoded(), len(raw))
	}
}

func TestCompactStreamStructuralTemplateZeroAllocsAndPoolBudget(t *testing.T) {
	urls := makeTemplateCorpus(256)[0].rows
	var sc Scratch
	enc := sc.EncodeInto(urls)
	raw, err := enc.AppendBinary(nil)
	if err != nil {
		t.Fatal(err)
	}
	sc.ClearBorrowed()

	view, err := Open(raw)
	if err != nil {
		t.Fatal(err)
	}
	var col structural.StructuralColumn
	if err := structural.DecodeStructuralColumnInto(&col, view.Data()); err != nil {
		t.Fatal(err)
	}
	if col.Kind() != structural.StructuralTemplate {
		t.Fatalf("expected StructuralTemplate, got %s", col.Kind())
	}

	// Check RetainedBytes of a 4096-row patterned column.
	large := makeTemplateCorpus(MaxStripeRows)[0].rows
	trialSc := new(structural.StructuralScratch)
	largeInner := make([][]byte, len(large))
	for i, r := range large {
		largeInner[i] = r[1 : len(r)-1]
	}
	var dst []byte
	dst, ok := structural.TryEncodeTemplate(dst[:0], largeInner, 1<<20, trialSc)
	if !ok {
		t.Fatal("expected 4096-row URLs to encode as template")
	}
	trialSc.ClearBorrowed()
	t.Logf("4096-row template encoded=%d bytes, StructuralScratch.RetainedBytes()=%d bytes", len(dst), trialSc.RetainedBytes())

	// Warm Open allocs.
	if n := testing.AllocsPerRun(20, func() {
		if _, err := Open(raw); err != nil {
			t.Fatal(err)
		}
	}); n != 0 {
		t.Fatalf("Open warm allocs = %g, want 0", n)
	}

	// Warm AppendValue allocs.
	rowBuf := make([]byte, 0, 256)
	if n := testing.AllocsPerRun(20, func() {
		out, ok := view.AppendValue(rowBuf[:0], 17)
		if !ok || !bytes.Equal(out, urls[17]) {
			t.Fatalf("AppendValue mismatch: got %q ok=%v", out, ok)
		}
	}); n != 0 {
		t.Fatalf("AppendValue warm allocs = %g, want 0", n)
	}

	// Warm tryEncodeStructuralString allocs.
	if n := testing.AllocsPerRun(20, func() {
		got, ok := sc.tryEncodeStructuralString(urls, 1<<16, false)
		if !ok || got.Kind() != KindStructural {
			t.Fatalf("tryEncodeStructuralString failed: ok=%v", ok)
		}
		sc.ClearBorrowed()
	}); n != 0 {
		t.Fatalf("tryEncodeStructuralString warm allocs = %g, want 0", n)
	}
}

func TestTryEncodeStructuralStringTemplateLosesSmallCandBufZeroAllocs(t *testing.T) {
	urls := makeTemplateCorpus(256)[0].rows
	inner := make([][]byte, len(urls))
	for i, u := range urls {
		inner[i] = u[1 : len(u)-1]
	}
	trialSc := acquireStructural()
	full, ok := structural.TryEncodeTemplate(nil, inner, 1<<16, trialSc)
	if !ok {
		releaseStructural(trialSc)
		t.Fatal("expected template to encode urls")
	}
	losingLimit := compactStreamHeader + len(full)
	tiny := make([]byte, 0, 16)
	trialSc.SetCandBuf(tiny[:0])
	releaseStructural(trialSc)

	var sc Scratch
	// Warmup once so structuralBuf / fsst scratch are retained.
	if _, ok := sc.tryEncodeStructuralString(urls, losingLimit, false); ok {
		t.Fatalf("expected tryEncodeStructuralString to reject at losingLimit=%d", losingLimit)
	}
	sc.ClearBorrowed()

	for _, tc := range []struct {
		name string
		buf  []byte
	}{
		{"nil_candbuf", nil},
		{"tiny_candbuf", tiny},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := acquireStructural()
			p.SetCandBuf(tc.buf)
			releaseStructural(p)

			allocs := testing.AllocsPerRun(20, func() {
				if _, ok := sc.tryEncodeStructuralString(urls, losingLimit, false); ok {
					t.Fatalf("expected rejection at losingLimit=%d", losingLimit)
				}
				sc.ClearBorrowed()
			})
			if allocs != 0 {
				t.Fatalf("%s tryEncodeStructuralString losing template warm allocs=%v, want 0", tc.name, allocs)
			}
		})
	}
}

func TestCompactStreamStructuralTemplateSpellingEqual(t *testing.T) {
	corpus := makeTemplateCorpus(512)
	for _, tc := range []struct {
		name string
		rows [][]byte
	}{
		{"urls", corpus[0].rows},
		{"escapes_utf8_empty_zeros", corpus[6].rows},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sc Scratch
			enc := sc.EncodeInto(tc.rows)
			raw, err := enc.AppendBinary(nil)
			if err != nil {
				t.Fatalf("AppendBinary: %v", err)
			}
			sc.ClearBorrowed()

			view, err := Open(raw)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			if view.Kind() != KindStructural {
				t.Fatalf("got kind %d, want KindStructural", view.Kind())
			}
			var col structural.StructuralColumn
			if err := structural.DecodeStructuralColumnAdmittedInto(&col, view.Data()); err != nil {
				t.Fatalf("decode structural: %v", err)
			}
			if col.Kind() != structural.StructuralTemplate {
				t.Fatalf("got structural kind %s, want template", col.Kind())
			}

			// Count exact ground-truth matches for multiple needles.
			needles := [][]byte{
				tc.rows[0],
				tc.rows[17],
				[]byte(`"definitely-missing-needle"`),
				[]byte(`""`),
			}
			var scratch []byte
			for _, needle := range needles {
				want := 0
				for _, r := range tc.rows {
					if bytes.Equal(r, needle) {
						want++
					}
				}
				var got int
				var ok bool
				got, scratch, ok = view.SpellingEqual(needle, scratch)
				if !ok {
					t.Fatalf("SpellingEqual(%s): supported=false, want true", needle)
				}
				if got != want {
					t.Fatalf("SpellingEqual(%s): got=%d, want=%d", needle, got, want)
				}
			}

			// Non-quoted needle must return supported=false.
			if _, _, ok := view.SpellingEqual([]byte(`123`), scratch); ok {
				t.Fatal("SpellingEqual(123): expected supported=false for non-quoted needle")
			}

			// Zero-alloc warm path.
			wantMatch := 0
			matchNeedle := tc.rows[17]
			for _, r := range tc.rows {
				if bytes.Equal(r, matchNeedle) {
					wantMatch++
				}
			}
			allocs := testing.AllocsPerRun(20, func() {
				var got int
				var ok bool
				got, scratch, ok = view.SpellingEqual(matchNeedle, scratch)
				if !ok || got != wantMatch {
					t.Fatalf("SpellingEqual warm: got=%d ok=%v want=%d", got, ok, wantMatch)
				}
			})
			if allocs != 0 {
				t.Fatalf("SpellingEqual warm allocs=%v, want 0", allocs)
			}
		})
	}
}

func makeQuotedTimestamps(n int) [][]byte {
	rows := make([][]byte, n)
	for i := range n {
		rows[i] = fmt.Appendf(nil, `"2026-03-14T%02d:%02d:%02dZ"`, (i/3600)%24, (i/60)%60, i%60)
	}
	return rows
}

func BenchmarkTryEncodeStructuralString_SkipFSST_URLs(b *testing.B) {
	urls := makeTemplateCorpus(512)[0].rows
	var sc Scratch
	sc.SetSkipFSST(true)
	_, _ = sc.tryEncodeStructuralString(urls, 1<<16, false)
	sc.ClearBorrowed()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_, _ = sc.tryEncodeStructuralString(urls, 1<<16, false)
		sc.ClearBorrowed()
	}
}

func BenchmarkTryEncodeStructuralString_SkipFSST_FreeText(b *testing.B) {
	freetext := makeTemplateCorpus(512)[7].rows
	var sc Scratch
	sc.SetSkipFSST(true)
	_, _ = sc.tryEncodeStructuralString(freetext, 1<<16, false)
	sc.ClearBorrowed()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_, _ = sc.tryEncodeStructuralString(freetext, 1<<16, false)
		sc.ClearBorrowed()
	}
}

func BenchmarkTryEncodeStructuralString_Timestamp(b *testing.B) {
	ts := makeQuotedTimestamps(512)
	var sc Scratch
	_, _ = sc.tryEncodeStructuralString(ts, 1<<16, false)
	sc.ClearBorrowed()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_, _ = sc.tryEncodeStructuralString(ts, 1<<16, false)
		sc.ClearBorrowed()
	}
}

func BenchmarkAppendValue_Sequential_UUID_200k(b *testing.B) {
	const rowsN = 2000
	rows := make([][]byte, rowsN)
	for i := range rowsN {
		rows[i] = fmt.Appendf(nil, `"%08x-%04x-4%03x-8%03x-%012x"`, uint32(i)*2654435761, (i*17)&0xffff, (i*31)&0xfff, (i*13)&0xfff, uint64(i)*0x9e3779b97f4a&0xffffffffffff)
	}
	var sc Scratch
	enc := sc.EncodeInto(rows)
	raw, err := enc.AppendBinary(nil)
	if err != nil {
		b.Fatal(err)
	}
	sc.ClearBorrowed()
	view, err := Open(raw)
	if err != nil {
		b.Fatal(err)
	}
	var dst []byte
	dst, _ = view.AppendValue(dst[:0], 0)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		for pass := range 100 {
			_ = pass
			for r := range rowsN {
				var ok bool
				dst, ok = view.AppendValue(dst[:0], r)
				if !ok {
					b.Fatal("AppendValue failed")
				}
			}
		}
	}
}

func BenchmarkAppendValue_Sequential_Template_200k(b *testing.B) {
	const rowsN = 2000
	rows := makeTemplateCorpus(rowsN)[0].rows
	var sc Scratch
	enc := sc.EncodeInto(rows)
	raw, err := enc.AppendBinary(nil)
	if err != nil {
		b.Fatal(err)
	}
	sc.ClearBorrowed()
	view, err := Open(raw)
	if err != nil {
		b.Fatal(err)
	}
	var dst []byte
	dst, _ = view.AppendValue(dst[:0], 0)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		for pass := range 100 {
			_ = pass
			for r := range rowsN {
				var ok bool
				dst, ok = view.AppendValue(dst[:0], r)
				if !ok {
					b.Fatal("AppendValue failed")
				}
			}
		}
	}
}
