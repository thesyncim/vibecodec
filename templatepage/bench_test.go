package templatepage

import (
	"bytes"
	"fmt"
	"math/rand"
	"testing"
)

func makeBenchURLRows(n int) [][]byte {
	rows := make([][]byte, n)
	refs := []string{"mail", "ads", "organic", "direct", "partner", "social", "push", "sms"}
	for i := range rows {
		rows[i] = fmt.Appendf(nil, "https://shop.example.com/product/%08d?ref=%s", 100000+i*3, refs[i%len(refs)])
	}
	return rows
}

func BenchmarkEncodeIntoWithScratch_URLs_4096(b *testing.B) {
	rows := makeBenchURLRows(4096)
	raw := defaultBaseline(rows, nil)
	dst := make([]byte, 0, raw)
	var sc EncodeScratch
	var err error
	if dst, err = EncodeIntoWithScratch(dst[:0], rows, nil, Options{BaselineBytes: raw}, &sc); err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(raw))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		dst, err = EncodeIntoWithScratch(dst[:0], rows, nil, Options{BaselineBytes: raw}, &sc)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkOpenInto_URLs_4096(b *testing.B) {
	rows := makeBenchURLRows(4096)
	enc, err := Encode(rows, nil, Options{})
	if err != nil {
		b.Fatal(err)
	}
	var p Page
	b.SetBytes(int64(len(enc)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := OpenInto(&p, enc); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeAllInto_URLs_4096(b *testing.B) {
	rows := makeBenchURLRows(4096)
	raw := defaultBaseline(rows, nil)
	enc, err := Encode(rows, nil, Options{})
	if err != nil {
		b.Fatal(err)
	}
	var p Page
	if err := OpenInto(&p, enc); err != nil {
		b.Fatal(err)
	}
	arena := make([]byte, 0, raw)
	dst := make([][]byte, 0, len(rows))
	b.SetBytes(int64(raw))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		arena, dst, err = p.DecodeAllInto(arena, dst)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkFilter_Eq_URLs_4096(b *testing.B) {
	rows := makeBenchURLRows(4096)
	enc, err := Encode(rows, nil, Options{})
	if err != nil {
		b.Fatal(err)
	}
	p, err := Open(enc)
	if err != nil {
		b.Fatal(err)
	}
	bits := make([]uint64, BitsetWords(p.RowCount()))
	var sc FilterScratch
	pred := Eq(rows[2048])
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := p.EvalPredicate(pred, bits, &sc); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkFilter_GT_URLs_4096(b *testing.B) {
	rows := makeBenchURLRows(4096)
	enc, err := Encode(rows, nil, Options{})
	if err != nil {
		b.Fatal(err)
	}
	p, err := Open(enc)
	if err != nil {
		b.Fatal(err)
	}
	bits := make([]uint64, BitsetWords(p.RowCount()))
	var sc FilterScratch
	pred := GT([]byte("https://shop.example.com/product/00106000"))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := p.EvalPredicate(pred, bits, &sc); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkFilter_LikePrefix_URLs_4096(b *testing.B) {
	rows := makeBenchURLRows(4096)
	enc, err := Encode(rows, nil, Options{})
	if err != nil {
		b.Fatal(err)
	}
	p, err := Open(enc)
	if err != nil {
		b.Fatal(err)
	}
	bits := make([]uint64, BitsetWords(p.RowCount()))
	var sc FilterScratch
	pred := Like("https://shop.example.com/product/00105%")
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := p.EvalPredicate(pred, bits, &sc); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkUpdateRowsInto_8Rows_URLs_4096(b *testing.B) {
	rows := makeBenchURLRows(4096)
	enc, err := Encode(rows, nil, Options{StreamSlackBytes: 64})
	if err != nil {
		b.Fatal(err)
	}
	ups := make([]RowUpdate, 8)
	for i := range 8 {
		r := i * 500
		ups[i] = RowUpdate{Row: r, Value: rows[(r+1)%len(rows)]}
	}
	dst := make([]byte, 0, len(enc))
	var sc UpdateScratch
	res, err := UpdateRowsInto(dst[:0], enc, ups, &sc)
	if err != nil {
		b.Fatal(err)
	}
	dst = res.Page
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		res, err := UpdateRowsInto(dst[:0], enc, ups, &sc)
		if err != nil {
			b.Fatal(err)
		}
		if len(res.Page) == 0 {
			b.Fatal("empty")
		}
		dst = res.Page
	}
}

func BenchmarkUpdateRowsInto_100Rows_URLs_4096(b *testing.B) {
	rows := makeBenchURLRows(4096)
	enc, err := Encode(rows, nil, Options{StreamSlackBytes: 64})
	if err != nil {
		b.Fatal(err)
	}
	ups := make([]RowUpdate, 100)
	for i := range 100 {
		r := i * 40
		ups[i] = RowUpdate{Row: r, Value: rows[(r+1)%len(rows)]}
	}
	dst := make([]byte, 0, len(enc))
	var sc UpdateScratch
	res, err := UpdateRowsInto(dst[:0], enc, ups, &sc)
	if err != nil {
		b.Fatal(err)
	}
	dst = res.Page
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		res, err := UpdateRowsInto(dst[:0], enc, ups, &sc)
		if err != nil {
			b.Fatal(err)
		}
		if len(res.Page) == 0 {
			b.Fatal("empty")
		}
		dst = res.Page
	}
}

func BenchmarkBailout_FreeText_4096(b *testing.B) {
	rng := rand.New(rand.NewSource(99))
	words := []string{"alpha", "bravo", "charlie", "delta", "echo", "foxtrot", "golf", "hotel", "india", "juliet", "kilo", "lima", "mike", "november", "oscar", "papa"}
	delims := []string{" ", ", ", "; ", ": ", " - ", ". "}
	rows := make([][]byte, 4096)
	for i := range rows {
		var buf bytes.Buffer
		nw := 5 + rng.Intn(14)
		for w := range nw {
			if w > 0 {
				buf.WriteString(delims[rng.Intn(len(delims))])
			}
			buf.WriteString(words[rng.Intn(len(words))])
		}
		rows[i] = buf.Bytes()
	}
	raw := defaultBaseline(rows, nil)
	var sc EncodeScratch
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_, ok, err := EncodeIfSmallerWithScratch(nil, rows, nil, raw, &sc)
		if err != nil || ok {
			b.Fatalf("expected bailout, ok=%v err=%v", ok, err)
		}
	}
}
