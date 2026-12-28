package columnbatch_test

import (
	"testing"

	"github.com/thesyncim/vibecodec/columnbatch"
)

func FuzzValidateAndDecodeStripe(f *testing.F) {
	b := columnbatch.GetBatch()
	b.ResetSchema(
		columnbatch.ColSpec{Name: "ts", Type: columnbatch.TypeInt64},
		columnbatch.ColSpec{Name: "val", Type: columnbatch.TypeFloat64},
		columnbatch.ColSpec{Name: "msg", Type: columnbatch.TypeBytes},
	)
	for i := range 32 {
		b.Cols[0].AppendInt64(int64(1700000000 + i*60))
		b.Cols[1].AppendFloat64(float64(i) * 0.5)
		b.Cols[2].AppendString("level=info status=200")
	}
	b.Rows = 32
	seed, err := columnbatch.EncodeBatch(nil, b)
	columnbatch.PutBatch(b)
	if err != nil {
		f.Fatalf("seed encode failed: %v", err)
	}
	f.Add(seed)
	f.Add([]byte("VCSB\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"))
	f.Add([]byte{})

	dst := columnbatch.GetBatch()
	defer columnbatch.PutBatch(dst)
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _, err := columnbatch.ValidateStripe(data)
		if err != nil {
			_ = columnbatch.DecodeBatchInto(dst, data)
			return
		}
		if err := columnbatch.DecodeBatchInto(dst, data); err != nil {
			return
		}
		// Re-encoding a successfully decoded batch must always succeed if non-empty.
		if dst.Rows > 0 && len(dst.Cols) > 0 && dst.Rows <= columnbatch.MaxBatchRows {
			if _, err := columnbatch.EncodeBatch(nil, dst); err != nil {
				t.Fatalf("re-encode decoded batch failed: %v", err)
			}
		}
	})
}
