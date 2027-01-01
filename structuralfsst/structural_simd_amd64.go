//go:build go1.27 && !go1.28 && goexperiment.simd && amd64

package structuralfsst

import (
	"math/bits"
	"simd/archsimd"
)

var (
	fsstNextEscapeImpl = fsstNextEscapeSWAR
	fsstNextCodeGEImpl = fsstNextCodeGESWAR
)

func init() {
	if !archsimd.X86.AVX2() {
		return
	}
	fsstNextEscapeImpl = fsstNextEscapeAVX2
	fsstNextCodeGEImpl = fsstNextCodeGEAVX2
}

func fsstNextEscapeAVX2(src []byte) int {
	n := len(src)
	if n < 32 {
		return fsstNextEscapeSWAR(src)
	}
	needle := archsimd.BroadcastUint8x32(fsstEscapeCode)
	i := 0
	for n-i >= 32 {
		m := archsimd.LoadUint8x32Array((*[32]uint8)(src[i:])).Equal(needle).ToBits()
		if m != 0 {
			archsimd.ClearAVXUpperBits()
			return i + bits.TrailingZeros32(m)
		}
		i += 32
	}
	archsimd.ClearAVXUpperBits()
	return i + fsstNextEscapeSWAR(src[i:])
}

func fsstNextCodeGEAVX2(src []byte, limit uint8) int {
	n := len(src)
	if limit == 0 {
		return 0
	}
	if n < 32 {
		return fsstNextCodeGESWAR(src, limit)
	}
	needle := archsimd.BroadcastUint8x32(limit)
	i := 0
	for n-i >= 32 {
		m := archsimd.LoadUint8x32Array((*[32]uint8)(src[i:])).GreaterEqual(needle).ToBits()
		if m != 0 {
			archsimd.ClearAVXUpperBits()
			return i + bits.TrailingZeros32(m)
		}
		i += 32
	}
	archsimd.ClearAVXUpperBits()
	return i + fsstNextCodeGESWAR(src[i:], limit)
}
