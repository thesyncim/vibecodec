package columnbatch

import (
	"bytes"
	"fmt"
	"testing"
)

func TestStripeBufLeaseAcquireAndRelease(t *testing.T) {
	lease := AcquireStripeBuf(4096)
	if len(lease.Bytes()) < 4096 {
		t.Fatalf("got len %d, want >= 4096", len(lease.Bytes()))
	}
	// Idempotent release.
	lease.Release()
	lease.Release()
	if lease.Bytes() != nil {
		t.Fatalf("expected nil bytes after release, got len %d", len(lease.Bytes()))
	}

	// Zero / negative requests return an empty lease.
	empty := AcquireStripeBuf(0)
	if empty.Bytes() != nil {
		t.Fatalf("expected nil bytes for 0 request")
	}
	empty.Release()

	// Overflow request (>256 KiB tier 1) still succeeds via spill/heap.
	big := AcquireStripeBuf(512 << 10)
	defer big.Release()
	if len(big.Bytes()) < 512<<10 {
		t.Fatalf("got len %d, want >= %d", len(big.Bytes()), 512<<10)
	}
}

func TestEncodeBatchSlabRoundTrip(t *testing.T) {
	src := GetBatch()
	defer PutBatch(src)
	src.ResetSchema(
		ColSpec{Name: "id", Type: TypeInt64},
		ColSpec{Name: "region", Type: TypeBytes},
		ColSpec{Name: "val", Type: TypeFloat64},
	)
	regions := []string{"us-east-1", "eu-west-1", "ap-southeast-1"}
	for i := range 256 {
		src.Cols[0].AppendInt64(int64(i * 10))
		src.Cols[1].AppendString(regions[i%len(regions)])
		src.Cols[2].AppendFloat64(float64(i) * 1.25)
	}
	src.Rows = 256

	wire, lease, err := EncodeBatchSlab(src)
	if err != nil {
		t.Fatalf("EncodeBatchSlab: %v", err)
	}
	defer lease.Release()

	if numCols, numRows, err := ValidateStripe(wire); err != nil {
		t.Fatalf("ValidateStripe: %v", err)
	} else if numCols != 3 || numRows != 256 {
		t.Fatalf("ValidateStripe = (%d, %d), want (3, 256)", numCols, numRows)
	}

	dst := GetBatch()
	defer PutBatch(dst)
	if err := DecodeBatchInto(dst, wire); err != nil {
		t.Fatalf("DecodeBatchInto: %v", err)
	}
	if dst.Rows != src.Rows || len(dst.Cols) != len(src.Cols) {
		t.Fatalf("shape mismatch: got (%d, %d), want (%d, %d)", len(dst.Cols), dst.Rows, len(src.Cols), src.Rows)
	}
	for i := range src.Rows {
		if dst.Cols[0].Int64(i) != src.Cols[0].Int64(i) {
			t.Fatalf("row %d id mismatch", i)
		}
		if !bytes.Equal(dst.Cols[1].Bytes(i), src.Cols[1].Bytes(i)) {
			t.Fatalf("row %d region mismatch: got %q want %q", i, dst.Cols[1].Bytes(i), src.Cols[1].Bytes(i))
		}
		if dst.Cols[2].Float64(i) != src.Cols[2].Float64(i) {
			t.Fatalf("row %d val mismatch", i)
		}
	}

	// Verify oversized batch that exceeds initial slab cap still succeeds cleanly.
	wide := GetBatch()
	defer PutBatch(wide)
	wide.ResetSchema(ColSpec{Name: "payload", Type: TypeBytes})
	payload := fmt.Sprintf("item-%032d", 1)
	for range 2000 {
		wide.Cols[0].AppendString(payload)
	}
	wide.Rows = 2000
	wire2, lease2, err := EncodeBatchSlab(wide)
	if err != nil {
		t.Fatalf("EncodeBatchSlab wide: %v", err)
	}
	defer lease2.Release()
	if _, rows, err := ValidateStripe(wire2); err != nil || rows != 2000 {
		t.Fatalf("ValidateStripe wide = (rows=%d, err=%v), want (2000, nil)", rows, err)
	}
}
