// Package columnarleaf provides pure-Go, zero-CGO, zero-unsafe codecs and
// zero-copy immutable views for "VCSB" typed columnar primary leaves (legacy v1
// and wide WSK1/VTT1 skip-indexed leaves with optional PageOverflow references)
// and restart-anchor front-coded key blocks.
package columnarleaf

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/thesyncim/vibecodec/compactprimary"
	"github.com/thesyncim/vibecodec/tablet"
)

// Re-exported durable page framing types and constants shared with
// github.com/thesyncim/vibecodec/tablet.
type (
	PageHeader = tablet.PageHeader
	PageRef    = tablet.PageRef
	PageKind   = tablet.PageKind
	BucketID   = tablet.BucketID
)

const (
	PageHeaderSize                  = tablet.PageHeaderSize
	PageTrailerSize                 = tablet.PageTrailerSize
	PageRefSize                     = tablet.PageRefSize
	PhysicalPageQuantum             = tablet.PhysicalPageQuantum
	MaxPhysicalPageSize             = tablet.MaxPhysicalPageSize
	CommonPrimaryLeafNarrowBytes    = tablet.CommonPrimaryLeafNarrowBytes
	CommonPrimaryLeafMaxExtentBytes = tablet.CommonPrimaryLeafMaxExtentBytes
	CommonPrimaryLeafMaxKeyBytes    = tablet.CommonPrimaryLeafMaxKeyBytes
	PrimaryFirstDynamicLogicalID    = tablet.PrimaryFirstDynamicLogicalID
	PagePrimaryLeaf                 = tablet.PagePrimaryLeaf
	PageOverflow                    = tablet.PageOverflow

	physicalPageQuantum     = PhysicalPageQuantum
	maxSuperblockFileOffset = uint64(^uint64(0) >> 1)
	superblockCopies        = 2
	journalSlotSize         = 4096
	journalSlotCopies       = 2
)

var (
	// ErrInvalidWrite reports invalid encoder inputs, bounds, or geometry.
	ErrInvalidWrite = tablet.ErrInvalidWrite
	// ErrCommonPrimaryLeafCorrupt reports that a leaf image failed checksum or
	// structural admission and must not be read.
	ErrCommonPrimaryLeafCorrupt = errors.New("vibecodec/columnarleaf: corrupt common primary leaf")
	// ErrCommonPrimaryLeafFull reports that the encoded leaf exceeds the
	// 64 KiB physical extent limit.
	ErrCommonPrimaryLeafFull = errors.New("vibecodec/columnarleaf: common primary leaf class is full")
)

// CommonPrimaryLeafBounds are the selecting state-root bounds needed to admit
// physical PageRefs for primary leaves and overflow extents.
type CommonPrimaryLeafBounds struct {
	FileEnd           uint64
	NextLogicalID     uint64
	AllocationQuantum uint32
}

// CommonPrimaryLeafHeader is a leaf's stable identity: store ID, sealing
// generation, 30-bit BucketID, and physical page extent size.
type CommonPrimaryLeafHeader struct {
	StoreID    [16]byte
	Generation uint64
	Bucket     BucketID
	PageSize   uint32
}

// CommonPrimaryLeafLogicalID derives the fixed logical ID for a 30-bit leaf
// BucketID.
func CommonPrimaryLeafLogicalID(bucket BucketID) (uint64, bool) {
	return tablet.CommonPrimaryLeafLogicalID(bucket)
}

// InitPage clears dst[:header.PageSize], writes header, and returns the
// capacity-clipped payload window ready to be filled and sealed with SealPage.
func InitPage(dst []byte, header PageHeader) ([]byte, error) {
	return tablet.InitPage(dst, header)
}

// SealPage validates header, reserved bytes, and zero padding, then writes the
// Castagnoli CRC-32C trailer.
func SealPage(page []byte) (uint32, error) {
	return tablet.SealPage(page)
}

// OpenPage verifies header, checksum trailer, and reserved bytes, returning a
// capacity-clipped borrowed payload slice.
func OpenPage(src []byte) (PageHeader, []byte, error) {
	return tablet.OpenPage(src)
}

// IsColumnarPrimaryLeafPage reports whether page carries a valid SJPAGE00
// header whose payload begins with the "VCSB" columnar primary leaf magic.
func IsColumnarPrimaryLeafPage(page []byte) bool {
	header, ok := tablet.DecodePageHeader(page)
	if !ok {
		return false
	}
	payloadEnd := PageHeaderSize + int(header.PayloadLength)
	if payloadEnd > len(page) || header.PayloadLength < 4 {
		return false
	}
	return string(page[PageHeaderSize:PageHeaderSize+4]) == columnarPrimaryMagic
}

func pageHeaderMatches(h PageHeader, storeID [16]byte, ref PageRef) bool {
	return h.StoreID == storeID &&
		h.Generation == ref.Generation &&
		h.LogicalID == ref.LogicalID &&
		h.PageSize == ref.Length &&
		h.Kind == ref.Kind
}

func encodePageRef(dst []byte, ref PageRef) {
	tablet.EncodePageRef(dst, ref)
}

func decodePageRef(src []byte) PageRef {
	return tablet.DecodePageRef(src)
}

func pageRefReservedZero(src []byte) bool {
	return len(src) >= PageRefSize && src[29] == 0 && src[30] == 0 && src[31] == 0
}

func validPhysicalPageSize(pageSize uint32) bool {
	return pageSize >= PhysicalPageQuantum &&
		pageSize <= MaxPhysicalPageSize &&
		pageSize&(pageSize-1) == 0
}

func validPageExtentSize(kind PageKind, size uint32) bool {
	if validPhysicalPageSize(size) {
		return true
	}
	switch kind {
	case PageOverflow, PagePrimaryLeaf:
		return size >= PhysicalPageQuantum && size%PhysicalPageQuantum == 0
	default:
		return false
	}
}

func mutableStoreDataStart(pageSize uint32) (uint64, error) {
	if !validPhysicalPageSize(pageSize) {
		return 0, fmt.Errorf("%w: mutable store page size=%d", ErrInvalidWrite, pageSize)
	}
	quantum := uint64(pageSize)
	journalEnd := uint64(superblockCopies)*quantum + uint64(journalSlotCopies*journalSlotSize)
	return (journalEnd + quantum - 1) &^ (quantum - 1), nil
}

func commonPrimaryLeafValidateBounds(bounds CommonPrimaryLeafBounds) bool {
	if !validPhysicalPageSize(bounds.AllocationQuantum) ||
		bounds.NextLogicalID < PrimaryFirstDynamicLogicalID {
		return false
	}
	dataStart, err := mutableStoreDataStart(bounds.AllocationQuantum)
	return err == nil && bounds.FileEnd >= dataStart &&
		bounds.FileEnd <= maxSuperblockFileOffset &&
		bounds.FileEnd%uint64(bounds.AllocationQuantum) == 0
}

func commonPrimaryLeafValidateExpectedRef(
	ref PageRef,
	bucket BucketID,
	selectingGeneration uint64,
	bounds CommonPrimaryLeafBounds,
) bool {
	logicalID, ok := CommonPrimaryLeafLogicalID(bucket)
	if !ok || selectingGeneration == 0 ||
		selectingGeneration >= uint64(1)<<48 ||
		!commonPrimaryLeafValidateBounds(bounds) {
		return false
	}
	return ref.Offset != 0 &&
		ref.LogicalID == logicalID &&
		ref.Offset%uint64(bounds.AllocationQuantum) == 0 &&
		ref.Offset <= maxSuperblockFileOffset &&
		ref.FitsIn(bounds.FileEnd) &&
		ref.Generation != 0 && ref.Generation < uint64(1)<<48 &&
		ref.Generation <= selectingGeneration &&
		ref.Kind == PagePrimaryLeaf &&
		ref.Length >= CommonPrimaryLeafNarrowBytes &&
		ref.Length <= CommonPrimaryLeafMaxExtentBytes &&
		validPageExtentSize(PagePrimaryLeaf, ref.Length)
}

func compactPrimaryStripeExtentClass(need int) int {
	switch {
	case need <= 4<<10:
		return 4 << 10
	case need <= 8<<10:
		return 8 << 10
	case need <= 12<<10:
		return 12 << 10
	case need <= 16<<10:
		return 16 << 10
	case need <= 24<<10:
		return 24 << 10
	case need <= 32<<10:
		return 32 << 10
	case need <= 48<<10:
		return 48 << 10
	case need <= CommonPrimaryLeafMaxExtentBytes:
		return CommonPrimaryLeafMaxExtentBytes
	default:
		return (need + int(physicalPageQuantum) - 1) &^ (int(physicalPageQuantum) - 1)
	}
}

func readFrontBlockHeadChecked(data []byte, block, minCursor, maxLen int) (head []byte, cursor int, ok bool) {
	return compactprimary.ReadFrontBlockHeadChecked(data, block, minCursor, maxLen)
}

func seekFrontBlock(data []byte, loBlock, hiBlock, minCursor, maxLen int, key []byte) (outBlock int, exact bool, ok bool) {
	for loBlock < hiBlock {
		midBlock := int(uint(loBlock+hiBlock) >> 1)
		head, _, ok := readFrontBlockHeadChecked(data, midBlock, minCursor, maxLen)
		if !ok {
			return 0, false, false
		}
		cmp := bytes.Compare(head, key)
		if cmp == 0 {
			return midBlock, true, true
		}
		if cmp < 0 {
			loBlock = midBlock + 1
		} else {
			hiBlock = midBlock
		}
	}
	return loBlock, false, true
}
