// Package vcd1 implements the VCD1 cross-column integer/timestamp delta + PFOR
// wire codec with Castagnoli CRC-32C integrity checks, pointer-free zero-copy
// views, and optional Go 1.27 SIMD (NEON/AVX2) decode kernels.
//
// Wire layout (little-endian, 32-byte header + body + 4-byte CRC-32C trailer):
//
//	[0..3]    magic "VCD1"
//	[4]       version (1)
//	[5]       bitWidth (0..64)
//	[6]       flags (FlagHasNullB = 1 << 0)
//	[7]       reserved (0)
//	[8..11]   rows (uint32)
//	[12..19]  minDelta (int64)
//	[20..23]  excCount (uint32)
//	[24..27]  nullLen (uint32)
//	[28..31]  packedLen (uint32)
//	body:     packed | exceptions (excCount * 12B: u32 rowID, i64 val) | nullPayload
//	trailer:  Castagnoli CRC-32C over header + body
package vcd1

import (
	"encoding/binary"
	"errors"
	"math"
	"math/bits"

	"github.com/thesyncim/vibekit/crc32c"
)

const (
	magic0 = 'V'
	magic1 = 'C'
	magic2 = 'D'
	magic3 = '1'

	// Version is the serialized VCD1 wire format version.
	Version uint8 = 1

	// HeaderLen is the fixed byte length of a VCD1 frame header.
	HeaderLen = 32

	// TrailerLen is the fixed byte length of the Castagnoli CRC-32C trailer.
	TrailerLen = 4

	// FlagHasNullB marks that the frame carries an opaque null-bitmap payload
	// (for example, a VRP1 roaring posting list) after the exception table.
	FlagHasNullB uint8 = 1 << 0

	// MaxCols bounds the column count inside a multi-column correlated frame.
	MaxCols = 64

	// Canonical physical column encodings shared by correlation engines and CBO planners.
	EncIntConst      uint8 = 0
	EncIntFOR        uint8 = 1
	EncIntAffine     uint8 = 2
	EncStrRaw        uint8 = 10
	EncStrDict       uint8 = 11
	EncStrFDFromDict uint8 = 12

	excEntryLen = 12
)

var (
	// ErrCorrupt is returned when a VCD1 block fails framing, CRC-32C, bounds,
	// or strictly ascending exception rowID checks.
	ErrCorrupt = errors.New("vcd1: corrupt cross-column delta block")
	// ErrNoBenefit is returned when cross-column delta encoding fails to beat
	// raw 8 B/row storage (or caller maxBytes when maxBytes > 0).
	ErrNoBenefit = errors.New("vcd1: cross-column delta does not improve storage")
	// ErrLengthMismatch is returned when input slices disagree in length.
	ErrLengthMismatch = errors.New("vcd1: input slice length mismatch")
	// ErrNullPayloadRequired is returned when validB contains nulls but no
	// serialized nullPayload was provided to BuildInto.
	ErrNullPayloadRequired = errors.New("vcd1: nullPayload required when validB has nulls")
)

// Scratch holds caller-owned reusable buffers for zero-alloc encode and decode.
type Scratch struct {
	deltas    []uint64
	packedBuf []byte
	excBuf    []byte
	excRows   []uint32
	excVals   []int64
}

// RetainedBytes returns the approximate heap capacity held by s.
func (s *Scratch) RetainedBytes() int {
	if s == nil {
		return 0
	}
	return 8*(cap(s.deltas)+cap(s.excVals)) + 4*cap(s.excRows) + cap(s.packedBuf) + cap(s.excBuf)
}

// View is a zero-copy, pointer-free validated view over a VCD1 block.
type View struct {
	raw         []byte
	packed      []byte
	exceptions  []byte // excCount * 12B (u32 rowID, i64 val)
	nullPayload []byte
	rows        uint32
	bitWidth    uint8
	hasNullB    bool
	minDelta    int64
	excCount    uint32
}

// Rows returns the logical row count.
func (v *View) Rows() int { return int(v.rows) }

// BitWidth returns the packed delta bit width (0 for constant offset).
func (v *View) BitWidth() int { return int(v.bitWidth) }

// MinDelta returns the FOR baseline offset (colB - colA).
func (v *View) MinDelta() int64 { return v.minDelta }

// ExceptionCount returns the number of PFOR outlier rows.
func (v *View) ExceptionCount() int { return int(v.excCount) }

// Bytes returns the serialized byte length of the VCD1 block.
func (v *View) Bytes() int { return len(v.raw) }

// HasNulls reports whether colB carries an embedded null-bitmap payload.
func (v *View) HasNulls() bool { return v.hasNullB }

// NullBytes returns the validated slice holding the opaque null-bitmap payload
// (empty if !HasNulls()). Callers using an inner format such as VRP1 should
// validate this slice with their inner decoder after OpenInto succeeds.
func (v *View) NullBytes() []byte { return v.nullPayload }

// ExceptionAt returns the (rowID, value) pair for exception index i
// (0 <= i < v.ExceptionCount()).
func (v *View) ExceptionAt(i int) (rowID uint32, val int64) {
	off := i * excEntryLen
	rowID = binary.LittleEndian.Uint32(v.exceptions[off : off+4])
	val = int64(binary.LittleEndian.Uint64(v.exceptions[off+4 : off+12]))
	return rowID, val
}

// CollectNullIDs appends the ascending row IDs where validB[i] == false into dst[:0].
func CollectNullIDs(dst []uint32, validB []bool) []uint32 {
	dst = dst[:0]
	for i, ok := range validB {
		if !ok {
			dst = append(dst, uint32(i))
		}
	}
	return dst
}

func packedBytes(rows int, bw uint8) int {
	if bw == 0 || rows == 0 {
		return 0
	}
	return int((uint64(rows)*uint64(bw) + 7) >> 3)
}

func selectPFORBitWidth(vals []uint64, baseU uint64, maxExc int) (bestBW, maxBW uint8) {
	var hist [65]int
	n := len(vals)
	for _, v := range vals {
		bw := uint8(bits.Len64(v - baseU))
		hist[bw]++
		if bw > maxBW {
			maxBW = bw
		}
	}
	bestBW = maxBW
	bestCost := packedBytes(n, maxBW)
	excRunning := 0
	for bw := int(maxBW) - 1; bw >= 0; bw-- {
		excRunning += hist[bw+1]
		if excRunning > maxExc {
			break
		}
		cost := packedBytes(n, uint8(bw)) + excRunning*excEntryLen
		if cost < bestCost {
			bestCost = cost
			bestBW = uint8(bw)
		}
	}
	return bestBW, maxBW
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

// BuildInto encodes colB relative to colA using a PFOR-selected bit width that
// minimizes (packed + 12*exceptions) bytes. When validB contains any false
// entries, the caller must supply the serialized nullPayload (e.g. a VRP1
// bitmap built from CollectNullIDs); otherwise ErrNullPayloadRequired is
// returned. Returns ErrNoBenefit when encoding fails to compress below 8 B/row
// (or maxBytes when maxBytes > 0).
func BuildInto(
	dst []byte,
	colA, colB []int64,
	validB []bool,
	nullPayload []byte,
	maxBytes int,
	sc *Scratch,
) ([]byte, error) {
	n := len(colB)
	if len(colA) != n || (len(validB) != 0 && len(validB) != n) {
		return dst, ErrLengthMismatch
	}
	if n == 0 {
		return finalize(dst, 0, 0, 0, 0, nil, nil, nil), nil
	}
	if uint64(n) > math.MaxInt32 {
		return dst, ErrCorrupt
	}
	if sc == nil {
		sc = &Scratch{}
	}

	allNonNull := len(validB) == 0
	hasNulls := false
	if !allNonNull {
		for _, ok := range validB {
			if !ok {
				hasNulls = true
				break
			}
		}
	}
	if hasNulls && len(nullPayload) == 0 {
		return dst, ErrNullPayloadRequired
	}
	if !hasNulls {
		nullPayload = nil
	}

	if cap(sc.deltas) < n {
		sc.deltas = make([]uint64, n)
	}
	deltas := sc.deltas[:n]
	var minD int64
	hasMin := false
	for i := range n {
		if !allNonNull && !validB[i] {
			continue
		}
		d := colB[i] - colA[i]
		if !hasMin || d < minD {
			minD = d
			hasMin = true
		}
	}
	if !hasMin {
		minD = 0
	}

	for i := range n {
		if !allNonNull && !validB[i] {
			deltas[i] = 0
			continue
		}
		deltas[i] = uint64(colB[i]-colA[i]) - uint64(minD)
	}

	maxExc := max(n/10, 8)
	bestBW, maxBW := selectPFORBitWidth(deltas, 0, maxExc)

	flags := uint8(0)
	if hasNulls {
		flags |= FlagHasNullB
	}

	sc.excRows = sc.excRows[:0]
	sc.excVals = sc.excVals[:0]
	var mask uint64
	if bestBW == 64 {
		mask = ^uint64(0)
	} else if bestBW > 0 {
		mask = (uint64(1) << bestBW) - 1
	}
	if bestBW < maxBW {
		for i := range n {
			if !allNonNull && !validB[i] {
				continue
			}
			if deltas[i] > mask {
				sc.excRows = append(sc.excRows, uint32(i))
				sc.excVals = append(sc.excVals, colB[i])
				deltas[i] = 0
			}
		}
	}

	packedLen := packedBytes(n, bestBW)
	excLen := len(sc.excRows) * excEntryLen
	totalBytes := HeaderLen + packedLen + excLen + len(nullPayload) + TrailerLen
	limit := n * 8
	if maxBytes > 0 && maxBytes < limit {
		limit = maxBytes
	}
	if totalBytes >= limit {
		return dst, ErrNoBenefit
	}

	if cap(sc.packedBuf) < packedLen {
		sc.packedBuf = make([]byte, packedLen)
	}
	packed := sc.packedBuf[:packedLen]
	clear(packed)
	if bestBW > 0 {
		packU64LE(packed, deltas, bestBW)
	}
	if cap(sc.excBuf) < excLen {
		sc.excBuf = make([]byte, excLen)
	}
	excBytes := sc.excBuf[:excLen]
	for i := range sc.excRows {
		off := i * excEntryLen
		binary.LittleEndian.PutUint32(excBytes[off:off+4], sc.excRows[i])
		binary.LittleEndian.PutUint64(excBytes[off+4:off+12], uint64(sc.excVals[i]))
	}
	return finalize(dst, uint32(n), bestBW, flags, minD, packed, excBytes, nullPayload), nil
}

func finalize(dst []byte, rows uint32, bw, flags uint8, minD int64, packed, exc, nullPayload []byte) []byte {
	start := len(dst)
	var hdr [HeaderLen]byte
	hdr[0], hdr[1], hdr[2], hdr[3] = magic0, magic1, magic2, magic3
	hdr[4] = Version
	hdr[5] = bw
	hdr[6] = flags
	binary.LittleEndian.PutUint32(hdr[8:12], rows)
	binary.LittleEndian.PutUint64(hdr[12:20], uint64(minD))
	binary.LittleEndian.PutUint32(hdr[20:24], uint32(len(exc)/excEntryLen))
	binary.LittleEndian.PutUint32(hdr[24:28], uint32(len(nullPayload)))
	binary.LittleEndian.PutUint32(hdr[28:32], uint32(len(packed)))
	dst = append(dst, hdr[:]...)
	dst = append(dst, packed...)
	dst = append(dst, exc...)
	dst = append(dst, nullPayload...)
	crc := crc32c.Checksum(dst[start:])
	return binary.LittleEndian.AppendUint32(dst, crc)
}

func packU64LE(dst []byte, vals []uint64, bw uint8) {
	pos := 0
	if bw == 64 {
		for _, v := range vals {
			binary.LittleEndian.PutUint64(dst[pos:pos+8], v)
			pos += 8
		}
		return
	}
	var acc uint64
	var accBits uint
	for _, v := range vals {
		prevBits := accBits
		acc |= v << prevBits
		spill := prevBits + uint(bw)
		accBits = spill
		if spill > 64 {
			binary.LittleEndian.PutUint64(dst[pos:pos+8], acc)
			pos += 8
			acc = v >> (64 - prevBits)
			accBits = spill - 64
		}
		for accBits >= 8 {
			dst[pos] = byte(acc)
			pos++
			acc >>= 8
			accBits -= 8
		}
	}
	if accBits > 0 {
		dst[pos] = byte(acc)
	}
}

func readTailBits(src []byte, bitPos uint64, bw uint8, mask uint64) uint64 {
	srcLen := len(src)
	byteIdx := int(bitPos >> 3)
	shift := uint(bitPos & 7)
	var word uint64
	if byteIdx+8 <= srcLen {
		word = binary.LittleEndian.Uint64(src[byteIdx : byteIdx+8])
	} else {
		for k := 0; byteIdx+k < srcLen && k < 8; k++ {
			word |= uint64(src[byteIdx+k]) << uint(k*8)
		}
	}
	val := (word >> shift) & mask
	if shift+uint(bw) > 64 {
		nextIdx := byteIdx + 8
		if nextIdx < srcLen {
			val |= (uint64(src[nextIdx]) << (64 - shift)) & mask
		}
	}
	return val
}

func unpackAddDelta(dst, colA []int64, src []byte, bw uint8, minDelta int64) {
	n := len(colA)
	dst = dst[:n]
	colA = colA[:n]
	switch bw {
	case 0:
		addConstImpl(dst, colA, minDelta)
		return
	case 8:
		src = src[:n]
		i := 0
		for ; i+4 <= n; i += 4 {
			a := colA[i : i+4]
			s := src[i : i+4]
			out := dst[i : i+4]
			out[0] = a[0] + int64(s[0]) + minDelta
			out[1] = a[1] + int64(s[1]) + minDelta
			out[2] = a[2] + int64(s[2]) + minDelta
			out[3] = a[3] + int64(s[3]) + minDelta
		}
		for ; i < n; i++ {
			dst[i] = colA[i] + int64(src[i]) + minDelta
		}
		return
	case 16:
		i := 0
		for ; i+4 <= n; i += 4 {
			a := colA[i : i+4]
			s := src[i*2 : i*2+8]
			out := dst[i : i+4]
			out[0] = a[0] + int64(binary.LittleEndian.Uint16(s[0:2])) + minDelta
			out[1] = a[1] + int64(binary.LittleEndian.Uint16(s[2:4])) + minDelta
			out[2] = a[2] + int64(binary.LittleEndian.Uint16(s[4:6])) + minDelta
			out[3] = a[3] + int64(binary.LittleEndian.Uint16(s[6:8])) + minDelta
		}
		for ; i < n; i++ {
			dst[i] = colA[i] + int64(binary.LittleEndian.Uint16(src[i*2:])) + minDelta
		}
		return
	case 32:
		i := 0
		for ; i+4 <= n; i += 4 {
			a := colA[i : i+4]
			s := src[i*4 : i*4+16]
			out := dst[i : i+4]
			out[0] = a[0] + int64(binary.LittleEndian.Uint32(s[0:4])) + minDelta
			out[1] = a[1] + int64(binary.LittleEndian.Uint32(s[4:8])) + minDelta
			out[2] = a[2] + int64(binary.LittleEndian.Uint32(s[8:12])) + minDelta
			out[3] = a[3] + int64(binary.LittleEndian.Uint32(s[12:16])) + minDelta
		}
		for ; i < n; i++ {
			dst[i] = colA[i] + int64(binary.LittleEndian.Uint32(src[i*4:])) + minDelta
		}
		return
	case 64:
		i := 0
		for ; i+4 <= n; i += 4 {
			a := colA[i : i+4]
			s := src[i*8 : i*8+32]
			out := dst[i : i+4]
			out[0] = a[0] + int64(binary.LittleEndian.Uint64(s[0:8])) + minDelta
			out[1] = a[1] + int64(binary.LittleEndian.Uint64(s[8:16])) + minDelta
			out[2] = a[2] + int64(binary.LittleEndian.Uint64(s[16:24])) + minDelta
			out[3] = a[3] + int64(binary.LittleEndian.Uint64(s[24:32])) + minDelta
		}
		for ; i < n; i++ {
			dst[i] = colA[i] + int64(binary.LittleEndian.Uint64(src[i*8:])) + minDelta
		}
		return
	}
	mask := (uint64(1) << bw) - 1
	var bitPos uint64
	srcLen := len(src)
	i := 0
	if bw <= 57 && srcLen >= 8 {
		safeBytes := uint64(srcLen - 8)
		bwU := uint64(bw)
		bw2 := bwU * 2
		bw3 := bwU * 3
		bw4 := bwU * 4
		for ; i+4 <= n && ((bitPos+bw3)>>3) <= safeBytes; i += 4 {
			p0, p1, p2, p3 := bitPos, bitPos+bwU, bitPos+bw2, bitPos+bw3
			bitPos += bw4
			d0 := int64((binary.LittleEndian.Uint64(src[p0>>3:]) >> uint(p0&7)) & mask)
			d1 := int64((binary.LittleEndian.Uint64(src[p1>>3:]) >> uint(p1&7)) & mask)
			d2 := int64((binary.LittleEndian.Uint64(src[p2>>3:]) >> uint(p2&7)) & mask)
			d3 := int64((binary.LittleEndian.Uint64(src[p3>>3:]) >> uint(p3&7)) & mask)
			a := colA[i : i+4]
			out := dst[i : i+4]
			out[0] = a[0] + d0 + minDelta
			out[1] = a[1] + d1 + minDelta
			out[2] = a[2] + d2 + minDelta
			out[3] = a[3] + d3 + minDelta
		}
		for ; i < n && (bitPos>>3) <= safeBytes; i++ {
			word := binary.LittleEndian.Uint64(src[bitPos>>3:])
			dst[i] = colA[i] + int64((word>>uint(bitPos&7))&mask) + minDelta
			bitPos += bwU
		}
	}
	for ; i < n; i++ {
		dst[i] = colA[i] + int64(readTailBits(src, bitPos, bw, mask)) + minDelta
		bitPos += uint64(bw)
	}
}

// OpenInto validates raw fail-closed (magic, version, flags, CRC-32C, section
// lengths, strictly ascending exception rowIDs, and null-flag consistency).
// Zero allocations.
func OpenInto(raw []byte, dst *View) error {
	if dst == nil || len(raw) < HeaderLen+TrailerLen {
		return ErrCorrupt
	}
	if raw[0] != magic0 || raw[1] != magic1 || raw[2] != magic2 || raw[3] != magic3 || raw[4] != Version {
		return ErrCorrupt
	}
	bw := raw[5]
	flags := raw[6]
	if bw > 64 || (flags & ^FlagHasNullB) != 0 || raw[7] != 0 {
		return ErrCorrupt
	}
	end := len(raw) - TrailerLen
	if crc32c.Checksum(raw[:end]) != binary.LittleEndian.Uint32(raw[end:]) {
		return ErrCorrupt
	}
	rows := binary.LittleEndian.Uint32(raw[8:12])
	minDelta := int64(binary.LittleEndian.Uint64(raw[12:20]))
	excCount := binary.LittleEndian.Uint32(raw[20:24])
	nullLen := binary.LittleEndian.Uint32(raw[24:28])
	packedLen := binary.LittleEndian.Uint32(raw[28:32])
	if uint64(rows) > math.MaxInt32 {
		return ErrCorrupt
	}

	var wantPacked uint64
	if bw > 0 && rows > 0 {
		wantPacked = (uint64(rows)*uint64(bw) + 7) >> 3
	}
	if uint64(packedLen) != wantPacked {
		return ErrCorrupt
	}
	excLen := uint64(excCount) * excEntryLen
	if uint64(HeaderLen)+wantPacked+excLen+uint64(nullLen) != uint64(end) {
		return ErrCorrupt
	}
	hasNull := (flags & FlagHasNullB) != 0
	if hasNull != (nullLen != 0) {
		return ErrCorrupt
	}
	pStart := HeaderLen
	eStart := pStart + int(packedLen)
	nStart := eStart + int(excLen)
	excRaw := raw[eStart:nStart]

	if !validateExcRows(excRaw, int(excCount), int(rows)) {
		return ErrCorrupt
	}

	dst.raw = raw
	dst.packed = raw[pStart:eStart]
	dst.exceptions = excRaw
	if hasNull {
		dst.nullPayload = raw[nStart:end]
	} else {
		dst.nullPayload = nil
	}
	dst.rows = rows
	dst.bitWidth = bw
	dst.hasNullB = hasNull
	dst.minDelta = minDelta
	dst.excCount = excCount
	return nil
}

// DecodeInto reconstructs colB = colA + minDelta + delta using NEON/AVX2 SIMD
// add (GOEXPERIMENT=simd) or exact scalar fallback, then patches any PFOR
// exceptions. Allocates 0 B/op, 0 allocs/op warm when cap(dst) >= v.Rows().
func (v *View) DecodeInto(dst, colA []int64, sc *Scratch) ([]int64, error) {
	n := int(v.rows)
	if len(colA) != n {
		return dst, ErrLengthMismatch
	}
	if n == 0 {
		return dst[:0], nil
	}
	_ = sc
	if cap(dst) < n {
		dst = make([]int64, n)
	}
	dst = dst[:n]

	if v.bitWidth == 0 {
		addConstImpl(dst, colA, v.minDelta)
	} else {
		unpackAddDelta(dst, colA, v.packed, v.bitWidth, v.minDelta)
	}

	for i := uint32(0); i < v.excCount; i++ {
		off := int(i) * excEntryLen
		id := binary.LittleEndian.Uint32(v.exceptions[off : off+4])
		val := int64(binary.LittleEndian.Uint64(v.exceptions[off+4 : off+12]))
		dst[id] = val
	}
	return dst, nil
}

// AddConst computes dst[i] = colA[i] + offset (exact two's-complement
// wraparound), using SIMD when GOEXPERIMENT=simd is enabled.
func AddConst(dst, colA []int64, offset int64) {
	addConstImpl(dst, colA, offset)
}

// AddDelta computes dst[i] = colA[i] + delta[i] + minDelta (exact
// two's-complement wraparound), using SIMD when GOEXPERIMENT=simd is enabled.
func AddDelta(dst, colA, delta []int64, minDelta int64) {
	addDeltaImpl(dst, colA, delta, minDelta)
}

func addConstScalar(dst, colA []int64, offset int64) {
	n := len(colA)
	dst = dst[:n]
	for i := range n {
		dst[i] = colA[i] + offset
	}
}

func addDeltaScalar(dst, colA, delta []int64, minDelta int64) {
	n := len(colA)
	dst = dst[:n]
	delta = delta[:n]
	for i := range n {
		dst[i] = colA[i] + delta[i] + minDelta
	}
}
