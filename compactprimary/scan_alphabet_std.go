//go:build !(go1.27 && !go1.28 && goexperiment.simd && arm64)

package compactprimary

// ScanAlphabetSIMD is the scalar fallback when arm64 GOEXPERIMENT=simd is not enabled.
func ScanAlphabetSIMD(dst, data []byte, bit, width, cardinality int, base byte) (int, bool) {
	return 0, true
}
