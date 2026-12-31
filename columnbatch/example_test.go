package columnbatch_test

import (
	"fmt"

	"github.com/thesyncim/vibecodec/columnbatch"
)

func ExampleEncodeBatch() {
	b := columnbatch.GetBatch()
	defer columnbatch.PutBatch(b)

	b.ResetSchema(
		columnbatch.ColSpec{Name: "id", Type: columnbatch.TypeInt64},
		columnbatch.ColSpec{Name: "region", Type: columnbatch.TypeBytes},
		columnbatch.ColSpec{Name: "metric", Type: columnbatch.TypeFloat64},
	)
	for i := range 4 {
		b.Cols[0].AppendInt64(int64(i + 1))
		b.Cols[1].AppendString("us-east-1")
		b.Cols[2].AppendFloat64(float64(i) * 2.5)
	}
	b.Rows = 4

	wire, err := columnbatch.EncodeBatch(nil, b)
	if err != nil {
		panic(err)
	}
	numCols, numRows, err := columnbatch.ValidateStripe(wire)
	if err != nil {
		panic(err)
	}

	out := columnbatch.GetBatch()
	defer columnbatch.PutBatch(out)
	if err := columnbatch.DecodeBatchInto(out, wire); err != nil {
		panic(err)
	}
	sel := columnbatch.FilterInt64(columnbatch.OpGE, &out.Cols[0], 3, nil, nil)
	sum, count, _ := columnbatch.SumInt64(&out.Cols[0], sel)
	fmt.Printf("cols=%d rows=%d matched=%d sum=%d\n", numCols, numRows, count, sum)
	// Output:
	// cols=3 rows=4 matched=2 sum=7
}

func ExampleEncodeBatchSlab() {
	b := columnbatch.GetBatch()
	defer columnbatch.PutBatch(b)

	b.ResetSchema(columnbatch.ColSpec{Name: "ts", Type: columnbatch.TypeInt64})
	for i := range 8 {
		b.Cols[0].AppendInt64(int64(1700000000 + i*60))
	}
	b.Rows = 8

	wire, lease, err := columnbatch.EncodeBatchSlab(b)
	if err != nil {
		panic(err)
	}
	defer lease.Release()

	numCols, numRows, err := columnbatch.ValidateStripe(wire)
	if err != nil {
		panic(err)
	}
	fmt.Printf("cols=%d rows=%d valid=%v\n", numCols, numRows, err == nil)
	// Output:
	// cols=1 rows=8 valid=true
}

func ExampleEncodeKeyBlockInto() {
	keys := [][]byte{[]byte("k-001"), []byte("k-002"), []byte("k-005")}
	block, err := columnbatch.EncodeKeyBlockInto(nil, keys)
	if err != nil {
		panic(err)
	}
	row, ok, valid := columnbatch.SeekKeyBlock(block, len(keys), []byte("k-002"))
	fmt.Printf("row=%d ok=%v\n", row, ok && valid)
	// Output:
	// row=1 ok=true
}

func ExampleOpenStripeDirectory() {
	var b columnbatch.Batch
	b.ResetSchema(columnbatch.ColSpec{Name: "id", Type: columnbatch.TypeInt64})
	b.Cols[0].AppendInt64(42)
	b.Rows = 1
	stripe, err := columnbatch.EncodeBatch(nil, &b)
	if err != nil {
		panic(err)
	}
	size, err := columnbatch.StripeDirectorySize(stripe[:columnbatch.StripeHeaderSize])
	if err != nil {
		panic(err)
	}
	dir, err := columnbatch.OpenStripeDirectory(stripe[:size], len(stripe))
	if err != nil {
		panic(err)
	}
	var dst columnbatch.Batch
	err = dir.DecodeChunkInto(&dst, 0, 1, []int{0}, nil, func(off, n int) ([]byte, error) { return stripe[off : off+n], nil })
	if err != nil {
		panic(err)
	}
	fmt.Println(dst.Cols[0].I64[0])
	// Output: 42
}
