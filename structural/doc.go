// Package structural implements the lossless VS v1 columnar string codec
// supporting Raw, Timestamp (RFC3339/ISO-8601 FOR-delta bit-packed with
// SIMD/SWAR range scans), UUID (16-byte raw + uniform or bitmap case),
// IP (canonical IPv4/IPv6), FSST (via structuralfsst), ALP exact JSON
// decimal (via alp), VRT1 byte-plane tuple, and VTP1 pattern-template (via
// templatepage) codecs.
//
// All code is pure Go with zero CGO, zero unsafe, and bit-identical scalar
// fallbacks for optional Go 1.27 GOEXPERIMENT=simd (NEON/AVX2) kernels.
package structural
