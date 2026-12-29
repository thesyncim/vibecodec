// Package vxp1 implements the canonical VXP1 64 KiB primary exact-index pack
// codec. The 32-byte header stays plain; the directory and opaque canonical
// leaves form a single raw or LZ4 body checksummed with Castagnoli CRC-32C.
//
// All code is pure Go with zero CGO, zero unsafe, and byte-for-byte wire
// compatibility with the canonical VXP1 format.
package vxp1

import (
	"encoding/binary"
	"errors"
	"slices"

	"github.com/pierrec/lz4/v4"
	"github.com/thesyncim/vibekit/crc32c"
)

const (
	// PageHeaderSize and PageTrailerSize match the common SJPAGE00 envelope
	// surrounding a VXP1 pack payload.
	PageHeaderSize  = 64
	PageTrailerSize = 8
	// EnvelopeBytes is the combined common page header and trailer overhead.
	EnvelopeBytes = PageHeaderSize + PageTrailerSize

	// MaxDecodedBytes is the hard ceiling for an enveloped VXP1 pack page.
	MaxDecodedBytes = 64 << 10
	// HeaderBytes is the fixed plain VXP1 header width.
	HeaderBytes = 32
	// MemberBytes is the fixed width of one directory entry (indexID, offset, length).
	MemberBytes = 8
	// MaxPayloadBytes is the maximum VXP1 payload fitting in MaxDecodedBytes.
	MaxPayloadBytes = MaxDecodedBytes - EnvelopeBytes
	// MaxMembers is the maximum member count fitting in one VXP1 pack.
	MaxMembers = (MaxPayloadBytes - HeaderBytes) / (MemberBytes + 1)

	// Magic identifies a VXP1 payload.
	Magic = "VXP1"
	// Version is the canonical VXP1 wire version.
	Version = 1
	// CodecRaw stores the directory and leaf bytes uncompressed.
	CodecRaw = 0
	// CodecLZ4 stores the directory and leaf bytes as a single LZ4 block.
	CodecLZ4 = 1
)

var (
	// ErrBounds reports an invalid capacity, extent, ordinal, or output buffer size.
	ErrBounds = errors.New("vxp1: bounds exceeded")
	// ErrCorrupt reports a malformed, truncated, or checksum-invalid pack.
	ErrCorrupt = errors.New("vxp1: corrupt pack")
	// ErrIndex reports a member whose index ID does not match the caller's expectation.
	ErrIndex = errors.New("vxp1: index mismatch")
)

// Member pairs an index ID with one opaque canonical leaf payload.
type Member struct {
	IndexID uint32
	Leaf    []byte
}

type memberMeta struct {
	indexID        uint32
	offset, length uint16
}

// Checksum returns the Castagnoli CRC-32C checksum over b.
func Checksum(b []byte) uint32 { return crc32c.Checksum(b) }

// HasRoom reports whether a pack holding members leaves occupying used bytes
// can accept another leaf of length leaf under a combined leaf budget of leafCap.
func HasRoom(members, used, leaf, leafCap int) bool {
	return leaf > 0 && members < MaxMembers && leaf <= leafCap-used &&
		EnvelopeBytes+HeaderBytes+(members+1)*MemberBytes+used+leaf <= MaxDecodedBytes
}

// RoundUp rounds non-negative n up to the next multiple of power-of-two q.
func RoundUp(n, q int) (int, bool) {
	if n < 0 || q < 1 || q&(q-1) != 0 || n > int(^uint(0)>>1)-(q-1) {
		return 0, false
	}
	return (n + q - 1) &^ (q - 1), true
}

// ValidFraming checks the plain VXP1 header invariants without decompressing
// or verifying the CRC-32C over the decoded frame.
func ValidFraming(pack []byte) bool {
	if len(pack) < HeaderBytes || string(pack[:4]) != Magic ||
		pack[5] != Version || pack[4] > CodecLZ4 {
		return false
	}
	for _, v := range pack[28:32] {
		if v != 0 {
			return false
		}
	}
	count := int(binary.LittleEndian.Uint16(pack[6:]))
	decoded := int(binary.LittleEndian.Uint32(pack[8:]))
	stored := int(binary.LittleEndian.Uint32(pack[12:]))
	dirBytes := int(binary.LittleEndian.Uint32(pack[16:]))
	total := int(binary.LittleEndian.Uint32(pack[20:]))
	if count < 1 || count > MaxMembers ||
		dirBytes != count*MemberBytes || dirBytes >= decoded ||
		decoded > MaxPayloadBytes-HeaderBytes ||
		stored < 1 || total != len(pack) ||
		uint64(HeaderBytes)+uint64(stored) != uint64(total) {
		return false
	}
	if pack[4] == CodecRaw {
		return stored == decoded
	}
	return stored < decoded
}

// Encoder builds a page-enveloped VXP1 pack bounded to 64 KiB. Prepared member
// and leaf capacities are independent so small packs do not retain maximum-size
// scratch buffers.
type Encoder struct {
	members                   []memberMeta
	leaves, frame, compressed []byte
	compressor                *lz4.Compressor
	memberCap, leafCap        int
}

// Prepare sizes the encoder scratch buffers for up to memberCapacity members
// and leafCapacity combined leaf bytes.
func (e *Encoder) Prepare(memberCapacity, leafCapacity int) error {
	maxLeaf := MaxPayloadBytes - HeaderBytes - MemberBytes
	if e == nil || memberCapacity < 1 || memberCapacity > MaxMembers || leafCapacity < 1 || leafCapacity > maxLeaf {
		return ErrBounds
	}
	e.members = slices.Grow(e.members[:0], memberCapacity)
	e.leaves = slices.Grow(e.leaves[:0], leafCapacity)
	maxBody := min(MaxPayloadBytes-HeaderBytes, memberCapacity*MemberBytes+leafCapacity)
	e.frame = slices.Grow(e.frame[:0], maxBody)
	e.compressed = slices.Grow(e.compressed[:0], lz4.CompressBlockBound(maxBody))
	e.memberCap, e.leafCap = memberCapacity, leafCapacity
	return nil
}

// Reset discards appended members while retaining prepared capacities.
func (e *Encoder) Reset() {
	if e != nil {
		e.members = e.members[:0]
		e.leaves = e.leaves[:0]
	}
}

// Append adds one member leaf to the pending pack.
func (e *Encoder) Append(indexID uint32, leaf []byte) error {
	if e == nil {
		return ErrBounds
	}
	if len(e.members) >= e.memberCap || !HasRoom(len(e.members), len(e.leaves), len(leaf), e.leafCap) {
		return ErrBounds
	}
	offset := len(e.leaves)
	e.leaves = append(e.leaves, leaf...)
	e.members = append(e.members, memberMeta{indexID, uint16(offset), uint16(len(leaf))})
	return nil
}

// Encode appends a complete VXP1 payload to dst (which must have sufficient
// spare capacity without reallocation). Admission uses physicalQuantum and the
// common page envelope, keeping raw when quantum-rounded extents tie.
func (e *Encoder) Encode(dst []byte, physicalQuantum int) ([]byte, error) {
	return e.encode(dst, physicalQuantum, true)
}

// EncodeRaw appends the canonical raw representation without running LZ4.
func (e *Encoder) EncodeRaw(dst []byte, physicalQuantum int) ([]byte, error) {
	return e.encode(dst, physicalQuantum, false)
}

func (e *Encoder) encode(dst []byte, physicalQuantum int, allowLZ4 bool) ([]byte, error) {
	if e == nil || len(e.members) == 0 || physicalQuantum < 1 || physicalQuantum > MaxDecodedBytes || physicalQuantum&(physicalQuantum-1) != 0 {
		return dst, ErrBounds
	}
	dirBytes := len(e.members) * MemberBytes
	decodedBytes := dirBytes + len(e.leaves)
	if EnvelopeBytes+HeaderBytes+decodedBytes > MaxDecodedBytes || cap(e.frame) < decodedBytes {
		return dst, ErrBounds
	}
	e.frame = e.frame[:decodedBytes]
	for i, m := range e.members {
		x := e.frame[i*MemberBytes:]
		binary.LittleEndian.PutUint32(x, m.indexID)
		binary.LittleEndian.PutUint16(x[4:], m.offset)
		binary.LittleEndian.PutUint16(x[6:], m.length)
	}
	copy(e.frame[dirBytes:], e.leaves)
	codec := byte(CodecRaw)
	body := e.frame
	if allowLZ4 {
		rawUsed := EnvelopeBytes + HeaderBytes + decodedBytes
		raw, rawOK := RoundUp(rawUsed, physicalQuantum)
		minCompressed, minOK := RoundUp(EnvelopeBytes+HeaderBytes+1, physicalQuantum)
		if !rawOK || !minOK {
			return dst, ErrBounds
		}
		if raw > minCompressed {
			bound := lz4.CompressBlockBound(decodedBytes)
			if cap(e.compressed) < bound {
				return dst, ErrBounds
			}
			e.compressed = e.compressed[:bound]
			if e.compressor == nil {
				e.compressor = new(lz4.Compressor)
			}
			n, err := e.compressor.CompressBlock(e.frame, e.compressed)
			if err != nil {
				return dst, ErrBounds
			}
			if n > 0 {
				compressed, compressedOK := RoundUp(EnvelopeBytes+HeaderBytes+n, physicalQuantum)
				if !compressedOK {
					return dst, ErrBounds
				}
				if compressed < raw {
					codec, body = CodecLZ4, e.compressed[:n]
				}
			}
		}
	}
	total := HeaderBytes + len(body)
	if cap(dst)-len(dst) < total {
		return dst, ErrBounds
	}
	start := len(dst)
	dst = dst[:start+total]
	pack := dst[start:]
	clear(pack[:HeaderBytes])
	copy(pack, Magic)
	pack[4], pack[5] = codec, Version
	binary.LittleEndian.PutUint16(pack[6:], uint16(len(e.members)))
	binary.LittleEndian.PutUint32(pack[8:], uint32(decodedBytes))
	binary.LittleEndian.PutUint32(pack[12:], uint32(len(body)))
	binary.LittleEndian.PutUint32(pack[16:], uint32(dirBytes))
	binary.LittleEndian.PutUint32(pack[20:], uint32(total))
	binary.LittleEndian.PutUint32(pack[24:], Checksum(e.frame))
	copy(pack[HeaderBytes:], body)
	return dst, nil
}

// Decoder opens a raw body by borrowing src or decodes an LZ4 body once into
// its prepared workspace. Raw member views require src to remain immutable and
// alive. Every member view is invalidated by Reset, Prepare, or the next Open
// call (including an Open that returns an error).
type Decoder struct {
	directory, leaves, workspace []byte
	count                        int
	codec                        byte
}

// Prepare sizes the LZ4 decompression workspace for decoded bodies up to
// decodedBodyCapacity bytes.
func (d *Decoder) Prepare(decodedBodyCapacity int) error {
	max := MaxPayloadBytes - HeaderBytes
	if d == nil || decodedBodyCapacity < MemberBytes+1 || decodedBodyCapacity > max {
		return ErrBounds
	}
	d.workspace = slices.Grow(d.workspace[:0], decodedBodyCapacity)
	d.Reset()
	return nil
}

// Reset clears the currently open pack state without releasing workspace capacity.
func (d *Decoder) Reset() {
	if d != nil {
		d.directory = nil
		d.leaves = nil
		d.count = 0
		d.codec = 0
	}
}

// Open validates framing, decompresses LZ4 if needed, verifies CRC-32C, and
// checks that member directory entries tile the decoded leaf body contiguously.
func (d *Decoder) Open(src []byte) error {
	if d == nil {
		return ErrBounds
	}
	d.Reset()
	if !ValidFraming(src) {
		return ErrCorrupt
	}
	count := int(binary.LittleEndian.Uint16(src[6:]))
	decoded := int(binary.LittleEndian.Uint32(src[8:]))
	stored := int(binary.LittleEndian.Uint32(src[12:]))
	dirBytes := int(binary.LittleEndian.Uint32(src[16:]))
	body, frame := src[HeaderBytes:], src[HeaderBytes:]
	if src[4] != CodecRaw {
		if stored >= decoded || cap(d.workspace) < decoded {
			return ErrCorrupt
		}
		d.workspace = d.workspace[:decoded]
		n, err := lz4.UncompressBlock(body, d.workspace)
		if err != nil || n != decoded {
			return ErrCorrupt
		}
		frame = d.workspace
	}
	if Checksum(frame) != binary.LittleEndian.Uint32(src[24:]) {
		return ErrCorrupt
	}
	dir := frame[:dirBytes]
	previous, leafBytes := uint32(0), decoded-dirBytes
	for i := range count {
		x := dir[i*MemberBytes:]
		offset, length := uint32(binary.LittleEndian.Uint16(x[4:])), uint32(binary.LittleEndian.Uint16(x[6:]))
		if offset != previous || length == 0 || uint64(offset)+uint64(length) > uint64(leafBytes) {
			return ErrCorrupt
		}
		previous = offset + length
	}
	if previous != uint32(leafBytes) {
		return ErrCorrupt
	}
	d.directory, d.leaves, d.count, d.codec = dir, frame[dirBytes:], count, src[4]
	return nil
}

// MemberCount returns the number of members in the currently open pack.
func (d *Decoder) MemberCount() int {
	if d == nil {
		return 0
	}
	return d.count
}

// MemberIndexID returns the index ID of member ordinal.
func (d *Decoder) MemberIndexID(ordinal int) (uint32, error) {
	if d == nil || ordinal < 0 || ordinal >= d.count {
		return 0, ErrBounds
	}
	x := d.directory[ordinal*MemberBytes:]
	return binary.LittleEndian.Uint32(x), nil
}

// Member returns a capacity-clipped view of member ordinal after verifying its
// index ID equals expectedIndexID.
func (d *Decoder) Member(ordinal int, expectedIndexID uint32) ([]byte, error) {
	if d == nil || ordinal < 0 || ordinal >= d.count {
		return nil, ErrBounds
	}
	x := d.directory[ordinal*MemberBytes:]
	if binary.LittleEndian.Uint32(x) != expectedIndexID {
		return nil, ErrIndex
	}
	offset, length := int(binary.LittleEndian.Uint16(x[4:])), int(binary.LittleEndian.Uint16(x[6:]))
	return d.leaves[offset : offset+length : offset+length], nil
}

// Codec returns "raw", "lz4", or "" when no pack is open.
func (d *Decoder) Codec() string {
	if d == nil || d.count == 0 {
		return ""
	}
	if d.codec == CodecLZ4 {
		return "lz4"
	}
	return "raw"
}
