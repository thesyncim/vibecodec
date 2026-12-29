//go:build go1.27 && !go1.28 && goexperiment.simd && amd64

package columnbatch

import (
	"math"
	"math/bits"
	"simd/archsimd"
)

var avxSeq07 = [8]uint16{0, 1, 2, 3, 4, 5, 6, 7}

func avxEmitMask8U16(dst []uint16, pos int, baseVec, eightVec archsimd.Uint16x8, mask uint8, hasNulls bool, nulls []uint64, i int) (int, archsimd.Uint16x8) {
	if hasNulls {
		mask &^= uint8(nulls[i>>6] >> (uint(i) & 63))
	}
	if mask != 0 {
		archsimd.LoadUint16x8Array(&compressOffsets8[mask]).Add(baseVec).Store(dst[pos : pos+8])
		pos += int(compressCount8[mask])
	}
	return pos, baseVec.Add(eightVec)
}

// Use ONLY AVX2 VPCMPEQQ (Equal) and VPCMPGTQ (Greater) — zero EVEX/AVX-512.
func (col *Column) filterInt64Dense(op CompareOp, target int64, selOut []uint16) []uint16 {
	if !archsimd.X86.AVX2() {
		return col.filterInt64DenseScalar(op, target, selOut)
	}
	vals := col.I64[:col.Rows]
	n := len(vals)
	if n == 0 {
		return selOut[:0]
	}
	dst := growScratch(selOut, n)
	pos := 0
	hasNulls := col.hasNulls
	nulls := col.Nulls
	tgt := archsimd.BroadcastInt64x4(target)
	baseVec := archsimd.BroadcastUint16x8(0)
	eightVec := archsimd.BroadcastUint16x8(8)
	i := 0
	switch op {
	case OpEQ:
		for ; i+8 <= n; i += 8 {
			w := vals[i : i+8 : i+8]
			mask := archsimd.LoadInt64x4(w[0:4]).Equal(tgt).ToBits() | (archsimd.LoadInt64x4(w[4:8]).Equal(tgt).ToBits() << 4)
			pos, baseVec = avxEmitMask8U16(dst, pos, baseVec, eightVec, mask, hasNulls, nulls, i)
		}
	case OpNE:
		for ; i+8 <= n; i += 8 {
			w := vals[i : i+8 : i+8]
			mask := ^(archsimd.LoadInt64x4(w[0:4]).Equal(tgt).ToBits() | (archsimd.LoadInt64x4(w[4:8]).Equal(tgt).ToBits() << 4))
			pos, baseVec = avxEmitMask8U16(dst, pos, baseVec, eightVec, mask, hasNulls, nulls, i)
		}
	case OpGT:
		for ; i+8 <= n; i += 8 {
			w := vals[i : i+8 : i+8]
			mask := archsimd.LoadInt64x4(w[0:4]).Greater(tgt).ToBits() | (archsimd.LoadInt64x4(w[4:8]).Greater(tgt).ToBits() << 4)
			pos, baseVec = avxEmitMask8U16(dst, pos, baseVec, eightVec, mask, hasNulls, nulls, i)
		}
	case OpLT:
		for ; i+8 <= n; i += 8 {
			w := vals[i : i+8 : i+8]
			mask := tgt.Greater(archsimd.LoadInt64x4(w[0:4])).ToBits() | (tgt.Greater(archsimd.LoadInt64x4(w[4:8])).ToBits() << 4)
			pos, baseVec = avxEmitMask8U16(dst, pos, baseVec, eightVec, mask, hasNulls, nulls, i)
		}
	case OpGE:
		for ; i+8 <= n; i += 8 {
			w := vals[i : i+8 : i+8]
			mask := ^(tgt.Greater(archsimd.LoadInt64x4(w[0:4])).ToBits() | (tgt.Greater(archsimd.LoadInt64x4(w[4:8])).ToBits() << 4))
			pos, baseVec = avxEmitMask8U16(dst, pos, baseVec, eightVec, mask, hasNulls, nulls, i)
		}
	case OpLE:
		for ; i+8 <= n; i += 8 {
			w := vals[i : i+8 : i+8]
			mask := ^(archsimd.LoadInt64x4(w[0:4]).Greater(tgt).ToBits() | (archsimd.LoadInt64x4(w[4:8]).Greater(tgt).ToBits() << 4))
			pos, baseVec = avxEmitMask8U16(dst, pos, baseVec, eightVec, mask, hasNulls, nulls, i)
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
	archsimd.ClearAVXUpperBits()
	return dst[:pos]
}

func (col *Column) filterFloat64Dense(op CompareOp, target float64, selOut []uint16) []uint16 {
	if !archsimd.X86.AVX2() || math.IsNaN(target) {
		return col.filterFloat64DenseScalar(op, target, selOut)
	}
	vals := col.F64[:col.Rows]
	n := len(vals)
	if n == 0 {
		return selOut[:0]
	}
	dst := growScratch(selOut, n)
	pos := 0
	hasNulls := col.hasNulls
	nulls := col.Nulls
	tgt := archsimd.BroadcastFloat64x4(target)
	baseVec := archsimd.BroadcastUint16x8(0)
	eightVec := archsimd.BroadcastUint16x8(8)
	i := 0
	switch op {
	case OpEQ:
		for ; i+8 <= n; i += 8 {
			w := vals[i : i+8 : i+8]
			mask := archsimd.LoadFloat64x4(w[0:4]).Equal(tgt).ToBits() | (archsimd.LoadFloat64x4(w[4:8]).Equal(tgt).ToBits() << 4)
			pos, baseVec = avxEmitMask8U16(dst, pos, baseVec, eightVec, mask, hasNulls, nulls, i)
		}
	case OpNE:
		for ; i+8 <= n; i += 8 {
			w := vals[i : i+8 : i+8]
			mask := archsimd.LoadFloat64x4(w[0:4]).NotEqual(tgt).ToBits() | (archsimd.LoadFloat64x4(w[4:8]).NotEqual(tgt).ToBits() << 4)
			pos, baseVec = avxEmitMask8U16(dst, pos, baseVec, eightVec, mask, hasNulls, nulls, i)
		}
	case OpLT:
		for ; i+8 <= n; i += 8 {
			w := vals[i : i+8 : i+8]
			mask := archsimd.LoadFloat64x4(w[0:4]).Less(tgt).ToBits() | (archsimd.LoadFloat64x4(w[4:8]).Less(tgt).ToBits() << 4)
			pos, baseVec = avxEmitMask8U16(dst, pos, baseVec, eightVec, mask, hasNulls, nulls, i)
		}
	case OpLE:
		for ; i+8 <= n; i += 8 {
			w := vals[i : i+8 : i+8]
			mask := archsimd.LoadFloat64x4(w[0:4]).LessEqual(tgt).ToBits() | (archsimd.LoadFloat64x4(w[4:8]).LessEqual(tgt).ToBits() << 4)
			pos, baseVec = avxEmitMask8U16(dst, pos, baseVec, eightVec, mask, hasNulls, nulls, i)
		}
	case OpGT:
		for ; i+8 <= n; i += 8 {
			w := vals[i : i+8 : i+8]
			mask := archsimd.LoadFloat64x4(w[0:4]).Greater(tgt).ToBits() | (archsimd.LoadFloat64x4(w[4:8]).Greater(tgt).ToBits() << 4)
			pos, baseVec = avxEmitMask8U16(dst, pos, baseVec, eightVec, mask, hasNulls, nulls, i)
		}
	case OpGE:
		for ; i+8 <= n; i += 8 {
			w := vals[i : i+8 : i+8]
			mask := archsimd.LoadFloat64x4(w[0:4]).GreaterEqual(tgt).ToBits() | (archsimd.LoadFloat64x4(w[4:8]).GreaterEqual(tgt).ToBits() << 4)
			pos, baseVec = avxEmitMask8U16(dst, pos, baseVec, eightVec, mask, hasNulls, nulls, i)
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
	archsimd.ClearAVXUpperBits()
	return dst[:pos]
}

func fillSeqUint16(n int, selOut []uint16) []uint16 {
	if !archsimd.X86.AVX2() {
		return fillSeqUint16Scalar(n, selOut)
	}
	dst := growScratch(selOut, n)
	v := archsimd.LoadUint16x8Array(&avxSeq07)
	step := archsimd.BroadcastUint16x8(8)
	i := 0
	for ; i+8 <= n; i += 8 {
		v.Store(dst[i : i+8])
		v = v.Add(step)
	}
	for ; i < n; i++ {
		dst[i] = uint16(i)
	}
	return dst
}

func filterBitsetDense(words []uint64, rows int, invertBits bool, selOut []uint16) []uint16 {
	if !archsimd.X86.AVX2() {
		return filterBitsetDenseScalar(words, rows, invertBits, selOut)
	}
	if rows == 0 {
		return selOut[:0]
	}
	dst := growScratch(selOut, rows)
	pos := 0
	fullWords := rows >> 6
	seq07 := archsimd.LoadUint16x8Array(&avxSeq07)
	eightVec := archsimd.BroadcastUint16x8(8)
	for w := 0; w < fullWords; w++ {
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
				v.Store(dst[pos : pos+8])
				v = v.Add(eightVec)
				pos += 8
			}
			continue
		}
		for b := range 8 {
			m := uint8(word >> uint(b*8))
			if m != 0 {
				archsimd.LoadUint16x8Array(&compressOffsets8[m]).Add(baseVec).Store(dst[pos : pos+8])
				pos += int(compressCount8[m])
			}
			baseVec = baseVec.Add(eightVec)
		}
	}
	pos = emitBitsetTailU16(dst, pos, words, fullWords, rows, invertBits)
	return dst[:pos]
}

func (col *Column) filterDictCodesAVX2(selOut []uint16, vecMask func(archsimd.Uint32x8) uint8, scalarMatch func(uint32) bool) []uint16 {
	codes := col.DictCodes[:col.Rows]
	n := len(codes)
	if n == 0 {
		return selOut[:0]
	}
	dst := growScratch(selOut, n)
	pos := 0
	baseVec := archsimd.BroadcastUint16x8(0)
	eightVec := archsimd.BroadcastUint16x8(8)
	hasNulls := col.hasNulls
	nulls := col.Nulls
	i := 0
	for ; i+8 <= n; i += 8 {
		mask := vecMask(archsimd.LoadUint32x8(codes[i : i+8]))
		if hasNulls {
			mask &^= uint8(nulls[i>>6] >> (uint(i) & 63))
		}
		if mask != 0 {
			archsimd.LoadUint16x8Array(&compressOffsets8[mask]).Add(baseVec).Store(dst[pos : pos+8])
			pos += int(compressCount8[mask])
		}
		baseVec = baseVec.Add(eightVec)
	}
	for ; i < n; i++ {
		if scalarMatch(codes[i]) && (!hasNulls || (nulls[i>>6]>>(uint(i)&63))&1 == 0) {
			dst[pos] = uint16(i)
			pos++
		}
	}
	archsimd.ClearAVXUpperBits()
	return dst[:pos]
}

func (col *Column) filterDictCodeSingleDense(code uint32, selOut []uint16) []uint16 {
	if !archsimd.X86.AVX2() {
		return col.filterDictCodeSingleDenseScalar(code, selOut)
	}
	tgt := archsimd.BroadcastUint32x8(code)
	return col.filterDictCodesAVX2(selOut, func(v archsimd.Uint32x8) uint8 {
		return v.Equal(tgt).ToBits()
	}, func(c uint32) bool { return c == code })
}

func (col *Column) filterDictCodeDualDense(c0, c1 uint32, selOut []uint16) []uint16 {
	if !archsimd.X86.AVX2() {
		return col.filterDictCodeDualDenseScalar(c0, c1, selOut)
	}
	t0 := archsimd.BroadcastUint32x8(c0)
	t1 := archsimd.BroadcastUint32x8(c1)
	return col.filterDictCodesAVX2(selOut, func(v archsimd.Uint32x8) uint8 {
		return v.Equal(t0).Or(v.Equal(t1)).ToBits()
	}, func(c uint32) bool { return c == c0 || c == c1 })
}

// sumInt64Dense uses pure AVX2 (VPADDQ, VPCMPGTQ, VPXOR, VPOR — zero EVEX)
// with magnitude tracking. Because n <= MaxBatchRows (4096 = 2^12), if every
// element satisfies |v| < 2^50 (orAcc >> 50 == 0), signed overflow is
// mathematically impossible; otherwise it falls back to exact checked scalar.
func (col *Column) sumInt64Dense() (sum int64, count int64, overflow bool) {
	if !archsimd.X86.AVX2() || col.hasNulls {
		return col.sumInt64DenseScalar()
	}
	vals := col.I64[:col.Rows]
	n := len(vals)
	if n < 8 || n > MaxBatchRows {
		return col.sumInt64DenseScalar()
	}

	zero := archsimd.BroadcastInt64x4(0)
	acc0 := zero
	acc1 := zero
	or0 := zero
	or1 := zero

	i := 0
	for ; i+8 <= n; i += 8 {
		w := vals[i : i+8 : i+8]
		v0 := archsimd.LoadInt64x4(w[0:4])
		v1 := archsimd.LoadInt64x4(w[4:8])

		acc0 = acc0.Add(v0)
		acc1 = acc1.Add(v1)

		// zero.Greater(v) is all-1s iff v < 0 (VPCMPGTQ, pure AVX2).
		sign0 := zero.Greater(v0).ToInt64x4()
		sign1 := zero.Greater(v1).ToInt64x4()
		or0 = or0.Or(v0.Xor(sign0))
		or1 = or1.Or(v1.Xor(sign1))
	}

	var orBuf [4]int64
	or0.Or(or1).StoreArray(&orBuf)
	hiBits := uint64(orBuf[0]) | uint64(orBuf[1]) | uint64(orBuf[2]) | uint64(orBuf[3])
	if (hiBits >> 50) != 0 {
		archsimd.ClearAVXUpperBits()
		return col.sumInt64DenseScalar()
	}

	var sumBuf [4]int64
	acc0.Add(acc1).StoreArray(&sumBuf)
	sum = sumBuf[0] + sumBuf[1] + sumBuf[2] + sumBuf[3]
	count = int64(i)
	for ; i < n; i++ {
		var ov bool
		sum, ov = addInt64Checked(sum, vals[i])
		if ov {
			archsimd.ClearAVXUpperBits()
			return 0, count, true
		}
		count++
	}
	archsimd.ClearAVXUpperBits()
	return sum, count, false
}

func avxMinI64x4(a, b archsimd.Int64x4) archsimd.Int64x4 {
	m := a.Greater(b).ToInt64x4()
	return b.And(m).Or(a.AndNot(m))
}

func avxMaxI64x4(a, b archsimd.Int64x4) archsimd.Int64x4 {
	m := a.Greater(b).ToInt64x4()
	return a.And(m).Or(b.AndNot(m))
}

// minMaxInt64Dense uses pure AVX2 (VPCMPGTQ + VPAND + VPANDN + VPOR — zero EVEX).
func (col *Column) minMaxInt64Dense() (minVal, maxVal int64, count int64) {
	if !archsimd.X86.AVX2() || col.hasNulls {
		return col.minMaxInt64DenseScalar()
	}
	vals := col.I64[:col.Rows]
	n := len(vals)
	if n < 8 {
		return col.minMaxInt64DenseScalar()
	}
	vMin0 := archsimd.LoadInt64x4(vals[0:4])
	vMax0 := vMin0
	vMin1 := archsimd.LoadInt64x4(vals[4:8])
	vMax1 := vMin1
	i := 8
	for ; i+8 <= n; i += 8 {
		w := vals[i : i+8 : i+8]
		a, b := archsimd.LoadInt64x4(w[0:4]), archsimd.LoadInt64x4(w[4:8])
		vMin0, vMax0 = avxMinI64x4(vMin0, a), avxMaxI64x4(vMax0, a)
		vMin1, vMax1 = avxMinI64x4(vMin1, b), avxMaxI64x4(vMax1, b)
	}
	var minBuf, maxBuf [4]int64
	avxMinI64x4(vMin0, vMin1).StoreArray(&minBuf)
	avxMaxI64x4(vMax0, vMax1).StoreArray(&maxBuf)
	minVal = min(min(minBuf[0], minBuf[1]), min(minBuf[2], minBuf[3]))
	maxVal = max(max(maxBuf[0], maxBuf[1]), max(maxBuf[2], maxBuf[3]))
	for ; i < n; i++ {
		minVal = min(minVal, vals[i])
		maxVal = max(maxVal, vals[i])
	}
	archsimd.ClearAVXUpperBits()
	return minVal, maxVal, int64(n)
}

func (col *Column) sumFloat64Dense() (sum float64, count int64) {
	if !archsimd.X86.AVX2() || col.hasNulls {
		return col.sumFloat64DenseScalar()
	}
	vals := col.F64[:col.Rows]
	n := len(vals)
	if n < 8 {
		return col.sumFloat64DenseScalar()
	}
	acc0 := archsimd.BroadcastFloat64x4(0)
	acc1 := archsimd.BroadcastFloat64x4(0)

	i := 0
	for ; i+8 <= n; i += 8 {
		w := vals[i : i+8 : i+8]
		acc0 = acc0.Add(archsimd.LoadFloat64x4(w[0:4]))
		acc1 = acc1.Add(archsimd.LoadFloat64x4(w[4:8]))
	}
	var buf [4]float64
	acc0.Add(acc1).StoreArray(&buf)
	sum = (buf[0] + buf[1]) + (buf[2] + buf[3])
	for ; i < n; i++ {
		sum += vals[i]
	}
	archsimd.ClearAVXUpperBits()
	return sum, int64(n)
}

func mixHashVec4(p, v, seedA, seedB, seedC archsimd.Uint64x4) archsimd.Uint64x4 {
	x := p.Xor(v.Add(seedA).Add(p.ShiftAllLeft(6)).Add(p.ShiftAllRight(2)))
	x = x.Xor(x.ShiftAllRight(30)).Add(seedB)
	x = x.Xor(x.ShiftAllRight(27))
	x = x.Add(x.ShiftAllLeft(13).Xor(seedC))
	return x.Xor(x.ShiftAllRight(31))
}

func hashInt64DenseSIMD(vals []int64, hashesOut []uint64) {
	if !archsimd.X86.AVX2() {
		hashInt64DenseScalar(vals, hashesOut)
		return
	}
	n := len(vals)
	seedA := archsimd.BroadcastUint64x4(hashSeedA)
	seedB := archsimd.BroadcastUint64x4(hashSeedB)
	seedC := archsimd.BroadcastUint64x4(hashSeedC)
	i := 0
	for ; i+8 <= n; i += 8 {
		vw := vals[i : i+8 : i+8]
		hw := hashesOut[i : i+8 : i+8]
		mixHashVec4(archsimd.LoadUint64x4(hw[0:4]), archsimd.LoadInt64x4(vw[0:4]).ToBits(), seedA, seedB, seedC).Store(hw[0:4])
		mixHashVec4(archsimd.LoadUint64x4(hw[4:8]), archsimd.LoadInt64x4(vw[4:8]).ToBits(), seedA, seedB, seedC).Store(hw[4:8])
	}
	for ; i < n; i++ {
		hashesOut[i] = mixHash64(hashesOut[i], uint64(vals[i]))
	}
	archsimd.ClearAVXUpperBits()
}

// analyzeInt64StatsDense uses pure AVX2 (VPCMPGTQ, VPCMPEQQ, VPSUBQ, VPAND, VPANDN, VPOR).
func analyzeInt64StatsDense(vals []int64) (minV, maxV, deltaMin, deltaMax int64, runs int) {
	n := len(vals)
	if !archsimd.X86.AVX2() || n < 10 {
		return analyzeInt64StatsDenseScalar(vals)
	}
	vMin := archsimd.BroadcastInt64x4(vals[0])
	vMax := vMin
	d0 := int64(uint64(vals[1]) - uint64(vals[0]))
	dMin := archsimd.BroadcastInt64x4(d0)
	dMax := dMin
	runs = 1

	i := 1
	for ; i+4 <= n; i += 4 {
		c := archsimd.LoadInt64x4(vals[i : i+4])
		p := archsimd.LoadInt64x4(vals[i-1 : i+3])
		vMin, vMax = avxMinI64x4(vMin, c), avxMaxI64x4(vMax, c)
		diff := c.Sub(p)
		dMin, dMax = avxMinI64x4(dMin, diff), avxMaxI64x4(dMax, diff)
		runs += bits.OnesCount8((^c.Equal(p).ToBits()) & 0xF)
	}
	var vMinBuf, vMaxBuf, dMinBuf, dMaxBuf [4]int64
	vMin.StoreArray(&vMinBuf)
	vMax.StoreArray(&vMaxBuf)
	dMin.StoreArray(&dMinBuf)
	dMax.StoreArray(&dMaxBuf)
	minV = min(min(vMinBuf[0], vMinBuf[1]), min(vMinBuf[2], vMinBuf[3]))
	maxV = max(max(vMaxBuf[0], vMaxBuf[1]), max(vMaxBuf[2], vMaxBuf[3]))
	deltaMin = min(min(dMinBuf[0], dMinBuf[1]), min(dMinBuf[2], dMinBuf[3]))
	deltaMax = max(max(dMaxBuf[0], dMaxBuf[1]), max(dMaxBuf[2], dMaxBuf[3]))
	minV, maxV, deltaMin, deltaMax, runs = finishInt64StatsTail(vals, i, minV, maxV, deltaMin, deltaMax, runs)
	archsimd.ClearAVXUpperBits()
	return minV, maxV, deltaMin, deltaMax, runs
}

func (col *Column) filterDictCodeRangeDense(lo, hi uint32, selOut []uint16) []uint16 {
	return col.filterDictCodeRangeDenseScalar(lo, hi, selOut)
}

func (col *Column) filterDictCodeIn4Dense(c0, c1, c2, c3 uint32, selOut []uint16) []uint16 {
	return col.filterDictCodeIn4DenseScalar(c0, c1, c2, c3, selOut)
}

func sumInt64ByDictBitsetDense(codes []uint32, vals []int64, mask []uint64) (sum int64, count int64, overflow bool) {
	return sumInt64ByDictBitsetDenseScalar(codes, vals, mask)
}
