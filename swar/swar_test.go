package swar

import (
	"math"
	"math/rand/v2"
	"testing"
)

func packValues(vals []uint64, width int, padGarbage bool) []byte {
	if width == 0 {
		return nil
	}
	n := len(vals)
	totalBits := n * width
	buf := make([]byte, (totalBits+7)/8)
	for i, v := range vals {
		bit := i * width
		rem := width
		for rem > 0 {
			bi := bit >> 3
			sh := bit & 7
			take := min(rem, 8-sh)
			mask := uint64(1<<uint(take)) - 1
			buf[bi] |= byte((v & mask) << uint(sh))
			v >>= uint(take)
			bit += take
			rem -= take
		}
	}
	if padGarbage && totalBits%8 != 0 {
		last := len(buf) - 1
		used := uint(totalBits % 8)
		buf[last] |= ^byte((1 << used) - 1)
	}
	return buf
}

func oracleCounts(vals []uint64, lo, hi uint64) (eq, lt, bet int) {
	for _, v := range vals {
		if v == lo {
			eq++
		}
		if v < lo {
			lt++
		}
		if v >= lo && v < hi {
			bet++
		}
	}
	return eq, lt, bet
}

func TestPackedParityAllWidths(t *testing.T) {
	rng := rand.New(rand.NewPCG(42, 99))
	widths := []int{0, 1, 2, 3, 5, 7, 8, 9, 10, 13, 16, 24, 32, 48, 56, 57, 63, 64}
	counts := []int{0, 1, 3, 4, 5, 7, 8, 9, 15, 16, 31, 32, 33, 63, 64, 65, 257}

	for _, w := range widths {
		var maxVal uint64
		if w == 64 {
			maxVal = math.MaxUint64
		} else if w > 0 {
			maxVal = (uint64(1) << uint(w)) - 1
		}
		probes := []uint64{0, 1, maxVal}
		if w > 1 {
			half := uint64(1) << uint(w-1)
			probes = append(probes, half-1, half, half+1)
		}
		if w < 64 {
			probes = append(probes, maxVal+1)
		}

		for _, n := range counts {
			vals := make([]uint64, n)
			for i := range vals {
				if w == 0 {
					vals[i] = 0
				} else if w == 64 {
					vals[i] = rng.Uint64()
				} else {
					vals[i] = rng.Uint64() & maxVal
				}
			}
			if n > 0 && w > 0 {
				vals[0] = 0
				vals[n-1] = maxVal
			}
			data := packValues(vals, w, true)

			for _, lo := range probes {
				hi := lo
				if w > 0 {
					hi = lo + maxVal/2 + 1
					if hi < lo {
						hi = maxVal
					}
				}
				wantEq, wantLt, wantBet := oracleCounts(vals, lo, hi)
				if got := CountEqual(data, n, w, lo); got != wantEq {
					t.Fatalf("w=%d n=%d eq(%d): got %d want %d", w, n, lo, got, wantEq)
				}
				if got := CountLess(data, n, w, lo); got != wantLt {
					t.Fatalf("w=%d n=%d lt(%d): got %d want %d", w, n, lo, got, wantLt)
				}
				if got := CountBetween(data, n, w, lo, hi); got != wantBet {
					t.Fatalf("w=%d n=%d between([%d,%d)): got %d want %d", w, n, lo, hi, got, wantBet)
				}
			}
		}
	}
}

func TestSWARBetweenAllSpansAndGuardSIMD(t *testing.T) {
	// Exhaustive 7-bit & 8-bit span boundary check (span <= half vs span > half).
	rng := rand.New(rand.NewPCG(7, 13))
	for _, w := range []int{7, 8, 10, 16} {
		full := uint64(1) << uint(w)
		vals := make([]uint64, 137)
		for i := range vals {
			vals[i] = rng.Uint64() & (full - 1)
		}
		data := packValues(vals, w, true)
		for _, lo := range []uint64{0, 1, full/2 - 1, full / 2, full/2 + 1, full - 2, full - 1, full, full + 5} {
			for _, hi := range []uint64{0, lo, lo + 1, lo + full/2, lo + full/2 + 1, full - 1, full, full + 3} {
				_, _, want := oracleCounts(vals, lo, hi)
				if got := CountBetween(data, len(vals), w, lo, hi); got != want {
					t.Fatalf("w=%d [%d,%d): got %d want %d", w, lo, hi, got, want)
				}
				if got := CountTail(data, len(vals), w, lo, hi, CmpBetween); got != want {
					t.Fatalf("tail w=%d [%d,%d): got %d want %d", w, lo, hi, got, want)
				}
			}
		}

		// GuardSIMD clamp check for lo > maxVal.
		early, adjLo, done := GuardSIMD(data, len(vals), w, full+3, 0, CmpEqual)
		if w == 7 || w == 10 {
			if done || adjLo != full {
				t.Fatalf("GuardSIMD w=%d lo>max: got (%d,%d,%v), want (0,%d,false)", w, early, adjLo, done, full)
			}
		} else {
			if !done || early != 0 {
				t.Fatalf("GuardSIMD w=%d lo>max: got (%d,%d,%v), want (0,_,true)", w, early, adjLo, done)
			}
		}
	}

	// Short/truncated buffer must never panic and returns 0.
	if CountEqual([]byte{1, 2}, 10, 8, 1) != 0 ||
		CountLess([]byte{1, 2}, 10, 8, 2) != 0 ||
		CountBetween([]byte{1, 2}, 10, 8, 1, 5) != 0 ||
		CountBetween([]byte{1, 2}, 10, 8, 1, 256) != 0 {
		t.Fatal("truncated input must return 0")
	}
	if CountEqual(nil, 4, 0, 0) != 4 || CountLess(nil, 4, 0, 1) != 4 || CountBetween(nil, 4, 0, 0, 1) != 4 {
		t.Fatal("zero-width handling mismatch")
	}
	if CountEqual(nil, 4, -1, 0) != 0 || CountEqual(nil, 4, 65, 0) != 0 {
		t.Fatal("invalid width must return 0")
	}
}

func TestSWARZeroAllocs(t *testing.T) {
	const n = 4096
	vals8 := make([]uint64, n)
	vals10 := make([]uint64, n)
	for i := range n {
		vals8[i] = uint64(i & 0xFF)
		vals10[i] = uint64(i & 0x3FF)
	}
	d8 := packValues(vals8, 8, false)
	d10 := packValues(vals10, 10, false)

	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{"CountEqual8", func() { _ = CountEqual8(d8, n, 42) }},
		{"CountLess8", func() { _ = CountLess8(d8, n, 100) }},
		{"CountBetween8", func() { _ = CountBetween8(d8, n, 20, 180) }},
		{"CountEqual10", func() { _ = CountEqual10(d10, n, 512) }},
		{"CountLess10", func() { _ = CountLess10(d10, n, 600) }},
		{"CountBetween10", func() { _ = CountBetween10(d10, n, 100, 900) }},
	} {
		if a := testing.AllocsPerRun(50, tc.fn); a != 0 {
			t.Fatalf("%s: got %.2f allocs/run, want 0", tc.name, a)
		}
	}
}

func BenchmarkSWAR(b *testing.B) {
	const n = 4096
	rng := rand.New(rand.NewPCG(1, 2))
	vals7 := make([]uint64, n)
	vals8 := make([]uint64, n)
	vals10 := make([]uint64, n)
	vals16 := make([]uint64, n)
	for i := range n {
		vals7[i] = rng.Uint64() & 0x7F
		vals8[i] = rng.Uint64() & 0xFF
		vals10[i] = rng.Uint64() & 0x3FF
		vals16[i] = rng.Uint64() & 0xFFFF
	}
	d7 := packValues(vals7, 7, false)
	d8 := packValues(vals8, 8, false)
	d10 := packValues(vals10, 10, false)
	d16 := packValues(vals16, 16, false)

	b.Run("Eq7_4096", func(b *testing.B) {
		b.SetBytes(int64(len(d7)))
		b.ReportAllocs()
		for b.Loop() {
			_ = CountEqual7(d7, n, 63)
		}
	})
	b.Run("Eq8_4096", func(b *testing.B) {
		b.SetBytes(int64(len(d8)))
		b.ReportAllocs()
		for b.Loop() {
			_ = CountEqual8(d8, n, 127)
		}
	})
	b.Run("Between10_4096", func(b *testing.B) {
		b.SetBytes(int64(len(d10)))
		b.ReportAllocs()
		for b.Loop() {
			_ = CountBetween10(d10, n, 128, 768)
		}
	})
	b.Run("Less16_4096", func(b *testing.B) {
		b.SetBytes(int64(len(d16)))
		b.ReportAllocs()
		for b.Loop() {
			_ = CountLess16(d16, n, 32768)
		}
	})
}
