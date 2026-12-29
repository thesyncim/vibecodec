//go:build go1.27 && !go1.28 && goexperiment.simd && amd64

package bp128

import "simd/archsimd"

var hasAVX2 = archsimd.X86.AVX2()

func unpack8Impl(src []byte, dst []uint32) {
	n := len(dst)
	if !hasAVX2 || n < 8 {
		unpack8Scalar(src, dst)
		return
	}
	s := src[:n:n]
	i := 0
	for ; i+16 <= n; i += 8 {
		v := archsimd.LoadUint8x16Array((*[16]uint8)(s[i : i+16]))
		v.ExtendLo8ToUint32().StoreArray((*[8]uint32)(dst[i : i+8]))
	}
	if i+8 <= n {
		var tail [16]uint8
		copy(tail[:8], s[i:i+8])
		archsimd.LoadUint8x16Array(&tail).ExtendLo8ToUint32().StoreArray((*[8]uint32)(dst[i : i+8]))
		i += 8
	}
	if i < n {
		unpack8Scalar(s[i:n], dst[i:n])
	}
	archsimd.ClearAVXUpperBits()
}

func unpack16Impl(src []byte, dst []uint32) {
	n := len(dst)
	if !hasAVX2 || n < 8 {
		unpack16Scalar(src, dst)
		return
	}
	s := src[: n*2 : n*2]
	i := 0
	for ; i+8 <= n; i += 8 {
		v := archsimd.LoadUint8x16Array((*[16]uint8)(s[i*2 : i*2+16])).ReshapeToUint16s()
		v.ExtendToUint32().StoreArray((*[8]uint32)(dst[i : i+8]))
	}
	if i < n {
		unpack16Scalar(s[i*2:n*2], dst[i:n])
	}
	archsimd.ClearAVXUpperBits()
}

func unpack32Impl(src []byte, dst []uint32) {
	n := len(dst)
	if !hasAVX2 || n < 8 {
		unpack32Scalar(src, dst)
		return
	}
	s := src[: n*4 : n*4]
	i := 0
	for ; i+8 <= n; i += 8 {
		v := archsimd.LoadUint8x32Array((*[32]uint8)(s[i*4 : i*4+32])).ReshapeToUint32s()
		v.StoreArray((*[8]uint32)(dst[i : i+8]))
	}
	if i < n {
		unpack32Scalar(s[i*4:n*4], dst[i:n])
	}
	archsimd.ClearAVXUpperBits()
}
