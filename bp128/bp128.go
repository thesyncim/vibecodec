// Package bp128 implements LSB-first bit-packed uint32 codecs with canonical
// padding validation and optional Go 1.27 SIMD (AVX2/NEON) fast paths for
// 8-, 16-, and 32-bit widths plus specialized 3-bit and 4-bit aligned unpackers.
package bp128

import (
	"encoding/binary"
	"math/bits"
)

// PackedBytes returns the number of bytes required to pack n values at bw bits each.
func PackedBytes(n int, bw uint8) int {
	if n <= 0 || bw == 0 {
		return 0
	}
	return (n*int(bw) + 7) >> 3
}

// BitWidth returns the minimum number of bits required to represent v.
func BitWidth(v uint32) uint8 {
	return uint8(bits.Len32(v))
}

// Pack packs n values from vals into dst using bw bits per value (LSB-first).
// Caller guarantees len(dst) >= PackedBytes(len(vals), bw) and every value fits
// in bw bits. Returns bytes written.
func Pack(dst []byte, vals []uint32, bw uint8) int {
	n := len(vals)
	if n == 0 || bw == 0 {
		return 0
	}
	need := PackedBytes(n, bw)
	switch bw {
	case 8:
		for i := range n {
			dst[i] = byte(vals[i])
		}
		return n
	case 16:
		for i := range n {
			binary.LittleEndian.PutUint16(dst[i*2:i*2+2], uint16(vals[i]))
		}
		return n * 2
	case 32:
		for i := range n {
			binary.LittleEndian.PutUint32(dst[i*4:i*4+4], vals[i])
		}
		return n * 4
	}
	clear(dst[:need])
	var acc uint64
	var accBits uint
	pos := 0
	for _, v := range vals {
		acc |= uint64(v) << accBits
		accBits += uint(bw)
		for accBits >= 8 {
			dst[pos] = byte(acc)
			pos++
			acc >>= 8
			accBits -= 8
		}
	}
	if accBits > 0 {
		dst[pos] = byte(acc)
		pos++
	}
	return pos
}

// ValidatePadding checks that len(src) matches PackedBytes(n, bw) and that
// unused high bits in the final packed byte are strictly zero (fail-closed
// canonical encoding).
func ValidatePadding(src []byte, n int, bw uint8) bool {
	if n <= 0 || bw == 0 {
		return len(src) == 0
	}
	want := PackedBytes(n, bw)
	if len(src) != want {
		return false
	}
	rem := (n * int(bw)) & 7
	if rem == 0 {
		return true
	}
	mask := ^byte((1 << uint(rem)) - 1)
	return src[want-1]&mask == 0
}

// UnpackSlice unpacks exactly n values starting at element offset start
// (0 <= start && start+n <= total) from a tightly packed LSB-first buffer of
// bit-width bw into dst[:n]. Zero heap allocations.
func UnpackSlice(src []byte, dst []uint32, start, n int, bw uint8) {
	if n <= 0 {
		return
	}
	if bw == 0 {
		clear(dst[:n])
		return
	}
	switch bw {
	case 3:
		unpack3(src, dst[:n], start, n)
		return
	case 4:
		if start&1 != 0 {
			bitOff := start * 4
			dst[0] = uint32(src[bitOff>>3] >> 4)
			if n > 1 {
				unpack4Aligned(src[(bitOff>>3)+1:], dst[1:n])
			}
			return
		}
		unpack4Aligned(src[start>>1:], dst[:n])
		return
	case 8:
		unpack8Impl(src[start:start+n], dst[:n])
		return
	case 16:
		unpack16Impl(src[start*2:(start+n)*2], dst[:n])
		return
	case 32:
		unpack32Impl(src[start*4:(start+n)*4], dst[:n])
		return
	}
	unpackGeneral(src, dst[:n], start, n, bw)
}

// UnpackDeltaChunk unpacks a chunk of delta values starting at logical offset
// off where logical index 0 is the implicit zero delta before deltaSrc.
func UnpackDeltaChunk(deltaSrc []byte, dst []uint32, off, chunk int, tileBW uint8) {
	if chunk <= 0 {
		return
	}
	if off == 0 {
		dst[0] = 0
		if chunk > 1 {
			UnpackSlice(deltaSrc, dst[1:chunk], 0, chunk-1, tileBW)
		}
		return
	}
	UnpackSlice(deltaSrc, dst[:chunk], off-1, chunk, tileBW)
}

func unpack3(src []byte, dst []uint32, start, n int) {
	bitOff := start * 3
	bytePos := bitOff >> 3
	bitPos := uint(bitOff & 7)
	srcLen := len(src)
	i := 0
	if bitPos != 0 {
		for ; i < n && bitPos != 0; i++ {
			var acc uint32
			if bytePos < srcLen {
				acc = uint32(src[bytePos]) >> bitPos
			}
			if bitPos > 5 && bytePos+1 < srcLen {
				acc |= uint32(src[bytePos+1]) << (8 - bitPos)
			}
			dst[i] = acc & 7
			bitPos += 3
			if bitPos >= 8 {
				bitPos -= 8
				bytePos++
			}
		}
	}
	for ; i+8 <= n && bytePos+3 <= srcLen; i += 8 {
		s3 := src[bytePos : bytePos+3]
		w := uint32(s3[0]) | uint32(s3[1])<<8 | uint32(s3[2])<<16
		bytePos += 3
		d := dst[i : i+8]
		_ = d[7]
		d[0] = w & 7
		d[1] = (w >> 3) & 7
		d[2] = (w >> 6) & 7
		d[3] = (w >> 9) & 7
		d[4] = (w >> 12) & 7
		d[5] = (w >> 15) & 7
		d[6] = (w >> 18) & 7
		d[7] = (w >> 21) & 7
	}
	if i < n {
		unpackGeneral(src, dst[i:n], start+i, n-i, 3)
	}
}

func unpack4Aligned(src []byte, dst []uint32) {
	n := len(dst)
	i := 0
	for ; i+8 <= n; i += 8 {
		b0 := src[i>>1]
		b1 := src[(i>>1)+1]
		b2 := src[(i>>1)+2]
		b3 := src[(i>>1)+3]
		dst[i] = uint32(b0 & 0x0f)
		dst[i+1] = uint32(b0 >> 4)
		dst[i+2] = uint32(b1 & 0x0f)
		dst[i+3] = uint32(b1 >> 4)
		dst[i+4] = uint32(b2 & 0x0f)
		dst[i+5] = uint32(b2 >> 4)
		dst[i+6] = uint32(b3 & 0x0f)
		dst[i+7] = uint32(b3 >> 4)
	}
	for ; i+2 <= n; i += 2 {
		b := src[i>>1]
		dst[i] = uint32(b & 0x0f)
		dst[i+1] = uint32(b >> 4)
	}
	if i < n {
		dst[i] = uint32(src[i>>1] & 0x0f)
	}
}

func unpackGeneral(src []byte, dst []uint32, start, n int, bw uint8) {
	bitOff := start * int(bw)
	bytePos := bitOff >> 3
	bitPos := uint(bitOff & 7)
	ubw := uint(bw)
	mask := uint64((uint64(1) << ubw) - 1)
	srcLen := len(src)

	var acc uint64
	var accBits uint
	if bytePos < srcLen {
		acc = uint64(src[bytePos]) >> bitPos
		accBits = 8 - bitPos
		bytePos++
	}
	for i := range n {
		if accBits < ubw {
			if bytePos+8 <= srcLen {
				word := binary.LittleEndian.Uint64(src[bytePos:])
				acc |= word << accBits
				consumed := (64 - accBits) >> 3
				bytePos += int(consumed)
				accBits += consumed << 3
			} else {
				for accBits < ubw && bytePos < srcLen {
					acc |= uint64(src[bytePos]) << accBits
					bytePos++
					accBits += 8
				}
			}
		}
		dst[i] = uint32(acc & mask)
		acc >>= ubw
		accBits -= ubw
	}
}

func unpack8Scalar(src []byte, dst []uint32) {
	n := len(dst)
	if n == 0 {
		return
	}
	s := src[:n:n]
	i := 0
	for ; i+8 <= n; i += 8 {
		s8 := s[i : i+8]
		d8 := dst[i : i+8]
		_ = s8[7]
		_ = d8[7]
		d8[0] = uint32(s8[0])
		d8[1] = uint32(s8[1])
		d8[2] = uint32(s8[2])
		d8[3] = uint32(s8[3])
		d8[4] = uint32(s8[4])
		d8[5] = uint32(s8[5])
		d8[6] = uint32(s8[6])
		d8[7] = uint32(s8[7])
	}
	for ; i < n; i++ {
		dst[i] = uint32(s[i])
	}
}

func unpack16Scalar(src []byte, dst []uint32) {
	n := len(dst)
	if n == 0 {
		return
	}
	s := src[: n*2 : n*2]
	i := 0
	for ; i+4 <= n; i += 4 {
		s8 := s[i*2 : i*2+8]
		d4 := dst[i : i+4]
		_ = s8[7]
		_ = d4[3]
		d4[0] = uint32(binary.LittleEndian.Uint16(s8[0:2]))
		d4[1] = uint32(binary.LittleEndian.Uint16(s8[2:4]))
		d4[2] = uint32(binary.LittleEndian.Uint16(s8[4:6]))
		d4[3] = uint32(binary.LittleEndian.Uint16(s8[6:8]))
	}
	for ; i < n; i++ {
		dst[i] = uint32(binary.LittleEndian.Uint16(s[i*2 : i*2+2]))
	}
}

func unpack32Scalar(src []byte, dst []uint32) {
	n := len(dst)
	if n == 0 {
		return
	}
	s := src[: n*4 : n*4]
	i := 0
	for ; i+4 <= n; i += 4 {
		s16 := s[i*4 : i*4+16]
		d4 := dst[i : i+4]
		_ = s16[15]
		_ = d4[3]
		d4[0] = binary.LittleEndian.Uint32(s16[0:4])
		d4[1] = binary.LittleEndian.Uint32(s16[4:8])
		d4[2] = binary.LittleEndian.Uint32(s16[8:12])
		d4[3] = binary.LittleEndian.Uint32(s16[12:16])
	}
	for ; i < n; i++ {
		dst[i] = binary.LittleEndian.Uint32(s[i*4 : i*4+4])
	}
}
