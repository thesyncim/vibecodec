package columnbatch

import (
	"encoding/binary"
	"fmt"
	"math"
	"math/rand"
	"testing"
)

func TestEncDoDRoundTripAndEdgeCases(t *testing.T) {
	rng := rand.New(rand.NewSource(101))

	cases := []struct {
		name  string
		rows  int
		build func(col *Column, rows int)
	}{
		{
			name: "constant_step_64",
			rows: 64,
			build: func(col *Column, rows int) {
				for i := 0; i < rows; i++ {
					col.AppendInt64(1_700_000_000_000 + int64(i)*1000)
				}
			},
		},
		{
			name: "jitter_timestamps_all_prefix_tiers",
			rows: 1024,
			build: func(col *Column, rows int) {
				ts := int64(1_700_000_000_000_000)
				for i := 0; i < rows; i++ {
					var jitter int64
					switch i % 10 {
					case 0, 1, 2:
						jitter = 0 // 1-bit code
					case 3, 4:
						jitter = int64((i % 127) - 63) // [-63, 64]
					case 5:
						jitter = 64 // upper boundary of 7-bit zigzag
					case 6:
						jitter = -63 // lower boundary of 7-bit zigzag
					case 7:
						jitter = 400 // 10-bit tier
					case 8:
						jitter = -5000 // 14-bit tier
					case 9:
						jitter = 5_000_000_000 // 64-bit tier
					}
					ts += 1_000_000 + jitter
					col.AppendInt64(ts)
				}
			},
		},
		{
			name: "min_max_int64_overflow",
			rows: 200,
			build: func(col *Column, rows int) {
				for i := 0; i < rows; i++ {
					switch i % 4 {
					case 0:
						col.AppendInt64(math.MinInt64)
					case 1:
						col.AppendInt64(math.MaxInt64)
					case 2:
						col.AppendInt64(math.MinInt64 + 1)
					case 3:
						col.AppendInt64(math.MaxInt64 - 1)
					}
				}
			},
		},
		{
			name: "nulls_leading_middle_all_null_block",
			rows: 260,
			build: func(col *Column, rows int) {
				for i := 0; i < rows; i++ {
					// Block 1 (rows 64..127) is entirely NULL.
					if i < 5 || (i >= 64 && i < 128) || i%13 == 0 || i == rows-1 {
						col.AppendNull()
					} else {
						col.AppendInt64(10_000 + int64(i)*100 + int64(rng.Intn(7)-3))
					}
				}
			},
		},
		{
			name: "boundary_lengths",
			rows: 65,
			build: func(col *Column, rows int) {
				for i := 0; i < rows; i++ {
					col.AppendInt64(-50000 + int64(i)*33 + int64((i%5)-2))
				}
			},
		},
		{
			name: "single_row_in_block_tail",
			rows: 4,
			build: func(col *Column, rows int) {
				col.AppendInt64(10)
				col.AppendInt64(25)
				col.AppendInt64(42)
				col.AppendInt64(60)
			},
		},
	}

	var enc StripeEncoder
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var src Column
			src.Init(ColSpec{Name: "ts", Type: TypeInt64})
			tc.build(&src, tc.rows)

			encoded, ok := enc.tryEncodeDoD(&src, tc.rows, math.MaxInt)
			if !ok {
				t.Fatalf("tryEncodeDoD returned ok=false for %s", tc.name)
			}

			var dst Column
			dst.Init(ColSpec{Name: "ts", Type: TypeInt64})
			dst.resizeNulls(tc.rows)
			copy(dst.Nulls, src.Nulls)
			dst.hasNulls = src.hasNulls
			dst.Rows = tc.rows

			if err := dst.decodeDoD(tc.rows, encoded); err != nil {
				t.Fatalf("decodeDoDColumn: %v", err)
			}
			for i := 0; i < tc.rows; i++ {
				if src.IsNull(i) {
					continue
				}
				if dst.I64[i] != src.I64[i] {
					t.Fatalf("row %d: got %d, want %d", i, dst.I64[i], src.I64[i])
				}
			}

			// Verify single-row decoder matches every non-null row.
			var rowCol Column
			rowCol.Init(ColSpec{Name: "ts", Type: TypeInt64})
			rowCol.Nulls = src.Nulls
			rowCol.hasNulls = src.hasNulls
			for _, idx := range []int{0, 1, tc.rows / 2, tc.rows - 1} {
				if src.IsNull(idx) {
					continue
				}
				if err := rowCol.decodeDoDRow(tc.rows, idx, encoded); err != nil {
					t.Fatalf("decodeDoDRow(%d): %v", idx, err)
				}
				if rowCol.I64[0] != src.I64[idx] {
					t.Fatalf("decodeDoDRow(%d): got %d, want %d", idx, rowCol.I64[0], src.I64[idx])
				}
			}
		})
	}
}

func TestEncDoDAutoSelectedAndZeroAlloc(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	src := GetBatch()
	defer PutBatch(src)
	src.ResetSchema(ColSpec{Name: "ts", Type: TypeInt64})
	ts := int64(1_735_000_000_000_000_000)
	for i := 0; i < MaxBatchRows; i++ {
		ts += 10_000_000 + int64(rng.Intn(9)-4)
		// Occasional big spike to defeat fixed-width DeltaFOR while DoD stays tiny.
		if i == 500 || i == 2500 {
			ts += 1_000_000_000_000
		}
		src.Cols[0].AppendInt64(ts)
	}
	src.Rows = MaxBatchRows

	stripe, err := EncodeBatch(nil, src)
	if err != nil {
		t.Fatalf("EncodeBatch: %v", err)
	}
	encs := inspectStripeColEncodings(t, stripe)
	if encs[0] != EncDoD {
		t.Fatalf("expected EncDoD to be auto-selected, got %v", encs[0])
	}

	dst := GetBatch()
	defer PutBatch(dst)
	if err := DecodeBatchInto(dst, stripe); err != nil {
		t.Fatalf("DecodeBatchInto: %v", err)
	}
	assertBatchesEqual(t, src, dst)

	if allocs := testing.AllocsPerRun(50, func() {
		if err := DecodeBatchInto(dst, stripe); err != nil {
			t.Fatal(err)
		}
	}); allocs != 0 {
		t.Fatalf("warm DecodeBatchInto(EncDoD) allocated %.2f allocs/op, want 0", allocs)
	}
}

func TestEncDoDFailClosed(t *testing.T) {
	var enc StripeEncoder
	var src Column
	src.Init(ColSpec{Name: "ts", Type: TypeInt64})
	for i := 0; i < 128; i++ {
		src.AppendInt64(1000 + int64(i)*10 + int64(i%3))
	}
	valid, ok := enc.tryEncodeDoD(&src, 128, math.MaxInt)
	if !ok {
		t.Fatal("tryEncodeDoD failed")
	}

	cases := []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"short_header", []byte{1, 0, 0}},
		{"wrong_block_count", func() []byte {
			b := append([]byte(nil), valid...)
			binary.LittleEndian.PutUint32(b[0:4], 99)
			return b
		}()},
		{"oob_offset", func() []byte {
			b := append([]byte(nil), valid...)
			binary.LittleEndian.PutUint32(b[4:8], 0xFFFF)
			return b
		}()},
		{"decreasing_offsets", func() []byte {
			b := append([]byte(nil), valid...)
			binary.LittleEndian.PutUint32(b[4:8], 10)
			binary.LittleEndian.PutUint32(b[8:12], 5)
			return b
		}()},
		{"min_gt_max", func() []byte {
			b := append([]byte(nil), valid...)
			blocksStart := 4 + 2*4
			off := int(binary.LittleEndian.Uint32(b[4:8]))
			binary.LittleEndian.PutUint64(b[blocksStart+off+16:blocksStart+off+24], 999)
			binary.LittleEndian.PutUint64(b[blocksStart+off+24:blocksStart+off+32], 1)
			return b
		}()},
		{"bad_bit_len", func() []byte {
			b := append([]byte(nil), valid...)
			blocksStart := 4 + 2*4
			off := int(binary.LittleEndian.Uint32(b[4:8]))
			binary.LittleEndian.PutUint16(b[blocksStart+off+32:blocksStart+off+34], 0xFFF)
			return b
		}()},
		{"truncated", valid[:len(valid)-1]},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var dst Column
			dst.Init(ColSpec{Name: "ts", Type: TypeInt64})
			dst.resizeNulls(128)
			if err := dst.decodeDoD(128, tc.data); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}

	// Ensure crafted EncDoD inside full stripe passes CRC check then fails closed.
	bad := append([]byte(nil), valid...)
	bad = bad[:len(bad)-2]
	stripe := craftSingleColStripe(t, TypeInt64, 128, EncDoD, bad)
	dst := GetBatch()
	defer PutBatch(dst)
	if err := DecodeBatchInto(dst, stripe); err == nil {
		t.Fatal("expected error for corrupted EncDoD stripe")
	}

	// Ensure bit flip fails CRC check.
	goodStripe := craftSingleColStripe(t, TypeInt64, 128, EncDoD, valid)
	goodStripe[len(goodStripe)-1] ^= 0x01
	if err := DecodeBatchInto(dst, goodStripe); err != ErrBadCRC {
		t.Fatalf("expected ErrBadCRC, got %v", err)
	}
	// Extra unused trailing byte must fail closed.
	extraByte := append(append([]byte(nil), valid...), 0x00)
	blocksStart := 4 + 2*4
	off1 := int(binary.LittleEndian.Uint32(extraByte[8:12]))
	bitLen := binary.LittleEndian.Uint16(extraByte[blocksStart+off1+32 : blocksStart+off1+34])
	binary.LittleEndian.PutUint16(extraByte[blocksStart+off1+32:blocksStart+off1+34], bitLen+1)
	var extraDst Column
	extraDst.Init(ColSpec{Name: "ts", Type: TypeInt64})
	extraDst.resizeNulls(128)
	if err := extraDst.decodeDoD(128, extraByte); err == nil {
		t.Fatal("expected error for extra unused trailing byte in DoD mini-block")
	}
	_ = fmt.Sprintf("")
}

func TestEncDoDDecodeBoundaryLengthsAndAllNullRanges(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	var enc StripeEncoder
	for _, rows := range []int{4, 7, 63, 64, 65, 127, 128, 129, 4096, 65536} {
		src := Column{Name: "k", Type: TypeInt64, Rows: rows, I64: make([]int64, rows), Nulls: make([]uint64, NullWords(rows))}
		val := int64(409_600)
		for i := range rows {
			if rows >= 64 && i%37 == 0 {
				src.Nulls[i>>6] |= 1 << uint(i&63)
				src.hasNulls = true
				continue
			}
			// Mix constant stride (hits all-zero fast path) with every prefix tier.
			if i%5 == 0 {
				switch (i / 5) % 4 {
				case 0:
					val += 100 + int64(rng.Intn(120)-60)
				case 1:
					val += 100 + int64(rng.Intn(900)-450)
				case 2:
					val += 100 + int64(rng.Intn(14000)-7000)
				case 3:
					val += 1_000_000_000
				}
			} else {
				val += 100
			}
			src.I64[i] = val
		}
		encoded, ok := enc.tryEncodeDoD(&src, rows, math.MaxInt)
		if !ok {
			t.Fatalf("tryEncodeDoD(rows=%d) failed", rows)
		}
		var nullData []byte
		if src.hasNulls {
			nullData = make([]byte, len(src.Nulls)*8)
			for i, w := range src.Nulls {
				binary.LittleEndian.PutUint64(nullData[i*8:i*8+8], w)
			}
		}
		full := make([]int64, rows)
		if err := decodeDoDRange(rows, 0, rows, nullData, src.hasNulls, encoded, full); err != nil {
			t.Fatalf("decodeDoDRange full rows=%d: %v", rows, err)
		}
		for i := range rows {
			if !src.IsNull(i) && full[i] != src.I64[i] {
				t.Fatalf("rows=%d i=%d got=%d want=%d", rows, i, full[i], src.I64[i])
			}
		}
		// Unaligned sub-range slice test.
		start := rows / 3
		count := max(1, rows/2)
		if start+count > rows {
			count = rows - start
		}
		sub := make([]int64, count)
		if err := decodeDoDRange(rows, start, count, nullData, src.hasNulls, encoded, sub); err != nil {
			t.Fatalf("decodeDoDRange sub rows=%d [%d,%d): %v", rows, start, start+count, err)
		}
		for i := range count {
			if !src.IsNull(start+i) && sub[i] != src.I64[start+i] {
				t.Fatalf("sub rows=%d i=%d got=%d want=%d", rows, start+i, sub[i], src.I64[start+i])
			}
		}
	}
}

func makeBenchDoDStripe(b *testing.B, rows int, constantStride bool) ([]byte, []byte) {
	b.Helper()
	col := Column{Name: "k", Type: TypeInt64, Rows: rows, I64: make([]int64, rows)}
	rng := rand.New(rand.NewSource(9))
	for i := range rows {
		if constantStride {
			if i%100 == 0 {
				col.I64[i] = int64((i % 4096) * 100)
			} else {
				col.I64[i] = 409600 + int64(i)*100 + 1
			}
		} else {
			col.I64[i] = int64(i)*100 + int64(rng.Intn(7)-3)
		}
	}
	var enc StripeEncoder
	raw, ok := enc.tryEncodeDoD(&col, rows, math.MaxInt)
	if !ok {
		b.Fatal("tryEncodeDoD failed")
	}
	rawCopy := append([]byte(nil), raw...)
	stripe, err := enc.EncodeWideStripe(nil, &WideBatch{Cols: []Column{col}, Rows: rows})
	if err != nil {
		b.Fatal(err)
	}
	return rawCopy, stripe
}

func BenchmarkDecodeDoD65k(b *testing.B) {
	const rows = 65536
	for _, tc := range []struct {
		name   string
		constS bool
	}{{"FactStride", true}, {"Jitter", false}} {
		raw, _ := makeBenchDoDStripe(b, rows, tc.constS)
		var col Column
		col.Init(ColSpec{Name: "k", Type: TypeInt64})
		col.resizeNulls(rows)
		col.resizeI64(rows)
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				if err := col.decodeDoD(rows, raw); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkDecodeWideChunkDoD65k(b *testing.B) {
	const rows = 65536
	_, stripe := makeBenchDoDStripe(b, rows, true)
	dst := GetBatch()
	defer PutBatch(dst)
	var sc CompressedOpScratch
	cols := []int{0}
	b.ReportAllocs()
	for range b.N {
		for start := 0; start < rows; start += MaxBatchRows {
			n := min(MaxBatchRows, rows-start)
			if err := DecodeWideStripeChunkWithScratchInto(dst, stripe, start, n, cols, &sc); err != nil {
				b.Fatal(err)
			}
		}
	}
}
