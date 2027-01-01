//go:build !go1.27 || go1.28 || !goexperiment.simd || (!arm64 && !amd64)

package structuralfsst

var (
	fsstNextEscapeImpl = fsstNextEscapeSWAR
	fsstNextCodeGEImpl = fsstNextCodeGESWAR
)
