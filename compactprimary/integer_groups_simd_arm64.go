//go:build go1.27 && !go1.28 && goexperiment.simd && arm64

package compactprimary

import "simd/archsimd"

var (
	packed7NEONIndices0 = [16]uint8{
		0, 1, 0, 1, 1, 2, 2, 3,
		3, 4, 4, 5, 5, 6, 6, 7,
	}
	packed7NEONIndices1 = [16]uint8{
		7, 8, 7, 8, 8, 9, 9, 10,
		10, 11, 11, 12, 12, 13, 13, 14,
	}
	packed7NEONShifts = [8]int16{0, -7, -6, -5, -4, -3, -2, -1}

	packed10NEONIndices = [16]uint8{
		0, 1, 1, 2, 2, 3, 3, 4,
		5, 6, 6, 7, 7, 8, 8, 9,
	}
	packed10NEONIndicesOffset6 = [16]uint8{
		6, 7, 7, 8, 8, 9, 9, 10,
		11, 12, 12, 13, 13, 14, 14, 15,
	}
	packed10NEONShifts = [8]int16{0, -2, -4, -6, 0, -2, -4, -6}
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
	if count < 32 {
		return packed4MaxBelowScalar(data, count, limit)
	}
	mask := archsimd.BroadcastUint8x16(0x0f)
	var maxVec0, maxVec1 archsimd.Uint8x16
	row := 0
	rem := data
	for ; row+64 <= count && len(rem) >= 32; row += 64 {
		v0 := archsimd.LoadUint8x16Array((*[16]uint8)(rem[:16]))
		v1 := archsimd.LoadUint8x16Array((*[16]uint8)(rem[16:32]))
		maxVec0 = maxVec0.Max(v0.And(mask)).Max(v0.ShiftAllRight(4))
		maxVec1 = maxVec1.Max(v1.And(mask)).Max(v1.ShiftAllRight(4))
		rem = rem[32:]
	}
	for ; row+32 <= count && len(rem) >= 16; row += 32 {
		v := archsimd.LoadUint8x16Array((*[16]uint8)(rem[:16]))
		maxVec0 = maxVec0.Max(v.And(mask)).Max(v.ShiftAllRight(4))
		rem = rem[16:]
	}
	if int(maxVec0.Max(maxVec1).ReduceMax()) >= limit {
		return false
	}
	if row < count {
		return packed4MaxBelowScalar(rem, count-row, limit)
	}
	return true
}

func unpackPacked4x32SIMD(dst *[32]uint8, src *[16]uint8) {
	v := archsimd.LoadUint8x16Array(src)
	lo := v.And(archsimd.BroadcastUint8x16(0x0f))
	hi := v.ShiftAllRight(4)
	lo.InterleaveLo(hi).StoreArray((*[16]uint8)(dst[:16]))
	lo.InterleaveHi(hi).StoreArray((*[16]uint8)(dst[16:32]))
}

func unpackPacked7x16SIMD(dst *[16]uint16, src *[16]uint8) {
	indices0 := archsimd.LoadUint8x16Array(&packed7NEONIndices0)
	indices1 := archsimd.LoadUint8x16Array(&packed7NEONIndices1)
	shifts := archsimd.LoadInt16x8Array(&packed7NEONShifts)
	mask := archsimd.BroadcastUint16x8(127)
	loaded := archsimd.LoadUint8x16Array(src)
	loaded.LookupOrZero(indices0).ReshapeToUint16s().Shift(shifts).And(mask).StoreArray((*[8]uint16)(dst[:8]))
	loaded.LookupOrZero(indices1).ReshapeToUint16s().Shift(shifts).And(mask).StoreArray((*[8]uint16)(dst[8:16]))
}

func unpackPacked10x32SIMD(dst *[32]uint16, src *[40]uint8) {
	indices := archsimd.LoadUint8x16Array(&packed10NEONIndices)
	indicesOffset6 := archsimd.LoadUint8x16Array(&packed10NEONIndicesOffset6)
	shifts := archsimd.LoadInt16x8Array(&packed10NEONShifts)
	mask := archsimd.BroadcastUint16x8(1023)
	l0 := archsimd.LoadUint8x16Array((*[16]uint8)(src[0:16]))
	l1 := archsimd.LoadUint8x16Array((*[16]uint8)(src[10:26]))
	l2 := archsimd.LoadUint8x16Array((*[16]uint8)(src[20:36]))
	l3 := archsimd.LoadUint8x16Array((*[16]uint8)(src[24:40]))
	l0.LookupOrZero(indices).ReshapeToUint16s().Shift(shifts).And(mask).StoreArray((*[8]uint16)(dst[0:8]))
	l1.LookupOrZero(indices).ReshapeToUint16s().Shift(shifts).And(mask).StoreArray((*[8]uint16)(dst[8:16]))
	l2.LookupOrZero(indices).ReshapeToUint16s().Shift(shifts).And(mask).StoreArray((*[8]uint16)(dst[16:24]))
	l3.LookupOrZero(indicesOffset6).ReshapeToUint16s().Shift(shifts).And(mask).StoreArray((*[8]uint16)(dst[24:32]))
}

// storeUint16x8AddBase widens 8 uint16 lanes to int64, adds baseV, and stores
// directly into dst without any stack staging buffer.
func storeUint16x8AddBase(dst *[8]int64, u archsimd.Uint16x8, baseV archsimd.Int64x2) {
	lo32 := u.ExtendLo4ToUint32()
	hi32 := u.HiToLo().ExtendLo4ToUint32()
	lo32.ExtendLo2ToUint64().ConvertToInt64().Add(baseV).StoreArray((*[2]int64)(dst[0:2]))
	lo32.HiToLo().ExtendLo2ToUint64().ConvertToInt64().Add(baseV).StoreArray((*[2]int64)(dst[2:4]))
	hi32.ExtendLo2ToUint64().ConvertToInt64().Add(baseV).StoreArray((*[2]int64)(dst[4:6]))
	hi32.HiToLo().ExtendLo2ToUint64().ConvertToInt64().Add(baseV).StoreArray((*[2]int64)(dst[6:8]))
}

func unpackFOR4x32SIMD(dst *[32]int64, src *[16]uint8, base int64) {
	v := archsimd.LoadUint8x16Array(src)
	lo := v.And(archsimd.BroadcastUint8x16(0x0f))
	hi := v.ShiftAllRight(4)
	a := lo.InterleaveLo(hi)
	b := lo.InterleaveHi(hi)
	baseV := archsimd.BroadcastInt64x2(base)
	storeUint16x8AddBase((*[8]int64)(dst[0:8]), a.ExtendLo8ToUint16(), baseV)
	storeUint16x8AddBase((*[8]int64)(dst[8:16]), a.HiToLo().ExtendLo8ToUint16(), baseV)
	storeUint16x8AddBase((*[8]int64)(dst[16:24]), b.ExtendLo8ToUint16(), baseV)
	storeUint16x8AddBase((*[8]int64)(dst[24:32]), b.HiToLo().ExtendLo8ToUint16(), baseV)
}

func unpackFOR8x32SIMD(dst *[32]int64, src *[32]uint8, base int64) {
	a := archsimd.LoadUint8x16Array((*[16]uint8)(src[0:16]))
	b := archsimd.LoadUint8x16Array((*[16]uint8)(src[16:32]))
	baseV := archsimd.BroadcastInt64x2(base)
	storeUint16x8AddBase((*[8]int64)(dst[0:8]), a.ExtendLo8ToUint16(), baseV)
	storeUint16x8AddBase((*[8]int64)(dst[8:16]), a.HiToLo().ExtendLo8ToUint16(), baseV)
	storeUint16x8AddBase((*[8]int64)(dst[16:24]), b.ExtendLo8ToUint16(), baseV)
	storeUint16x8AddBase((*[8]int64)(dst[24:32]), b.HiToLo().ExtendLo8ToUint16(), baseV)
}

func unpackFOR10x32SIMD(dst *[32]int64, src *[40]uint8, base int64) {
	indices := archsimd.LoadUint8x16Array(&packed10NEONIndices)
	indicesOffset6 := archsimd.LoadUint8x16Array(&packed10NEONIndicesOffset6)
	shifts := archsimd.LoadInt16x8Array(&packed10NEONShifts)
	mask := archsimd.BroadcastUint16x8(1023)
	baseV := archsimd.BroadcastInt64x2(base)
	l0 := archsimd.LoadUint8x16Array((*[16]uint8)(src[0:16]))
	l1 := archsimd.LoadUint8x16Array((*[16]uint8)(src[10:26]))
	l2 := archsimd.LoadUint8x16Array((*[16]uint8)(src[20:36]))
	l3 := archsimd.LoadUint8x16Array((*[16]uint8)(src[24:40]))
	storeUint16x8AddBase((*[8]int64)(dst[0:8]), l0.LookupOrZero(indices).ReshapeToUint16s().Shift(shifts).And(mask), baseV)
	storeUint16x8AddBase((*[8]int64)(dst[8:16]), l1.LookupOrZero(indices).ReshapeToUint16s().Shift(shifts).And(mask), baseV)
	storeUint16x8AddBase((*[8]int64)(dst[16:24]), l2.LookupOrZero(indices).ReshapeToUint16s().Shift(shifts).And(mask), baseV)
	storeUint16x8AddBase((*[8]int64)(dst[24:32]), l3.LookupOrZero(indicesOffset6).ReshapeToUint16s().Shift(shifts).And(mask), baseV)
}

func unpackFOR16x32SIMD(dst *[32]int64, src *[64]uint8, base int64) {
	baseV := archsimd.BroadcastInt64x2(base)
	u0 := archsimd.LoadUint8x16Array((*[16]uint8)(src[0:16])).ReshapeToUint16s()
	u1 := archsimd.LoadUint8x16Array((*[16]uint8)(src[16:32])).ReshapeToUint16s()
	u2 := archsimd.LoadUint8x16Array((*[16]uint8)(src[32:48])).ReshapeToUint16s()
	u3 := archsimd.LoadUint8x16Array((*[16]uint8)(src[48:64])).ReshapeToUint16s()
	storeUint16x8AddBase((*[8]int64)(dst[0:8]), u0, baseV)
	storeUint16x8AddBase((*[8]int64)(dst[8:16]), u1, baseV)
	storeUint16x8AddBase((*[8]int64)(dst[16:24]), u2, baseV)
	storeUint16x8AddBase((*[8]int64)(dst[24:32]), u3, baseV)
}
