package compactstream

import (
	"fmt"
	"math/bits"
	"math/rand/v2"
	"testing"
)

func refValidatePackedCodesBelow(src []byte, count, width int, limit uint64) bool {
	if count <= 0 {
		return true
	}
	if limit == 0 || width < 0 || width > 64 {
		return false
	}
	if width == 0 {
		return true
	}
	if (uint64(count)*uint64(width)+7)/8 > uint64(len(src)) {
		return false
	}
	for i := range count {
		if compactReadBits(src, i*width, width) >= limit {
			return false
		}
	}
	return true
}

func TestValidatePackedCodesBelowDifferential(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x5eed1234, 0xcafebabe))

	// Exhaustive boundary checks for small widths & limits.
	for width := 1; width <= 8; width++ {
		maxCode := uint64(1) << uint(width)
		for limit := uint64(1); limit <= maxCode; limit++ {
			for _, count := range []int{0, 1, 7, 8, 9, 15, 16, 17, 31, 32, 33, 64, 65} {
				nbytes := (count*width + 7) / 8
				buf := make([]byte, nbytes)
				for i := range count {
					compactPutBits(buf, i*width, width, uint64(i)%limit)
				}
				if got, want := validatePackedCodesBelow(buf, count, width, limit), refValidatePackedCodesBelow(buf, count, width, limit); got != want || !got {
					t.Fatalf("valid w=%d lim=%d count=%d got=%v want=%v", width, limit, count, got, want)
				}
				if count > 0 && limit < maxCode {
					// Corrupt last element to exactly limit.
					clear(buf)
					compactPutBits(buf, (count-1)*width, width, limit)
					if got, want := validatePackedCodesBelow(buf, count, width, limit), refValidatePackedCodesBelow(buf, count, width, limit); got != want || got {
						t.Fatalf("corrupt last w=%d lim=%d count=%d got=%v want=%v", width, limit, count, got, want)
					}
				}
			}
		}
	}

	// 25,000 randomized valid & corrupted inputs across ALL widths 0..64.
	const trials = 25000
	var buf []byte
	for trial := range trials {
		width := rng.IntN(65)
		count := rng.IntN(140)
		if trial%20 == 0 {
			count = 0
		}
		var maxCode uint64
		if width == 64 {
			maxCode = ^uint64(0)
		} else {
			maxCode = (uint64(1) << uint(width)) - 1
		}
		var limit uint64
		switch rng.IntN(5) {
		case 0:
			limit = uint64(rng.IntN(16))
		case 1:
			limit = uint64(127 + rng.IntN(4))
		case 2:
			limit = maxCode
		case 3:
			if width < 64 {
				limit = maxCode + 1
			} else {
				limit = ^uint64(0)
			}
		default:
			if maxCode == ^uint64(0) {
				limit = rng.Uint64()
			} else {
				limit = rng.Uint64N(maxCode + 2)
			}
		}
		nbytes := (count*width + 7) / 8
		if cap(buf) < nbytes {
			buf = make([]byte, nbytes)
		} else {
			buf = buf[:nbytes]
			clear(buf)
		}
		mode := rng.IntN(3)
		if width > 0 && count > 0 && limit > 0 {
			switch mode {
			case 0:
				// Guaranteed valid codes in [0, limit).
				for i := range count {
					v := rng.Uint64N(limit)
					if width < 64 {
						v &= maxCode
					}
					compactPutBits(buf, i*width, width, v)
				}
			case 1:
				// Valid base with one corrupted code (at random position).
				for i := range count {
					v := rng.Uint64N(limit)
					if width < 64 {
						v &= maxCode
					}
					compactPutBits(buf, i*width, width, v)
				}
				if limit <= maxCode {
					pos := rng.IntN(count)
					bad := limit
					if maxCode > limit && rng.IntN(2) == 0 {
						bad = limit + rng.Uint64N(maxCode-limit+1)
					}
					// Clear existing bits at pos first.
					for b := range width {
						bit := pos*width + b
						buf[bit>>3] &^= 1 << uint(bit&7)
					}
					compactPutBits(buf, pos*width, width, bad)
				}
			case 2:
				// Completely random bytes (exercises OR false positives & multi-error).
				for i := range buf {
					buf[i] = byte(rng.Uint32())
				}
			}
		}
		got := validatePackedCodesBelow(buf, count, width, limit)
		want := refValidatePackedCodesBelow(buf, count, width, limit)
		if got != want {
			t.Fatalf("trial=%d mode=%d width=%d count=%d limit=%d: got=%v want=%v", trial, mode, width, count, limit, got, want)
		}
	}
}

func makePackedCodes(count, width int, limit uint64) []byte {
	nbytes := (count*width + 7) / 8
	buf := make([]byte, nbytes)
	for i := range count {
		v := uint64(i*37+13) % limit
		compactPutBits(buf, i*width, width, v)
	}
	return buf
}

func BenchmarkValidatePackedCodes(b *testing.B) {
	cases := []struct {
		name  string
		count int
		width int
		limit uint64
	}{
		{"w2_lim3_4096", 4096, 2, 3},
		{"w3_lim5_4096", 4096, 3, 5},
		{"w4_lim12_4096", 4096, 4, 12},
		{"w5_lim26_4096", 4096, 5, 26},
		{"w6_lim37_4096", 4096, 6, 37},
		{"w8_lim200_4096", 4096, 8, 200},
		{"w9_lim300_4096", 4096, 9, 300},
		{"w10_lim700_4096", 4096, 10, 700},
	}
	for _, tc := range cases {
		// Build a valid compactStreamDictionary view and call validate() directly.
		dictDir := make([]byte, 2*tc.limit)
		dictData := make([]byte, tc.limit)
		for i := range int(tc.limit) {
			dictData[i] = byte('a' + (i % 26))
			dictDir[i*2] = byte(i + 1)
			dictDir[i*2+1] = byte((i + 1) >> 8)
		}
		data := makePackedCodes(tc.count, tc.width, tc.limit)
		v := compactStreamView{
			kind:      compactStreamDictionary,
			width:     uint8(bits.Len(uint(tc.limit - 1))),
			count:     tc.count,
			dictCount: int(tc.limit),
			dictDir:   dictDir,
			dictData:  dictData,
			data:      data,
		}
		if err := v.validate(); err != nil {
			b.Fatalf("%s: unexpected error: %v", tc.name, err)
		}
		b.Run(fmt.Sprintf("dict_%s", tc.name), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if err := v.validate(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkValidateCompactAlphabet(b *testing.B) {
	for _, tc := range []struct {
		name     string
		rows     int
		rowLen   int
		alphabet int
	}{
		{"a26_w5_256x32", 256, 32, 26},
		{"a37_w6_256x32", 256, 32, 37},
		{"a10_w4_256x32", 256, 32, 10},
	} {
		width := bits.Len(uint(tc.alphabet - 1))
		blocks := (tc.rows + compactStreamRestart - 1) / compactStreamRestart
		buf := make([]byte, 4*blocks)
		for blk := range blocks {
			off := len(buf)
			buf[blk*4] = byte(off)
			buf[blk*4+1] = byte(off >> 8)
			buf[blk*4+2] = byte(off >> 16)
			buf[blk*4+3] = byte(off >> 24)
			buf = appendCompactUvarint(buf, uint64(tc.rowLen))
			buf = append(buf, 0) // lengthWidth = 0
			rowsInBlk := min(compactStreamRestart, tc.rows-blk*compactStreamRestart)
			chars := rowsInBlk * tc.rowLen
			packed := makePackedCodes(chars, width, uint64(tc.alphabet))
			buf = append(buf, packed...)
		}
		if !validateCompactAlphabet(buf, tc.rows, width, tc.alphabet) {
			b.Fatalf("%s: validation failed", tc.name)
		}
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if !validateCompactAlphabet(buf, tc.rows, width, tc.alphabet) {
					b.Fatal("unexpected fail")
				}
			}
		})
	}
}
