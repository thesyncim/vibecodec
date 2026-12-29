package backupimage

import (
	"crypto/sha256"
	"encoding/binary"
	"hash/crc32"
)

const (
	// ArchiveMagic identifies VSP1 split archive frames.
	ArchiveMagic = "VSP1"
	// ArchiveHeaderLen is the fixed byte length of a VSP1 archive header.
	ArchiveHeaderLen = 120
	// ArchiveWindowBytes is the serialized byte width of one split window descriptor.
	ArchiveWindowBytes = 48
	// ArchiveTrailerLen is the trailing SHA-256 digest length of each VSP1 frame.
	ArchiveTrailerLen = sha256.Size
	// SplitAckOffsetBits is the bit width allocated to packed offset granules in SplitAck.
	SplitAckOffsetBits = 22
)

// SplitWindow describes one retained physical journal window in a split archive.
type SplitWindow struct {
	Base       uint64
	Generation uint64
	Sequence   uint64
	Start      uint32
	End        uint32
}

// BaseSequence recovers the base sequence implied by the window's generation span.
func (w SplitWindow) BaseSequence() uint64 {
	return w.Sequence - 1 - (w.Generation - w.Base)
}

// NewSplitWindow validates and constructs a SplitWindow descriptor.
func NewSplitWindow(base, baseSeq, start, end, gen, seq, maxCapacity uint64) (SplitWindow, bool) {
	if start > end || end > maxCapacity || gen < base || seq <= baseSeq || seq-1-baseSeq != gen-base {
		return SplitWindow{}, false
	}
	return SplitWindow{
		Base:       base,
		Generation: gen,
		Sequence:   seq,
		Start:      uint32(start),
		End:        uint32(end),
	}, true
}

// SplitAck packs a coherent (base generation, aligned offset) pair into one uint64.
// Zero represents no acknowledgement.
type SplitAck uint64

// MakeSplitAck encodes (baseGen, offset) into a SplitAck when within range and alignment.
func MakeSplitAck(baseGen, offset, maxCapacity, alignment uint64) SplitAck {
	if baseGen == 0 || alignment == 0 || offset > maxCapacity || offset%alignment != 0 {
		return 0
	}
	granule := offset/alignment + 1
	if granule >= 1<<SplitAckOffsetBits {
		return 0
	}
	return SplitAck(baseGen<<SplitAckOffsetBits | granule)
}

// Position decodes the base generation closest to near and its aligned offset.
// A zero base means no acknowledgement.
func (a SplitAck) Position(near, alignment uint64) (base, offset uint64) {
	if a == 0 {
		return 0, 0
	}
	ahead := int64(uint64(a)-near<<SplitAckOffsetBits) >> SplitAckOffsetBits
	return near + uint64(ahead), (uint64(a)&(1<<SplitAckOffsetBits-1) - 1) * alignment
}

// ArchiveIdentity binds a VSP1 split archive to one store, journal, and anchor proof.
type ArchiveIdentity struct {
	Parked         [32]byte
	StoreID        [16]byte
	JournalID      [16]byte
	BaseGeneration uint64
	BaseSequence   uint64
	ImageProof     [32]byte
}

// AppendArchiveHeader writes a VSP1 frame header for count windows onto dst[:0].
func AppendArchiveHeader(dst []byte, id ArchiveIdentity, count int) []byte {
	dst = append(dst[:0], ArchiveMagic...)
	dst = binary.LittleEndian.AppendUint32(dst, uint32(count))
	dst = append(dst, id.Parked[:]...)
	dst = append(dst, id.StoreID[:]...)
	dst = append(dst, id.JournalID[:]...)
	dst = binary.LittleEndian.AppendUint64(dst, id.BaseGeneration)
	dst = binary.LittleEndian.AppendUint64(dst, id.BaseSequence)
	dst = append(dst, id.ImageProof[:]...)
	return dst
}

// AppendArchiveWindows serializes windows (6 little-endian uint64 values each).
func AppendArchiveWindows(dst []byte, windows []SplitWindow) []byte {
	for _, w := range windows {
		for _, v := range [...]uint64{w.Base, w.BaseSequence(), uint64(w.Start), uint64(w.End), w.Generation, w.Sequence} {
			dst = binary.LittleEndian.AppendUint64(dst, v)
		}
	}
	return dst
}

// AppendArchivePrefix writes the VSP1 header followed by serialized window descriptors.
func AppendArchivePrefix(dst []byte, id ArchiveIdentity, windows []SplitWindow) []byte {
	return AppendArchiveWindows(AppendArchiveHeader(dst, id, len(windows)), windows)
}

// AppendArchiveSeal computes SHA-256 over dst and appends the 32-byte digest.
func AppendArchiveSeal(dst []byte) []byte {
	sum := sha256.Sum256(dst)
	return append(dst, sum[:]...)
}

// AppendSplitArchive encodes a complete single-frame VSP1 archive into dst.
// Returns nil when maxBytes > 0 and the encoded frame would exceed maxBytes.
func AppendSplitArchive(dst []byte, id ArchiveIdentity, windows []SplitWindow, raw []byte, maxBytes int) []byte {
	size := ArchiveHeaderLen + len(windows)*ArchiveWindowBytes + len(raw) + ArchiveTrailerLen
	if maxBytes > 0 && size > maxBytes {
		return nil
	}
	if cap(dst) < size {
		dst = make([]byte, 0, size)
	}
	dst = AppendArchivePrefix(dst, id, windows)
	dst = append(dst, raw...)
	return AppendArchiveSeal(dst)
}

// DecodeArchiveWindow parses one 48-byte serialized SplitWindow descriptor.
func DecodeArchiveWindow(p []byte, maxCapacity uint64) (SplitWindow, bool) {
	if len(p) < ArchiveWindowBytes {
		return SplitWindow{}, false
	}
	le := binary.LittleEndian
	return NewSplitWindow(
		le.Uint64(p[0:]), le.Uint64(p[8:]),
		le.Uint64(p[16:]), le.Uint64(p[24:]),
		le.Uint64(p[32:]), le.Uint64(p[40:]),
		maxCapacity,
	)
}

// ParseArchiveHeader parses a VSP1 frame header without checking trailer digests.
func ParseArchiveHeader(raw []byte) (count int, id ArchiveIdentity, ok bool) {
	if len(raw) < ArchiveHeaderLen || string(raw[:4]) != ArchiveMagic {
		return 0, ArchiveIdentity{}, false
	}
	count = int(binary.LittleEndian.Uint32(raw[4:]))
	copy(id.Parked[:], raw[8:40])
	copy(id.StoreID[:], raw[40:56])
	copy(id.JournalID[:], raw[56:72])
	id.BaseGeneration = binary.LittleEndian.Uint64(raw[72:80])
	id.BaseSequence = binary.LittleEndian.Uint64(raw[80:88])
	copy(id.ImageProof[:], raw[88:120])
	return count, id, true
}

// MatchesArchiveIdentity reports whether raw's VSP1 header matches id's store,
// journal, base generation/sequence, and non-zero anchor proof.
func MatchesArchiveIdentity(raw []byte, id ArchiveIdentity) bool {
	if len(raw) < ArchiveHeaderLen+ArchiveWindowBytes || string(raw[:4]) != ArchiveMagic || id.ImageProof == [32]byte{} {
		return false
	}
	return [16]byte(raw[40:56]) == id.StoreID &&
		[16]byte(raw[56:72]) == id.JournalID &&
		binary.LittleEndian.Uint64(raw[72:80]) == id.BaseGeneration &&
		binary.LittleEndian.Uint64(raw[80:88]) == id.BaseSequence &&
		[32]byte(raw[88:120]) == id.ImageProof
}

// ArchiveBaseAt returns the initial window's (base, baseSequence) when raw
// matches id.
func ArchiveBaseAt(raw []byte, id ArchiveIdentity) (base, baseSeq uint64, ok bool) {
	if !MatchesArchiveIdentity(raw, id) {
		return 0, 0, false
	}
	return binary.LittleEndian.Uint64(raw[ArchiveHeaderLen:]),
		binary.LittleEndian.Uint64(raw[ArchiveHeaderLen+8:]), true
}

// SingleArchiveBase verifies a single-frame VSP1 archive's SHA-256 trailer and
// identity, returning its initial (base, baseSequence).
func SingleArchiveBase(raw []byte, id ArchiveIdentity, maxBytes int) (base, baseSeq uint64, ok bool) {
	if len(raw) < ArchiveHeaderLen+ArchiveWindowBytes+ArchiveTrailerLen || (maxBytes > 0 && len(raw) > maxBytes) {
		return 0, 0, false
	}
	n := len(raw) - ArchiveTrailerLen
	count := binary.LittleEndian.Uint32(raw[4:])
	if count == 0 || count > uint32((n-ArchiveHeaderLen)/ArchiveWindowBytes) {
		return 0, 0, false
	}
	if sha256.Sum256(raw[:n]) != [32]byte(raw[n:]) {
		return 0, 0, false
	}
	return ArchiveBaseAt(raw, id)
}

// ScanArchiveChain verifies a chained VSP1 archive (one initial frame plus zero
// or more single-window extension frames). Callbacks receive each window and
// payload chunk only after bounds pass; callers must only publish bytes up to
// total / valid. Returns the latest verified header paired with the first
// verified window descriptor.
func ScanArchiveChain(
	raw []byte,
	maxFileBytes, maxWindows int,
	maxCapacity, maxSpillBytes uint64,
	onWindow func(SplitWindow) bool,
	onPayload func(data []byte, last bool) bool,
) (prefix [ArchiveHeaderLen + ArchiveWindowBytes]byte, total, valid int) {
	if maxFileBytes > 0 && len(raw) > maxFileBytes {
		return
	}
	var accepted int
	var sum [sha256.Size]byte
	digest := sha256.New()
	for valid < len(raw) {
		if valid+ArchiveHeaderLen > len(raw) || string(raw[valid:valid+4]) != ArchiveMagic {
			return
		}
		hdr := raw[valid : valid+ArchiveHeaderLen]
		count := binary.LittleEndian.Uint32(hdr[4:])
		if count == 0 || int(count) > maxWindows || int(count) > maxWindows-accepted {
			return
		}
		if valid != 0 && (count != 1 || [64]byte(hdr[8:72]) != [64]byte(prefix[8:72])) {
			return
		}
		start := valid + ArchiveHeaderLen
		end := start + int(count)*ArchiveWindowBytes
		if end > len(raw)-ArchiveTrailerLen {
			return
		}
		digest.Reset()
		digest.Write(hdr)
		winBytes := raw[start:end]
		digest.Write(winBytes)
		if valid == 0 {
			copy(prefix[ArchiveHeaderLen:], winBytes[:ArchiveWindowBytes])
		} else if [16]byte(winBytes[:16]) != [16]byte(prefix[72:88]) || binary.LittleEndian.Uint64(winBytes[16:]) != 0 {
			return
		}
		n := uint64(0)
		for d := winBytes; len(d) > 0; d = d[ArchiveWindowBytes:] {
			w, ok := DecodeArchiveWindow(d, maxCapacity)
			if !ok {
				return
			}
			span := uint64(w.End - w.Start)
			if maxSpillBytes > 0 && span > maxSpillBytes-uint64(total)-n {
				return
			}
			n += span
		}
		if n > uint64(len(raw)-end-ArchiveTrailerLen) {
			return
		}
		payload := raw[end : end+int(n)]
		digest.Write(payload)
		want := raw[end+int(n) : end+int(n)+ArchiveTrailerLen]
		if [32]byte(want) != [32]byte(digest.Sum(sum[:0])) {
			return
		}
		// Only publish windows and payload after the frame SHA-256 verifies.
		if onWindow != nil {
			for d := winBytes; len(d) > 0; d = d[ArchiveWindowBytes:] {
				w, _ := DecodeArchiveWindow(d, maxCapacity)
				if !onWindow(w) {
					return
				}
			}
		}
		if onPayload != nil && len(payload) > 0 {
			last := end+int(n)+ArchiveTrailerLen == len(raw)
			if !onPayload(payload, last) {
				return prefix, 0, 0
			}
		}
		accepted += int(count)
		copy(prefix[:ArchiveHeaderLen], hdr)
		total += int(n)
		valid = end + int(n) + ArchiveTrailerLen
	}
	return
}

// ExtendCRC32C updates a Castagnoli CRC32C checksum over data without mutating data.
func ExtendCRC32C(prev uint32, data []byte) uint32 {
	return crc32.Update(prev, castagnoliTable, data)
}
