//go:build go1.27 && !go1.28 && goexperiment.simd && amd64

package compactstream

import "simd/archsimd"

// ReduceUint8x32MaxAVX2 returns the maximum unsigned byte lane across x.
func ReduceUint8x32MaxAVX2(x archsimd.Uint8x32) uint8 {
	return reduceUint8x32MaxAVX2(x)
}
