//go:build go1.27 && !go1.28 && goexperiment.simd && amd64

package compactprimary

import (
	"simd/archsimd"

	"github.com/thesyncim/vibecodec/compactstream"
)

var (
	integerGroupsUseAVX2 = archsimd.X86.AVX2()

	packed7AVX2Indices0 = [16]int8{
		0, 1, 0, 1, 1, 2, 2, 3,
		3, 4, 4, 5, 5, 6, 6, 7,
	}
	packed7AVX2Indices1 = [16]int8{
		7, 8, 7, 8, 8, 9, 9, 10,
		10, 11, 11, 12, 12, 13, 13, 14,
	}
	packed7AVX2Factors = [8]uint16{512, 4, 8, 16, 32, 64, 128, 256}

	packed10AVX2Indices = [16]int8{
		0, 1, 1, 2, 2, 3, 3, 4,
		5, 6, 6, 7, 7, 8, 8, 9,
	}
	packed10AVX2IndicesOffset6 = [16]int8{
		6, 7, 7, 8, 8, 9, 9, 10,
		11, 12, 12, 13, 13, 14, 14, 15,
	}
	packed10AVX2Factors = [8]uint16{64, 16, 4, 1, 64, 16, 4, 1}
)

func packed4MaxBelowSIMD(data []byte, count, limit int) bool {
	if count <= 0 {
		return true
	}
	if limit <= 0 {
		return false
	}
	if limit >= 16 {
		return true
	}
	if !integerGroupsUseAVX2 || count < 64 {
		return packed4MaxBelowScalar(data, count, limit)
	}
	mask := archsimd.BroadcastUint8x32(0x0f)
	var maxVec archsimd.Uint8x32
	row := 0
	rem := data
	for ; row+64 <= count && len(rem) >= 32; row += 64 {
		v := archsimd.LoadUint8x32Array((*[32]uint8)(rem))
		lo := v.And(mask)
		hi := v.ReshapeToUint16s().ShiftAllRight(4).ReshapeToUint8s().And(mask)
		maxVec = maxVec.Max(lo).Max(hi)
		rem = rem[32:]
	}
	if int(compactstream.ReduceUint8x32MaxAVX2(maxVec)) >= limit {
		archsimd.ClearAVXUpperBits()
		return false
	}
	if row < count {
		archsimd.ClearAVXUpperBits()
		return packed4MaxBelowScalar(rem, count-row, limit)
	}
	archsimd.ClearAVXUpperBits()
	return true
}

func unpackPacked4x32SIMD(dst *[32]uint8, src *[16]uint8) {
	if !integerGroupsUseAVX2 {
		unpackPacked4x32Scalar(dst, src)
		return
	}
	w := archsimd.LoadUint8x16Array(src).ExtendToUint16()
	lo := w.And(archsimd.BroadcastUint16x16(0x000f))
	hi := w.And(archsimd.BroadcastUint16x16(0x00f0)).ShiftAllLeft(4)
	lo.Or(hi).ReshapeToUint8s().StoreArray(dst)
	archsimd.ClearAVXUpperBits()
}

func unpackPacked7x16SIMD(dst *[16]uint16, src *[16]uint8) {
	if !integerGroupsUseAVX2 {
		unpackPacked7x16Scalar(dst, src)
		return
	}
	indices0 := archsimd.LoadInt8x16Array(&packed7AVX2Indices0)
	indices1 := archsimd.LoadInt8x16Array(&packed7AVX2Indices1)
	factors := archsimd.LoadUint16x8Array(&packed7AVX2Factors)
	loaded := archsimd.LoadUint8x16Array(src)
	loaded.PermuteOrZero(indices0).ReshapeToUint16s().Mul(factors).ShiftAllRight(9).StoreArray((*[8]uint16)(dst[:8]))
	loaded.PermuteOrZero(indices1).ReshapeToUint16s().Mul(factors).ShiftAllRight(9).StoreArray((*[8]uint16)(dst[8:16]))
}

func unpackPacked10x32SIMD(dst *[32]uint16, src *[40]uint8) {
	if !integerGroupsUseAVX2 {
		unpackPacked10x32Scalar(dst, src)
		return
	}
	indices := archsimd.LoadInt8x16Array(&packed10AVX2Indices)
	indicesOffset6 := archsimd.LoadInt8x16Array(&packed10AVX2IndicesOffset6)
	factors := archsimd.LoadUint16x8Array(&packed10AVX2Factors)
	l0 := archsimd.LoadUint8x16Array((*[16]uint8)(src[0:16]))
	l1 := archsimd.LoadUint8x16Array((*[16]uint8)(src[10:26]))
	l2 := archsimd.LoadUint8x16Array((*[16]uint8)(src[20:36]))
	l3 := archsimd.LoadUint8x16Array((*[16]uint8)(src[24:40]))
	l0.PermuteOrZero(indices).ReshapeToUint16s().Mul(factors).ShiftAllRight(6).StoreArray((*[8]uint16)(dst[0:8]))
	l1.PermuteOrZero(indices).ReshapeToUint16s().Mul(factors).ShiftAllRight(6).StoreArray((*[8]uint16)(dst[8:16]))
	l2.PermuteOrZero(indices).ReshapeToUint16s().Mul(factors).ShiftAllRight(6).StoreArray((*[8]uint16)(dst[16:24]))
	l3.PermuteOrZero(indicesOffset6).ReshapeToUint16s().Mul(factors).ShiftAllRight(6).StoreArray((*[8]uint16)(dst[24:32]))
}

func unpackFOR4x32SIMD(dst *[32]int64, src *[16]uint8, base int64) {
	var codes [32]uint8
	unpackPacked4x32SIMD(&codes, src)
	for i := 0; i < 32; i += 4 {
		dst[i] = base + int64(codes[i])
		dst[i+1] = base + int64(codes[i+1])
		dst[i+2] = base + int64(codes[i+2])
		dst[i+3] = base + int64(codes[i+3])
	}
}

func unpackFOR8x32SIMD(dst *[32]int64, src *[32]uint8, base int64) {
	unpackFOR8x32Scalar(dst, src, base)
}

func unpackFOR10x32SIMD(dst *[32]int64, src *[40]uint8, base int64) {
	var u [32]uint16
	unpackPacked10x32SIMD(&u, src)
	for i := 0; i < 32; i += 4 {
		dst[i] = base + int64(u[i])
		dst[i+1] = base + int64(u[i+1])
		dst[i+2] = base + int64(u[i+2])
		dst[i+3] = base + int64(u[i+3])
	}
}

func unpackFOR16x32SIMD(dst *[32]int64, src *[64]uint8, base int64) {
	unpackFOR16x32Scalar(dst, src, base)
}
