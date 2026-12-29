package vkl1

import (
	"encoding/binary"
	"math/bits"

	"github.com/thesyncim/vibecodec/swar"
	"github.com/thesyncim/vibecodec/vli1"
)

const (
	// CompactStreamRestart is the restart-block row stride used by front-coded
	// and alphabet-packed key streams.
	CompactStreamRestart = 64
	// CommonPrimaryLeafMaxExtentBytes bounds a single leaf extent (64 KiB).
	CommonPrimaryLeafMaxExtentBytes = 64 << 10

	compactStreamFront    uint8 = 1
	compactStreamAlphabet uint8 = 7
	compactStreamRestart        = CompactStreamRestart
)

func parseASCIIDecimal(s []byte) (uint64, bool) {
	return vli1.ParseASCIIDecimal(s)
}

func compactReadBits(src []byte, bit, width int) uint64 {
	return swar.ReadBits(src, bit, width)
}

func readCompactUvarint(src []byte) (uint64, int, bool) {
	if len(src) == 0 {
		return 0, 0, false
	}
	b0 := src[0]
	if b0 < 0x80 {
		return uint64(b0), 1, true
	}
	if len(src) < 2 {
		return 0, 0, false
	}
	b1 := src[1]
	value := uint64(b0&0x7f) | uint64(b1&0x7f)<<7
	if b1 < 0x80 {
		return value, 2, true
	}
	limit := min(len(src), 10)
	for i := 2; i < limit; i++ {
		b := src[i]
		if i == 9 && b > 1 {
			return 0, 0, false
		}
		value |= uint64(b&0x7f) << uint(7*i)
		if b < 0x80 {
			return value, i + 1, true
		}
	}
	return 0, 0, false
}

func cmpAlphabetWord(data []byte, dataBits, bitPos, targetLen, symWidth int, uSymWidth uint, symMask, alphaLen, wordMask, targetWord uint64, codes []byte) (cmp int, valid bool) {
	if (bitPos&7)+targetLen*symWidth <= 64 && (bitPos>>3)+8 <= len(data) && bitPos+targetLen*symWidth <= dataBits {
		word := (binary.LittleEndian.Uint64(data[bitPos>>3:]) >> uint(bitPos&7)) & wordMask
		if word == targetWord {
			return 0, true
		}
		shift := uint(bits.TrailingZeros64(word^targetWord)) / uSymWidth * uSymWidth
		candCode := (word >> shift) & symMask
		if candCode >= alphaLen {
			return 0, false
		}
		if candCode < (targetWord>>shift)&symMask {
			return -1, true
		}
		return 1, true
	}
	return cmpAlphabetCodes(data, dataBits, bitPos, targetLen, symWidth, symMask, alphaLen, codes)
}

func cmpAlphabetCodes(
	data []byte,
	dataBits int,
	bitPos int,
	candLen int,
	symWidth int,
	mask uint64,
	alphaLen uint64,
	targetCodes []byte,
) (int, bool) {
	if bitPos+candLen*symWidth > dataBits {
		return 0, false
	}
	targetLen := len(targetCodes)
	cmpLen := min(candLen, targetLen)
	i := 0
	for i < cmpLen {
		byteOff := bitPos >> 3
		bitOff := uint(bitPos & 7)
		if byteOff+8 <= len(data) {
			word := binary.LittleEndian.Uint64(data[byteOff:]) >> bitOff
			avail := (64 - int(bitOff)) / symWidth
			if avail > cmpLen-i {
				avail = cmpLen - i
			}
			for j := 0; j < avail; j++ {
				code := word & mask
				if code >= alphaLen {
					return 0, false
				}
				want := uint64(targetCodes[i])
				if code != want {
					if code < want {
						return -1, true
					}
					return 1, true
				}
				word >>= uint(symWidth)
				bitPos += symWidth
				i++
			}
			continue
		}
		code := compactReadBits(data, bitPos, symWidth)
		if code >= alphaLen {
			return 0, false
		}
		want := uint64(targetCodes[i])
		if code != want {
			if code < want {
				return -1, true
			}
			return 1, true
		}
		bitPos += symWidth
		i++
	}
	if candLen < targetLen {
		return -1, true
	}
	if candLen > targetLen {
		return 1, true
	}
	return 0, true
}
