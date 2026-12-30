// Package storeframe implements pure-Go, zero-CGO, zero-unsafe wire framing
// codecs for Store format-0 pages (SJPAGE00), page references, inline
// superblock envelopes (SJINL000), packed posting pages (PageIndexPosting), and
// canonical Store page catalogs (SJCATC00).
package storeframe

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/thesyncim/vibekit/crc32c"
)

const (
	// PageHeaderSize is the fixed prefix shared by every SJPAGE00 page.
	PageHeaderSize = 64
	// PageTrailerSize stores CRC-32C and its bitwise complement at the page tail.
	PageTrailerSize = 8
	// PageRefSize is the fixed encoded width of one pointer-free physical reference.
	PageRefSize = 32
	// DevelopmentFormatVersion is the wire schema version for format-0 frames.
	DevelopmentFormatVersion = uint32(0)
	// PhysicalPageQuantum is the minimum allocation quantum (4 KiB).
	PhysicalPageQuantum = uint32(4096)
	// MaxPhysicalPageSize bounds contiguous extents admitted from durable metadata.
	MaxPhysicalPageSize = uint32(64 << 20)
	// MaxFileOffset is the maximum addressable non-negative file offset.
	MaxFileOffset = uint64(^uint64(0) >> 1)

	pageMagic   = "SJPAGE00"
	pageVersion = uint16(DevelopmentFormatVersion)
)

// ErrPageCorrupt reports a malformed, truncated, or checksum-invalid SJPAGE00 page.
var ErrPageCorrupt = errors.New("storeframe: corrupt page")

// ErrInvalidWrite reports invalid encoder input or insufficient buffer capacity.
var ErrInvalidWrite = errors.New("storeframe: invalid write")

// PageKind identifies the pointer-free payload schema inside a common SJPAGE00 page.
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

// PageRef is a pointer-free physical page reference (32 bytes on the wire).
type PageRef struct {
	Offset     uint64
	LogicalID  uint64
	Generation uint64
	Length     uint32
	Kind       PageKind
}

// FitsIn reports whether the referenced extent ends at or before fileEnd.
func (r PageRef) FitsIn(fileEnd uint64) bool {
	return r.Length != 0 && uint64(r.Length) <= fileEnd && r.Offset <= fileEnd-uint64(r.Length)
}

// PageHeader is the decoded identity of one immutable SJPAGE00 physical page.
type PageHeader struct {
	StoreID       [16]byte
	Generation    uint64
	LogicalID     uint64
	PageSize      uint32
	PayloadLength uint32
	Kind          PageKind
}

// MatchesRef reports whether h matches the identity fields carried in ref.
func (h *PageHeader) MatchesRef(ref PageRef) bool {
	return h.LogicalID == ref.LogicalID && h.Generation == ref.Generation &&
		h.PageSize == ref.Length && h.Kind == ref.Kind
}

// Matches reports whether h matches storeID and ref.
func (h *PageHeader) Matches(storeID [16]byte, ref PageRef) bool {
	return h.StoreID == storeID && h.MatchesRef(ref)
}

// PageChecksum returns the Castagnoli CRC-32C checksum over data.
func PageChecksum(data []byte) uint32 { return crc32c.Checksum(data) }

// ValidPhysicalPageSize reports whether pageSize is a power of two within
// [PhysicalPageQuantum, MaxPhysicalPageSize].
func ValidPhysicalPageSize(pageSize uint32) bool {
	return pageSize >= PhysicalPageQuantum &&
		pageSize <= MaxPhysicalPageSize &&
		pageSize&(pageSize-1) == 0
}

// AllZero reports whether every byte in b is zero using bounds-safe word loads.
func AllZero(b []byte) bool {
	if len(b) == 8 {
		return binary.LittleEndian.Uint64(b) == 0
	}
	for len(b) >= 8 {
		if binary.LittleEndian.Uint64(b) != 0 {
			return false
		}
		b = b[8:]
	}
	var acc byte
	for _, v := range b {
		acc |= v
	}
	return acc == 0
}

// EncodePageRef writes ref in canonical 32-byte little-endian layout.
func EncodePageRef(dst []byte, ref PageRef) {
	binary.LittleEndian.PutUint64(dst[0:8], ref.Offset)
	binary.LittleEndian.PutUint64(dst[8:16], ref.LogicalID)
	binary.LittleEndian.PutUint64(dst[16:24], ref.Generation)
	binary.LittleEndian.PutUint32(dst[24:28], ref.Length)
	dst[28] = byte(ref.Kind)
	clear(dst[29:PageRefSize])
}

// DecodePageRef decodes a 32-byte little-endian PageRef. Callers validating
// untrusted bytes must also check PageRefReservedZero.
func DecodePageRef(src []byte) PageRef {
	return PageRef{
		Offset:     binary.LittleEndian.Uint64(src[0:8]),
		LogicalID:  binary.LittleEndian.Uint64(src[8:16]),
		Generation: binary.LittleEndian.Uint64(src[16:24]),
		Length:     binary.LittleEndian.Uint32(src[24:28]),
		Kind:       PageKind(src[28]),
	}
}

// PageRefReservedZero reports whether the trailing reserved bytes of an encoded
// PageRef are zero.
func PageRefReservedZero(src []byte) bool {
	return len(src) >= PageRefSize && (src[29]|src[30]|src[31]) == 0
}

// InitPage clears dst[:header.PageSize], writes the canonical SJPAGE00 header,
// and returns the capacity-clipped payload window.
func InitPage(dst []byte, header PageHeader) ([]byte, error) {
	if err := header.validate(); err != nil {
		return nil, err
	}
	if uint64(len(dst)) < uint64(header.PageSize) {
		return nil, fmt.Errorf("%w: page buffer has %d bytes, need %d", ErrInvalidWrite, len(dst), header.PageSize)
	}
	page := dst[:int(header.PageSize)]
	clear(page)
	header.writeTo(page)
	end := PageHeaderSize + int(header.PayloadLength)
	return page[PageHeaderSize:end:end], nil
}

// SealPage validates header/reserved/padding bytes and writes the CRC-32C trailer.
func SealPage(page []byte) (uint32, error) {
	return sealPage(page, true)
}

// SealInitializedPage writes the CRC-32C trailer onto a page already zero-initialized
// via InitPage without re-scanning padding bytes.
func SealInitializedPage(page []byte) (uint32, error) {
	return sealInitializedPage(page)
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
	if !pageReservedZero(page) || (validatePadding && !AllZero(page[payloadEnd:trailer])) {
		return 0, fmt.Errorf("%w: non-zero page reserved bytes or padding", ErrInvalidWrite)
	}
	checksum := PageChecksum(page[:trailer])
	binary.LittleEndian.PutUint32(page[trailer:trailer+4], checksum)
	binary.LittleEndian.PutUint32(page[trailer+4:trailer+8], ^checksum)
	return checksum, nil
}

// OpenPage verifies and decodes one SJPAGE00 page, returning a capacity-clipped
// payload slice borrowing src with zero allocations.
func OpenPage(src []byte) (PageHeader, []byte, error) {
	header, ok := decodePageHeader(src)
	if !ok || uint64(len(src)) < uint64(header.PageSize) {
		return PageHeader{}, nil, fmt.Errorf("%w: header", ErrPageCorrupt)
	}
	page := src[:int(header.PageSize)]
	payloadEnd := PageHeaderSize + int(header.PayloadLength)
	trailer := len(page) - PageTrailerSize
	got := binary.LittleEndian.Uint32(page[trailer : trailer+4])
	comp := binary.LittleEndian.Uint32(page[trailer+4 : trailer+8])
	if comp != ^got || PageChecksum(page[:trailer]) != got {
		return PageHeader{}, nil, fmt.Errorf("%w: checksum", ErrPageCorrupt)
	}
	if !pageReservedZero(page) {
		return PageHeader{}, nil, fmt.Errorf("%w: reserved bytes", ErrPageCorrupt)
	}
	return header, page[PageHeaderSize:payloadEnd:payloadEnd], nil
}

func pageReservedZero(page []byte) bool {
	return page[13]|page[14]|page[15] == 0 &&
		binary.LittleEndian.Uint64(page[56:PageHeaderSize]) == 0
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

func (h *PageHeader) validate() error {
	if h.StoreID == ([16]byte{}) || h.Generation == 0 || h.LogicalID == 0 {
		return fmt.Errorf("%w: zero page identity", ErrInvalidWrite)
	}
	if h.Kind < PageOverflow || h.Kind > PageMigrationRetirementList {
		return fmt.Errorf("%w: page kind", ErrInvalidWrite)
	}
	if !validPageExtentSize(h.Kind, h.PageSize) ||
		uint64(h.PayloadLength) > uint64(h.PageSize)-PageHeaderSize-PageTrailerSize {
		return fmt.Errorf("%w: page or payload size", ErrInvalidWrite)
	}
	return nil
}

// ValidPageExtentSize reports whether size is a valid physical extent size for kind.
func ValidPageExtentSize(kind PageKind, size uint32) bool {
	return validPageExtentSize(kind, size)
}

func validPageExtentSize(kind PageKind, size uint32) bool {
	if ValidPhysicalPageSize(size) {
		return true
	}
	switch kind {
	case PageOverflow, PagePrimaryLeaf, PagePrimaryExactPack, PagePrimaryExactInventory:
		return size >= PhysicalPageQuantum && size%PhysicalPageQuantum == 0
	default:
		return false
	}
}

func cascadeMix64(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}
