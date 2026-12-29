//go:build go1.27 && !go1.28 && goexperiment.simd && arm64

package structural

import (
	"encoding/binary"
	"simd/archsimd"
)

var countStructuralRangeU32Impl = countStructuralRangeU32NEON

func countStructuralRangeU32NEON(data []byte, rows int, lo, hi uint32) int {
	if rows < 16 {
		return countStructuralRangeU32Scalar(data, rows, lo, hi)
	}
	span := hi - lo
	loVec := archsimd.BroadcastUint32x4(lo)
	spanVec := archsimd.BroadcastUint32x4(span)
	var sum0, sum1 archsimd.Uint32x4
	i := 0
	for ; i+8 <= rows && (i+8)*4 <= len(data); i += 8 {
		t0 := bytesAsU32Array4(data[i*4:])
		t1 := bytesAsU32Array4(data[(i+4)*4:])
		v0 := archsimd.LoadUint32x4Array(&t0)
		v1 := archsimd.LoadUint32x4Array(&t1)
		m0 := v0.Sub(loVec).LessEqual(spanVec)
		m1 := v1.Sub(loVec).LessEqual(spanVec)
		sum0 = sum0.Sub(m0.ToInt32x4().ToBits())
		sum1 = sum1.Sub(m1.ToInt32x4().ToBits())
	}
	matched := int(sum0.Add(sum1).ReduceSum())
	for ; i < rows; i++ {
		if binary.LittleEndian.Uint32(data[i*4:])-lo <= span {
			matched++
		}
	}
	return matched
}

func bytesAsU32Array4(b []byte) [4]uint32 {
	return [4]uint32{
		binary.LittleEndian.Uint32(b[0:4]),
		binary.LittleEndian.Uint32(b[4:8]),
		binary.LittleEndian.Uint32(b[8:12]),
		binary.LittleEndian.Uint32(b[12:16]),
	}
}
