package primaryleaf

import "github.com/thesyncim/vibecodec/compactstream"

// CanonicalIntMaxDigits is the digit cap that makes the int64 fit proof
// one-directional.
const CanonicalIntMaxDigits = compactstream.CanonicalIntMaxDigits

// CanonicalIntValue delegates to github.com/thesyncim/vibecodec/compactstream.
func CanonicalIntValue(spelling []byte) (int64, bool) {
	return compactstream.CanonicalIntValue(spelling)
}

// ExactDecimalInt64Value delegates to github.com/thesyncim/vibecodec/compactstream.
func ExactDecimalInt64Value(spelling []byte) (int64, bool) {
	return compactstream.ExactDecimalInt64Value(spelling)
}

// AppendCanonicalInt delegates to github.com/thesyncim/vibecodec/compactstream.
func AppendCanonicalInt(dst []byte, v int64) []byte {
	return compactstream.AppendCanonicalInt(dst, v)
}

// AppendCanonicalUint6 delegates to github.com/thesyncim/vibecodec/compactstream.
func AppendCanonicalUint6(dst []byte, v uint64) []byte {
	return compactstream.AppendCanonicalUint6(dst, v)
}

// AppendFixedUint8 delegates to github.com/thesyncim/vibecodec/compactstream.
func AppendFixedUint8(dst []byte, v uint32) []byte {
	return compactstream.AppendFixedUint8(dst, v)
}

// AppendZigzagVarint delegates to github.com/thesyncim/vibecodec/compactstream.
func AppendZigzagVarint(dst []byte, v int64) []byte {
	return compactstream.AppendZigzagVarint(dst, v)
}

// DecodeZigzagVarint delegates to github.com/thesyncim/vibecodec/compactstream.
func DecodeZigzagVarint(b []byte) (v int64, n int) {
	return compactstream.DecodeZigzagVarint(b)
}
