// Package tablet provides pure-Go, zero-CGO, zero-unsafe codecs and
// persistent routing structures for the vibedb primary tablet graph:
//
//   - Common SJPAGE00 page framing, Castagnoli CRC-32C trailer sealing,
//     PageRef encoding, SipHash-1-3 KeyHashBytes, and 30-bit hierarchical
//     BucketID / logical-ID namespace arithmetic.
//   - TabletAnchorMap (AMLAB000): front-coded immutable fence maps with
//     257-slot first-byte accelerators and single-pass ApplyBatch edits.
//   - SegmentedTabletRouter (STRROOT0 + PagePrimaryAnchor): 4 KiB tablet root,
//     8 KiB dense LocalID locator, and up to 16 independently replaceable
//     8 KiB anchor pages with exact-fit fence geometry planning and COW edits.
//   - GlobalTabletCatalog: 2- or 3-level exact lexical catalog nodes,
//     independently cached 8 KiB tablet-root wrappers, 14-bit packed locators,
//     context-free admission validators, splits, root promotion, and batched
//     anchor/root handle rewrites.
//   - ResidentPrimaryRouter: persistent copy-on-write B-tree router (fanout 64,
//     leaf block 128) with vli1 learned-index acceleration, path-copied radix
//     bucket directory, seqlock-protected coherent leaf cells, and O(1)
//     ResidentPrimaryRankView.
package tablet

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"sync/atomic"

	"github.com/thesyncim/vibekit/crc32c"
)

const (
	// PageHeaderSize is the fixed, architecture-independent prefix shared by
	// every attached-Store page.
	PageHeaderSize = 64
	// PageTrailerSize stores CRC-32C and its bitwise complement at the end of
	// each physical page.
	PageTrailerSize = 8
	// PageRefSize is the fixed encoded width of one durable PageRef.
	PageRefSize = 32

	// DevelopmentFormatVersion is zero for every unreleased on-disk schema.
	DevelopmentFormatVersion = uint32(0)

	// PhysicalPageQuantum is the minimum allocation quantum for exact-quantum
	// primary leaf and overflow extents.
	PhysicalPageQuantum = uint32(4096)
	// MaxPhysicalPageSize bounds every contiguous extent admitted from durable
	// metadata.
	MaxPhysicalPageSize = uint32(64 << 20)

	// CommonPrimaryLeafNarrowBytes is the 4 KiB narrow leaf extent size.
	CommonPrimaryLeafNarrowBytes = 4 << 10
	// CommonPrimaryLeafWideBytes is the 8 KiB wide leaf extent size.
	CommonPrimaryLeafWideBytes = 8 << 10
	// CommonPrimaryLeafMaxExtentBytes is the largest physical extent a common
	// primary leaf may occupy.
	CommonPrimaryLeafMaxExtentBytes = 64 << 10
	// CommonPrimaryLeafMaxKeyBytes is the maximum primary-key length in bytes.
	CommonPrimaryLeafMaxKeyBytes = 256

	// TabletLocalIdentityTabletBits and TabletLocalIdentityLocalBits define the
	// 18/12 split of the 30-bit durable BucketID namespace.
	TabletLocalIdentityTabletBits  = 18
	TabletLocalIdentityLocalBits   = 12
	TabletLocalIdentityLocalCount  = 1 << TabletLocalIdentityLocalBits
	TabletLocalIdentityTabletCount = 1 << TabletLocalIdentityTabletBits
	TabletLocalIdentityBucketCount = 1 << (TabletLocalIdentityTabletBits + TabletLocalIdentityLocalBits)

	// PrimaryBucketIDLimit is the first value outside the durable 30-bit
	// primary-leaf identity namespace.
	PrimaryBucketIDLimit = uint32(1 << 30)

	// Primary logical-ID namespace bands. Fixed identities make a BucketID,
	// TabletID, anchor coordinate, or catalog node reconstructible without
	// duplicating uint64 logical IDs in every routing row.
	PrimaryLeafLogicalIDBase           = uint64(1)
	PrimaryLeafLogicalIDLimit          = PrimaryLeafLogicalIDBase + uint64(PrimaryBucketIDLimit)
	PrimaryAnchorLogicalIDBase         = PrimaryLeafLogicalIDLimit
	PrimaryAnchorLogicalIDLimit        = PrimaryAnchorLogicalIDBase + 1<<18*16
	PrimaryTabletRootLogicalIDBase     = PrimaryAnchorLogicalIDLimit
	PrimaryTabletRootLogicalIDLimit    = PrimaryTabletRootLogicalIDBase + 1<<18
	PrimaryLocatorLogicalIDBase        = PrimaryTabletRootLogicalIDLimit
	PrimaryLocatorLogicalIDLimit       = PrimaryLocatorLogicalIDBase + 1<<18
	PrimaryCatalogLeafLogicalIDBase    = PrimaryLocatorLogicalIDLimit
	PrimaryCatalogLeafLogicalIDLimit   = PrimaryCatalogLeafLogicalIDBase + 1<<13
	PrimaryCatalogBranchLogicalIDBase  = PrimaryCatalogLeafLogicalIDLimit
	PrimaryCatalogBranchLogicalIDLimit = PrimaryCatalogBranchLogicalIDBase + 1<<9
	PrimaryCatalogRootLogicalID        = PrimaryCatalogBranchLogicalIDLimit
	PrimaryTabletRouteLogicalIDBase    = PrimaryCatalogRootLogicalID + 1
	PrimaryTabletRouteLogicalIDLimit   = PrimaryTabletRouteLogicalIDBase + 1<<20
	PrimaryFirstDynamicLogicalID       = PrimaryTabletRouteLogicalIDLimit

	pageMagic   = "SJPAGE00"
	pageVersion = uint16(DevelopmentFormatVersion)
	maxIntValue = int(^uint(0) >> 1)
)

var (
	// ErrInvalidWrite reports invalid encoder inputs, bounds, or geometry.
	ErrInvalidWrite = errors.New("vibecodec/tablet: invalid write")
	// ErrPageCorrupt reports a malformed, truncated, or checksum-invalid
	// SJPAGE00 common page.
	ErrPageCorrupt = errors.New("vibecodec/tablet: corrupt page")
)

// PageKind identifies the pointer-free payload schema inside a common page.
// Values are durable format identifiers matching vibedb's internal/storeio.
type PageKind uint8

const (
	PageOverflow PageKind = iota + 1
	PageIndexPosting
	PageFreeImage
	PageFreeDelta
	PageFreeIndex
	PageCatalogSegment
	PagePrimaryCatalog
	PagePrimaryLocator
	PageTabletRoute
	PagePrimaryAnchor
	PagePrimaryLeaf
	PagePrimaryExactRoot
	PagePrimaryExactLeaf
	PagePrimaryExactCatalog
	PagePrimaryExactPack
	PagePrimaryExactInventory
	PageMigrationExactRun
	PageMigrationStagingChain
	PageMigrationPadding
	PageMigrationRetirementList
)

// PageHeader is the decoded 64-byte SJPAGE00 envelope header.
type PageHeader struct {
	StoreID       [16]byte
	Generation    uint64
	LogicalID     uint64
	PageSize      uint32
	PayloadLength uint32
	Kind          PageKind
}

func (h PageHeader) matches(storeID [16]byte, ref PageRef) bool {
	return h.StoreID == storeID &&
		h.Generation == ref.Generation &&
		h.LogicalID == ref.LogicalID &&
		h.PageSize == ref.Length &&
		h.Kind == ref.Kind
}

func (h *PageHeader) validate() error {
	if h.StoreID == ([16]byte{}) || h.Generation == 0 || h.LogicalID == 0 {
		return fmt.Errorf("%w: zero page identity", ErrInvalidWrite)
	}
	if !validPageKind(h.Kind) {
		return fmt.Errorf("%w: page kind", ErrInvalidWrite)
	}
	if !validPageExtentSize(h.Kind, h.PageSize) ||
		uint64(h.PayloadLength) > uint64(h.PageSize)-PageHeaderSize-PageTrailerSize {
		return fmt.Errorf("%w: page or payload size", ErrInvalidWrite)
	}
	return nil
}

func (h *PageHeader) writeTo(page []byte) {
	copy(page[0:8], pageMagic)
	binary.LittleEndian.PutUint16(page[8:10], pageVersion)
	binary.LittleEndian.PutUint16(page[10:12], PageHeaderSize)
	page[12] = byte(h.Kind)
	clear(page[13:16])
	binary.LittleEndian.PutUint32(page[16:20], h.PageSize)
	binary.LittleEndian.PutUint32(page[20:24], h.PayloadLength)
	binary.LittleEndian.PutUint64(page[24:32], h.Generation)
	binary.LittleEndian.PutUint64(page[32:40], h.LogicalID)
	copy(page[40:56], h.StoreID[:])
	clear(page[56:PageHeaderSize])
}

// PageRef is a durable pointer to one immutable logical-page version.
type PageRef struct {
	Offset     uint64
	LogicalID  uint64
	Generation uint64
	Length     uint32
	Kind       PageKind
}

// FitsIn reports whether ref's physical range fits within [0, fileEnd] without
// overflowing Offset + Length.
func (ref PageRef) FitsIn(fileEnd uint64) bool {
	length := uint64(ref.Length)
	return length <= fileEnd && ref.Offset <= fileEnd-length
}

func (ref PageRef) fitsIn(fileEnd uint64) bool { return ref.FitsIn(fileEnd) }

// BucketID is the stable 30-bit identity carried by secondary posting tiles.
type BucketID uint32

// BucketZone is the compact 4-byte leaf summary carried by a primary router
// handle.
type BucketZone [4]byte

// FrameHint is mutable cache-local acceleration stored beside a router cell's
// immutable routing payload.
type FrameHint struct {
	Packed atomic.Uint64
}

// PageFetcher acquires one authenticated physical page image and returns its
// borrowed bytes together with a release callback.
type PageFetcher func(ref PageRef) (page []byte, release func(), err error)

// MakeTabletLocalIdentityBucket combines an 18-bit tablet and 12-bit local
// identity into a 30-bit BucketID.
func MakeTabletLocalIdentityBucket(tabletID, localID uint32) (uint32, bool) {
	if tabletID >= TabletLocalIdentityTabletCount ||
		localID >= TabletLocalIdentityLocalCount {
		return 0, false
	}
	return tabletID<<TabletLocalIdentityLocalBits | localID, true
}

// SplitTabletLocalIdentityBucket inverts MakeTabletLocalIdentityBucket.
func SplitTabletLocalIdentityBucket(bucketID uint32) (tabletID uint32, localID uint16, ok bool) {
	if bucketID >= TabletLocalIdentityBucketCount {
		return 0, 0, false
	}
	return bucketID >> TabletLocalIdentityLocalBits,
		uint16(bucketID & (TabletLocalIdentityLocalCount - 1)), true
}

// CommonPrimaryLeafLogicalID derives the fixed logical ID for a 30-bit leaf
// BucketID.
func CommonPrimaryLeafLogicalID(bucket BucketID) (uint64, bool) {
	if uint32(bucket) >= PrimaryBucketIDLimit {
		return 0, false
	}
	return PrimaryLeafLogicalIDBase + uint64(bucket), true
}

// PageChecksum returns the Castagnoli CRC-32C checksum for data.
func PageChecksum(data []byte) uint32 {
	return crc32c.Checksum(data)
}

// KeyHashBytes returns the deterministic 64-bit keyed SipHash-1-3 hash of key
// derived from storeID. It performs zero allocations and is bit-identical to
// vibekit/keyhash.KeyHashBytes.
func KeyHashBytes(storeID [16]byte, key []byte) uint64 {
	k0 := binary.LittleEndian.Uint64(storeID[0:8])
	k1 := binary.LittleEndian.Uint64(storeID[8:16])
	v0 := k0 ^ 0x736f6d6570736575
	v1 := k1 ^ 0x646f72616e646f6d
	v2 := k0 ^ 0x6c7967656e657261
	v3 := k1 ^ 0x7465646279746573

	n := len(key)
	i := 0
	for ; i+8 <= n; i += 8 {
		m := binary.LittleEndian.Uint64(key[i:])
		v3 ^= m
		v0, v1, v2, v3 = sipRound(v0, v1, v2, v3)
		v0 ^= m
	}
	b := uint64(n) << 56
	tail := key[i:]
	switch len(tail) {
	case 7:
		b |= uint64(tail[6]) << 48
		fallthrough
	case 6:
		b |= uint64(tail[5]) << 40
		fallthrough
	case 5:
		b |= uint64(tail[4]) << 32
		fallthrough
	case 4:
		b |= uint64(binary.LittleEndian.Uint32(tail))
	case 3:
		b |= uint64(tail[2]) << 16
		fallthrough
	case 2:
		b |= uint64(binary.LittleEndian.Uint16(tail))
	case 1:
		b |= uint64(tail[0])
	}
	v3 ^= b
	v0, v1, v2, v3 = sipRound(v0, v1, v2, v3)
	v0 ^= b
	v2 ^= 0xff
	v0, v1, v2, v3 = sipRound(v0, v1, v2, v3)
	v0, v1, v2, v3 = sipRound(v0, v1, v2, v3)
	v0, v1, v2, v3 = sipRound(v0, v1, v2, v3)
	return v0 ^ v1 ^ v2 ^ v3
}

func sipRound(v0, v1, v2, v3 uint64) (uint64, uint64, uint64, uint64) {
	v0 += v1
	v1 = bits.RotateLeft64(v1, 13)
	v1 ^= v0
	v0 = bits.RotateLeft64(v0, 32)
	v2 += v3
	v3 = bits.RotateLeft64(v3, 16)
	v3 ^= v2
	v0 += v3
	v3 = bits.RotateLeft64(v3, 21)
	v3 ^= v0
	v2 += v1
	v1 = bits.RotateLeft64(v1, 17)
	v1 ^= v2
	v2 = bits.RotateLeft64(v2, 32)
	return v0, v1, v2, v3
}

// InitPage clears dst[:header.PageSize], writes header, and returns the
// capacity-clipped payload window ready to be filled and sealed with SealPage.
func InitPage(dst []byte, header PageHeader) ([]byte, error) {
	if err := header.validate(); err != nil {
		return nil, err
	}
	if uint64(len(dst)) < uint64(header.PageSize) {
		return nil, fmt.Errorf("%w: page buffer has %d bytes, need %d", ErrInvalidWrite, len(dst), header.PageSize)
	}
	page := dst[:int(header.PageSize)]
	end := PageHeaderSize + int(header.PayloadLength)
	clear(page)
	header.writeTo(page)
	return page[PageHeaderSize:end:end], nil
}

// SealPage validates header, reserved bytes, and zero padding, then writes the
// Castagnoli CRC-32C trailer.
func SealPage(page []byte) (uint32, error) {
	return sealPage(page, true)
}

func sealInitializedPage(page []byte) (uint32, error) {
	return sealPage(page, false)
}

func sealPage(page []byte, validatePadding bool) (uint32, error) {
	header, ok := decodePageHeader(page)
	if !ok || uint64(len(page)) < uint64(header.PageSize) {
		return 0, fmt.Errorf("%w: invalid page header", ErrInvalidWrite)
	}
	page = page[:int(header.PageSize)]
	payloadEnd := PageHeaderSize + int(header.PayloadLength)
	trailer := len(page) - PageTrailerSize
	if !pageReservedZero(page) ||
		validatePadding && !allZero(page[payloadEnd:trailer]) {
		return 0, fmt.Errorf("%w: non-zero page reserved bytes or padding", ErrInvalidWrite)
	}
	checksum := PageChecksum(page[:trailer])
	binary.LittleEndian.PutUint32(page[trailer:trailer+4], checksum)
	binary.LittleEndian.PutUint32(page[trailer+4:trailer+8], ^checksum)
	return checksum, nil
}

// OpenPage verifies header, checksum trailer, and reserved bytes, returning a
// capacity-clipped borrowed payload slice. Zero allocations on success.
func OpenPage(src []byte) (PageHeader, []byte, error) {
	header, ok := decodePageHeader(src)
	if !ok || uint64(len(src)) < uint64(header.PageSize) {
		return PageHeader{}, nil, fmt.Errorf("%w: header", ErrPageCorrupt)
	}
	page := src[:int(header.PageSize)]
	payloadEnd := PageHeaderSize + int(header.PayloadLength)
	trailer := len(page) - PageTrailerSize
	if !crc32cTrailerValidAt(page, uint64(trailer)) {
		return PageHeader{}, nil, fmt.Errorf("%w: checksum", ErrPageCorrupt)
	}
	if !pageReservedZero(page) {
		return PageHeader{}, nil, fmt.Errorf("%w: reserved bytes", ErrPageCorrupt)
	}
	return header, page[PageHeaderSize:payloadEnd:payloadEnd], nil
}

// CopyPageWithGeneration copies a validated page image into dst, updates its
// Generation header field, and re-seals its page checksum.
func CopyPageWithGeneration(dst, src []byte, generation uint64) error {
	if _, _, err := OpenPage(src); err != nil {
		return err
	}
	if len(dst) != len(src) || generation == 0 || generation >= uint64(1)<<48 {
		return ErrInvalidWrite
	}
	copy(dst, src)
	binary.LittleEndian.PutUint64(dst[24:32], generation)
	_, err := SealPage(dst)
	return err
}

// DecodePageHeader parses a 64-byte SJPAGE00 header without verifying the
// checksum trailer.
func DecodePageHeader(src []byte) (PageHeader, bool) {
	return decodePageHeader(src)
}

func decodePageHeader(src []byte) (PageHeader, bool) {
	if len(src) < PageHeaderSize || string(src[0:8]) != pageMagic ||
		binary.LittleEndian.Uint16(src[8:10]) != pageVersion ||
		binary.LittleEndian.Uint16(src[10:12]) != PageHeaderSize {
		return PageHeader{}, false
	}
	header := PageHeader{
		Kind:          PageKind(src[12]),
		PageSize:      binary.LittleEndian.Uint32(src[16:20]),
		PayloadLength: binary.LittleEndian.Uint32(src[20:24]),
		Generation:    binary.LittleEndian.Uint64(src[24:32]),
		LogicalID:     binary.LittleEndian.Uint64(src[32:40]),
	}
	copy(header.StoreID[:], src[40:56])
	return header, header.validate() == nil
}

func pageReservedZero(page []byte) bool {
	return page[13]|page[14]|page[15] == 0 &&
		binary.LittleEndian.Uint64(page[56:PageHeaderSize]) == 0
}

func crc32cTrailerValidAt(src []byte, bodyEnd uint64) bool {
	if bodyEnd+8 > uint64(len(src)) {
		return false
	}
	checksum := binary.LittleEndian.Uint32(src[bodyEnd : bodyEnd+4])
	return binary.LittleEndian.Uint32(src[bodyEnd+4:bodyEnd+8]) == ^checksum &&
		PageChecksum(src[:bodyEnd]) == checksum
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
	case PageOverflow, PagePrimaryLeaf, PagePrimaryExactPack, PagePrimaryExactInventory:
		return size >= PhysicalPageQuantum && size%PhysicalPageQuantum == 0
	default:
		return false
	}
}

func validPageKind(kind PageKind) bool {
	return kind >= PageOverflow && kind <= PageMigrationRetirementList
}

// EncodePageRef encodes ref into dst[:PageRefSize].
func EncodePageRef(dst []byte, ref PageRef) {
	encodePageRef(dst, ref)
}

func encodePageRef(dst []byte, ref PageRef) {
	binary.LittleEndian.PutUint64(dst[0:8], ref.Offset)
	binary.LittleEndian.PutUint64(dst[8:16], ref.LogicalID)
	binary.LittleEndian.PutUint64(dst[16:24], ref.Generation)
	binary.LittleEndian.PutUint32(dst[24:28], ref.Length)
	dst[28] = byte(ref.Kind)
	clear(dst[29:32])
}

// DecodePageRef decodes one durable PageRef from src[:PageRefSize].
func DecodePageRef(src []byte) PageRef {
	return decodePageRef(src)
}

func decodePageRef(src []byte) PageRef {
	return PageRef{
		Offset:     binary.LittleEndian.Uint64(src[0:8]),
		LogicalID:  binary.LittleEndian.Uint64(src[8:16]),
		Generation: binary.LittleEndian.Uint64(src[16:24]),
		Length:     binary.LittleEndian.Uint32(src[24:28]),
		Kind:       PageKind(src[28]),
	}
}

func pageRefReservedZero(src []byte) bool {
	return allZero(src[29:PageRefSize])
}

func allZero(b []byte) bool {
	if len(b) == 8 {
		return binary.LittleEndian.Uint64(b) == 0
	}
	for len(b) >= 8 {
		if binary.LittleEndian.Uint64(b) != 0 {
			return false
		}
		b = b[8:]
	}
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

func checkedSizeAdd(total, addition, limit uint64) (uint64, bool) {
	if total > limit || addition > limit-total {
		return 0, false
	}
	return total + addition, true
}

func checkedSizeMul(count, width, limit uint64) (uint64, bool) {
	if count != 0 && width > limit/count {
		return 0, false
	}
	return count * width, true
}
