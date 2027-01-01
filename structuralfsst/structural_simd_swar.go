package structuralfsst

import (
	"encoding/binary"
	"math/bits"
)

const (
	fsstSWARLo8  uint64 = 0x0101010101010101
	fsstSWARHi8  uint64 = 0x8080808080808080
	fsstSWARMid8 uint64 = 0x7f7f7f7f7f7f7f7f
)

// fsstNextCodeGESWAR returns the index of the first byte >= limit in src, or
// len(src) if every byte is strictly less than limit. Uses borrow-free 64-bit
// SWAR checks across 8 bytes per iteration for all limit values in 0..255.
func fsstNextCodeGESWAR(src []byte, limit uint8) int {
	n := len(src)
	if limit == 0 {
		return 0
	}
	i := 0
	if limit <= 128 {
		add := uint64(128-limit) * fsstSWARLo8
		for n-i >= 8 {
			word := binary.LittleEndian.Uint64(src[i:])
			if ge := (((word & fsstSWARMid8) + add) | word) & fsstSWARHi8; ge != 0 {
				return i + (bits.TrailingZeros64(ge) >> 3)
			}
			i += 8
		}
	} else {
		add := uint64(256-uint16(limit)) * fsstSWARLo8
		for n-i >= 8 {
			word := binary.LittleEndian.Uint64(src[i:])
			if ge := (((word & fsstSWARMid8) + add) & word) & fsstSWARHi8; ge != 0 {
				return i + (bits.TrailingZeros64(ge) >> 3)
			}
			i += 8
		}
	}
	for ; i < n; i++ {
		if src[i] >= limit {
			return i
		}
	}
	return n
}

func fsstNextEscapeSWAR(src []byte) int {
	return fsstNextCodeGESWAR(src, fsstEscapeCode)
}
