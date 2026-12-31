package columnbatch

import (
	"bytes"
	"fmt"
	"testing"
)

// A wide byte slot plus its LZ4 workspace exceeds 512 KiB. Reconstruct
// all four chunks to exercise repeated use within and across scans.
func wideTemplateScan(tb testing.TB) func() {
	tb.Helper()
	const rows = 4 * MaxBatchRows
	var wb WideBatch
	wb.ResetSchema(ColSpec{Name: "message", Type: TypeBytes})
	wb.Rows = rows
	for i := range rows {
		wb.Cols[0].AppendWideBytes([]byte(fmt.Sprintf("payload-col-05-row-%06d-tag-%d", i, i%19)))
	}
	var enc StripeEncoder
	src, err := enc.EncodeWideStripe(nil, &wb)
	if err != nil {
		tb.Fatal(err)
	}
	if sp := stripeSpan(src, 0); sp.enc != EncTemplate {
		tb.Fatalf("expected template, got %v", sp.enc)
	}
	var dst Batch
	var sc CompressedOpScratch
	return func() {
		for start := 0; start < rows; start += MaxBatchRows {
			if err := DecodeWideStripeChunkWithScratchInto(&dst, src, start, MaxBatchRows, nil, &sc); err != nil {
				tb.Fatal(err)
			}
			if dst.Rows != MaxBatchRows || !bytes.Equal(dst.Cols[0].Bytes(MaxBatchRows-1), wb.Cols[0].Bytes(start+MaxBatchRows-1)) {
				tb.Fatalf("bad chunk at row %d", start)
			}
		}
	}
}

func TestWideTemplateReuse(t *testing.T) {
	scan := wideTemplateScan(t)
	scan()
	if n := testing.AllocsPerRun(1, func() { scan(); scan() }); n != 0 {
		t.Fatalf("warm template scans allocated %v times", n)
	}
}

func BenchmarkWideTemplateReuse(b *testing.B) {
	scan := wideTemplateScan(b)
	scan()
	b.ReportAllocs()
	for b.Loop() {
		scan()
	}
}

func TestTemplateScratchBounds(t *testing.T) {
	var sc tplDecodeScratch
	sc.cols = make([]Column, 2)
	sc.cols[1].Name = "borrowed"
	sc.cols[1].Arena = make([]byte, tplDecodeScratchMaxBytes)
	sc.cols = sc.cols[:1]
	if !sc.reset() || sc.cols[:2][1].Name != "" {
		t.Fatal("lost in-budget storage or retained name")
	}
	sc.resCol.Refs = make([]uint64, 1)
	if sc.reset() || sc.cols != nil || sc.resCol.Refs != nil {
		t.Fatal("kept an oversized workspace")
	}
}
