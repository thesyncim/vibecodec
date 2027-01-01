package structuralfsst

import (
	"math/rand/v2"
	"testing"
)

func refNextCodeGE(src []byte, limit uint8) int {
	for i, b := range src {
		if b >= limit {
			return i
		}
	}
	return len(src)
}

func refValidateOffsetsFSST(idx OffsetIndex, data []byte, symCnt int) error {
	if err := idx.validate(len(data)); err != nil {
		return err
	}
	if symCnt < 0 || symCnt > MaxSymbols {
		return ErrStructuralCorrupt
	}
	for row := range idx.rows {
		s, e, err := idx.rowSpan(row, len(data))
		if err != nil {
			return err
		}
		for p := s; p < e; {
			code := data[p]
			if code == EscapeCode {
				if p+1 >= e {
					return ErrStructuralCorrupt
				}
				p += 2
				continue
			}
			if int(code) >= symCnt {
				return ErrStructuralCorrupt
			}
			p++
		}
	}
	return nil
}

func TestFSSTBulkValidationDifferential(t *testing.T) {
	// Exhaustive limit/position checks for fsstNextCodeGEImpl & fsstNextEscapeImpl.
	for _, n := range []int{0, 1, 7, 8, 9, 15, 16, 17, 31, 32, 33, 63, 64, 65, 97} {
		buf := make([]byte, n)
		for _, limit := range []uint8{0, 1, 2, 127, 128, 129, 254, 255} {
			if limit > 0 {
				for i := range buf {
					buf[i] = limit - 1
				}
			}
			if got, want := fsstNextCodeGEImpl(buf, limit), refNextCodeGE(buf, limit); got != want {
				t.Fatalf("absent n=%d lim=%d got=%d want=%d", n, limit, got, want)
			}
			for _, pos := range []int{0, 1, 7, 8, 15, 16, 24, 31, 32, n / 2, n - 1} {
				if pos < 0 || pos >= n {
					continue
				}
				buf[pos] = limit
				if got, want := fsstNextCodeGEImpl(buf, limit), refNextCodeGE(buf, limit); got != want {
					t.Fatalf("hit n=%d lim=%d pos=%d got=%d want=%d", n, limit, pos, got, want)
				}
				if limit > 0 {
					buf[pos] = limit - 1
				}
			}
		}
	}

	// 25,000 random valid & corrupted multi-row FSST offset inputs.
	rng := rand.New(rand.NewPCG(0x12345678, 0x9abcdef0))
	const trials = 25000
	for trial := range trials {
		symCnt := rng.IntN(256)
		switch trial % 10 {
		case 0:
			symCnt = 0
		case 1:
			symCnt = 128
		case 2:
			symCnt = 129
		case 3:
			symCnt = 254
		case 4:
			symCnt = 255
		}
		rows := rng.IntN(48)
		rowSlices := make([][]byte, rows)
		corrupt := rng.IntN(2) == 1
		var data []byte
		for r := range rows {
			var rlen int
			switch rng.IntN(6) {
			case 0:
				rlen = 0
			case 1:
				rlen = 1
			case 2:
				rlen = 2 + rng.IntN(5)
			default:
				rlen = rng.IntN(48)
			}
			b := make([]byte, rlen)
			if !corrupt {
				// Construct guaranteed valid row.
				for p := 0; p < rlen; {
					if symCnt == 0 {
						if rlen&1 != 0 {
							b = b[:rlen-1]
							break
						}
						b[p] = EscapeCode
						b[p+1] = byte(rng.IntN(256))
						p += 2
						continue
					}
					if p+1 < rlen && rng.IntN(8) == 0 {
						b[p] = EscapeCode
						b[p+1] = byte(rng.IntN(256))
						p += 2
						continue
					}
					b[p] = byte(rng.IntN(symCnt))
					p++
				}
			} else {
				// Mix valid codes, escapes, invalid codes, and boundary escapes.
				for p := 0; p < rlen; {
					if symCnt > 0 && rng.IntN(6) != 0 {
						b[p] = byte(rng.IntN(symCnt))
						p++
						continue
					}
					if rng.IntN(2) == 0 {
						b[p] = EscapeCode
						if p+1 < rlen {
							b[p+1] = byte(rng.IntN(256))
						}
						p += 2
						continue
					}
					b[p] = byte(symCnt + rng.IntN(256-symCnt))
					p++
				}
			}
			rowSlices[r] = b
			data = append(data, b...)
		}
		// Inject a single targeted corruption on ~half of corrupt trials.
		if corrupt && len(data) > 0 && rng.IntN(2) == 0 {
			pos := rng.IntN(len(data))
			if symCnt < MaxSymbols && rng.IntN(2) == 0 {
				data[pos] = byte(symCnt + rng.IntN(MaxSymbols-symCnt))
			} else {
				data[pos] = EscapeCode
			}
		}
		offBuf := EncodeOffsets(nil, rowSlices)
		idx, _, err := ParseOffsets(offBuf, rows)
		if err != nil {
			t.Fatalf("trial=%d ParseOffsets: %v", trial, err)
		}
		got := ValidateOffsets(idx, data, symCnt)
		want := refValidateOffsetsFSST(idx, data, symCnt)
		if (got == nil) != (want == nil) {
			t.Fatalf("trial=%d symCnt=%d rows=%d len=%d: got=%v want=%v", trial, symCnt, rows, len(data), got, want)
		}
	}
}

func makeSyntheticFSST(rows, rowLen, symCnt, escEvery int) (OffsetIndex, []byte) {
	rowSlices := make([][]byte, rows)
	for r := range rows {
		b := make([]byte, rowLen)
		for i := range rowLen {
			if escEvery > 0 && (r*rowLen+i)%escEvery == escEvery-1 && i+1 < rowLen {
				b[i] = EscapeCode
				continue
			}
			if symCnt > 0 {
				b[i] = byte((r*13 + i*7) % symCnt)
			}
		}
		if symCnt == 0 {
			for i := 0; i+1 < rowLen; i += 2 {
				b[i] = EscapeCode
				b[i+1] = byte(i)
			}
		}
		rowSlices[r] = b
	}
	var offBuf []byte
	offBuf = EncodeOffsets(offBuf, rowSlices)
	idx, _, err := ParseOffsets(offBuf, rows)
	if err != nil {
		panic(err)
	}
	data := make([]byte, 0, rows*rowLen)
	for _, r := range rowSlices {
		data = append(data, r...)
	}
	return idx, data
}

func BenchmarkValidateOffsetsFSST(b *testing.B) {
	cases := []struct {
		name     string
		rows     int
		rowLen   int
		symCnt   int
		escEvery int
	}{
		{"sym120_noesc_256x32", 256, 32, 120, 0},
		{"sym200_noesc_256x32", 256, 32, 200, 0},
		{"sym200_esc17_256x32", 256, 32, 200, 17},
		{"sym200_short_1024x8", 1024, 8, 200, 0},
		{"sym255_noesc_256x32", 256, 32, 255, 0},
		{"sym255_esc17_256x32", 256, 32, 255, 17},
	}
	for _, tc := range cases {
		idx, data := makeSyntheticFSST(tc.rows, tc.rowLen, tc.symCnt, tc.escEvery)
		if err := ValidateOffsets(idx, data, tc.symCnt); err != nil {
			b.Fatalf("%s: unexpected error: %v", tc.name, err)
		}
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if err := ValidateOffsets(idx, data, tc.symCnt); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
