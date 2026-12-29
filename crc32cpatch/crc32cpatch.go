// Package crc32cpatch implements GF(2)-linear Castagnoli CRC-32C span patching.
//
// Replacing a contiguous byte span oldSlice inside a message with a same-length
// newSlice followed by tailZeroBytes trailing bytes updates the CRC-32C in
// O(len(oldSlice) + log(tailZeroBytes)) time with zero allocations.
package crc32cpatch

import (
	"math/bits"

	"github.com/thesyncim/vibekit/crc32c"
)

// Castagnoli reflected CRC32C generator polynomial (x^32 + ... + 1).
const castagnoliPoly uint32 = 0x82F63B78

// shiftMat[k] is the 32x32 GF(2) matrix representing appending 2^k zero bytes
// to an un-inverted Castagnoli CRC32C state (k = 0..31 covers up to 2^32-1
// trailing zero bytes). Stored column-major: col j holds M * (1 << j).
// Total static footprint is 4 KiB (fits in L1 data cache).
var shiftMat [32][32]uint32

var castagnoliTable = crc32c.Table

func init() {
	var base [32]uint32
	for j := range 32 {
		r := uint32(1) << uint(j)
		for range 8 {
			if r&1 != 0 {
				r = (r >> 1) ^ castagnoliPoly
			} else {
				r >>= 1
			}
		}
		base[j] = r
	}
	shiftMat[0] = base
	for k := 1; k < len(shiftMat); k++ {
		shiftMat[k] = gf2MatSquare(shiftMat[k-1])
	}
}

func gf2MatVec(mat [32]uint32, v uint32) uint32 {
	var out uint32
	for v != 0 {
		out ^= mat[bits.TrailingZeros32(v)]
		v &= v - 1
	}
	return out
}

func gf2MatSquare(mat [32]uint32) [32]uint32 {
	var sq [32]uint32
	for j := range 32 {
		sq[j] = gf2MatVec(mat, mat[j])
	}
	return sq
}

// PatchBytes returns the updated Castagnoli CRC-32C checksum when a contiguous
// span oldSlice inside a message is replaced with same-length newSlice, with
// tailZeroBytes bytes following the end of the span.
//
// Exploits GF(2) linearity of CRC-32C: the initial/final 0xFFFFFFFF inversions
// cancel out in oldCRC ^ newCRC, so only len(oldSlice) bytes plus O(log tail)
// matrix-vector steps are evaluated. Performs 0 B/op and 0 allocs/op.
//
// Panics if len(oldSlice) != len(newSlice) or tailZeroBytes < 0.
func PatchBytes(oldCRC uint32, oldSlice, newSlice []byte, tailZeroBytes int) uint32 {
	if len(oldSlice) != len(newSlice) || tailZeroBytes < 0 {
		panic("crc32cpatch: PatchBytes length mismatch or negative tail")
	}
	if len(oldSlice) == 0 {
		return oldCRC
	}
	var diff uint32
	for i := range len(oldSlice) {
		b := oldSlice[i] ^ newSlice[i]
		diff = (diff >> 8) ^ castagnoliTable[byte(diff)^b]
	}
	if diff == 0 {
		return oldCRC
	}
	tail := uint64(tailZeroBytes)
	for tail != 0 {
		k := bits.TrailingZeros64(tail)
		if k >= len(shiftMat) {
			break
		}
		diff = gf2MatVec(shiftMat[k], diff)
		tail &= tail - 1
	}
	return oldCRC ^ diff
}
