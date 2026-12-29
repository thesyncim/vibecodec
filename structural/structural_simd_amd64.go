//go:build go1.27 && !go1.28 && goexperiment.simd && amd64

package structural

import (
	"encoding/binary"
	"simd/archsimd"
)

var countStructuralRangeU32Impl = countStructuralRangeU32Scalar

func init() {
	if !archsimd.X86.AVX2() {
		return
	}
	countStructuralRangeU32Impl = countStructuralRangeU32AVX2
}

func countStructuralRangeU32AVX2(data []byte, rows int, lo, hi uint32) int {
	if rows < 16 {
		return countStructuralRangeU32Scalar(data, rows, lo, hi)
	}
	span := hi - lo
	loVec := archsimd.BroadcastUint32x8(lo)
	spanVec := archsimd.BroadcastUint32x8(span)
	var sum archsimd.Uint32x8
	i := 0
	for ; i+8 <= rows && (i+8)*4 <= len(data); i += 8 {
		var tmp [8]uint32
		for k := range 8 {
			tmp[k] = binary.LittleEndian.Uint32(data[(i+k)*4:])
		}
		v := archsimd.LoadUint32x8Array(&tmp)
		m := v.Sub(loVec).LessEqual(spanVec)
		sum = sum.Sub(m.ToInt32x8().ToBits())
	}
	var out [8]uint32
	sum.Store(out[:])
	matched := 0
	for _, v := range out {
		matched += int(v)
	}
	for ; i < rows; i++ {
		if binary.LittleEndian.Uint32(data[i*4:])-lo <= span {
			matched++
		}
	}
	archsimd.ClearAVXUpperBits()
	return matched
}
