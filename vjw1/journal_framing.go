package vjw1

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

// Journal and VRED record wire-format constants.
const (
	JournalMagic                 = "VJOURNAL"
	JournalFormat                = uint32(0)
	JournalHeaderSize            = 512
	JournalHeaderSlots           = 2
	JournalRegionStart           = JournalHeaderSize * JournalHeaderSlots
	RecordMagic                  = uint32(0x44455256) // "VRED", little-endian.
	RecordPrefixSize             = 32
	RecordTrailerSize            = 8
	MinSectorSize                = 512
	PackedAlignment              = 8
	MaxCapacityBytes             = uint64(51563) * MinSectorSize
	ReplicaJournalMaxBytes       = uint64(1<<63 - JournalRegionStart - MinSectorSize)
	AdaptiveInitialCapacityBytes = uint64(64 << 10)
	AdaptiveGrowthFactor         = uint64(4)
	MinPhysicalPageSize          = uint32(4096)
	MaxPhysicalPageSize          = uint32(64 << 20)

	JournalFlagSealedCapacity   = uint32(1 << 0)
	JournalFlagPortableCapacity = uint32(1 << 1)
	JournalFlagAdaptiveCapacity = uint32(1 << 2)
	JournalFlagImageProof       = uint32(1 << 3)
	JournalFlagExtendedImage    = uint32(1 << 4)

	RecordKindPut                  = uint16(1)
	RecordKindDelete               = uint16(2)
	RecordKindBatch                = uint16(3)
	RecordKindConditionalBatch     = uint16(4)
	RecordKindDeltaBatch           = uint16(5)
	RecordKindStampedPut           = uint16(6)
	RecordKindCompressedBatch      = uint16(7)
	RecordKindCompressedDeltaBatch = uint16(8)
	RecordKindFieldDelta           = uint16(9)

	FieldDeltaOpAddInt64  = uint8(0)
	FieldDeltaOpSetInt64  = uint8(1)
	StampBytes            = 12
	BatchEntryHeaderSize  = 12
	ConditionalHeaderSize = 32

	// Conservative 64-bit BatchEntry footprint (Kind+pad=8, Key=24, Value=24).
	batchEntrySizeBytes = uint64(56)
)

var (
	// ErrJournalCorrupt reports a journal header whose framing, checksum, or geometry is invalid.
	ErrJournalCorrupt = errors.New("vjw1: corrupt recovery journal header")
	// ErrInvalidWrite reports invalid input supplied to an encoder.
	ErrInvalidWrite = errors.New("vjw1: invalid write")
	// ErrRecordInvalid reports a record that failed framing, checksum, sequence, or semantic validation.
	ErrRecordInvalid = errors.New("vjw1: invalid recovery journal record")
	// ErrTruncatableTail marks ErrRecordInvalid errors consistent with a torn or reordered tail.
	ErrTruncatableTail = errors.New("vjw1: truncatable recovery journal tail")

	errTailMagic = tailError("magic")
)

func tailError(reason string) error {
	return fmt.Errorf("%w: %w: %s", ErrRecordInvalid, ErrTruncatableTail, reason)
}

func semanticError(reason string) error {
	return fmt.Errorf("%w: semantic: %s", ErrRecordInvalid, reason)
}

func journalCorrupt(reason string) error {
	return fmt.Errorf("%w: %s", ErrJournalCorrupt, reason)
}

func checkedMul(a, b, limit uint64) (uint64, bool) {
	if b != 0 && a > limit/b {
		return 0, false
	}
	return a * b, true
}

func checkedInt(v, limit uint64) (int, bool) {
	if v > limit || v > uint64(math.MaxInt) {
		return 0, false
	}
	return int(v), true
}

func allZeroBytes(b []byte) bool {
	if len(b) == 8 {
		return binary.LittleEndian.Uint64(b) == 0
	}
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

// ValidPhysicalPageSize reports whether pageSize is a power of two within
// [MinPhysicalPageSize, MaxPhysicalPageSize].
func ValidPhysicalPageSize(pageSize uint32) bool {
	return pageSize >= MinPhysicalPageSize &&
		pageSize <= MaxPhysicalPageSize &&
		pageSize&(pageSize-1) == 0
}

// RowStamp carries a nonzero, non-negative hybrid logical clock stamp.
type RowStamp struct {
	Wall    int64
	Logical int32
}

// IsZero reports whether both components of s are zero.
func (s RowStamp) IsZero() bool { return s.Wall == 0 && s.Logical == 0 }

// Valid reports whether both components of s are non-negative.
func (s RowStamp) Valid() bool { return s.Wall >= 0 && s.Logical >= 0 }

// JournalHeader is the pointer-free format, identity, and geometry of one
// VJOURNAL file header sector.
type JournalHeader struct {
	Format           uint32
	StoreID          [16]byte
	JournalID        [16]byte
	PageSize         uint32
	SectorSize       uint32
	BaseGeneration   uint64
	BaseSequence     uint64
	Capacity         uint64
	SealedCapacity   bool
	PortableCapacity bool
	AdaptiveCapacity bool
	InitialCapacity  uint64
	MaxCapacity      uint64
	RecycleCount     uint64
	ImageProof       [32]byte `json:",omitzero"`
}

// ConditionalHeader is the pointer-free prepare binding carried by a
// RecordKindConditionalBatch record.
type ConditionalHeader struct {
	MarkerID    [16]byte
	MarkerEpoch uint64
	TxnID       uint64
}

// Valid reports whether h has a nonzero marker ID, epoch, and transaction ID.
func (h ConditionalHeader) Valid() bool {
	return h.MarkerID != ([16]byte{}) && h.MarkerEpoch != 0 && h.TxnID != 0
}

// EncodeConditionalHeader writes h into the first ConditionalHeaderSize bytes of dst.
func EncodeConditionalHeader(dst []byte, h ConditionalHeader) {
	copy(dst[0:16], h.MarkerID[:])
	binary.LittleEndian.PutUint64(dst[16:24], h.MarkerEpoch)
	binary.LittleEndian.PutUint64(dst[24:32], h.TxnID)
}

// DecodeConditionalHeader decodes and validates a ConditionalHeader from src.
func DecodeConditionalHeader(src []byte) (ConditionalHeader, bool) {
	if len(src) < ConditionalHeaderSize {
		return ConditionalHeader{}, false
	}
	var h ConditionalHeader
	copy(h.MarkerID[:], src[0:16])
	h.MarkerEpoch = binary.LittleEndian.Uint64(src[16:24])
	h.TxnID = binary.LittleEndian.Uint64(src[24:32])
	if !h.Valid() {
		return ConditionalHeader{}, false
	}
	return h, true
}

// BatchEntry is an alias for Entry used in VRED batch, conditional, and delta records.
type BatchEntry = Entry

// StampedValue splits a RecordKindStampedPut entry value into its stamp and row value.
func (e Entry) StampedValue() (RowStamp, []byte, bool) {
	if e.Kind != RecordKindStampedPut {
		return RowStamp{}, nil, false
	}
	return DecodeStampedValue(e.Value)
}

// Record is one decoded VRED redo record. Byte slices alias the input or scratch buffers.
type Record struct {
	Sequence    uint64
	Generation  uint64
	Kind        uint16
	Key         []byte
	Value       []byte
	Entries     []BatchEntry
	Conditional ConditionalHeader
}

// RecordFamily classifies records in a single live journal window.
type RecordFamily uint8

const (
	RecordFamilyEmpty RecordFamily = iota
	RecordFamilyAtomic
	RecordFamilyDelta
)

// ConditionalChain enforces one marker epoch and strictly increasing txn IDs
// across conditional batch records in a single live window.
type ConditionalChain struct {
	MarkerID [16]byte
	Epoch    uint64
	LastTxn  uint64
	Set      bool
}

// Advance checks rec against c and returns the updated chain.
func (c ConditionalChain) Advance(rec Record) (ConditionalChain, error) {
	if rec.Kind != RecordKindConditionalBatch {
		return c, nil
	}
	if !c.Set {
		return ConditionalChain{
			MarkerID: rec.Conditional.MarkerID,
			Epoch:    rec.Conditional.MarkerEpoch,
			LastTxn:  rec.Conditional.TxnID,
			Set:      true,
		}, nil
	}
	if rec.Conditional.MarkerID != c.MarkerID ||
		rec.Conditional.MarkerEpoch != c.Epoch ||
		rec.Conditional.TxnID <= c.LastTxn {
		return ConditionalChain{}, semanticError(
			"conditional records do not share one marker epoch and increasing transaction ids",
		)
	}
	c.LastTxn = rec.Conditional.TxnID
	return c, nil
}

// CRC32CTrailerValidAt verifies the CRC-32C + bitwise-complement trailer at bodyEnd.
func CRC32CTrailerValidAt(src []byte, bodyEnd uint64) bool {
	if bodyEnd+8 > uint64(len(src)) {
		return false
	}
	checksum := binary.LittleEndian.Uint32(src[bodyEnd : bodyEnd+4])
	return binary.LittleEndian.Uint32(src[bodyEnd+4:bodyEnd+8]) == ^checksum &&
		Checksum(src[:bodyEnd]) == checksum
}

// WriteCRC32CTrailer computes and writes the CRC-32C + complement trailer at bodyEnd.
func WriteCRC32CTrailer(dst []byte, bodyEnd int) uint32 {
	checksum := Checksum(dst[:bodyEnd])
	binary.LittleEndian.PutUint32(dst[bodyEnd:bodyEnd+4], checksum)
	binary.LittleEndian.PutUint32(dst[bodyEnd+4:bodyEnd+8], ^checksum)
	return checksum
}

// SectorHeaderAuthenticated reports whether src holds a valid CRC-32C trailer for size.
func SectorHeaderAuthenticated(src []byte, size int) bool {
	return len(src) >= size && CRC32CTrailerValidAt(src[:size], uint64(size-8))
}

// CheckedPadRaw rounds raw up to a multiple of sectorSize, failing on zero sectorSize or overflow.
func CheckedPadRaw(sectorSize uint32, raw uint64) (int, bool) {
	if sectorSize == 0 {
		return 0, false
	}
	if rem := raw % uint64(sectorSize); rem != 0 {
		var ok bool
		if raw, ok = checkedAdd(raw, uint64(sectorSize)-rem, uint64(math.MaxInt)); !ok {
			return 0, false
		}
	}
	return checkedInt(raw, ^uint64(0))
}

// CheckedRecordPadded computes the exact sector-padded byte size of a standalone record.
func CheckedRecordPadded(sectorSize uint32, keyLen, valueLen int) (int, bool) {
	if keyLen < 0 || valueLen < 0 {
		return 0, false
	}
	const wireLimit = uint64(^uint32(0))
	if uint64(keyLen) > wireLimit || uint64(valueLen) > wireLimit {
		return 0, false
	}
	raw, ok := checkedAdd(RecordPrefixSize+RecordTrailerSize, uint64(keyLen), uint64(math.MaxInt))
	if ok {
		raw, ok = checkedAdd(raw, uint64(valueLen), uint64(math.MaxInt))
	}
	if !ok {
		return 0, false
	}
	return CheckedPadRaw(sectorSize, raw)
}

// RecordPaddedSize returns the padded byte size of a standalone record,
// saturating at math.MaxInt on invalid or unrepresentable inputs.
func RecordPaddedSize(sectorSize uint32, keyLen, valueLen int) int {
	padded, ok := CheckedRecordPadded(sectorSize, keyLen, valueLen)
	if !ok {
		return math.MaxInt
	}
	return padded
}

// AppendStampedValue appends a stamped put entry value: 12-byte stamp followed by value.
func AppendStampedValue(dst []byte, stamp RowStamp, value []byte) ([]byte, error) {
	if stamp.IsZero() || !stamp.Valid() || len(value) == 0 {
		return dst, fmt.Errorf("%w: stamped journal entry", ErrInvalidWrite)
	}
	dst = binary.LittleEndian.AppendUint64(dst, uint64(stamp.Wall))
	dst = binary.LittleEndian.AppendUint32(dst, uint32(stamp.Logical))
	return append(dst, value...), nil
}

// DecodeStampedValue splits a stamped put entry value into its stamp and row value.
func DecodeStampedValue(raw []byte) (RowStamp, []byte, bool) {
	if len(raw) <= StampBytes {
		return RowStamp{}, nil, false
	}
	stamp := RowStamp{
		Wall:    int64(binary.LittleEndian.Uint64(raw)),
		Logical: int32(binary.LittleEndian.Uint32(raw[8:])),
	}
	if stamp.IsZero() || !stamp.Valid() {
		return RowStamp{}, nil, false
	}
	return stamp, raw[StampBytes:], true
}

// AppendFieldDeltaValue appends a compact binary field-delta payload:
//
//	[op: 1 B][zigzag uvarint(operand): 1..10 B][fieldKeyLen: 1 B][fieldKey: N B]
func AppendFieldDeltaValue(dst []byte, op uint8, operand int64, fieldKey []byte) ([]byte, error) {
	if (op != FieldDeltaOpAddInt64 && op != FieldDeltaOpSetInt64) ||
		len(fieldKey) < 3 || len(fieldKey) > 255 ||
		fieldKey[0] != '"' || fieldKey[len(fieldKey)-1] != ':' {
		return dst, fmt.Errorf("%w: field-delta journal entry", ErrInvalidWrite)
	}
	zz := (uint64(operand) << 1) ^ uint64(operand>>63)
	dst = append(dst, op)
	dst = binary.AppendUvarint(dst, zz)
	dst = append(dst, byte(len(fieldKey)))
	return append(dst, fieldKey...), nil
}

// DecodeFieldDeltaValue decodes and strictly validates a compact binary field-delta payload.
func DecodeFieldDeltaValue(raw []byte) (op uint8, operand int64, fieldKey []byte, ok bool) {
	if len(raw) < 6 {
		return 0, 0, nil, false
	}
	op = raw[0]
	if op != FieldDeltaOpAddInt64 && op != FieldDeltaOpSetInt64 {
		return 0, 0, nil, false
	}
	zz, n := binary.Uvarint(raw[1:])
	if n <= 0 {
		return 0, 0, nil, false
	}
	pos := 1 + n
	if pos >= len(raw) {
		return 0, 0, nil, false
	}
	fkLen := int(raw[pos])
	pos++
	if fkLen < 3 || pos+fkLen != len(raw) {
		return 0, 0, nil, false
	}
	fk := raw[pos:]
	if fk[0] != '"' || fk[fkLen-1] != ':' {
		return 0, 0, nil, false
	}
	operand = int64(zz>>1) ^ -int64(zz&1)
	return op, operand, fk, true
}

// ValidateJournalGeometry checks page size and sector size invariants of h.
func ValidateJournalGeometry(h JournalHeader) error {
	if !ValidPhysicalPageSize(h.PageSize) {
		return journalCorrupt("page size")
	}
	if (h.SectorSize != MinSectorSize && h.SectorSize != PackedAlignment) ||
		h.SectorSize > h.PageSize || h.PageSize%h.SectorSize != 0 {
		return journalCorrupt("sector size")
	}
	return nil
}

// ValidateJournalHeader validates all invariants of a VJOURNAL header.
func ValidateJournalHeader(h JournalHeader) error {
	if h.PortableCapacity && !h.SealedCapacity {
		return journalCorrupt("portable capacity requires sealed geometry")
	}
	if h.AdaptiveCapacity && (h.SealedCapacity || h.PortableCapacity) {
		return journalCorrupt("adaptive capacity conflicts with sealed geometry")
	}
	if h.Format != JournalFormat {
		return journalCorrupt("format")
	}
	if h.StoreID == ([16]byte{}) || h.JournalID == ([16]byte{}) {
		return journalCorrupt("zero identity")
	}
	if err := ValidateJournalGeometry(h); err != nil {
		return err
	}
	if h.BaseGeneration == 0 {
		return journalCorrupt("base generation")
	}
	sector := uint64(h.SectorSize)
	if h.Capacity == 0 || h.Capacity > ReplicaJournalMaxBytes ||
		(!h.AdaptiveCapacity && h.Capacity > MaxCapacityBytes) || h.Capacity%sector != 0 {
		return journalCorrupt("capacity")
	}
	if h.AdaptiveCapacity {
		if h.InitialCapacity == 0 || h.InitialCapacity > MaxCapacityBytes ||
			h.InitialCapacity%sector != 0 || h.MaxCapacity == 0 ||
			h.MaxCapacity > MaxCapacityBytes || h.MaxCapacity%sector != 0 ||
			h.InitialCapacity > h.MaxCapacity || h.Capacity < h.InitialCapacity {
			return journalCorrupt("adaptive capacity bounds")
		}
	} else if h.InitialCapacity != 0 || h.MaxCapacity != 0 {
		return journalCorrupt("non-adaptive header carries adaptive bounds")
	}
	if h.RecycleCount == 0 {
		return journalCorrupt("recycle count")
	}
	return nil
}

// EncodeJournalHeader writes one sealed 512-byte VJOURNAL header sector into dst.
func EncodeJournalHeader(dst []byte, h JournalHeader) ([]byte, error) {
	if len(dst) < JournalHeaderSize {
		return nil, fmt.Errorf("%w: header buffer has %d bytes", ErrInvalidWrite, len(dst))
	}
	if err := ValidateJournalHeader(h); err != nil {
		return nil, err
	}
	sector := dst[:JournalHeaderSize]
	clear(sector)
	copy(sector[0:8], JournalMagic)
	binary.LittleEndian.PutUint32(sector[8:12], h.Format)
	binary.LittleEndian.PutUint32(sector[12:16], JournalHeaderSize)
	copy(sector[16:32], h.StoreID[:])
	copy(sector[32:48], h.JournalID[:])
	binary.LittleEndian.PutUint32(sector[48:52], h.PageSize)
	binary.LittleEndian.PutUint32(sector[52:56], h.SectorSize)
	binary.LittleEndian.PutUint64(sector[56:64], h.BaseGeneration)
	binary.LittleEndian.PutUint64(sector[64:72], h.BaseSequence)
	binary.LittleEndian.PutUint64(sector[72:80], h.Capacity)
	binary.LittleEndian.PutUint64(sector[80:88], h.RecycleCount)
	var flags uint32
	if h.SealedCapacity {
		flags |= JournalFlagSealedCapacity
	}
	if h.PortableCapacity {
		flags |= JournalFlagPortableCapacity
	}
	if h.AdaptiveCapacity {
		flags |= JournalFlagAdaptiveCapacity
		if h.Capacity > MaxCapacityBytes {
			flags |= JournalFlagExtendedImage
		}
	}
	if h.ImageProof != ([32]byte{}) {
		flags |= JournalFlagImageProof
		copy(sector[108:140], h.ImageProof[:])
	}
	binary.LittleEndian.PutUint32(sector[88:92], flags)
	if h.AdaptiveCapacity {
		binary.LittleEndian.PutUint64(sector[92:100], h.MaxCapacity)
		binary.LittleEndian.PutUint64(sector[100:108], h.InitialCapacity)
	}
	WriteCRC32CTrailer(sector, JournalHeaderSize-8)
	return sector, nil
}

// DecodeJournalHeader validates one 512-byte VJOURNAL header sector.
func DecodeJournalHeader(src []byte) (JournalHeader, error) {
	if len(src) < JournalHeaderSize {
		return JournalHeader{}, journalCorrupt("short header")
	}
	src = src[:JournalHeaderSize]
	if string(src[0:8]) != JournalMagic {
		return JournalHeader{}, journalCorrupt("magic")
	}
	if !CRC32CTrailerValidAt(src, JournalHeaderSize-8) {
		return JournalHeader{}, journalCorrupt("checksum")
	}
	format := binary.LittleEndian.Uint32(src[8:12])
	if format != JournalFormat || binary.LittleEndian.Uint32(src[12:16]) != JournalHeaderSize {
		return JournalHeader{}, journalCorrupt("format or header size")
	}
	h := JournalHeader{Format: format}
	copy(h.StoreID[:], src[16:32])
	copy(h.JournalID[:], src[32:48])
	h.PageSize = binary.LittleEndian.Uint32(src[48:52])
	h.SectorSize = binary.LittleEndian.Uint32(src[52:56])
	h.BaseGeneration = binary.LittleEndian.Uint64(src[56:64])
	h.BaseSequence = binary.LittleEndian.Uint64(src[64:72])
	h.Capacity = binary.LittleEndian.Uint64(src[72:80])
	h.RecycleCount = binary.LittleEndian.Uint64(src[80:88])
	flags := binary.LittleEndian.Uint32(src[88:92])
	const allowed = JournalFlagSealedCapacity | JournalFlagPortableCapacity |
		JournalFlagAdaptiveCapacity | JournalFlagImageProof | JournalFlagExtendedImage
	if flags&^allowed != 0 || (flags&JournalFlagExtendedImage != 0) != (h.Capacity > MaxCapacityBytes) {
		return JournalHeader{}, journalCorrupt("header flags")
	}
	h.SealedCapacity = flags&JournalFlagSealedCapacity != 0
	h.PortableCapacity = flags&JournalFlagPortableCapacity != 0
	h.AdaptiveCapacity = flags&JournalFlagAdaptiveCapacity != 0
	if h.AdaptiveCapacity {
		h.MaxCapacity = binary.LittleEndian.Uint64(src[92:100])
		h.InitialCapacity = binary.LittleEndian.Uint64(src[100:108])
	} else if !allZeroBytes(src[92:108]) {
		return JournalHeader{}, journalCorrupt("header reserved bytes")
	}
	reserved := 108
	if flags&JournalFlagImageProof != 0 {
		copy(h.ImageProof[:], src[108:140])
		if h.ImageProof == ([32]byte{}) {
			return JournalHeader{}, journalCorrupt("empty image proof")
		}
		reserved = 140
	}
	if !allZeroBytes(src[reserved : JournalHeaderSize-8]) {
		return JournalHeader{}, journalCorrupt("header reserved bytes")
	}
	if err := ValidateJournalHeader(h); err != nil {
		return JournalHeader{}, err
	}
	return h, nil
}

// SealRecordTail writes the generation-bound sentinel into the padding after the trailer.
func SealRecordTail(buf []byte, bodyEnd int, generation uint64, checksum uint32) {
	tail := buf[bodyEnd+RecordTrailerSize:]
	if len(tail) == 0 {
		return
	}
	if len(tail) < 8 {
		clear(tail)
		return
	}
	binary.LittleEndian.PutUint64(tail[:8], ^(generation ^ (uint64(checksum)<<32 | uint64(^checksum))))
}

// WriteRecordPrefix writes the 32-byte VRED record header into dst.
func WriteRecordPrefix(dst []byte, kind uint16, sequence, generation uint64, word24, word28 uint32) {
	hdr := dst[:RecordPrefixSize]
	_ = hdr[31]
	binary.LittleEndian.PutUint32(hdr[0:4], RecordMagic)
	binary.LittleEndian.PutUint16(hdr[4:6], kind)
	hdr[6], hdr[7] = 0, 0
	binary.LittleEndian.PutUint64(hdr[8:16], sequence)
	binary.LittleEndian.PutUint64(hdr[16:24], generation)
	binary.LittleEndian.PutUint32(hdr[24:28], word24)
	binary.LittleEndian.PutUint32(hdr[28:32], word28)
}

// WriteRecordTrailer writes the CRC-32C trailer and seals any trailing sector padding.
func WriteRecordTrailer(dst []byte, bodyEnd int, generation uint64, checksum uint32) {
	trl := dst[bodyEnd : bodyEnd+RecordTrailerSize]
	_ = trl[7]
	binary.LittleEndian.PutUint32(trl[0:4], checksum)
	binary.LittleEndian.PutUint32(trl[4:8], ^checksum)
	SealRecordTail(dst, bodyEnd, generation, checksum)
}

// EncodeRecord writes one sector-padded standalone VRED record into dst.
func EncodeRecord(dst []byte, sectorSize uint32, rec Record) (int, error) {
	if rec.Sequence == 0 || rec.Generation == 0 {
		return 0, fmt.Errorf("%w: zero sequence or generation", ErrInvalidWrite)
	}
	if rec.Kind != RecordKindPut && rec.Kind != RecordKindDelete && rec.Kind != RecordKindFieldDelta {
		return 0, fmt.Errorf("%w: record kind", ErrInvalidWrite)
	}
	if rec.Kind == RecordKindFieldDelta {
		if _, _, _, valid := DecodeFieldDeltaValue(rec.Value); !valid {
			return 0, fmt.Errorf("%w: field-delta value", ErrInvalidWrite)
		}
	}
	if len(rec.Key) == 0 {
		return 0, fmt.Errorf("%w: record key or value length", ErrInvalidWrite)
	}
	padded, ok := CheckedRecordPadded(sectorSize, len(rec.Key), len(rec.Value))
	if !ok {
		return 0, fmt.Errorf("%w: record key or value length", ErrInvalidWrite)
	}
	if len(dst) < padded {
		return 0, fmt.Errorf("%w: record buffer has %d bytes, need %d", ErrInvalidWrite, len(dst), padded)
	}
	buf := dst[:padded]
	WriteRecordPrefix(buf, rec.Kind, rec.Sequence, rec.Generation, uint32(len(rec.Key)), uint32(len(rec.Value)))
	cursor := RecordPrefixSize
	cursor += copy(buf[cursor:], rec.Key)
	cursor += copy(buf[cursor:], rec.Value)
	WriteRecordTrailer(buf, cursor, rec.Generation, Checksum(buf[:cursor]))
	return padded, nil
}

// DecodeRecord validates and decodes any VRED record (standalone, batch, delta,
// conditional, or VJW1 compressed batch/delta) at the start of src.
func DecodeRecord(
	src []byte,
	sectorSize uint32,
	expectedSequence uint64,
	scratch []BatchEntry,
	vjwSc *Scratch,
	discard bool,
) (Record, int, error) {
	if expectedSequence == 0 {
		return Record{}, 0, semanticError("record sequence space exhausted")
	}
	if len(src) < RecordPrefixSize+RecordTrailerSize {
		return Record{}, 0, tailError("short record")
	}
	if binary.LittleEndian.Uint32(src[0:4]) != RecordMagic {
		if RecordHasAuthenticatedCurrentLayout(src) {
			return Record{}, 0, semanticError("checksum-valid non-current record domain")
		}
		return Record{}, 0, errTailMagic
	}
	kind := binary.LittleEndian.Uint16(src[4:6])
	switch kind {
	case RecordKindBatch, RecordKindDeltaBatch:
		return DecodeBatchFrame(src, sectorSize, expectedSequence, kind, scratch, discard, false)
	case RecordKindCompressedBatch, RecordKindCompressedDeltaBatch:
		return DecodeCompressedBatchRecord(src, sectorSize, expectedSequence, kind, scratch, vjwSc, discard)
	case RecordKindConditionalBatch:
		return DecodeBatchFrame(src, sectorSize, expectedSequence, RecordKindConditionalBatch, scratch, discard, true)
	}
	sequence := binary.LittleEndian.Uint64(src[8:16])
	if sequence != expectedSequence && sequence != 0 {
		return Record{}, 0, tailError("sequence")
	}
	standalone := kind == RecordKindPut || kind == RecordKindDelete || kind == RecordKindFieldDelta
	if !standalone && RecordHasAuthenticatedCurrentLayout(src) {
		return Record{}, 0, semanticError("checksum-valid unknown record kind")
	}
	generation := binary.LittleEndian.Uint64(src[16:24])
	keyLen, valueLen := binary.LittleEndian.Uint32(src[24:28]), binary.LittleEndian.Uint32(src[28:32])
	keyStart := uint64(RecordPrefixSize)
	valueStart := keyStart + uint64(keyLen)
	bodyEnd := valueStart + uint64(valueLen)
	if bodyEnd+RecordTrailerSize > uint64(len(src)) {
		return Record{}, 0, tailError("length overruns region")
	}
	if !CRC32CTrailerValidAt(src, bodyEnd) {
		if BatchLayoutAuthenticated(src) {
			return Record{}, 0, semanticError("standalone kind authenticates batch layout")
		}
		return Record{}, 0, tailError("checksum")
	}
	if sequence == 0 || generation == 0 || keyLen == 0 || binary.LittleEndian.Uint16(src[6:8]) != 0 {
		return Record{}, 0, semanticError("checksum-valid standalone record framing")
	}
	if !standalone {
		return Record{}, 0, semanticError("checksum-valid standalone record kind")
	}
	if kind == RecordKindFieldDelta {
		if _, _, _, valid := DecodeFieldDeltaValue(src[valueStart:bodyEnd]); !valid {
			return Record{}, 0, semanticError("checksum-valid field-delta record value")
		}
	}
	padded, ok := CheckedPadRaw(sectorSize, bodyEnd+RecordTrailerSize)
	if !ok {
		return Record{}, 0, semanticError("checksum-valid padded record length")
	}
	return Record{Sequence: sequence, Generation: generation, Kind: kind, Key: src[keyStart:valueStart], Value: src[valueStart:bodyEnd]}, padded, nil
}

// RecordHasAuthenticatedCurrentLayout reports whether src carries a valid CRC-32C
// trailer under either the standalone or batch length interpretation.
func RecordHasAuthenticatedCurrentLayout(src []byte) bool {
	return StandaloneLayoutAuthenticated(src) || BatchLayoutAuthenticated(src)
}

// StandaloneLayoutAuthenticated checks CRC-32C under standalone keyLen+valueLen layout.
func StandaloneLayoutAuthenticated(src []byte) bool {
	if len(src) < RecordPrefixSize+RecordTrailerSize {
		return false
	}
	return CRC32CTrailerValidAt(src, RecordPrefixSize+uint64(binary.LittleEndian.Uint32(src[24:28]))+uint64(binary.LittleEndian.Uint32(src[28:32])))
}

// BatchLayoutAuthenticated checks CRC-32C under batch bodyLen layout.
func BatchLayoutAuthenticated(src []byte) bool {
	if len(src) < RecordPrefixSize+RecordTrailerSize {
		return false
	}
	return CRC32CTrailerValidAt(src, RecordPrefixSize+uint64(binary.LittleEndian.Uint32(src[28:32])))
}

// ValidateRecord validates rec's semantic invariants.
func ValidateRecord(rec Record) error {
	switch rec.Kind {
	case RecordKindPut, RecordKindDelete:
		return nil
	case RecordKindFieldDelta:
		if _, _, _, ok := DecodeFieldDeltaValue(rec.Value); !ok {
			return semanticError("invalid field-delta value")
		}
		return nil
	case RecordKindBatch, RecordKindConditionalBatch, RecordKindDeltaBatch:
		if rec.Kind == RecordKindDeltaBatch && rec.Generation < uint64(len(rec.Entries)) {
			return semanticError("invalid delta-batch generation range")
		}
		if _, ok := checkedBatchEntriesAndBodyLen(rec.Kind, rec.Entries); !ok {
			return semanticError("invalid batch entries or order")
		}
		return nil
	default:
		return semanticError("unsupported record kind")
	}
}

// RecordFamilyForKind maps a top-level record kind to its window family.
func RecordFamilyForKind(kind uint16) (RecordFamily, bool) {
	switch kind {
	case RecordKindPut, RecordKindDelete, RecordKindFieldDelta, RecordKindBatch, RecordKindConditionalBatch:
		return RecordFamilyAtomic, true
	case RecordKindDeltaBatch:
		return RecordFamilyDelta, true
	default:
		return RecordFamilyEmpty, false
	}
}

// RecordBuildsAfterBase reports whether rec advances past baseGeneration.
func RecordBuildsAfterBase(rec Record, count, baseGeneration uint64) bool {
	if rec.Kind != RecordKindDeltaBatch {
		return rec.Generation > baseGeneration
	}
	return count != 0 && rec.Generation >= count && rec.Generation-count >= baseGeneration
}

// NextRecordFamily validates mixing rules for record kinds within one live window.
func NextRecordFamily(current RecordFamily, kind uint16) (RecordFamily, bool) {
	next, ok := RecordFamilyForKind(kind)
	if !ok || (current != RecordFamilyEmpty && current != next) {
		return RecordFamilyEmpty, false
	}
	return next, true
}

// ValidateRecordInWindow checks generation progression and family consistency for rec.
func ValidateRecordInWindow(
	rec Record,
	count, baseGeneration uint64,
	current RecordFamily,
	deltaEndGeneration, atomicLastGeneration uint64,
	atomicLastKind uint16,
) (RecordFamily, uint64, uint64, uint16, error) {
	if !RecordBuildsAfterBase(rec, count, baseGeneration) {
		return RecordFamilyEmpty, 0, 0, 0, semanticError("record generation does not build beyond journal base")
	}
	next, ok := NextRecordFamily(current, rec.Kind)
	if !ok {
		return RecordFamilyEmpty, 0, 0, 0, semanticError("mixed recovery-record families in one live window")
	}
	if next == RecordFamilyAtomic {
		valid := false
		if current == RecordFamilyEmpty {
			valid = baseGeneration != ^uint64(0) && rec.Generation == baseGeneration+1
		} else if rec.Generation == atomicLastGeneration {
			valid = atomicLastKind == RecordKindConditionalBatch
		} else {
			valid = atomicLastGeneration != ^uint64(0) && rec.Generation == atomicLastGeneration+1
		}
		if !valid {
			return RecordFamilyEmpty, 0, 0, 0, semanticError("atomic records do not form a valid generation chain")
		}
		return next, deltaEndGeneration, rec.Generation, rec.Kind, nil
	}
	chainEnd := baseGeneration
	if current == RecordFamilyDelta {
		chainEnd = deltaEndGeneration
	}
	if chainEnd == ^uint64(0) || rec.Generation-count+1 != chainEnd+1 {
		return RecordFamilyEmpty, 0, 0, 0, semanticError("delta batches do not form one contiguous generation chain")
	}
	return next, rec.Generation, atomicLastGeneration, atomicLastKind, nil
}
