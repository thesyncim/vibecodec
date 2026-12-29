//go:build !(go1.27 && !go1.28 && goexperiment.simd && (arm64 || amd64))

package compactprimary

func packed4MaxBelowSIMD(data []byte, count, limit int) bool {
	return packed4MaxBelowScalar(data, count, limit)
}

func unpackPacked4x32SIMD(dst *[32]uint8, src *[16]uint8) {
	unpackPacked4x32Scalar(dst, src)
}

func unpackPacked7x16SIMD(dst *[16]uint16, src *[16]uint8) {
	unpackPacked7x16Scalar(dst, src)
}

func unpackPacked10x32SIMD(dst *[32]uint16, src *[40]uint8) {
	unpackPacked10x32Scalar(dst, src)
}

func unpackFOR4x32SIMD(dst *[32]int64, src *[16]uint8, base int64) {
	unpackFOR4x32Scalar(dst, src, base)
}

func unpackFOR8x32SIMD(dst *[32]int64, src *[32]uint8, base int64) {
	unpackFOR8x32Scalar(dst, src, base)
}

func unpackFOR10x32SIMD(dst *[32]int64, src *[40]uint8, base int64) {
	unpackFOR10x32Scalar(dst, src, base)
}

func unpackFOR16x32SIMD(dst *[32]int64, src *[64]uint8, base int64) {
	unpackFOR16x32Scalar(dst, src, base)
}
