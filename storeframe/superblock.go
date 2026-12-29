package storeframe

import (
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	// SuperblockCopies is the number of alternating fixed inline root slots.
	SuperblockCopies = 2

	// InlineSuperblockSize is the fixed checksummed byte width of one SJINL000 record.
	InlineSuperblockSize = 4096
	// InlineSuperblockMagic identifies an inline superblock envelope.
	InlineSuperblockMagic   = "SJINL000"
	InlineSuperblockVersion = DevelopmentFormatVersion

	InlineSuperblockStateOffset  = 96
	InlineSuperblockStateSize    = 512
	InlineSuperblockStateEnd     = InlineSuperblockStateOffset + InlineSuperblockStateSize
	InlineSuperblockChecksumFrom = InlineSuperblockSize - 8

	InlineFreeDeltaOffset          = InlineSuperblockStateEnd
	InlineFreeDeltaVersion         = DevelopmentFormatVersion
	InlineFreeDeltaCountOffset     = InlineFreeDeltaOffset + 4
	InlineFreeDeltaPrevOffset      = InlineFreeDeltaOffset + 8
	InlineFreeDeltaIndexHeadOffset = InlineFreeDeltaPrevOffset + PageRefSize
	InlineFreeDeltaRecordsOffset   = InlineFreeDeltaIndexHeadOffset + PageRefSize
	InlineFreeDeltaRecordSize      = 32
	// InlineFreeDeltaCapacity is the maximum cumulative free-set delta entries
	// carried inside one 4 KiB inline superblock.
	InlineFreeDeltaCapacity = (InlineSuperblockChecksumFrom - InlineFreeDeltaRecordsOffset) / InlineFreeDeltaRecordSize
)

// ErrSuperblockCorrupt reports an invalid SJINL000 envelope, reserved byte,
// complement mismatch, or CRC-32C failure.
var ErrSuperblockCorrupt = errors.New("storeframe: corrupt inline superblock")

// SuperblockHeader holds the outer framing identity fields of an SJINL000 record.
type SuperblockHeader struct {
	StoreID    [16]byte
	Generation uint64
	FileEnd    uint64
	PageSize   uint32
}

// InlineFreeDeltaRecord is one 32-byte cumulative free-set delta entry.
type InlineFreeDeltaRecord struct {
	Op                uint8
	Offset            uint64
	Length            uint64
	RetiredGeneration uint64
}

// SuperblockSlotOffset returns the alternating physical root slot offset for
// generation under pageSize.
func SuperblockSlotOffset(generation uint64, pageSize uint32) (int64, error) {
	if generation == 0 || !ValidPhysicalPageSize(pageSize) {
		return 0, fmt.Errorf("%w: generation=%d page-size=%d", ErrInvalidWrite, generation, pageSize)
	}
	return int64((generation-1)&(SuperblockCopies-1)) * int64(pageSize), nil
}

// EncodeInlineEnvelope writes header, statePayload (512 bytes), and
// freeDeltaTail (up to InlineSuperblockChecksumFrom-InlineSuperblockStateEnd
// bytes) into dst[:InlineSuperblockSize] and seals it with CRC-32C and its
// bitwise complement. Performs zero allocations.
func EncodeInlineEnvelope(
	dst []byte,
	header SuperblockHeader,
	statePayload []byte,
	freeDeltaTail []byte,
) ([]byte, error) {
	if len(dst) < InlineSuperblockSize {
		return nil, fmt.Errorf("%w: inline superblock buffer has %d bytes", ErrInvalidWrite, len(dst))
	}
	if header.StoreID == ([16]byte{}) || header.Generation == 0 || !ValidPhysicalPageSize(header.PageSize) {
		return nil, fmt.Errorf("%w: invalid inline superblock header", ErrInvalidWrite)
	}
	maxTail := InlineSuperblockChecksumFrom - InlineSuperblockStateEnd
	if len(statePayload) != InlineSuperblockStateSize || len(freeDeltaTail) > maxTail {
		return nil, fmt.Errorf("%w: inline superblock section bounds", ErrInvalidWrite)
	}
	out := dst[:InlineSuperblockSize]
	clear(out)
	copy(out[0:8], InlineSuperblockMagic)
	binary.LittleEndian.PutUint32(out[8:12], InlineSuperblockVersion)
	binary.LittleEndian.PutUint32(out[12:16], InlineSuperblockSize)
	binary.LittleEndian.PutUint32(out[20:24], header.PageSize)
	binary.LittleEndian.PutUint64(out[24:32], header.Generation)
	binary.LittleEndian.PutUint64(out[32:40], ^header.Generation)
	binary.LittleEndian.PutUint64(out[40:48], header.FileEnd)
	copy(out[72:88], header.StoreID[:])
	copy(out[InlineSuperblockStateOffset:InlineSuperblockStateEnd], statePayload)
	copy(out[InlineSuperblockStateEnd:InlineSuperblockStateEnd+len(freeDeltaTail)], freeDeltaTail)
	checksum := PageChecksum(out[:InlineSuperblockChecksumFrom])
	binary.LittleEndian.PutUint32(out[InlineSuperblockChecksumFrom:InlineSuperblockChecksumFrom+4], checksum)
	binary.LittleEndian.PutUint32(out[InlineSuperblockChecksumFrom+4:InlineSuperblockSize], ^checksum)
	return out, nil
}

// DecodeInlineEnvelope verifies the SJINL000 magic, version, size, CRC-32C +
// complement, reserved-zero ranges, and generation complement. The returned
// statePayload and freeDeltaTail slices borrow src directly.
func DecodeInlineEnvelope(src []byte) (header SuperblockHeader, statePayload, freeDeltaTail []byte, err error) {
	if len(src) < InlineSuperblockSize {
		return SuperblockHeader{}, nil, nil, fmt.Errorf("%w: short inline record", ErrSuperblockCorrupt)
	}
	rec := src[:InlineSuperblockSize]
	if string(rec[0:8]) != InlineSuperblockMagic {
		return SuperblockHeader{}, nil, nil, fmt.Errorf("%w: inline magic", ErrSuperblockCorrupt)
	}
	if binary.LittleEndian.Uint32(rec[8:12]) != InlineSuperblockVersion ||
		binary.LittleEndian.Uint32(rec[12:16]) != InlineSuperblockSize {
		return SuperblockHeader{}, nil, nil, fmt.Errorf("%w: inline version or size", ErrSuperblockCorrupt)
	}
	checksum := binary.LittleEndian.Uint32(rec[InlineSuperblockChecksumFrom : InlineSuperblockChecksumFrom+4])
	if binary.LittleEndian.Uint32(rec[InlineSuperblockChecksumFrom+4:InlineSuperblockSize]) != ^checksum ||
		PageChecksum(rec[:InlineSuperblockChecksumFrom]) != checksum {
		return SuperblockHeader{}, nil, nil, fmt.Errorf("%w: inline checksum", ErrSuperblockCorrupt)
	}
	if !AllZero(rec[16:20]) || !AllZero(rec[48:72]) || !AllZero(rec[88:InlineSuperblockStateOffset]) {
		return SuperblockHeader{}, nil, nil, fmt.Errorf("%w: inline reserved bytes", ErrSuperblockCorrupt)
	}
	header = SuperblockHeader{
		Generation: binary.LittleEndian.Uint64(rec[24:32]),
		FileEnd:    binary.LittleEndian.Uint64(rec[40:48]),
		PageSize:   binary.LittleEndian.Uint32(rec[20:24]),
	}
	copy(header.StoreID[:], rec[72:88])
	if binary.LittleEndian.Uint64(rec[32:40]) != ^header.Generation {
		return SuperblockHeader{}, nil, nil, fmt.Errorf("%w: inline complement", ErrSuperblockCorrupt)
	}
	return header,
		rec[InlineSuperblockStateOffset:InlineSuperblockStateEnd:InlineSuperblockStateEnd],
		rec[InlineSuperblockStateEnd:InlineSuperblockChecksumFrom:InlineSuperblockChecksumFrom],
		nil
}

// EncodeInlineFreeDeltaRecord encodes one 32-byte cumulative free-set delta record into dst.
func EncodeInlineFreeDeltaRecord(dst []byte, rec InlineFreeDeltaRecord) {
	clear(dst[:InlineFreeDeltaRecordSize])
	dst[0] = rec.Op
	binary.LittleEndian.PutUint64(dst[8:16], rec.Offset)
	binary.LittleEndian.PutUint64(dst[16:24], rec.Length)
	binary.LittleEndian.PutUint64(dst[24:32], rec.RetiredGeneration)
}

// DecodeInlineFreeDeltaRecord decodes one 32-byte cumulative free-set delta record
// and verifies its reserved zero bytes (1..7).
func DecodeInlineFreeDeltaRecord(src []byte) (InlineFreeDeltaRecord, error) {
	if len(src) < InlineFreeDeltaRecordSize {
		return InlineFreeDeltaRecord{}, fmt.Errorf("%w: short free delta record", ErrSuperblockCorrupt)
	}
	if !AllZero(src[1:8]) {
		return InlineFreeDeltaRecord{}, fmt.Errorf("%w: free delta reserved bytes", ErrSuperblockCorrupt)
	}
	return InlineFreeDeltaRecord{
		Op:                src[0],
		Offset:            binary.LittleEndian.Uint64(src[8:16]),
		Length:            binary.LittleEndian.Uint64(src[16:24]),
		RetiredGeneration: binary.LittleEndian.Uint64(src[24:32]),
	}, nil
}
