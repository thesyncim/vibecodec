package columnbatch_test

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/thesyncim/vibecodec/columnbatch"
)

func TestLeafHeaderAndKeyBlockRoundTrip(t *testing.T) {
	want := columnbatch.LeafHeader{
		Version:      columnbatch.LeafVersion,
		Flags:        columnbatch.LeafFlagWideSkip | columnbatch.LeafFlagStripeOverflow,
		ColCount:     12,
		RowCount:     40,
		KeySecLen:    512,
		StripeSecLen: 1024,
		SkipLen:      256,
	}
	var hdr [columnbatch.LeafHeaderBytes]byte
	if err := columnbatch.EncodeLeafHeader(hdr[:], want); err != nil {
		t.Fatalf("EncodeLeafHeader: %v", err)
	}
	got, err := columnbatch.ParseLeafHeader(hdr[:])
	if err != nil || got != want {
		t.Fatalf("ParseLeafHeader = (%+v, %v), want %+v", got, err, want)
	}
	// Reject unknown flag bits.
	bad := hdr
	bad[5] = 0x80
	if _, err := columnbatch.ParseLeafHeader(bad[:]); err == nil {
		t.Fatal("expected ParseLeafHeader to reject unknown flags")
	}

	keys := make([][]byte, 40)
	for i := range keys {
		keys[i] = []byte(fmt.Sprintf("tenant-alpha/row-%04d", i*3))
	}
	kb, err := columnbatch.EncodeKeyBlockInto(nil, keys)
	if err != nil {
		t.Fatalf("EncodeKeyBlockInto: %v", err)
	}
	if err := columnbatch.ValidateKeyBlock(kb, len(keys)); err != nil {
		t.Fatalf("ValidateKeyBlock: %v", err)
	}
	if first, ok := columnbatch.FirstKeyInBlock(kb, len(keys)); !ok || !bytes.Equal(first, keys[0]) {
		t.Fatalf("FirstKeyInBlock = (%q, %v), want %q", first, ok, keys[0])
	}
	for i, k := range keys {
		row, ok, valid := columnbatch.SeekKeyBlock(kb, len(keys), k)
		if !valid || !ok || row != i {
			t.Fatalf("SeekKeyBlock(%q) = (%d, %v), want (%d, true)", k, row, ok, i)
		}
		gotKey, ok := columnbatch.AppendKeyFromBlock(nil, kb, len(keys), i)
		if !ok || !bytes.Equal(gotKey, k) {
			t.Fatalf("AppendKeyFromBlock(%d) = (%q, %v), want %q", i, gotKey, ok, k)
		}
	}
	if _, ok, valid := columnbatch.SeekKeyBlock(kb, len(keys), []byte("tenant-alpha/row-0001")); ok || !valid {
		t.Fatal("SeekKeyBlock unexpectedly found missing key")
	}
	decoded, _, ok := columnbatch.DecodeKeyBlockInto(kb, len(keys), nil, nil)
	if !ok || len(decoded) != len(keys) {
		t.Fatalf("DecodeKeyBlockInto failed: len=%d ok=%v", len(decoded), ok)
	}
	for i, k := range keys {
		if !bytes.Equal(decoded[i], k) {
			t.Fatalf("DecodeKeyBlockInto[%d] = %q, want %q", i, decoded[i], k)
		}
	}

	// Reject unsorted keys.
	if _, err := columnbatch.EncodeKeyBlockInto(nil, [][]byte{[]byte("b"), []byte("a")}); err == nil {
		t.Fatal("expected EncodeKeyBlockInto to reject unsorted keys")
	}
	// Reject zero-alloc lookup regression.
	probe := keys[23]
	if allocs := testing.AllocsPerRun(100, func() {
		if row, ok, valid := columnbatch.SeekKeyBlock(kb, len(keys), probe); !valid || !ok || row != 23 {
			t.Fatal("lookup failed")
		}
	}); allocs != 0 {
		t.Fatalf("SeekKeyBlock allocs/run = %v, want 0", allocs)
	}
}

func TestWideSkipMetaViewAndStripVTT1(t *testing.T) {
	var wb columnbatch.WideBatch
	wb.ResetSchema(
		columnbatch.ColSpec{Name: "id", Type: columnbatch.TypeInt64},
		columnbatch.ColSpec{Name: "score", Type: columnbatch.TypeFloat64},
		columnbatch.ColSpec{Name: "active", Type: columnbatch.TypeBool},
		columnbatch.ColSpec{Name: "msg", Type: columnbatch.TypeBytes},
		columnbatch.ColSpec{Name: "empty", Type: columnbatch.TypeInt64},
	)
	for i := range 32 {
		wb.Cols[0].AppendInt64(int64(100 + i))
		wb.Cols[1].AppendFloat64(float64(i) * 1.5)
		wb.Cols[2].AppendBool(true)
		if i == 0 {
			wb.Cols[3].AppendString("postgres query planner optimizer")
		} else {
			wb.Cols[3].AppendString("vibedb columnar storage engine")
		}
		wb.Cols[4].AppendNull()
	}
	wb.Rows = 32

	var b columnbatch.WideSkipBuilder
	raw, err := b.BuildMetaInto(nil, &wb, []int{3})
	if err != nil {
		t.Fatalf("BuildMetaInto: %v", err)
	}
	v, err := columnbatch.OpenWideSkipView(raw, 5)
	if err != nil {
		t.Fatalf("OpenWideSkipView: %v", err)
	}
	if !v.Valid() || v.ColCount() != 5 {
		t.Fatalf("WideSkipView invalid: valid=%v cols=%d", v.Valid(), v.ColCount())
	}
	if mn, mx, hasNull, allNull, ok := v.Int64Bounds(0); !ok || hasNull || allNull || mn != 100 || mx != 131 {
		t.Fatalf("Int64Bounds(0) = (%d,%d,%v,%v,%v)", mn, mx, hasNull, allNull, ok)
	}
	if !v.CanSkipInt64Range(0, 200, 300, true, true) || v.CanSkipInt64Range(0, 110, 120, true, true) {
		t.Fatal("CanSkipInt64Range mismatch")
	}
	if !v.CanSkipFloat64Range(1, 100.0, 200.0, true, true) || v.CanSkipFloat64Range(1, 10.0, 20.0, true, true) {
		t.Fatal("CanSkipFloat64Range mismatch")
	}
	if !v.CanSkipBoolEq(2, false) || v.CanSkipBoolEq(2, true) {
		t.Fatal("CanSkipBoolEq mismatch")
	}
	if !v.CanSkipBytesEq(3, []byte("alpha")) || v.CanSkipBytesEq(3, []byte("vibedb columnar storage engine")) {
		t.Fatal("CanSkipBytesEq mismatch")
	}
	if !v.HasVTT1(3) {
		t.Fatal("expected col 3 to have embedded VTT1 filter")
	}
	if v.CanSkipLike(3, []byte("%optimizer%"), false) {
		t.Fatal("CanSkipLike false positive on present term")
	}
	if v.CanSkipTokens(3, [][]byte{[]byte("postgres"), []byte("optimizer")}) {
		t.Fatal("CanSkipTokens false positive on present tokens")
	}
	if !v.CanSkipInt64Range(4, 0, 10, true, true) {
		t.Fatal("expected all-null column to skip any range")
	}

	// StripWideSkipVTT1Into removes VTT1 while preserving min/max bounds.
	stripped, err := columnbatch.StripWideSkipVTT1Into(nil, raw, 5)
	if err != nil {
		t.Fatalf("StripWideSkipVTT1Into: %v", err)
	}
	sv, err := columnbatch.OpenWideSkipView(stripped, 5)
	if err != nil {
		t.Fatalf("OpenWideSkipView(stripped): %v", err)
	}
	if sv.HasVTT1(3) || len(stripped) >= len(raw) {
		t.Fatalf("StripWideSkipVTT1Into did not strip VTT1: before=%d after=%d has=%v", len(raw), len(stripped), sv.HasVTT1(3))
	}
	if !sv.CanSkipBytesEq(3, []byte("alpha")) || !sv.CanSkipInt64Range(0, 200, 300, true, true) {
		t.Fatal("stripped view lost min/max bounds")
	}

	// Corrupt CRC fails closed.
	corrupt := append([]byte{}, raw...)
	corrupt[len(corrupt)-1] ^= 0xff
	if _, err := columnbatch.OpenWideSkipView(corrupt, 5); err == nil {
		t.Fatal("expected OpenWideSkipView to reject corrupt CRC")
	}
}

func FuzzKeyBlockAndWideSkip(f *testing.F) {
	kb := columnbatch.EncodeKeyBlock(nil, [][]byte{[]byte("a"), []byte("b"), []byte("c")})
	f.Add(kb)
	f.Add([]byte("WSK1\x01\x00\x01\x00\x00\x00\x00\x00"))
	f.Fuzz(func(t *testing.T, data []byte) {
		_ = columnbatch.ValidateKeyBlock(data, 3)
		_, _ = columnbatch.ParseLeafHeader(data)
		_, _ = columnbatch.OpenWideSkipView(data, 1)
	})
}

func TestSeekKeyBlockLowerBounds(t *testing.T) {
	keys := make([][]byte, 47)
	for i := range keys {
		keys[i] = []byte(fmt.Sprintf("prefix-%03d", i*2))
	}
	block, err := columnbatch.EncodeKeyBlockInto(nil, keys)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i <= 2*len(keys); i++ {
		key := []byte(fmt.Sprintf("prefix-%03d", i))
		rank, found, ok := columnbatch.SeekKeyBlock(block, len(keys), key)
		if !ok || rank != (i+1)/2 || found != (i%2 == 0 && i < 2*len(keys)) {
			t.Fatalf("probe %s got %d,%v,%v", key, rank, found, ok)
		}
	}
	if _, _, ok := columnbatch.SeekKeyBlock(block[:len(block)-1], len(keys), []byte("z")); ok {
		t.Fatal("truncated run")
	}
}
