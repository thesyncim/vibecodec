package columnbatch

import (
	"encoding/binary"
	"fmt"
	"testing"
)

func BenchmarkV0200MultiTemplateWarm(b *testing.B) {
	const t0Rows = 1600
	const t1Rows = 200
	total := t0Rows + t1Rows
	var wb WideBatch
	wb.ResetSchema(ColSpec{Name: "url", Type: TypeBytes})
	rawBytes := 0
	i0, i1 := 0, 0
	for r := range total {
		var s string
		if i1 < t1Rows && (r%9 == 4 || i0 >= t0Rows) {
			s = fmt.Sprintf("https://api.example.com/users/%d", i1)
			i1++
		} else {
			s = fmt.Sprintf("https://api.example.com/orders/%d", 5_000_001+i0)
			i0++
		}
		rawBytes += len(s)
		wb.Cols[0].AppendString(s)
	}
	wb.Rows = total
	stripe, err := EncodeWideStripe(nil, &wb)
	if err != nil {
		b.Fatal(err)
	}
	var vs VerifiedStripe
	if err := OpenVerifiedStripe(stripe, &vs); err != nil {
		b.Fatal(err)
	}
	var tv TemplateView
	var sc CompressedOpScratch
	var dst []uint32
	target := []byte("https://api.example.com/orders/5000420")
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if ok, err := vs.OpenTemplateInt64View(0, &tv, &sc); !ok || err != nil {
			b.Fatal("OpenTemplateInt64View failed")
		}
		var ok2 bool
		var err2 error
		dst, ok2, err2 = vs.MatchTextEq(0, target, dst[:0], &sc)
		if !ok2 || err2 != nil || len(dst) != 1 {
			b.Fatal("MatchTextEq failed")
		}
	}
	b.ReportMetric(float64(len(stripe)), "encoded_bytes")
	b.ReportMetric(float64(rawBytes), "raw_bytes")
}

func BenchmarkV0200MonotonicKeyBlockSeek(b *testing.B) {
	const n = 1024
	keys := make([][]byte, n)
	for i := range n {
		k := make([]byte, 9)
		k[0] = 0x10
		binary.BigEndian.PutUint64(k[1:9], uint64(1_000_000+i))
		keys[i] = k
	}
	kb := EncodeKeyBlock(nil, keys)
	probe := keys[777]
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		r, f, ok := SeekKeyBlock(kb, n, probe)
		if !ok || !f || r != 777 {
			b.Fatal("SeekKeyBlock failed")
		}
	}
	b.ReportMetric(float64(len(kb)), "keyblock_bytes")
}

func BenchmarkV0200WSK1TemplateSkip(b *testing.B) {
	const n = 200
	var wb WideBatch
	wb.ResetSchema(ColSpec{Name: "url", Type: TypeBytes})
	for i := range n {
		if i%5 == 0 {
			wb.Cols[0].AppendString(fmt.Sprintf("https://example.com/users/%d/profile", 100+i/5))
		} else {
			wb.Cols[0].AppendString(fmt.Sprintf("https://example.com/orders/%d", 5_000_001+i))
		}
	}
	wb.Rows = n
	var builder WideSkipBuilder
	raw, err := builder.BuildMetaInto(nil, &wb, nil)
	if err != nil {
		b.Fatal(err)
	}
	v, err := OpenWideSkipView(raw, 1)
	if err != nil {
		b.Fatal(err)
	}
	lit := []byte("https://example.com/orders/4999999")
	pfx := []byte("https://example.com/orders/4")
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if !v.CanSkipTemplateEq(0, lit) || !v.CanSkipTemplatePrefix(0, pfx) {
			b.Fatal("expected skip")
		}
	}
}
