//go:build go1.27 && !go1.28 && goexperiment.simd && arm64

package structuralfsst

import (
	"math/bits"
	"simd/archsimd"
)

var (
	fsstNextEscapeImpl = fsstNextEscapeNEON
	fsstNextCodeGEImpl = fsstNextCodeGENEON
)

func fsstNextEscapeNEON(src []byte) int {
	n := len(src)
	if n < 16 {
		return fsstNextEscapeSWAR(src)
	}
	needle := archsimd.BroadcastUint8x16(fsstEscapeCode)
	i := 0
	for n-i >= 32 {
		eq0 := archsimd.LoadUint8x16Array((*[16]uint8)(src[i:])).Equal(needle)
		eq1 := archsimd.LoadUint8x16Array((*[16]uint8)(src[i+16:])).Equal(needle)
		anyW := eq0.Or(eq1).ToInt8x16().ToBits().ReshapeToUint64s()
		if anyW.GetElem(0)|anyW.GetElem(1) != 0 {
			w0 := eq0.ToInt8x16().ToBits().ReshapeToUint64s()
			if lo := w0.GetElem(0); lo != 0 {
				return i + bits.TrailingZeros64(lo)/8
			}
			if hi := w0.GetElem(1); hi != 0 {
				return i + 8 + bits.TrailingZeros64(hi)/8
			}
			w1 := eq1.ToInt8x16().ToBits().ReshapeToUint64s()
			if lo := w1.GetElem(0); lo != 0 {
				return i + 16 + bits.TrailingZeros64(lo)/8
			}
			return i + 24 + bits.TrailingZeros64(w1.GetElem(1))/8
		}
		i += 32
	}
	for n-i >= 16 {
		eq := archsimd.LoadUint8x16Array((*[16]uint8)(src[i:])).Equal(needle)
		w := eq.ToInt8x16().ToBits().ReshapeToUint64s()
		if lo := w.GetElem(0); lo != 0 {
			return i + bits.TrailingZeros64(lo)/8
		}
		if hi := w.GetElem(1); hi != 0 {
			return i + 8 + bits.TrailingZeros64(hi)/8
		}
		i += 16
	}
	return i + fsstNextEscapeSWAR(src[i:])
}

func fsstNextCodeGENEON(src []byte, limit uint8) int {
	n := len(src)
	if limit == 0 {
		return 0
	}
	if n < 16 {
		return fsstNextCodeGESWAR(src, limit)
	}
	needle := archsimd.BroadcastUint8x16(limit)
	i := 0
	for n-i >= 32 {
		ge0 := archsimd.LoadUint8x16Array((*[16]uint8)(src[i:])).GreaterEqual(needle)
		ge1 := archsimd.LoadUint8x16Array((*[16]uint8)(src[i+16:])).GreaterEqual(needle)
		anyW := ge0.Or(ge1).ToInt8x16().ToBits().ReshapeToUint64s()
		if anyW.GetElem(0)|anyW.GetElem(1) != 0 {
			w0 := ge0.ToInt8x16().ToBits().ReshapeToUint64s()
			if lo := w0.GetElem(0); lo != 0 {
				return i + bits.TrailingZeros64(lo)/8
			}
			if hi := w0.GetElem(1); hi != 0 {
				return i + 8 + bits.TrailingZeros64(hi)/8
			}
			w1 := ge1.ToInt8x16().ToBits().ReshapeToUint64s()
			if lo := w1.GetElem(0); lo != 0 {
				return i + 16 + bits.TrailingZeros64(lo)/8
			}
			return i + 24 + bits.TrailingZeros64(w1.GetElem(1))/8
		}
		i += 32
	}
	for n-i >= 16 {
		ge := archsimd.LoadUint8x16Array((*[16]uint8)(src[i:])).GreaterEqual(needle)
		w := ge.ToInt8x16().ToBits().ReshapeToUint64s()
		if lo := w.GetElem(0); lo != 0 {
			return i + bits.TrailingZeros64(lo)/8
		}
		if hi := w.GetElem(1); hi != 0 {
			return i + 8 + bits.TrailingZeros64(hi)/8
		}
		i += 16
	}
	return i + fsstNextCodeGESWAR(src[i:], limit)
}
