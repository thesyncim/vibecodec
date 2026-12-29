package compactprimary

import (
	"encoding/binary"
	"strconv"

	"github.com/thesyncim/vibecodec/compactstream"
)

// ScanBlitSmall copies src into dst using fixed-width unaligned moves for short spans.
func ScanBlitSmall(dst, src []byte) int {
	return scanCopyFast(dst, src)
}

// ScanBlitLarge copies src into dst using 32-byte chunked moves up to 256 bytes.
func ScanBlitLarge(dst, src []byte) int {
	n := len(src)
	if n <= 32 {
		return scanCopyFast(dst, src)
	}
	if n <= 64 {
		*(*[32]byte)(dst) = *(*[32]byte)(src)
		*(*[32]byte)(dst[n-32:]) = *(*[32]byte)(src[n-32:])
		return n
	}
	if n <= 128 {
		*(*[32]byte)(dst) = *(*[32]byte)(src)
		*(*[32]byte)(dst[32:]) = *(*[32]byte)(src[32:])
		if n > 96 {
			*(*[32]byte)(dst[64:]) = *(*[32]byte)(src[64:])
		}
		*(*[32]byte)(dst[n-32:]) = *(*[32]byte)(src[n-32:])
		return n
	}
	if n <= 256 {
		_ = dst[n-1]
		i := 0
		for ; i+32 < n; i += 32 {
			*(*[32]byte)(dst[i:]) = *(*[32]byte)(src[i:])
		}
		*(*[32]byte)(dst[n-32:]) = *(*[32]byte)(src[n-32:])
		return n
	}
	return copy(dst[:n], src)
}

// ScanBlitBytes copies src into dst using the short-span fast path.
func ScanBlitBytes(dst, src []byte) int {
	return scanCopyFast(dst, src)
}

// ScanWriteFixedUint8 writes v as an 8-digit zero-padded decimal string into dst.
func ScanWriteFixedUint8(dst []byte, v uint32) {
	compactstream.AppendFixedUint8(dst[:0], v)
}

// ScanWriteCanonicalUint6 writes a 0..999999 uint64 in canonical decimal into dst.
func ScanWriteCanonicalUint6(dst []byte, v uint64) int {
	return len(compactstream.AppendCanonicalUint6(dst[:0], v))
}

// ScanWriteCanonicalInt writes v in canonical signed decimal into dst.
func ScanWriteCanonicalInt(dst []byte, v int64) int {
	return len(strconv.AppendInt(dst[:0], v, 10))
}

// ScanWriteCompactDate12 renders ordinal as a quoted YYYY-MM-DD JSON string into dst.
func ScanWriteCompactDate12(dst []byte, ordinal int32) {
	compactstream.AppendCompactDateArithmetic(dst[:0], ordinal)
}

// ScanReadBitsAt reads width bits starting at bitPos from data, returning false
// if data ends before width bits are read.
func ScanReadBitsAt(data []byte, bitPos, width int) (uint64, bool) {
	if width == 0 {
		return 0, true
	}
	if width < 0 || width > 64 || bitPos < 0 {
		return 0, false
	}
	byteAt := bitPos >> 3
	shift := uint(bitPos & 7)
	mask := uint64(1)<<uint(width) - 1
	if width == 64 {
		mask = ^uint64(0)
	}
	if byteAt+8 <= len(data) {
		return (binary.LittleEndian.Uint64(data[byteAt:]) >> shift) & mask, true
	}
	var out uint64
	rem := width
	got := uint(0)
	cur := byteAt
	s := shift
	for rem > 0 {
		if cur >= len(data) {
			return 0, false
		}
		out |= uint64(data[cur]>>s) << got
		take := 8 - int(s)
		if take > rem {
			take = rem
		}
		got += uint(take)
		rem -= take
		s = 0
		cur++
	}
	return out & mask, true
}

func scanCopyFast(dst, src []byte) int {
	n := len(src)
	if n == 0 {
		return 0
	}
	if n <= 16 {
		if n >= 8 {
			binary.LittleEndian.PutUint64(dst, binary.LittleEndian.Uint64(src))
			binary.LittleEndian.PutUint64(dst[n-8:], binary.LittleEndian.Uint64(src[n-8:]))
			return n
		}
		if n >= 4 {
			binary.LittleEndian.PutUint32(dst, binary.LittleEndian.Uint32(src))
			binary.LittleEndian.PutUint32(dst[n-4:], binary.LittleEndian.Uint32(src[n-4:]))
			return n
		}
		dst[0] = src[0]
		if n > 1 {
			dst[n-1] = src[n-1]
			if n == 3 {
				dst[1] = src[1]
			}
		}
		return n
	}
	if n <= 32 {
		*(*[16]byte)(dst) = *(*[16]byte)(src)
		*(*[16]byte)(dst[n-16:]) = *(*[16]byte)(src[n-16:])
		return n
	}
	return ScanBlitLarge(dst, src)
}
