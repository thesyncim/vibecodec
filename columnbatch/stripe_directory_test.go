package columnbatch

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
)

func TestDirectorySparseReads(t *testing.T) {
	var b Batch
	b.ResetSchema(ColSpec{Name: "id", Type: TypeInt64}, ColSpec{Name: "service", Type: TypeBytes}, ColSpec{Name: "other", Type: TypeBool})
	b.Rows = 40
	for i := range b.Rows {
		b.Cols[0].AppendInt64(int64(i))
		if i%7 == 0 {
			b.Cols[1].AppendNull()
		} else {
			b.Cols[1].AppendString("test")
		}
		b.Cols[2].AppendBool(i%2 == 0)
	}
	raw, err := EncodeBatch([]byte{1, 2, 3}, &b)
	if err != nil {
		t.Fatal(err)
	}
	src := raw[3:]
	size, err := StripeDirectorySize(src[:StripeHeaderSize])
	if err != nil || size != 16+12*3 {
		t.Fatalf("size=%d err=%v", size, err)
	}
	d, err := OpenStripeDirectory(src[:size:size], len(src))
	if err != nil || d.NumCols() != 3 || d.Rows() != 40 {
		t.Fatal(err)
	}
	var dst Batch
	var sc CompressedOpScratch
	calls := 0
	read := func(off, n int) ([]byte, error) { calls++; return src[off : off+n], nil }
	cols := []int{1, 0, 1}
	if err = d.DecodeChunkInto(&dst, 6, 4, cols, &sc, read); err != nil || calls != 3 || !dst.Cols[0].IsNull(1) || dst.Cols[1].I64[3] != 9 || !bytes.Equal(dst.Cols[2].Bytes(2), []byte("test")) {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
	if a := testing.AllocsPerRun(30, func() {
		if err := d.DecodeChunkInto(&dst, 6, 4, cols, &sc, read); err != nil {
			panic(err)
		}
	}); a != 0 {
		t.Fatalf("warm allocations: %v", a)
	}
	calls = 0
	if err = d.DecodeChunkInto(&dst, 10, 5, []int{}, &sc, read); err != nil || calls != 0 || dst.Rows != 5 || len(dst.Cols) != 0 {
		t.Fatalf("count-only calls=%d err=%v", calls, err)
	}
	src[len(src)-1] ^= 1
	if _, _, err = ValidateStripe(src); !errors.Is(err, ErrBadCRC) {
		t.Fatal(err)
	}
	if err = d.DecodeChunkInto(&dst, 1, 1, []int{0}, &sc, read); err != nil {
		t.Fatal(err)
	}
	if err = d.DecodeChunkInto(&dst, 1, 1, []int{0, 2}, &sc, read); !errors.Is(err, ErrBadCRC) || dst.Rows != 0 {
		t.Fatal(err)
	}
	if err = d.DecodeChunkInto(&dst, 1, 1, []int{0}, &sc, func(int, int) ([]byte, error) { return nil, nil }); !errors.Is(err, ErrCorruptStream) {
		t.Fatal(err)
	}
}

func TestDirectoryRejectsInvalidPrefix(t *testing.T) {
	raw := buildBenchStripe(TypeInt64, 1, EncConst, make([]byte, 8))
	size := directorySize(1)
	for n := 0; n < size; n++ {
		if _, err := OpenStripeDirectory(raw[:n], len(raw)); err == nil {
			t.Fatalf("accepted %d bytes", n)
		}
	}
	for i := range size {
		raw[i] ^= 1
		if _, err := OpenStripeDirectory(raw[:size], len(raw)); err == nil {
			t.Fatalf("accepted corruption at %d", i)
		}
		raw[i] ^= 1
	}
	for _, end := range []uint32{0, uint32(size), uint32(len(raw) - 1), uint32(len(raw) + 1), ^uint32(0)} {
		binary.LittleEndian.PutUint32(raw[16:], end)
		binary.LittleEndian.PutUint32(raw[12:], directoryCRC(raw[:size]))
		if _, err := OpenStripeDirectory(raw[:size], len(raw)); err == nil {
			t.Fatalf("accepted end %d", end)
		}
	}
}
