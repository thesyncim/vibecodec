// Package vdf1 implements the VDF1 functional-dependency dictionary folding
// wire codec with Castagnoli CRC-32C integrity verification and zero-copy,
// pointer-free views.
//
// Dependent categorical column B is encoded as:
//
//	dictCode(colB[i]) = fdMap[dictCode(colA[i])]
//
// with a sparse sorted exception list for outlier rows (bounded by maxExcPct,
// default 5%).
//
// Wire layout (little-endian, 28-byte header + body + 4-byte CRC-32C trailer):
//
//	[0..3]    magic "VDF1"
//	[4]       version (1)
//	[5..7]    reserved (0)
//	[8..11]   rows (uint32)
//	[12..15]  cardA (uint32)
//	[16..19]  cardB (uint32)
//	[20..23]  excCount (uint32)
//	[24..27]  dataBLen (uint32)
//	body:     fdMap (cardA*4B) | offsets ((cardB+1)*4B) | dataB | exc (excCount*8B)
//	trailer:  Castagnoli CRC-32C over header + body
package vdf1

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"slices"

	"github.com/thesyncim/vibekit/crc32c"
)

const (
	magic0 = 'V'
	magic1 = 'D'
	magic2 = 'F'
	magic3 = '1'

	// Version is the serialized VDF1 wire format version.
	Version uint8 = 1

	// HeaderLen is the fixed byte length of a VDF1 frame header.
	HeaderLen = 28

	// TrailerLen is the fixed byte length of the Castagnoli CRC-32C trailer.
	TrailerLen = 4

	// NullCode is the sentinel dictionary code representing SQL NULL in VDF1.
	NullCode uint32 = 0xFFFFFFFF

	// DefaultMaxExcPct bounds exception rate for functional-dependency folding.
	DefaultMaxExcPct = 5

	excEntryLen = 8
)

var (
	// ErrCorrupt is returned when a VDF1 block fails framing, CRC-32C, bounds,
	// dictionary sort-order, or strictly ascending exception rowID checks.
	ErrCorrupt = errors.New("vdf1: corrupt functional-dependency block")
	// ErrNoBenefit is returned when exceptions exceed maxExcPct.
	ErrNoBenefit = errors.New("vdf1: functional dependency exceeds exception threshold")
)

func fnv1a64(b []byte) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	for _, c := range b {
		h ^= uint64(c)
		h *= prime64
	}
	return h
}

func validateExcRows(excRaw []byte, count, rows int) bool {
	if rows < 0 {
		return false
	}
	var prevID uint32
	for i := range count {
		off := i * excEntryLen
		id := binary.LittleEndian.Uint32(excRaw[off : off+4])
		if uint64(id) >= uint64(rows) || (i > 0 && id <= prevID) {
			return false
		}
		prevID = id
	}
	return true
}

func findExcIndex(excRaw []byte, count int, rowID uint32) (int, bool) {
	lo, hi := 0, count
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		off := mid * excEntryLen
		id := binary.LittleEndian.Uint32(excRaw[off : off+4])
		if id < rowID {
			lo = mid + 1
		} else if id > rowID {
			hi = mid
		} else {
			return mid, true
		}
	}
	return -1, false
}

func validateOffsets(raw []byte, count int) (uint32, bool) {
	if len(raw) < (count+1)*4 {
		return 0, false
	}
	var prev uint32
	for i := range count + 1 {
		cur := binary.LittleEndian.Uint32(raw[i*4 : i*4+4])
		if (i == 0 && cur != 0) || cur < prev {
			return 0, false
		}
		prev = cur
	}
	return prev, true
}

// View is a zero-copy, pointer-free validated view over a VDF1 block.
type View struct {
	raw        []byte
	fdMapRaw   []byte // cardA * 4B u32 LE (0..cardB-1 or NullCode)
	offsetsRaw []byte // (cardB+1) * 4B u32 LE
	dataB      []byte // sorted unique string bytes for colB
	excRaw     []byte // excCount * 8B (u32 rowID, u32 codeB)
	rows       uint32
	cardA      uint32
	cardB      uint32
	excCount   uint32
}

// Rows returns the logical row count.
func (v *View) Rows() int { return int(v.rows) }

// CardA returns the determinant dictionary cardinality.
func (v *View) CardA() int { return int(v.cardA) }

// CardB returns the dependent dictionary cardinality.
func (v *View) CardB() int { return int(v.cardB) }

// ExceptionCount returns the number of rows deviating from fdMap[codeA].
func (v *View) ExceptionCount() int { return int(v.excCount) }

// Bytes returns the serialized byte length of the VDF1 block.
func (v *View) Bytes() int { return len(v.raw) }

// MappedCode returns the default colB dictionary code (or NullCode) for codeA.
// Caller must ensure 0 <= codeA < v.CardA().
func (v *View) MappedCode(codeA int) uint32 {
	return binary.LittleEndian.Uint32(v.fdMapRaw[codeA*4 : codeA*4+4])
}

// EntryB returns dependent dictionary entry i as a zero-copy byte slice.
// Caller must ensure 0 <= i < v.CardB().
func (v *View) EntryB(i int) []byte {
	base := i * 4
	lo := binary.LittleEndian.Uint32(v.offsetsRaw[base : base+4])
	hi := binary.LittleEndian.Uint32(v.offsetsRaw[base+4 : base+8])
	return v.dataB[lo:hi]
}

// ExceptionAt returns the (rowID, codeB) pair for exception index i
// (0 <= i < v.ExceptionCount()).
func (v *View) ExceptionAt(i int) (rowID, codeB uint32) {
	off := i * excEntryLen
	rowID = binary.LittleEndian.Uint32(v.excRaw[off : off+4])
	codeB = binary.LittleEndian.Uint32(v.excRaw[off+4 : off+8])
	return rowID, codeB
}

// LookupB returns the dictionary code for val in colB, or (-1, false) if absent.
func (v *View) LookupB(val []byte) (int, bool) {
	lo, hi := 0, int(v.cardB)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		c := bytes.Compare(v.EntryB(mid), val)
		if c < 0 {
			lo = mid + 1
		} else if c > 0 {
			hi = mid
		} else {
			return mid, true
		}
	}
	return -1, false
}

// BuildInto builds a VDF1 block expressing colB as a function of determinant
// dictA's codes (0..cardA-1 or NullCode for NULL in colA). Returns ErrNoBenefit
// if exceptions exceed maxExcPct (defaults to DefaultMaxExcPct when <= 0).
func BuildInto(
	dst []byte,
	codesA []uint32,
	cardA int,
	valsB [][]byte,
	validB []bool,
	maxExcPct int,
) ([]byte, error) {
	n := len(valsB)
	if len(codesA) != n || (len(validB) != 0 && len(validB) != n) {
		return dst, errors.New("vdf1: BuildInto length mismatch")
	}
	if maxExcPct <= 0 {
		maxExcPct = DefaultMaxExcPct
	}
	if cardA < 0 {
		return dst, errors.New("vdf1: BuildInto negative cardA")
	}
	if uint64(n) >= uint64(NullCode) || uint64(cardA) > math.MaxUint32 {
		return dst, errors.New("vdf1: BuildInto dimension overflow")
	}

	allNonNullB := len(validB) == 0
	ht := make([]uint32, 64)
	mask := uint64(len(ht) - 1)
	uniqueIdx := make([]uint32, 0, min(n, 32))
	codesB := make([]uint32, n)
	var dataBLen64 uint64
	for i, s := range valsB {
		if !allNonNullB && !validB[i] {
			codesB[i] = NullCode
			continue
		}
		h := fnv1a64(s)
		slot := h & mask
		for {
			entry := ht[slot]
			if entry == 0 {
				rawID := uint32(len(uniqueIdx))
				dataBLen64 += uint64(len(s))
				if dataBLen64 > math.MaxUint32 {
					return dst, errors.New("vdf1: BuildInto dictB overflow")
				}
				uniqueIdx = append(uniqueIdx, uint32(i))
				codesB[i] = rawID
				ht[slot] = rawID + 1
				if len(uniqueIdx)*2 >= len(ht) {
					newHT := make([]uint32, len(ht)*2)
					newMask := uint64(len(newHT) - 1)
					for k, rowIdx := range uniqueIdx {
						ns := fnv1a64(valsB[rowIdx]) & newMask
						for newHT[ns] != 0 {
							ns = (ns + 1) & newMask
						}
						newHT[ns] = uint32(k) + 1
					}
					ht = newHT
					mask = newMask
				}
				break
			}
			rawID := entry - 1
			if bytes.Equal(valsB[uniqueIdx[rawID]], s) {
				codesB[i] = rawID
				break
			}
			slot = (slot + 1) & mask
		}
	}
	cardB := len(uniqueIdx)
	var perm []uint32
	if cardB > 1 {
		perm = make([]uint32, cardB)
		for i := range perm {
			perm[i] = uint32(i)
		}
		slices.SortFunc(perm, func(a, b uint32) int {
			return bytes.Compare(valsB[uniqueIdx[a]], valsB[uniqueIdx[b]])
		})
		invPerm := make([]uint32, cardB)
		for sortedID, rawID := range perm {
			invPerm[rawID] = uint32(sortedID)
		}
		for i, cb := range codesB {
			if cb != NullCode {
				codesB[i] = invPerm[cb]
			}
		}
	}

	unseen := uint32(cardB) // strictly distinct from 0..cardB-1 and NullCode
	fdMap := make([]uint32, cardA)
	for ca := range fdMap {
		fdMap[ca] = unseen
	}
	hasConflict := false
	for i := range n {
		ca := codesA[i]
		if ca == NullCode {
			continue
		}
		if uint64(ca) >= uint64(cardA) {
			return dst, errors.New("vdf1: BuildInto codeA >= cardA")
		}
		cb := codesB[i]
		cur := fdMap[ca]
		if cur == unseen {
			fdMap[ca] = cb
		} else if cur != cb {
			hasConflict = true
		}
	}
	if hasConflict {
		pairs := make([]uint64, 0, n)
		for i := range n {
			ca := codesA[i]
			if ca != NullCode {
				pairs = append(pairs, uint64(ca)<<32|uint64(codesB[i]))
			}
		}
		slices.Sort(pairs)
		for i := 0; i < len(pairs); {
			ca := uint32(pairs[i] >> 32)
			bestCode := NullCode
			bestCnt := 0
			for i < len(pairs) && uint32(pairs[i]>>32) == ca {
				cb := uint32(pairs[i])
				j := i + 1
				for j < len(pairs) && pairs[j] == pairs[i] {
					j++
				}
				if cnt := j - i; cnt > bestCnt {
					bestCnt = cnt
					bestCode = cb
				}
				i = j
			}
			fdMap[ca] = bestCode
		}
	}
	for ca, cb := range fdMap {
		if cb == unseen {
			fdMap[ca] = NullCode
		}
	}

	excMax := int(min(uint64(n)*uint64(maxExcPct)/100, uint64(n)))
	var excRows []uint32
	var excCodes []uint32
	for i := range n {
		ca := codesA[i]
		expected := NullCode
		if ca != NullCode {
			expected = fdMap[ca]
		}
		if codesB[i] != expected {
			if len(excRows) >= excMax {
				return dst, ErrNoBenefit
			}
			excRows = append(excRows, uint32(i))
			excCodes = append(excCodes, codesB[i])
		}
	}

	start := len(dst)
	var hdr [HeaderLen]byte
	hdr[0], hdr[1], hdr[2], hdr[3] = magic0, magic1, magic2, magic3
	hdr[4] = Version
	binary.LittleEndian.PutUint32(hdr[8:12], uint32(n))
	binary.LittleEndian.PutUint32(hdr[12:16], uint32(cardA))
	binary.LittleEndian.PutUint32(hdr[16:20], uint32(cardB))
	binary.LittleEndian.PutUint32(hdr[20:24], uint32(len(excRows)))
	binary.LittleEndian.PutUint32(hdr[24:28], uint32(dataBLen64))
	dst = append(dst, hdr[:]...)

	for _, c := range fdMap {
		dst = binary.LittleEndian.AppendUint32(dst, c)
	}
	off := uint32(0)
	dst = binary.LittleEndian.AppendUint32(dst, off)
	if cardB == 1 {
		off += uint32(len(valsB[uniqueIdx[0]]))
		dst = binary.LittleEndian.AppendUint32(dst, off)
		dst = append(dst, valsB[uniqueIdx[0]]...)
	} else {
		for _, rawID := range perm {
			off += uint32(len(valsB[uniqueIdx[rawID]]))
			dst = binary.LittleEndian.AppendUint32(dst, off)
		}
		for _, rawID := range perm {
			dst = append(dst, valsB[uniqueIdx[rawID]]...)
		}
	}
	for i := range excRows {
		dst = binary.LittleEndian.AppendUint32(dst, excRows[i])
		dst = binary.LittleEndian.AppendUint32(dst, excCodes[i])
	}
	crc := crc32c.Checksum(dst[start:])
	return binary.LittleEndian.AppendUint32(dst, crc), nil
}

// OpenInto validates raw fail-closed (magic, version, reserved bytes, CRC-32C,
// section sizes, fdMap bounds, strictly ascending dictB order, and strictly
// ascending exception rowIDs with valid codes). Zero allocations.
func OpenInto(raw []byte, dst *View) error {
	if dst == nil || len(raw) < HeaderLen+TrailerLen {
		return ErrCorrupt
	}
	if raw[0] != magic0 || raw[1] != magic1 || raw[2] != magic2 || raw[3] != magic3 || raw[4] != Version {
		return ErrCorrupt
	}
	if raw[5] != 0 || raw[6] != 0 || raw[7] != 0 {
		return ErrCorrupt
	}
	end := len(raw) - TrailerLen
	if crc32c.Checksum(raw[:end]) != binary.LittleEndian.Uint32(raw[end:]) {
		return ErrCorrupt
	}

	rows := binary.LittleEndian.Uint32(raw[8:12])
	cardA := binary.LittleEndian.Uint32(raw[12:16])
	cardB := binary.LittleEndian.Uint32(raw[16:20])
	excCount := binary.LittleEndian.Uint32(raw[20:24])
	dataBLen := binary.LittleEndian.Uint32(raw[24:28])
	if uint64(rows) > math.MaxInt32 || uint64(cardA) > math.MaxInt32 || uint64(cardB) > math.MaxInt32 {
		return ErrCorrupt
	}

	mapBytes := uint64(cardA) * 4
	offBytes := (uint64(cardB) + 1) * 4
	excBytes := uint64(excCount) * excEntryLen
	if uint64(HeaderLen)+mapBytes+offBytes+uint64(dataBLen)+excBytes != uint64(end) {
		return ErrCorrupt
	}
	mStart := HeaderLen
	oStart := mStart + int(mapBytes)
	dStart := oStart + int(offBytes)
	eStart := dStart + int(dataBLen)

	fdMapRaw := raw[mStart:oStart]
	for i := uint32(0); i < cardA; i++ {
		c := binary.LittleEndian.Uint32(fdMapRaw[int(i)*4 : int(i)*4+4])
		if c != NullCode && c >= cardB {
			return ErrCorrupt
		}
	}
	offsetsRaw := raw[oStart:dStart]
	dataB := raw[dStart:eStart]
	lastOff, ok := validateOffsets(offsetsRaw, int(cardB))
	if !ok || lastOff != dataBLen {
		return ErrCorrupt
	}
	var prevEntry []byte
	prev := uint32(0)
	for i := uint32(1); i <= cardB; i++ {
		cur := binary.LittleEndian.Uint32(offsetsRaw[int(i)*4 : int(i)*4+4])
		entry := dataB[prev:cur]
		if i > 1 && bytes.Compare(prevEntry, entry) >= 0 {
			return ErrCorrupt
		}
		prevEntry = entry
		prev = cur
	}
	excRaw := raw[eStart:end]
	if !validateExcRows(excRaw, int(excCount), int(rows)) {
		return ErrCorrupt
	}
	for i := uint32(0); i < excCount; i++ {
		cb := binary.LittleEndian.Uint32(excRaw[int(i)*excEntryLen+4 : int(i)*excEntryLen+8])
		if cb != NullCode && cb >= cardB {
			return ErrCorrupt
		}
	}

	dst.raw = raw
	dst.fdMapRaw = fdMapRaw
	dst.offsetsRaw = offsetsRaw
	dst.dataB = dataB
	dst.excRaw = excRaw
	dst.rows = rows
	dst.cardA = cardA
	dst.cardB = cardB
	dst.excCount = excCount
	return nil
}

// LookupRowCode returns colB's dictionary code (or NullCode) for rowID given
// colA's code at rowID (or NullCode if colA is NULL). Caller must ensure
// codeA == NullCode || codeA < uint32(v.CardA()). 0 B/op, 0 allocs/op warm.
func (v *View) LookupRowCode(rowID, codeA uint32) uint32 {
	if v.excCount > 0 {
		if idx, hit := findExcIndex(v.excRaw, int(v.excCount), rowID); hit {
			off := idx * excEntryLen
			return binary.LittleEndian.Uint32(v.excRaw[off+4 : off+8])
		}
	}
	if codeA == NullCode {
		return NullCode
	}
	return v.MappedCode(int(codeA))
}

// DecodeCodesInto decodes colB's dictionary codes from colA's codes in one pass,
// patching sparse sorted exceptions directly. 0 B/op, 0 allocs/op warm when
// cap(dst) >= v.Rows().
func (v *View) DecodeCodesInto(dst, codesA []uint32) ([]uint32, error) {
	n := int(v.rows)
	if len(codesA) != n {
		return dst, errors.New("vdf1: DecodeCodesInto length mismatch")
	}
	if cap(dst) < n {
		dst = make([]uint32, n)
	}
	dst = dst[:n]
	for i := range n {
		ca := codesA[i]
		if ca == NullCode {
			dst[i] = NullCode
		} else {
			dst[i] = v.MappedCode(int(ca))
		}
	}
	for i := uint32(0); i < v.excCount; i++ {
		off := int(i) * excEntryLen
		id := binary.LittleEndian.Uint32(v.excRaw[off : off+4])
		cb := binary.LittleEndian.Uint32(v.excRaw[off+4 : off+8])
		dst[id] = cb
	}
	return dst, nil
}
