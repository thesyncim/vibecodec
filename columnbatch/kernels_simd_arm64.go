//go:build go1.27 && !go1.28 && goexperiment.simd && arm64

package columnbatch

import (
	"math"
	"simd/archsimd"
)

var (
	neonBitWeights64_01 = [2]uint64{1, 2}
	neonBitWeights64_23 = [2]uint64{4, 8}
	neonBitWeights64_45 = [2]uint64{16, 32}
	neonBitWeights64_67 = [2]uint64{64, 128}
	neonBitWeights32_03 = [4]uint32{1, 2, 4, 8}
	neonBitWeights32_47 = [4]uint32{16, 32, 64, 128}
	neonSeq07           = [8]uint16{0, 1, 2, 3, 4, 5, 6, 7}
)

func emitMask8U16Branchless(dst []uint16, pos int, baseVec archsimd.Uint16x8, mask uint8) int {
	archsimd.LoadUint16x8Array(&compressOffsets8[mask]).Add(baseVec).StoreArray((*[8]uint16)(dst[pos : pos+8]))
	return pos + int(compressCount8[mask])
}

func neonPackMask8x2(m01, m23, m45, m67 archsimd.Mask64x2, w01, w23, w45, w67 archsimd.Uint64x2) archsimd.Uint64x2 {
	return m01.ToInt64x2().ToBits().And(w01).
		Or(m23.ToInt64x2().ToBits().And(w23)).
		Or(m45.ToInt64x2().ToBits().And(w45).
			Or(m67.ToInt64x2().ToBits().And(w67)))
}

func neonEmitPairU16(dst []uint16, pos int, baseVec, eightVec archsimd.Uint16x8, pair archsimd.Uint64x2, sparse bool) (int, archsimd.Uint16x8) {
	m0 := uint8(pair.GetElem(0))
	if !sparse || m0 != 0 {
		pos = emitMask8U16Branchless(dst, pos, baseVec, m0)
	}
	baseVec = baseVec.Add(eightVec)
	m1 := uint8(pair.GetElem(1))
	if !sparse || m1 != 0 {
		pos = emitMask8U16Branchless(dst, pos, baseVec, m1)
	}
	return pos, baseVec.Add(eightVec)
}

func neonEmitOneU16(dst []uint16, pos int, baseVec, eightVec archsimd.Uint16x8, all archsimd.Uint64x2, hasNulls bool, nulls []uint64, i int, sparse bool) (int, archsimd.Uint16x8) {
	mask := uint8(all.ConcatAddPairs(all).GetElem(0))
	if hasNulls {
		mask &^= uint8(nulls[i>>6] >> (uint(i) & 63))
	}
	if !sparse || mask != 0 {
		pos = emitMask8U16Branchless(dst, pos, baseVec, mask)
	}
	return pos, baseVec.Add(eightVec)
}

func (col *Column) filterInt64Dense(op CompareOp, target int64, selOut []uint16) []uint16 {
	vals := col.I64[:col.Rows]
	n := len(vals)
	if n == 0 {
		return selOut[:0]
	}
	dst := growScratch(selOut, n)
	pos := 0
	hasNulls := col.hasNulls
	nulls := col.Nulls
	tgt := archsimd.BroadcastInt64x2(target)
	w01 := archsimd.LoadUint64x2Array(&neonBitWeights64_01)
	w23 := archsimd.LoadUint64x2Array(&neonBitWeights64_23)
	w45 := archsimd.LoadUint64x2Array(&neonBitWeights64_45)
	w67 := archsimd.LoadUint64x2Array(&neonBitWeights64_67)
	baseVec := archsimd.BroadcastUint16x8(0)
	eightVec := archsimd.BroadcastUint16x8(8)
	i := 0
	if !hasNulls {
		switch op {
		case OpEQ:
			for ; i+16 <= n; i += 16 {
				w := (*[16]int64)(vals[i : i+16])
				a0 := neonPackMask8x2(
					archsimd.LoadInt64x2Array((*[2]int64)(w[0:2])).Equal(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[2:4])).Equal(tgt),
					archsimd.LoadInt64x2Array((*[2]int64)(w[4:6])).Equal(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[6:8])).Equal(tgt), w01, w23, w45, w67)
				a1 := neonPackMask8x2(
					archsimd.LoadInt64x2Array((*[2]int64)(w[8:10])).Equal(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[10:12])).Equal(tgt),
					archsimd.LoadInt64x2Array((*[2]int64)(w[12:14])).Equal(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[14:16])).Equal(tgt), w01, w23, w45, w67)
				pos, baseVec = neonEmitPairU16(dst, pos, baseVec, eightVec, a0.ConcatAddPairs(a1), true)
			}
		case OpNE:
			for ; i+16 <= n; i += 16 {
				w := (*[16]int64)(vals[i : i+16])
				a0 := neonPackMask8x2(
					archsimd.LoadInt64x2Array((*[2]int64)(w[0:2])).NotEqual(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[2:4])).NotEqual(tgt),
					archsimd.LoadInt64x2Array((*[2]int64)(w[4:6])).NotEqual(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[6:8])).NotEqual(tgt), w01, w23, w45, w67)
				a1 := neonPackMask8x2(
					archsimd.LoadInt64x2Array((*[2]int64)(w[8:10])).NotEqual(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[10:12])).NotEqual(tgt),
					archsimd.LoadInt64x2Array((*[2]int64)(w[12:14])).NotEqual(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[14:16])).NotEqual(tgt), w01, w23, w45, w67)
				pos, baseVec = neonEmitPairU16(dst, pos, baseVec, eightVec, a0.ConcatAddPairs(a1), false)
			}
		case OpLT:
			for ; i+16 <= n; i += 16 {
				w := (*[16]int64)(vals[i : i+16])
				a0 := neonPackMask8x2(
					archsimd.LoadInt64x2Array((*[2]int64)(w[0:2])).Less(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[2:4])).Less(tgt),
					archsimd.LoadInt64x2Array((*[2]int64)(w[4:6])).Less(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[6:8])).Less(tgt), w01, w23, w45, w67)
				a1 := neonPackMask8x2(
					archsimd.LoadInt64x2Array((*[2]int64)(w[8:10])).Less(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[10:12])).Less(tgt),
					archsimd.LoadInt64x2Array((*[2]int64)(w[12:14])).Less(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[14:16])).Less(tgt), w01, w23, w45, w67)
				pos, baseVec = neonEmitPairU16(dst, pos, baseVec, eightVec, a0.ConcatAddPairs(a1), false)
			}
		case OpLE:
			for ; i+16 <= n; i += 16 {
				w := (*[16]int64)(vals[i : i+16])
				a0 := neonPackMask8x2(
					archsimd.LoadInt64x2Array((*[2]int64)(w[0:2])).LessEqual(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[2:4])).LessEqual(tgt),
					archsimd.LoadInt64x2Array((*[2]int64)(w[4:6])).LessEqual(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[6:8])).LessEqual(tgt), w01, w23, w45, w67)
				a1 := neonPackMask8x2(
					archsimd.LoadInt64x2Array((*[2]int64)(w[8:10])).LessEqual(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[10:12])).LessEqual(tgt),
					archsimd.LoadInt64x2Array((*[2]int64)(w[12:14])).LessEqual(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[14:16])).LessEqual(tgt), w01, w23, w45, w67)
				pos, baseVec = neonEmitPairU16(dst, pos, baseVec, eightVec, a0.ConcatAddPairs(a1), false)
			}
		case OpGT:
			for ; i+16 <= n; i += 16 {
				w := (*[16]int64)(vals[i : i+16])
				a0 := neonPackMask8x2(
					archsimd.LoadInt64x2Array((*[2]int64)(w[0:2])).Greater(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[2:4])).Greater(tgt),
					archsimd.LoadInt64x2Array((*[2]int64)(w[4:6])).Greater(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[6:8])).Greater(tgt), w01, w23, w45, w67)
				a1 := neonPackMask8x2(
					archsimd.LoadInt64x2Array((*[2]int64)(w[8:10])).Greater(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[10:12])).Greater(tgt),
					archsimd.LoadInt64x2Array((*[2]int64)(w[12:14])).Greater(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[14:16])).Greater(tgt), w01, w23, w45, w67)
				pos, baseVec = neonEmitPairU16(dst, pos, baseVec, eightVec, a0.ConcatAddPairs(a1), false)
			}
		case OpGE:
			for ; i+16 <= n; i += 16 {
				w := (*[16]int64)(vals[i : i+16])
				a0 := neonPackMask8x2(
					archsimd.LoadInt64x2Array((*[2]int64)(w[0:2])).GreaterEqual(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[2:4])).GreaterEqual(tgt),
					archsimd.LoadInt64x2Array((*[2]int64)(w[4:6])).GreaterEqual(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[6:8])).GreaterEqual(tgt), w01, w23, w45, w67)
				a1 := neonPackMask8x2(
					archsimd.LoadInt64x2Array((*[2]int64)(w[8:10])).GreaterEqual(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[10:12])).GreaterEqual(tgt),
					archsimd.LoadInt64x2Array((*[2]int64)(w[12:14])).GreaterEqual(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[14:16])).GreaterEqual(tgt), w01, w23, w45, w67)
				pos, baseVec = neonEmitPairU16(dst, pos, baseVec, eightVec, a0.ConcatAddPairs(a1), false)
			}
		default:
			return selOut[:0]
		}
	}
	switch op {
	case OpEQ:
		for ; i+8 <= n; i += 8 {
			w := (*[8]int64)(vals[i : i+8])
			all := neonPackMask8x2(
				archsimd.LoadInt64x2Array((*[2]int64)(w[0:2])).Equal(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[2:4])).Equal(tgt),
				archsimd.LoadInt64x2Array((*[2]int64)(w[4:6])).Equal(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[6:8])).Equal(tgt), w01, w23, w45, w67)
			pos, baseVec = neonEmitOneU16(dst, pos, baseVec, eightVec, all, hasNulls, nulls, i, true)
		}
	case OpNE:
		for ; i+8 <= n; i += 8 {
			w := (*[8]int64)(vals[i : i+8])
			all := neonPackMask8x2(
				archsimd.LoadInt64x2Array((*[2]int64)(w[0:2])).NotEqual(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[2:4])).NotEqual(tgt),
				archsimd.LoadInt64x2Array((*[2]int64)(w[4:6])).NotEqual(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[6:8])).NotEqual(tgt), w01, w23, w45, w67)
			pos, baseVec = neonEmitOneU16(dst, pos, baseVec, eightVec, all, hasNulls, nulls, i, false)
		}
	case OpLT:
		for ; i+8 <= n; i += 8 {
			w := (*[8]int64)(vals[i : i+8])
			all := neonPackMask8x2(
				archsimd.LoadInt64x2Array((*[2]int64)(w[0:2])).Less(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[2:4])).Less(tgt),
				archsimd.LoadInt64x2Array((*[2]int64)(w[4:6])).Less(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[6:8])).Less(tgt), w01, w23, w45, w67)
			pos, baseVec = neonEmitOneU16(dst, pos, baseVec, eightVec, all, hasNulls, nulls, i, false)
		}
	case OpLE:
		for ; i+8 <= n; i += 8 {
			w := (*[8]int64)(vals[i : i+8])
			all := neonPackMask8x2(
				archsimd.LoadInt64x2Array((*[2]int64)(w[0:2])).LessEqual(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[2:4])).LessEqual(tgt),
				archsimd.LoadInt64x2Array((*[2]int64)(w[4:6])).LessEqual(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[6:8])).LessEqual(tgt), w01, w23, w45, w67)
			pos, baseVec = neonEmitOneU16(dst, pos, baseVec, eightVec, all, hasNulls, nulls, i, false)
		}
	case OpGT:
		for ; i+8 <= n; i += 8 {
			w := (*[8]int64)(vals[i : i+8])
			all := neonPackMask8x2(
				archsimd.LoadInt64x2Array((*[2]int64)(w[0:2])).Greater(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[2:4])).Greater(tgt),
				archsimd.LoadInt64x2Array((*[2]int64)(w[4:6])).Greater(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[6:8])).Greater(tgt), w01, w23, w45, w67)
			pos, baseVec = neonEmitOneU16(dst, pos, baseVec, eightVec, all, hasNulls, nulls, i, false)
		}
	case OpGE:
		for ; i+8 <= n; i += 8 {
			w := (*[8]int64)(vals[i : i+8])
			all := neonPackMask8x2(
				archsimd.LoadInt64x2Array((*[2]int64)(w[0:2])).GreaterEqual(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[2:4])).GreaterEqual(tgt),
				archsimd.LoadInt64x2Array((*[2]int64)(w[4:6])).GreaterEqual(tgt), archsimd.LoadInt64x2Array((*[2]int64)(w[6:8])).GreaterEqual(tgt), w01, w23, w45, w67)
			pos, baseVec = neonEmitOneU16(dst, pos, baseVec, eightVec, all, hasNulls, nulls, i, false)
		}
	default:
		return selOut[:0]
	}
	for ; i < n; i++ {
		if (!hasNulls || (nulls[i>>6]>>(uint(i)&63))&1 == 0) && evalCompareOp(op, vals[i], target) {
			dst[pos] = uint16(i)
			pos++
		}
	}
	return dst[:pos]
}

func (col *Column) filterFloat64Dense(op CompareOp, target float64, selOut []uint16) []uint16 {
	vals := col.F64[:col.Rows]
	n := len(vals)
	if n == 0 {
		return selOut[:0]
	}
	// Delegate NaN targets to scalar to guarantee exact IEEE 754 NaN semantics.
	if math.IsNaN(target) {
		return col.filterFloat64DenseScalar(op, target, selOut)
	}
	dst := growScratch(selOut, n)
	pos := 0
	hasNulls := col.hasNulls
	nulls := col.Nulls
	tgt := archsimd.BroadcastFloat64x2(target)
	w01 := archsimd.LoadUint64x2Array(&neonBitWeights64_01)
	w23 := archsimd.LoadUint64x2Array(&neonBitWeights64_23)
	w45 := archsimd.LoadUint64x2Array(&neonBitWeights64_45)
	w67 := archsimd.LoadUint64x2Array(&neonBitWeights64_67)
	baseVec := archsimd.BroadcastUint16x8(0)
	eightVec := archsimd.BroadcastUint16x8(8)
	i := 0
	switch op {
	case OpEQ:
		for ; i+8 <= n; i += 8 {
			w := (*[8]float64)(vals[i : i+8])
			all := neonPackMask8x2(
				archsimd.LoadFloat64x2Array((*[2]float64)(w[0:2])).Equal(tgt), archsimd.LoadFloat64x2Array((*[2]float64)(w[2:4])).Equal(tgt),
				archsimd.LoadFloat64x2Array((*[2]float64)(w[4:6])).Equal(tgt), archsimd.LoadFloat64x2Array((*[2]float64)(w[6:8])).Equal(tgt), w01, w23, w45, w67)
			pos, baseVec = neonEmitOneU16(dst, pos, baseVec, eightVec, all, hasNulls, nulls, i, true)
		}
	case OpNE:
		for ; i+8 <= n; i += 8 {
			w := (*[8]float64)(vals[i : i+8])
			all := neonPackMask8x2(
				archsimd.LoadFloat64x2Array((*[2]float64)(w[0:2])).NotEqual(tgt), archsimd.LoadFloat64x2Array((*[2]float64)(w[2:4])).NotEqual(tgt),
				archsimd.LoadFloat64x2Array((*[2]float64)(w[4:6])).NotEqual(tgt), archsimd.LoadFloat64x2Array((*[2]float64)(w[6:8])).NotEqual(tgt), w01, w23, w45, w67)
			pos, baseVec = neonEmitOneU16(dst, pos, baseVec, eightVec, all, hasNulls, nulls, i, false)
		}
	case OpLT:
		for ; i+8 <= n; i += 8 {
			w := (*[8]float64)(vals[i : i+8])
			all := neonPackMask8x2(
				archsimd.LoadFloat64x2Array((*[2]float64)(w[0:2])).Less(tgt), archsimd.LoadFloat64x2Array((*[2]float64)(w[2:4])).Less(tgt),
				archsimd.LoadFloat64x2Array((*[2]float64)(w[4:6])).Less(tgt), archsimd.LoadFloat64x2Array((*[2]float64)(w[6:8])).Less(tgt), w01, w23, w45, w67)
			pos, baseVec = neonEmitOneU16(dst, pos, baseVec, eightVec, all, hasNulls, nulls, i, false)
		}
	case OpLE:
		for ; i+8 <= n; i += 8 {
			w := (*[8]float64)(vals[i : i+8])
			all := neonPackMask8x2(
				archsimd.LoadFloat64x2Array((*[2]float64)(w[0:2])).LessEqual(tgt), archsimd.LoadFloat64x2Array((*[2]float64)(w[2:4])).LessEqual(tgt),
				archsimd.LoadFloat64x2Array((*[2]float64)(w[4:6])).LessEqual(tgt), archsimd.LoadFloat64x2Array((*[2]float64)(w[6:8])).LessEqual(tgt), w01, w23, w45, w67)
			pos, baseVec = neonEmitOneU16(dst, pos, baseVec, eightVec, all, hasNulls, nulls, i, false)
		}
	case OpGT:
		for ; i+8 <= n; i += 8 {
			w := (*[8]float64)(vals[i : i+8])
			all := neonPackMask8x2(
				archsimd.LoadFloat64x2Array((*[2]float64)(w[0:2])).Greater(tgt), archsimd.LoadFloat64x2Array((*[2]float64)(w[2:4])).Greater(tgt),
				archsimd.LoadFloat64x2Array((*[2]float64)(w[4:6])).Greater(tgt), archsimd.LoadFloat64x2Array((*[2]float64)(w[6:8])).Greater(tgt), w01, w23, w45, w67)
			pos, baseVec = neonEmitOneU16(dst, pos, baseVec, eightVec, all, hasNulls, nulls, i, false)
		}
	case OpGE:
		for ; i+8 <= n; i += 8 {
			w := (*[8]float64)(vals[i : i+8])
			all := neonPackMask8x2(
				archsimd.LoadFloat64x2Array((*[2]float64)(w[0:2])).GreaterEqual(tgt), archsimd.LoadFloat64x2Array((*[2]float64)(w[2:4])).GreaterEqual(tgt),
				archsimd.LoadFloat64x2Array((*[2]float64)(w[4:6])).GreaterEqual(tgt), archsimd.LoadFloat64x2Array((*[2]float64)(w[6:8])).GreaterEqual(tgt), w01, w23, w45, w67)
			pos, baseVec = neonEmitOneU16(dst, pos, baseVec, eightVec, all, hasNulls, nulls, i, false)
		}
	default:
		return selOut[:0]
	}
	for ; i < n; i++ {
		if (!hasNulls || (nulls[i>>6]>>(uint(i)&63))&1 == 0) && evalCompareOp(op, vals[i], target) {
			dst[pos] = uint16(i)
			pos++
		}
	}
	return dst[:pos]
}

func fillSeqUint16(n int, selOut []uint16) []uint16 {
	dst := growScratch(selOut, n)
	v := archsimd.LoadUint16x8Array(&neonSeq07)
	step := archsimd.BroadcastUint16x8(8)
	i := 0
	for ; i+8 <= n; i += 8 {
		v.StoreArray((*[8]uint16)(dst[i : i+8]))
		v = v.Add(step)
	}
	for ; i < n; i++ {
		dst[i] = uint16(i)
	}
	return dst
}

func filterBitsetDense(words []uint64, rows int, invertBits bool, selOut []uint16) []uint16 {
	if rows == 0 {
		return selOut[:0]
	}
	dst := growScratch(selOut, rows)
	pos := 0
	fullWords := rows >> 6
	seq07 := archsimd.LoadUint16x8Array(&neonSeq07)
	eightVec := archsimd.BroadcastUint16x8(8)
	for w := range fullWords {
		word := words[w]
		if invertBits {
			word = ^word
		}
		if word == 0 {
			continue
		}
		baseVec := archsimd.BroadcastUint16x8(uint16(w << 6))
		if word == ^uint64(0) {
			v := seq07.Add(baseVec)
			for range 8 {
				v.StoreArray((*[8]uint16)(dst[pos : pos+8]))
				v = v.Add(eightVec)
				pos += 8
			}
			continue
		}
		for b := range 8 {
			m := uint8(word >> uint(b*8))
			if m != 0 {
				archsimd.LoadUint16x8Array(&compressOffsets8[m]).Add(baseVec).StoreArray((*[8]uint16)(dst[pos : pos+8]))
				pos += int(compressCount8[m])
			}
			baseVec = baseVec.Add(eightVec)
		}
	}
	pos = emitBitsetTailU16(dst, pos, words, fullWords, rows, invertBits)
	return dst[:pos]
}

type neonDictPred interface {
	vec(v archsimd.Uint32x4) archsimd.Mask32x4
	scalar(c uint32) bool
}

type neonDictSingle struct {
	tgt archsimd.Uint32x4
	c   uint32
}

func (p neonDictSingle) vec(v archsimd.Uint32x4) archsimd.Mask32x4 { return v.Equal(p.tgt) }
func (p neonDictSingle) scalar(c uint32) bool                      { return c == p.c }

type neonDictDual struct {
	t0, t1 archsimd.Uint32x4
	c0, c1 uint32
}

func (p neonDictDual) vec(v archsimd.Uint32x4) archsimd.Mask32x4 {
	return v.Equal(p.t0).Or(v.Equal(p.t1))
}
func (p neonDictDual) scalar(c uint32) bool { return c == p.c0 || c == p.c1 }

type neonDictRange struct {
	loVec, spanVec archsimd.Uint32x4
	lo, span       uint32
}

func (p neonDictRange) vec(v archsimd.Uint32x4) archsimd.Mask32x4 {
	return v.Sub(p.loVec).LessEqual(p.spanVec)
}
func (p neonDictRange) scalar(c uint32) bool { return c-p.lo <= p.span }

type neonDictIn4 struct {
	t0, t1, t2, t3 archsimd.Uint32x4
	c0, c1, c2, c3 uint32
}

func (p neonDictIn4) vec(v archsimd.Uint32x4) archsimd.Mask32x4 {
	return v.Equal(p.t0).Or(v.Equal(p.t1)).Or(v.Equal(p.t2).Or(v.Equal(p.t3)))
}
func (p neonDictIn4) scalar(c uint32) bool { return c == p.c0 || c == p.c1 || c == p.c2 || c == p.c3 }

func filterDictCodesNEON[P neonDictPred](col *Column, p P, tail8 bool, selOut []uint16) []uint16 {
	codes := col.DictCodes[:col.Rows]
	n := len(codes)
	if n == 0 {
		return selOut[:0]
	}
	dst := growScratch(selOut, n)
	pos := 0
	w0 := archsimd.LoadUint32x4Array(&neonBitWeights32_03)
	w1 := archsimd.LoadUint32x4Array(&neonBitWeights32_47)
	baseVec := archsimd.BroadcastUint16x8(0)
	eightVec := archsimd.BroadcastUint16x8(8)
	hasNulls := col.hasNulls
	nulls := col.Nulls
	i := 0
	for ; i+16 <= n; i += 16 {
		cw := (*[16]uint32)(codes[i : i+16])
		m01 := p.vec(archsimd.LoadUint32x4Array((*[4]uint32)(cw[0:4]))).ToInt32x4().ToBits().And(w0).
			Or(p.vec(archsimd.LoadUint32x4Array((*[4]uint32)(cw[4:8]))).ToInt32x4().ToBits().And(w1))
		m23 := p.vec(archsimd.LoadUint32x4Array((*[4]uint32)(cw[8:12]))).ToInt32x4().ToBits().And(w0).
			Or(p.vec(archsimd.LoadUint32x4Array((*[4]uint32)(cw[12:16]))).ToInt32x4().ToBits().And(w1))
		pr := m01.ConcatAddPairs(m23)
		pr = pr.ConcatAddPairs(pr)
		mask0 := uint8(pr.GetElem(0))
		mask1 := uint8(pr.GetElem(1))
		if hasNulls {
			nw := uint16(nulls[i>>6] >> (uint(i) & 63))
			mask0 &^= uint8(nw)
			mask1 &^= uint8(nw >> 8)
		}
		pos = emitMask8U16Branchless(dst, pos, baseVec, mask0)
		baseVec = baseVec.Add(eightVec)
		pos = emitMask8U16Branchless(dst, pos, baseVec, mask1)
		baseVec = baseVec.Add(eightVec)
	}
	if tail8 {
		for ; i+8 <= n; i += 8 {
			cw := (*[8]uint32)(codes[i : i+8])
			m0 := p.vec(archsimd.LoadUint32x4Array((*[4]uint32)(cw[0:4]))).ToInt32x4().ToBits().And(w0)
			m1 := p.vec(archsimd.LoadUint32x4Array((*[4]uint32)(cw[4:8]))).ToInt32x4().ToBits().And(w1)
			pr := m0.Or(m1)
			pr = pr.ConcatAddPairs(pr)
			mask := uint8(pr.ConcatAddPairs(pr).GetElem(0))
			if hasNulls {
				mask &^= uint8(nulls[i>>6] >> (uint(i) & 63))
			}
			pos = emitMask8U16Branchless(dst, pos, baseVec, mask)
			baseVec = baseVec.Add(eightVec)
		}
	}
	for ; i < n; i++ {
		if p.scalar(codes[i]) && (!hasNulls || (nulls[i>>6]>>(uint(i)&63))&1 == 0) {
			dst[pos] = uint16(i)
			pos++
		}
	}
	return dst[:pos]
}

func (col *Column) filterDictCodeSingleDense(code uint32, selOut []uint16) []uint16 {
	return filterDictCodesNEON(col, neonDictSingle{archsimd.BroadcastUint32x4(code), code}, true, selOut)
}

func (col *Column) filterDictCodeDualDense(c0, c1 uint32, selOut []uint16) []uint16 {
	return filterDictCodesNEON(col, neonDictDual{archsimd.BroadcastUint32x4(c0), archsimd.BroadcastUint32x4(c1), c0, c1}, true, selOut)
}

func (col *Column) filterDictCodeRangeDense(lo, hi uint32, selOut []uint16) []uint16 {
	span := hi - lo
	return filterDictCodesNEON(col, neonDictRange{archsimd.BroadcastUint32x4(lo), archsimd.BroadcastUint32x4(span), lo, span}, false, selOut)
}

func (col *Column) filterDictCodeIn4Dense(c0, c1, c2, c3 uint32, selOut []uint16) []uint16 {
	return filterDictCodesNEON(col, neonDictIn4{
		archsimd.BroadcastUint32x4(c0), archsimd.BroadcastUint32x4(c1),
		archsimd.BroadcastUint32x4(c2), archsimd.BroadcastUint32x4(c3),
		c0, c1, c2, c3,
	}, false, selOut)
}
