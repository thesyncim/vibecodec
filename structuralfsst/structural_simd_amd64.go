//go:build go1.27 && !go1.28 && goexperiment.simd && amd64

package structuralfsst

import (
	"math/bits"
	"simd/archsimd"
)

var fsstNextEscapeImpl = fsstNextEscapeScalar

func init() {
	if !archsimd.X86.AVX2() {
		return
	}
	fsstNextEscapeImpl = fsstNextEscapeAVX2
}

func fsstNextEscapeScalar(src []byte) int {
	for i, b := range src {
		if b == fsstEscapeCode {
			return i
		}
	}
	return len(src)
}

func fsstNextEscapeAVX2(src []byte) int {
	n := len(src)
	if n < 32 {
		return fsstNextEscapeScalar(src)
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
	return i + fsstNextEscapeScalar(src[i:])
}
