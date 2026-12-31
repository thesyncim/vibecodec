package columnbatch

import (
	"bytes"
	"strconv"
	"testing"
)

func templateSampleBatch() WideBatch {
	var wb WideBatch
	wb.ResetSchema(ColSpec{Name: "log", Type: TypeBytes})
	wb.Rows = 128
	prefix := bytes.Repeat([]byte("event "), 236)
	for i := range wb.Rows {
		row := append(prefix[:len(prefix):len(prefix)], "id="...)
		wb.Cols[0].AppendWideBytes(strconv.AppendInt(row, int64(10000+i), 10))
	}
	return wb
}

func BenchmarkWideEncoderReuse(b *testing.B) {
	wb := templateSampleBatch()
	b.Run("LongTemplate", func(b *testing.B) {
		var enc StripeEncoder
		dst, err := enc.EncodeWideStripe(nil, &wb)
		if err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		for b.Loop() {
			dst, err = enc.EncodeWideStripe(dst[:0], &wb)
			if err != nil {
				b.Fatal(err)
			}
		}
		b.ReportMetric(float64(len(dst)), "stripe-B")
	})
	b.Run("Reject", func(b *testing.B) {
		var enc StripeEncoder
		bad := WideBatch{Rows: MaxWideStripeRows + 1}
		b.ReportAllocs()
		for b.Loop() {
			if _, err := enc.EncodeWideStripe(nil, &bad); err == nil {
				b.Fatal("accepted oversized batch")
			}
		}
	})
	b.Run("Skip", func(b *testing.B) {
		var builder WideSkipBuilder
		cols := []int{0}
		dst, err := builder.BuildMetaInto(nil, &wb, cols)
		if err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		for b.Loop() {
			dst, err = builder.BuildMetaInto(dst[:0], &wb, cols)
			if err != nil {
				b.Fatal(err)
			}
		}
	})
}

func TestWideEncoderReuse(t *testing.T) {
	wb := templateSampleBatch()
	var enc StripeEncoder
	var skip WideSkipBuilder
	var dst, trailer []byte
	reject := WideBatch{Rows: MaxWideStripeRows + 1}
	write := func() {
		var err error
		if err = wb.Validate(); err != nil {
			t.Fatal(err)
		}
		dst, err = enc.EncodeWideStripe(dst[:0], &wb)
		if err != nil {
			t.Fatal(err)
		}
		trailer, err = skip.BuildMetaInto(trailer[:0], &wb, []int{0})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = enc.EncodeWideStripe(nil, &reject); err != ErrInvalidBatch {
			t.Fatal(err)
		}
	}
	if a := testing.AllocsPerRun(5, write); a != 0 {
		t.Fatalf("wide encode+skip+reject allocated %.1f", a)
	}
	enc.ResetScratch()
	skip.Reset()
	var decoded Batch
	if err := DecodeBatchInto(&decoded, dst); err != nil {
		t.Fatal(err)
	}
	for i := range wb.Rows {
		if !bytes.Equal(decoded.Cols[0].Bytes(i), wb.Cols[0].Bytes(i)) {
			t.Fatalf("row %d", i)
		}
	}
	if _, err := OpenWideSkipView(trailer, 1); err != nil {
		t.Fatal(err)
	}
}

func TestWideBatchValidationAndBorrow(t *testing.T) {
	var wb WideBatch
	wb.ResetSchema(ColSpec{Type: TypeInt64}, ColSpec{Name: "borrow", Type: TypeBytes})
	wb.Rows = 1
	wb.Cols[0].ViewInt64Wide([]int64{12}, nil, false)
	wb.Cols[1].ViewBytesWide([]uint64{PackRef(0, 1)}, []byte("x"), nil, false)
	if err := wb.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []Column{
		{Type: TypeInt64, Rows: 1},
		{Type: TypeDecimal, Rows: 1},
		{Type: TypeBool, Rows: 1},
		{Type: TypeFloat64, Rows: 1},
		{Type: TypeBytes, Rows: 1},
		{Type: TypeBytes, Rows: 1, Refs: []uint64{^uint64(0)}},
		{Type: TypeInt64, Rows: 1, I64: []int64{0}, hasNulls: true},
		{Type: TypeDynamic, Rows: 1, Kinds: []uint8{uint8(DynJSON)}, Words: []uint64{PackRef(1, 1)}},
		{Type: TypeDynamic, Rows: 1, Kinds: []uint8{255}, Words: []uint64{0}},
	} {
		malformed := WideBatch{Rows: 1, Cols: []Column{bad}}
		if err := malformed.Validate(); err == nil {
			t.Fatalf("accepted malformed %s", bad.Type)
		}
	}
	wb.ResetSchema(ColSpec{Type: TypeInt64})
	hidden := wb.Cols[:2][1]
	if hidden.Arena != nil || hidden.Refs != nil || hidden.Name != "" {
		t.Fatal("retained hidden input")
	}
}

func TestWideSkipWindows(t *testing.T) {
	var wb WideBatch
	wb.ResetSchema(ColSpec{Type: TypeBytes})
	wb.Rows = 1
	token := bytes.Repeat([]byte("Xy_Z0"), 500)
	row := append(bytes.Repeat([]byte("a "), 511), token...)
	wb.Cols[0].AppendWideBytes(row)
	var builder WideSkipBuilder
	meta, err := builder.BuildMetaInto(nil, &wb, []int{0})
	if err != nil {
		t.Fatal(err)
	}
	v, err := OpenWideSkipView(meta, 1)
	if err != nil || !v.HasVTT1(0) || v.CanSkipTokens(0, [][]byte{token}) || v.CanSkipLike(0, []byte("%y_Z0Xy%"), false) {
		t.Fatalf("lost crossing token or trigram: %v", err)
	}
	for _, input := range [][]byte{meta[:WideSkipHeaderBytes], meta[:1], nil} {
		if _, ok := AdmittedWideSkipView(input, 1); ok {
			t.Fatal("accepted short offset table")
		}
	}
	minB, maxB, _, _, ok := v.BytesMinMax(0)
	if !ok || cap(minB) != len(minB) || cap(maxB) != len(maxB) || cap(v.Raw()) != len(meta) {
		t.Fatal("unclipped borrowed bounds")
	}
}
