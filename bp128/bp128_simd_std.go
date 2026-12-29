//go:build !go1.27 || go1.28 || !goexperiment.simd || (!arm64 && !amd64)

package bp128

func unpack8Impl(src []byte, dst []uint32) {
	unpack8Scalar(src, dst)
}

func unpack16Impl(src []byte, dst []uint32) {
	unpack16Scalar(src, dst)
}

func unpack32Impl(src []byte, dst []uint32) {
	unpack32Scalar(src, dst)
}
