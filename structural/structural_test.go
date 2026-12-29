package structural

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand"
	"testing"
)

func TestStructuralKindsRoundTrip(t *testing.T) {
	cases := []struct {
		name     string
		rows     [][]byte
		wantKind StructuralKind
	}{
		{
			name: "timestamp",
			rows: func() [][]byte {
				out := make([][]byte, 128)
				for i := range out {
					out[i] = []byte(fmt.Sprintf("2026-06-15T12:%02d:%02dZ", i/60, i%60))
				}
				return out
			}(),
			wantKind: StructuralTimestamp,
		},
		{
			name: "uuid",
			rows: func() [][]byte {
				out := make([][]byte, 64)
				for i := range out {
					out[i] = []byte(fmt.Sprintf("550e8400-e29b-41d4-a716-%012x", i))
				}
				return out
			}(),
			wantKind: StructuralUUID,
		},
		{
			name: "ip",
			rows: func() [][]byte {
				out := make([][]byte, 64)
				for i := range out {
					out[i] = []byte(fmt.Sprintf("10.0.%d.%d", i/16, i%16+1))
				}
				return out
			}(),
			wantKind: StructuralIP,
		},
		{
			name: "alp_decimal",
			rows: func() [][]byte {
				rng := rand.New(rand.NewSource(7))
				out := make([][]byte, 256)
				for i := range out {
					out[i] = []byte(fmt.Sprintf("%d.%04d", 100000+rng.Intn(500000), rng.Intn(10000)))
				}
				return out
			}(),
			wantKind: StructuralALP,
		},
		{
			name: "fsst_strings",
			rows: func() [][]byte {
				out := make([][]byte, 256)
				for i := range out {
					out[i] = []byte(fmt.Sprintf("https://api.example.com/v1/organizations/%03d/projects/item-%04d", i%12, i))
				}
				return out
			}(),
			wantKind: StructuralFSST,
		},
		{
			name: "raw",
			rows: [][]byte{
				[]byte("alpha"), []byte("beta"), []byte("gamma"), []byte("delta"),
			},
			wantKind: StructuralRaw,
		},
	}

	var sc StructuralScratch
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			enc, kind := EncodeStructuralStringsInto(nil, tc.rows, &sc)
			if kind != tc.wantKind {
				if tc.wantKind == StructuralALP {
					var ok bool
					enc, ok = tryEncodeALP(nil, tc.rows, &sc.alp)
					if !ok {
						t.Fatalf("tryEncodeALP returned false")
					}
					kind = StructuralALP
				} else {
					t.Fatalf("got kind=%s want=%s", kind, tc.wantKind)
				}
			}
			col, err := DecodeStructuralColumn(enc)
			if err != nil {
				t.Fatalf("DecodeStructuralColumn: %v", err)
			}
			if col.Kind() != kind || col.Len() != len(tc.rows) {
				t.Fatalf("header mismatch: kind=%s len=%d", col.Kind(), col.Len())
			}
			var buf []byte
			for i, want := range tc.rows {
				buf, err = col.DecodeRow(buf[:0], i)
				if err != nil {
					t.Fatalf("DecodeRow(%d): %v", i, err)
				}
				if !bytes.Equal(buf, want) {
					t.Fatalf("row %d: got %q want %q", i, buf, want)
				}
			}
			_, all, err := col.DecodeAllInto(nil, nil, &sc)
			if err != nil {
				t.Fatalf("DecodeAllInto: %v", err)
			}
			for i, want := range tc.rows {
				if !bytes.Equal(all[i], want) {
					t.Fatalf("DecodeAllInto row %d: got %q want %q", i, all[i], want)
				}
			}
		})
	}
}

func TestStructuralVRT1RoundTrip(t *testing.T) {
	const n = 64
	rows := make([][]byte, n)
	for i := range n {
		var buf [16]byte
		copy(buf[0:8], []byte{'V', 'R', 'T', '1', 1, 0, 0, 0})
		buf[8] = byte(i / 8)
		buf[9] = byte(i)
		binary.LittleEndian.PutUint32(buf[10:14], uint32(1000+i))
		buf[14] = 'A'
		buf[15] = 'Z'
		extra := fmt.Sprintf(":tail-%03d-common-suffix-text", i%5)
		rows[i] = append(buf[:], extra...)
	}
	var sc StructuralScratch
	enc, _, ok := TryEncodeVRT1(nil, rows, 1<<20, false, &sc, nil)
	if !ok {
		t.Fatalf("TryEncodeVRT1 returned false")
	}
	col, err := DecodeStructuralColumn(enc)
	if err != nil {
		t.Fatalf("DecodeStructuralColumn(VRT1): %v", err)
	}
	if col.Kind() != StructuralVRT1 {
		t.Fatalf("got kind=%s want vrt1", col.Kind())
	}
	var dst []byte
	for i, want := range rows {
		dst, err = col.DecodeRow(dst[:0], i)
		if err != nil || !bytes.Equal(dst, want) {
			t.Fatalf("row %d: err=%v got=%q want=%q", i, err, dst, want)
		}
	}
}

func TestStructuralSIMDParityU32(t *testing.T) {
	rng := rand.New(rand.NewSource(99))
	for _, n := range []int{0, 1, 7, 15, 16, 23, 64, 255, 512} {
		data := make([]byte, n*4)
		for i := range n {
			binary.LittleEndian.PutUint32(data[i*4:], uint32(rng.Intn(1000)))
		}
		for _, r := range [][2]uint32{{0, 0}, {10, 200}, {500, 999}, {0, 999}} {
			got := countStructuralRangeU32Impl(data, n, r[0], r[1])
			want := countStructuralRangeU32Scalar(data, n, r[0], r[1])
			if got != want {
				t.Fatalf("n=%d [%d,%d]: impl=%d scalar=%d", n, r[0], r[1], got, want)
			}
		}
	}
}

func TestStructuralTimestampZeroAllocsWarm(t *testing.T) {
	rows := make([][]byte, 256)
	for i := range rows {
		rows[i] = []byte(fmt.Sprintf("2026-06-15T12:%02d:%02dZ", i/60, i%60))
	}
	var sc StructuralScratch
	enc, _ := EncodeStructuralStringsInto(nil, rows, &sc)
	var col StructuralColumn
	if err := DecodeStructuralColumnInto(&col, enc); err != nil {
		t.Fatal(err)
	}
	var buf [64]byte
	t0, _ := col.TimestampNanos(10)
	t1, _ := col.TimestampNanos(100)
	allocs := testing.AllocsPerRun(500, func() {
		_, err := col.DecodeRow(buf[:0], 42)
		if err != nil {
			t.Fatal(err)
		}
		c, err := col.CountTimestampRange(t0, t1, true, true)
		if err != nil || c != 91 {
			t.Fatalf("range count=(%d,%v) want 91", c, err)
		}
	})
	if allocs != 0 {
		t.Fatalf("structural warm allocs = %.2f, want 0", allocs)
	}
}

func FuzzDecodeStructuralColumn(f *testing.F) {
	f.Add([]byte{'V', 'S', 1, 0, 0, 0, 0, 0})
	f.Add(make([]byte, 32))
	f.Fuzz(func(t *testing.T, data []byte) {
		var col StructuralColumn
		_ = DecodeStructuralColumnInto(&col, data)
	})
}
