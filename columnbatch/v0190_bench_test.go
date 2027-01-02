package columnbatch

import (
	"fmt"
	"testing"
)

func buildBenchUUIDCol(rows int, upper bool, mixed bool) Column {
	var col Column
	col.Init(ColSpec{Name: "id", Type: TypeBytes})
	hex := "0123456789abcdef"
	upperHex := "0123456789ABCDEF"
	var buf [36]byte
	buf[8], buf[13], buf[18], buf[23] = '-', '-', '-', '-'
	for i := range rows {
		tbl := hex
		if upper || (mixed && (i&1) == 1) {
			tbl = upperHex
		}
		x := uint64(i)*0x9e3779b97f4a7c15 + 0x123456789abcdef0
		y := uint64(i)*0xbf58476d1ce4e5b9 + 0xfedcba9876543210
		pos := 0
		for j := range 16 {
			if pos == 8 || pos == 13 || pos == 18 || pos == 23 {
				pos++
			}
			buf[pos] = tbl[(x>>(60-4*uint(j)))&0xF]
			pos++
		}
		for j := range 16 {
			if pos == 8 || pos == 13 || pos == 18 || pos == 23 {
				pos++
			}
			buf[pos] = tbl[(y>>(60-4*uint(j)))&0xF]
			pos++
		}
		col.AppendBytes(buf[:])
	}
	return col
}

func buildBenchFSSTCol(rows int) Column {
	var col Column
	col.Init(ColSpec{Name: "msg", Type: TypeBytes})
	services := []string{"auth-gateway", "billing-worker", "order-service", "inventory-api", "search-indexer", "notify-mailer"}
	levels := []string{"INFO", "WARN", "ERROR", "DEBUG"}
	regions := []string{"us-east-1", "us-west-2", "eu-central-1", "ap-northeast-1"}
	paths := []string{"/v2/checkout/confirm", "/v2/items/lookup", "/v1/users/profile", "/v2/events/ingest", "/internal/healthz"}
	for i := range rows {
		s := fmt.Sprintf("ts=2027-01-02T14:%02d:%02d.%03dZ level=%s service=%s region=%s method=POST path=%s status=%d latency_ms=%d trace_id=%016x req_id=%08x msg=\"processed request successfully\"",
			i%60, (i*7)%60, (i*13)%1000,
			levels[i%len(levels)],
			services[i%len(services)],
			regions[i%len(regions)],
			paths[i%len(paths)],
			200+(i%5)*10,
			(i*37)%950,
			uint64(i)*0x9e3779b97f4a7c15+0xabc123,
			uint32(i)*0x85ebca6b+0x12345,
		)
		col.AppendBytes([]byte(s))
	}
	return col
}

func BenchmarkUUIDParseCanonical(b *testing.B) {
	raw := []byte("550e8400-e29b-41d4-a716-446655440000")
	b.ReportAllocs()
	var sink uint64
	for b.Loop() {
		hi, lo, _, _, ok := parseUUIDCanonical(raw)
		if !ok {
			b.Fatal("parse failed")
		}
		sink ^= hi ^ lo
	}
	_ = sink
}

func BenchmarkUUIDEncode_4096(b *testing.B) {
	col := buildBenchUUIDCol(4096, false, false)
	var enc StripeEncoder
	// Warm
	out, ok := enc.tryEncodeUUID(&col, 4096, len(col.Arena)+4096*4)
	if !ok {
		b.Fatal("tryEncodeUUID failed")
	}
	b.SetBytes(int64(len(col.Arena)))
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		out, ok = enc.tryEncodeUUID(&col, 4096, len(col.Arena)+4096*4)
		if !ok {
			b.Fatal("tryEncodeUUID failed")
		}
	}
	_ = out
}

func BenchmarkUUIDEncodeMixed_4096(b *testing.B) {
	col := buildBenchUUIDCol(4096, false, true)
	var enc StripeEncoder
	out, ok := enc.tryEncodeUUID(&col, 4096, len(col.Arena)+4096*4)
	if !ok {
		b.Fatal("tryEncodeUUID failed")
	}
	b.SetBytes(int64(len(col.Arena)))
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		out, ok = enc.tryEncodeUUID(&col, 4096, len(col.Arena)+4096*4)
		if !ok {
			b.Fatal("tryEncodeUUID failed")
		}
	}
	_ = out
}

func BenchmarkUUIDFormatCanonical(b *testing.B) {
	var dst [36]byte
	hi := uint64(0x550e8400e29b41d4)
	lo := uint64(0xa716446655440000)
	b.ReportAllocs()
	var sink byte
	for b.Loop() {
		formatUUIDCanonical(dst[:], hi, lo, false)
		sink ^= dst[0] ^ dst[35]
	}
	_ = sink
}

func BenchmarkFSSTEncode_4096(b *testing.B) {
	col := buildBenchFSSTCol(4096)
	var enc StripeEncoder
	limit := len(col.Arena) + 4096*4 + 4
	out, ok := enc.tryEncodeFSST(&col, 4096, limit)
	if !ok {
		b.Fatal("tryEncodeFSST failed")
	}
	b.SetBytes(int64(len(col.Arena)))
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		out, ok = enc.tryEncodeFSST(&col, 4096, limit)
		if !ok {
			b.Fatal("tryEncodeFSST failed")
		}
	}
	_ = out
}

func BenchmarkFSSTTrain_4096(b *testing.B) {
	col := buildBenchFSSTCol(4096)
	var fs fsstEncoderScratch
	limit := len(col.Arena) + 4096*4 + 4
	if !fs.train(&col, 4096, limit) {
		b.Fatal("train failed")
	}
	b.SetBytes(int64(fsstTrainBytes))
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if !fs.train(&col, 4096, limit) {
			b.Fatal("train failed")
		}
	}
}

func BenchmarkOpenTemplateInt64View_4096(b *testing.B) {
	var batch Batch
	batch.ResetSchema(ColSpec{Name: "url", Type: TypeBytes})
	for i := range 4096 {
		id := int64(100000 + (i%2600)*7)
		if i%3 == 0 {
			batch.Cols[0].AppendBytes([]byte(fmt.Sprintf("https://api.example.com/v2/items/%d/detail?env=prod", id)))
		} else {
			batch.Cols[0].AppendBytes([]byte(fmt.Sprintf("https://cdn.example.com/v1/assets/%d/thumb.webp", id*3+1)))
		}
	}
	batch.Rows = 4096
	stripe, err := EncodeBatch(nil, &batch)
	if err != nil {
		b.Fatal(err)
	}
	var vs VerifiedStripe
	if err := OpenVerifiedStripe(stripe, &vs); err != nil {
		b.Fatal(err)
	}
	var tv TemplateView
	var sc CompressedOpScratch
	if ok, err := vs.OpenTemplateInt64View(0, &tv, &sc); err != nil || !ok {
		b.Fatalf("OpenTemplateInt64View: ok=%v err=%v", ok, err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		ok, err := vs.OpenTemplateInt64View(0, &tv, &sc)
		if err != nil || !ok {
			b.Fatalf("OpenTemplateInt64View: ok=%v err=%v", ok, err)
		}
	}
}

func BenchmarkOpenUUIDView_4096(b *testing.B) {
	col := buildBenchUUIDCol(4096, false, true)
	var batch Batch
	batch.Cols = []Column{col}
	batch.Rows = 4096
	stripe, err := EncodeBatch(nil, &batch)
	if err != nil {
		b.Fatal(err)
	}
	var vs VerifiedStripe
	if err := OpenVerifiedStripe(stripe, &vs); err != nil {
		b.Fatal(err)
	}
	var uv UUIDView
	if ok, err := vs.OpenUUIDView(0, &uv); err != nil || !ok {
		b.Fatalf("OpenUUIDView: ok=%v err=%v", ok, err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		ok, err := vs.OpenUUIDView(0, &uv)
		if err != nil || !ok {
			b.Fatalf("OpenUUIDView: ok=%v err=%v", ok, err)
		}
	}
}

func BenchmarkSpliceStripeColumnsInto_1of6(b *testing.B) {
	const rows = 4096
	var orig Batch
	orig.ResetSchema(
		ColSpec{Name: "ts", Type: TypeInt64},
		ColSpec{Name: "uuid", Type: TypeBytes},
		ColSpec{Name: "price", Type: TypeDecimal, Scale: 2},
		ColSpec{Name: "url", Type: TypeBytes},
		ColSpec{Name: "score", Type: TypeFloat64},
		ColSpec{Name: "flag", Type: TypeBool},
	)
	uuidCol := buildBenchUUIDCol(rows, false, false)
	for i := range rows {
		orig.Cols[0].AppendInt64(1700000000 + int64(i)*1000)
		orig.Cols[1].AppendBytes(uuidCol.Bytes(i))
		orig.Cols[2].AppendInt64(int64(100 + i*7))
		orig.Cols[3].AppendBytes([]byte(fmt.Sprintf("https://api.example.com/v2/items/%d/detail", 5000+i)))
		orig.Cols[4].AppendFloat64(float64(i) * 0.25)
		orig.Cols[5].AppendBool(i%3 == 0)
	}
	orig.Rows = rows
	src, err := EncodeBatch(nil, &orig)
	if err != nil {
		b.Fatal(err)
	}
	var repCol Column
	repCol.Init(ColSpec{Name: "ts", Type: TypeInt64})
	for i := range rows {
		repCol.AppendInt64(1800000000 + int64(i)*500)
	}
	reps := []ColumnReplacement{{ColIdx: 0, Col: &repCol}}
	var enc StripeEncoder
	dst := make([]byte, 0, len(src)+1024)
	dst, err = enc.SpliceStripeColumnsInto(dst[:0], src, reps)
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(src)))
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		dst, err = enc.SpliceStripeColumnsInto(dst[:0], src, reps)
		if err != nil {
			b.Fatal(err)
		}
	}
}
