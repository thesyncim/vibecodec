package primaryexact

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"

	"github.com/thesyncim/vibecodec/storeframe"
	"github.com/thesyncim/vibecodec/vxp1"
)

const (
	// Version is the canonical wire schema version for ordered-primary exact-index pages.
	Version = storeframe.DevelopmentFormatVersion
	// RootHeaderBytes is the fixed header width of a PagePrimaryExactRoot payload.
	RootHeaderBytes = 16
	// RootEntryBytes is the fixed width of one physical index record in the exact root.
	RootEntryBytes = 8 + storeframe.PageRefSize
	// MaxExactIndexes bounds the physical exact-index count so one PageSize root
	// always carries every per-index catalog reference.
	MaxExactIndexes = 64

	// CatalogHeaderBytes is the fixed header width of a PagePrimaryExactCatalog payload.
	CatalogHeaderBytes = 16
	// CatalogEntryFixedBytes is one level-0 record without its routing prefix:
	// PageRef, first tile, flags, prefix length, member ordinal.
	CatalogEntryFixedBytes = storeframe.PageRefSize + 4 + 1 + 1 + 2
	// CatalogPrefixBytes caps the routing prefix of a leaf's first term stored
	// in its catalog entry.
	CatalogPrefixBytes = 40

	// CatalogPiece marks a leaf that is one stripe piece of a giant term.
	CatalogPiece = uint8(1)
	// CatalogRunCut marks a leaf whose first term satisfies the rule-1 run-cut predicate.
	CatalogRunCut = uint8(2)
	// CatalogRepeatPack flags a layout-1 level-0 entry that reuses the preceding
	// entry's pack PageRef instead of re-encoding it.
	CatalogRepeatPack = uint8(0x80)
	catalogFlags      = CatalogPiece | CatalogRunCut

	// TermLeafHeaderBytes is the minimum encoded length of a canonical term leaf.
	TermLeafHeaderBytes = 32
	// TermLeafMaxBytes keeps every internal term-leaf offset bounded to 16 bits.
	TermLeafMaxBytes = 1<<16 - 1
)

// ErrCorrupt reports a malformed ordered-primary exact-index page, reference
// catalog, or posting record that fails self-describing admission.
var ErrCorrupt = errors.New("primaryexact: corrupt ordered-primary exact index")

// ErrInvalidWrite reports invalid encoder arguments or insufficient buffer capacity.
var ErrInvalidWrite = storeframe.ErrInvalidWrite

// Bounds are the publication bounds shared by exact-index root, catalog, leaf,
// pack, and inventory envelopes. IndexCount is the canonical physical index count.
type Bounds struct {
	StoreID           [16]byte
	Generation        uint64
	FileEnd           uint64
	NextLogicalID     uint64
	AllocationQuantum uint32
	MaxPageSize       uint32
	IndexCount        uint32
}

// Valid reports whether b satisfies the baseline publication invariants.
func (b Bounds) Valid() bool {
	return b.StoreID != ([16]byte{}) && b.Generation != 0 &&
		b.FileEnd != 0 && b.NextLogicalID != 0 &&
		b.AllocationQuantum >= storeframe.PhysicalPageQuantum &&
		b.MaxPageSize >= b.AllocationQuantum && b.IndexCount != 0
}

// ValidRef reports whether ref is a valid extent of kind within b.
func (b Bounds) ValidRef(ref storeframe.PageRef, kind storeframe.PageKind) bool {
	if !b.Valid() || ref.Kind != kind ||
		!storeframe.ValidPageExtentSize(kind, ref.Length) ||
		ref.Length < b.AllocationQuantum ||
		ref.Length > b.MaxPageSize ||
		ref.Length%b.AllocationQuantum != 0 ||
		ref.Generation == 0 || ref.Generation > b.Generation ||
		ref.LogicalID == 0 ||
		ref.LogicalID >= b.NextLogicalID {
		return false
	}
	layout, err := storeframe.MutableStoreLayout(b.AllocationQuantum)
	return err == nil && ref.Offset >= layout.DataStart &&
		ref.Offset%uint64(b.AllocationQuantum) == 0 &&
		ref.FitsIn(b.FileEnd)
}

// ValidCatalogLeaf reports whether (ref, member) is a valid level-0 leaf or
// pack-member reference within b.
func (b Bounds) ValidCatalogLeaf(ref storeframe.PageRef, member uint16) bool {
	switch ref.Kind {
	case storeframe.PagePrimaryExactPack:
		return member < uint16(vxp1.MaxMembers) &&
			b.ValidRef(ref, storeframe.PagePrimaryExactPack)
	case storeframe.PagePrimaryExactLeaf:
		return member == 0 && b.ValidRef(ref, storeframe.PagePrimaryExactLeaf)
	default:
		return false
	}
}

func corrupt(what string) error {
	return fmt.Errorf("%w: %s", ErrCorrupt, what)
}

func copyAndSealPage(
	dst []byte, storeID [16]byte, generation, logicalID uint64,
	kind storeframe.PageKind, encoded []byte,
) ([]byte, error) {
	payload, err := storeframe.InitPage(dst, storeframe.PageHeader{
		StoreID: storeID, Generation: generation, LogicalID: logicalID,
		PageSize: uint32(len(dst)), PayloadLength: uint32(len(encoded)),
		Kind: kind,
	})
	if err != nil {
		return nil, err
	}
	copy(payload, encoded)
	if _, err := storeframe.SealInitializedPage(dst); err != nil {
		return nil, err
	}
	return dst, nil
}

func initAndSealPage(
	dst []byte, storeID [16]byte, generation, logicalID uint64,
	kind storeframe.PageKind, payloadBytes int, fill func([]byte) error,
) ([]byte, error) {
	payload, err := storeframe.InitPage(dst, storeframe.PageHeader{
		StoreID: storeID, Generation: generation, LogicalID: logicalID,
		PageSize: uint32(len(dst)), PayloadLength: uint32(payloadBytes),
		Kind: kind,
	})
	if err != nil {
		return nil, err
	}
	if err := fill(payload); err != nil {
		return nil, err
	}
	if _, err := storeframe.SealInitializedPage(dst); err != nil {
		return nil, err
	}
	return dst, nil
}

func openPage(
	src []byte, expected storeframe.PageRef, kind storeframe.PageKind, bounds Bounds, label string,
) (storeframe.PageHeader, []byte, error) {
	if !bounds.ValidRef(expected, kind) {
		return storeframe.PageHeader{}, nil, corrupt(label + " reference")
	}
	header, payload, err := storeframe.OpenPage(src)
	if err != nil {
		return storeframe.PageHeader{}, nil, corrupt(label + " envelope")
	}
	return header, payload, nil
}

func checkLoaded(
	header storeframe.PageHeader, payload []byte, expected storeframe.PageRef,
	kind storeframe.PageKind, bounds Bounds, label string,
) error {
	if !bounds.ValidRef(expected, kind) {
		return corrupt(label + " reference")
	}
	if header.PayloadLength != uint32(len(payload)) {
		return corrupt(label + " envelope")
	}
	return nil
}

// EncodeLeafPage wraps one canonical term leaf payload in the common SJPAGE00 envelope.
func EncodeLeafPage(
	dst []byte, storeID [16]byte, generation, logicalID uint64,
	encoded []byte,
) ([]byte, error) {
	if len(encoded) < TermLeafHeaderBytes || len(encoded) > TermLeafMaxBytes {
		return nil, fmt.Errorf("%w: term leaf length", ErrInvalidWrite)
	}
	return copyAndSealPage(dst, storeID, generation, logicalID, storeframe.PagePrimaryExactLeaf, encoded)
}

// OpenLeafPage validates the SJPAGE00 envelope and returns the exact
// capacity-clipped term-leaf payload borrowing src.
func OpenLeafPage(
	src []byte, expected storeframe.PageRef, bounds Bounds,
) ([]byte, error) {
	header, payload, err := openPage(src, expected, storeframe.PagePrimaryExactLeaf, bounds, "leaf")
	if err != nil {
		return nil, err
	}
	return openLeafPagePayload(header, payload, expected, bounds)
}

// ValidateLeafPageLoaded validates an already CRC-verified exact leaf payload.
func ValidateLeafPageLoaded(
	header storeframe.PageHeader, payload []byte, expected storeframe.PageRef, bounds Bounds,
) error {
	if err := checkLoaded(header, payload, expected, storeframe.PagePrimaryExactLeaf, bounds, "leaf"); err != nil {
		return err
	}
	_, err := openLeafPagePayload(header, payload, expected, bounds)
	return err
}

func openLeafPagePayload(
	header storeframe.PageHeader, payload []byte, expected storeframe.PageRef, bounds Bounds,
) ([]byte, error) {
	if !header.Matches(bounds.StoreID, expected) ||
		len(payload) < TermLeafHeaderBytes ||
		len(payload) > TermLeafMaxBytes {
		return nil, corrupt("leaf envelope")
	}
	return payload[:len(payload):len(payload)], nil
}

// RootEntry is one physical index's row in the exact root: how many term leaves
// the index spans and the reference of its ordered catalog. LeafCount == 0 names
// an empty physical index (zero Catalog).
type RootEntry struct {
	Catalog   storeframe.PageRef
	LeafCount uint32
}

// EncodeRootPage writes the canonical physical-index-id to term-leaf-catalog mapping.
func EncodeRootPage(
	dst []byte, storeID [16]byte, generation, logicalID uint64,
	entries []RootEntry,
) ([]byte, error) {
	payloadBytes := RootHeaderBytes + len(entries)*RootEntryBytes
	if len(entries) == 0 || len(entries) > MaxExactIndexes ||
		payloadBytes > len(dst)-storeframe.PageHeaderSize-storeframe.PageTrailerSize {
		return nil, fmt.Errorf("%w: exact root size", ErrInvalidWrite)
	}
	return initAndSealPage(
		dst, storeID, generation, logicalID, storeframe.PagePrimaryExactRoot, payloadBytes,
		func(payload []byte) error {
			binary.LittleEndian.PutUint32(payload[0:4], Version)
			binary.LittleEndian.PutUint32(payload[4:8], uint32(len(entries)))
			for i, entry := range entries {
				if (entry.LeafCount == 0) != (entry.Catalog == (storeframe.PageRef{})) ||
					(entry.Catalog != (storeframe.PageRef{}) &&
						entry.Catalog.Kind != storeframe.PagePrimaryExactCatalog) {
					return fmt.Errorf("%w: exact catalog entry", ErrInvalidWrite)
				}
				at := RootHeaderBytes + i*RootEntryBytes
				binary.LittleEndian.PutUint32(payload[at:at+4], entry.LeafCount)
				storeframe.EncodePageRef(payload[at+8:at+8+storeframe.PageRefSize], entry.Catalog)
			}
			return nil
		},
	)
}

// RootView is a validated exact root view detached from its source page buffer.
type RootView struct {
	payload []byte
	count   uint32
}

// OpenRootPage validates an exact root page and returns a RootView owning a
// detached copy of the payload.
func OpenRootPage(
	src []byte, expected storeframe.PageRef, bounds Bounds,
) (RootView, error) {
	if !bounds.Valid() || bounds.IndexCount > MaxExactIndexes {
		return RootView{}, corrupt("root reference")
	}
	header, payload, err := openPage(src, expected, storeframe.PagePrimaryExactRoot, bounds, "root")
	if err != nil {
		return RootView{}, err
	}
	return openRootPagePayload(header, payload, expected, bounds, true)
}

// ValidateRootPageLoaded validates an already CRC-verified exact root payload
// without copying payload bytes.
func ValidateRootPageLoaded(
	header storeframe.PageHeader, payload []byte, expected storeframe.PageRef, bounds Bounds,
) error {
	if !bounds.Valid() || bounds.IndexCount > MaxExactIndexes {
		return corrupt("root reference")
	}
	if err := checkLoaded(header, payload, expected, storeframe.PagePrimaryExactRoot, bounds, "root"); err != nil {
		return err
	}
	_, err := openRootPagePayload(header, payload, expected, bounds, false)
	return err
}

func openRootPagePayload(
	header storeframe.PageHeader, payload []byte, expected storeframe.PageRef, bounds Bounds, detach bool,
) (RootView, error) {
	if !header.Matches(bounds.StoreID, expected) ||
		len(payload) != RootHeaderBytes+int(bounds.IndexCount)*RootEntryBytes ||
		binary.LittleEndian.Uint32(payload[0:4]) != Version ||
		binary.LittleEndian.Uint32(payload[4:8]) != bounds.IndexCount ||
		!storeframe.AllZero(payload[8:RootHeaderBytes]) {
		return RootView{}, corrupt("root envelope")
	}
	view := RootView{payload: payload, count: bounds.IndexCount}
	for i := uint32(0); i < bounds.IndexCount; i++ {
		entry, ok := view.Entry(i)
		if !ok {
			return RootView{}, corrupt("root catalog")
		}
		if entry.LeafCount == 0 {
			continue
		}
		if !bounds.ValidRef(entry.Catalog, storeframe.PagePrimaryExactCatalog) ||
			entry.Catalog.LogicalID == expected.LogicalID ||
			entry.Catalog.Offset == expected.Offset {
			return RootView{}, corrupt("root catalog")
		}
		for prevID := uint32(0); prevID < i; prevID++ {
			prev, ok := view.Entry(prevID)
			if !ok {
				return RootView{}, corrupt("root catalog")
			}
			if prev.Catalog != (storeframe.PageRef{}) &&
				(prev.Catalog.LogicalID == entry.Catalog.LogicalID ||
					prev.Catalog.Offset == entry.Catalog.Offset) {
				return RootView{}, corrupt("root catalog")
			}
		}
	}
	if detach {
		view.payload = append([]byte(nil), payload...)
	}
	return view, nil
}

// Len returns the number of physical index entries in v.
func (v RootView) Len() int { return int(v.count) }

// Entry returns one physical index's catalog row. ok is false for an
// out-of-range index or a non-canonical record.
func (v RootView) Entry(index uint32) (RootEntry, bool) {
	if index >= v.count {
		return RootEntry{}, false
	}
	at := RootHeaderBytes + int(index)*RootEntryBytes
	record := v.payload[at : at+RootEntryBytes]
	leafCount := binary.LittleEndian.Uint32(record[0:4])
	if !storeframe.AllZero(record[4:8]) || !storeframe.PageRefReservedZero(record[8:8+storeframe.PageRefSize]) {
		return RootEntry{}, false
	}
	catalog := storeframe.DecodePageRef(record[8 : 8+storeframe.PageRefSize])
	if (leafCount == 0) != (catalog == (storeframe.PageRef{})) {
		return RootEntry{}, false
	}
	return RootEntry{Catalog: catalog, LeafCount: leafCount}, true
}

// CatalogEntry is one ordered term-leaf reference in a level-0 catalog page.
type CatalogEntry struct {
	LegacyCuts bool // decoded from the level-zero catalog header
	Leaf       storeframe.PageRef
	Member     uint16
	FirstTile  uint32
	Flags      uint8
	Prefix     []byte
}

// CatalogEntryBytes returns the encoded size of one level-0 entry with a prefixLen-byte prefix.
func CatalogEntryBytes(prefixLen int) int {
	return CatalogEntryFixedBytes + prefixLen
}

// EncodeCatalogLeafPage writes one level-0 catalog page. When consecutive
// entries share a PagePrimaryExactPack ref, layout-1 repeat-pack elision is
// enabled automatically.
func EncodeCatalogLeafPage(
	dst []byte, storeID [16]byte, generation, logicalID uint64,
	entries []CatalogEntry,
) ([]byte, error) {
	payloadBytes := CatalogHeaderBytes
	shared := false
	for i := range entries {
		e := &entries[i]
		if len(e.Prefix) > CatalogPrefixBytes ||
			e.Flags&^catalogFlags != 0 ||
			(e.Leaf.Kind != storeframe.PagePrimaryExactPack &&
				e.Leaf.Kind != storeframe.PagePrimaryExactLeaf) ||
			(e.Leaf.Kind == storeframe.PagePrimaryExactPack &&
				int(e.Member) >= vxp1.MaxMembers) ||
			(e.Leaf.Kind == storeframe.PagePrimaryExactLeaf && e.Member != 0) {
			return nil, fmt.Errorf("%w: exact catalog entry", ErrInvalidWrite)
		}
		payloadBytes += CatalogEntryBytes(len(e.Prefix))
		if i > 0 && e.Leaf == entries[i-1].Leaf && e.Leaf.Kind == storeframe.PagePrimaryExactPack {
			shared = true
			payloadBytes -= storeframe.PageRefSize
		}
	}
	if len(entries) == 0 ||
		payloadBytes > len(dst)-storeframe.PageHeaderSize-storeframe.PageTrailerSize {
		return nil, fmt.Errorf("%w: exact catalog size", ErrInvalidWrite)
	}
	return initAndSealPage(
		dst, storeID, generation, logicalID, storeframe.PagePrimaryExactCatalog, payloadBytes,
		func(payload []byte) error {
			binary.LittleEndian.PutUint32(payload[0:4], Version)
			payload[4] = 0 // level 0
			payload[6] = 1 // wide term runs
			if shared {
				payload[5] = 1
			}
			binary.LittleEndian.PutUint32(payload[8:12], uint32(len(entries)))
			at := CatalogHeaderBytes
			for i := range entries {
				entry := &entries[i]
				same := shared && i > 0 && entry.Leaf.Kind == storeframe.PagePrimaryExactPack && entries[i-1].Leaf == entry.Leaf
				if !shared {
					storeframe.EncodePageRef(payload[at:at+storeframe.PageRefSize], entry.Leaf)
					at += storeframe.PageRefSize
				}
				binary.LittleEndian.PutUint32(payload[at:at+4], entry.FirstTile)
				payload[at+4] = entry.Flags
				payload[at+5] = uint8(len(entry.Prefix))
				binary.LittleEndian.PutUint16(payload[at+6:at+8], entry.Member)
				copy(payload[at+8:], entry.Prefix)
				if same {
					payload[at+4] |= CatalogRepeatPack
				}
				at += 8 + len(entry.Prefix)
				if shared && !same {
					storeframe.EncodePageRef(payload[at:at+storeframe.PageRefSize], entry.Leaf)
					at += storeframe.PageRefSize
				}
			}
			return nil
		},
	)
}

// EncodeCatalogIndexPage writes one level-1 catalog page pointing to ordered
// level-0 child catalog pages.
func EncodeCatalogIndexPage(
	dst []byte, storeID [16]byte, generation, logicalID uint64,
	children []storeframe.PageRef,
) ([]byte, error) {
	payloadBytes := CatalogHeaderBytes + len(children)*storeframe.PageRefSize
	if len(children) < 2 ||
		payloadBytes > len(dst)-storeframe.PageHeaderSize-storeframe.PageTrailerSize {
		return nil, fmt.Errorf("%w: exact catalog size", ErrInvalidWrite)
	}
	return initAndSealPage(
		dst, storeID, generation, logicalID, storeframe.PagePrimaryExactCatalog, payloadBytes,
		func(payload []byte) error {
			binary.LittleEndian.PutUint32(payload[0:4], Version)
			payload[4] = 1 // level 1
			binary.LittleEndian.PutUint32(payload[8:12], uint32(len(children)))
			for i, child := range children {
				if child.Kind != storeframe.PagePrimaryExactCatalog {
					return fmt.Errorf("%w: exact catalog child", ErrInvalidWrite)
				}
				storeframe.EncodePageRef(payload[CatalogHeaderBytes+i*storeframe.PageRefSize:], child)
			}
			return nil
		},
	)
}

// CatalogView is one validated catalog page of level 0 or level 1.
type CatalogView struct {
	payload []byte
	count   uint32
	level   uint8
}

// OpenCatalogPage validates the SJPAGE00 envelope and catalog contents.
func OpenCatalogPage(
	src []byte, expected storeframe.PageRef, bounds Bounds,
) (CatalogView, error) {
	header, payload, err := openPage(src, expected, storeframe.PagePrimaryExactCatalog, bounds, "catalog")
	if err != nil {
		return CatalogView{}, err
	}
	return openCatalogPagePayload(header, payload, expected, bounds)
}

// ValidateCatalogPageLoaded validates an already CRC-verified exact catalog payload.
func ValidateCatalogPageLoaded(
	header storeframe.PageHeader, payload []byte, expected storeframe.PageRef, bounds Bounds,
) error {
	if err := checkLoaded(header, payload, expected, storeframe.PagePrimaryExactCatalog, bounds, "catalog"); err != nil {
		return err
	}
	_, err := openCatalogPagePayload(header, payload, expected, bounds)
	return err
}

func openCatalogPagePayload(
	header storeframe.PageHeader, payload []byte, expected storeframe.PageRef, bounds Bounds,
) (CatalogView, error) {
	if !header.Matches(bounds.StoreID, expected) ||
		len(payload) < CatalogHeaderBytes ||
		binary.LittleEndian.Uint32(payload[0:4]) != Version ||
		payload[4] > 1 || payload[5] > 1 || payload[6] > 1 ||
		(payload[4] != 0 && (payload[5] != 0 || payload[6] != 0)) ||
		payload[7] != 0 ||
		!storeframe.AllZero(payload[12:CatalogHeaderBytes]) {
		return CatalogView{}, corrupt("catalog envelope")
	}
	view := CatalogView{
		payload: payload,
		count:   binary.LittleEndian.Uint32(payload[8:12]),
		level:   payload[4],
	}
	if view.count == 0 {
		return CatalogView{}, corrupt("catalog empty")
	}
	if view.level == 1 {
		if len(payload) != CatalogHeaderBytes+int(view.count)*storeframe.PageRefSize || view.count < 2 {
			return CatalogView{}, corrupt("catalog children")
		}
		for i := uint32(0); i < view.count; i++ {
			child, ok := view.Child(i)
			if !ok || !bounds.ValidRef(child, storeframe.PagePrimaryExactCatalog) ||
				child.LogicalID == expected.LogicalID {
				return CatalogView{}, corrupt("catalog children")
			}
		}
		return view, nil
	}
	at := CatalogHeaderBytes
	var previousPrefix []byte
	previousTile := uint32(0)
	previousFull := false
	var prev storeframe.PageRef
	for i := uint32(0); i < view.count; i++ {
		entry, next, ok := view.readEntry(at, prev)
		if !ok || !bounds.ValidCatalogLeaf(entry.Leaf, entry.Member) {
			return CatalogView{}, corrupt("catalog entry")
		}
		prev, at = entry.Leaf, next
		prefix, tile := entry.Prefix, entry.FirstTile
		full := len(prefix) < CatalogPrefixBytes
		if i != 0 {
			switch bytes.Compare(previousPrefix, prefix) {
			case 1:
				return CatalogView{}, corrupt("catalog order")
			case 0:
				if previousFull && full && tile <= previousTile {
					return CatalogView{}, corrupt("catalog order")
				}
			}
		}
		previousPrefix, previousTile, previousFull = prefix, tile, full
	}
	if at != len(payload) {
		return CatalogView{}, corrupt("catalog length")
	}
	return view, nil
}

// Level returns 0 for leaf catalogs and 1 for index catalogs.
func (v CatalogView) Level() uint8 { return v.level }

// Len returns the number of entries (level 0) or children (level 1).
func (v CatalogView) Len() int { return int(v.count) }

// Child returns one level-1 child catalog reference.
func (v CatalogView) Child(index uint32) (storeframe.PageRef, bool) {
	if v.level != 1 || index >= v.count {
		return storeframe.PageRef{}, false
	}
	at := CatalogHeaderBytes + int(index)*storeframe.PageRefSize
	if !storeframe.PageRefReservedZero(v.payload[at : at+storeframe.PageRefSize]) {
		return storeframe.PageRef{}, false
	}
	return storeframe.DecodePageRef(v.payload[at : at+storeframe.PageRefSize]), true
}

// CatalogIter iterates a validated level-0 catalog page in order as a value
// type with zero heap allocations and no callback closure.
type CatalogIter struct {
	view CatalogView
	at   int
	idx  uint32
	prev storeframe.PageRef
}

// Iter returns a zero-allocation value-type iterator over a validated level-0
// catalog page.
func (v CatalogView) Iter() (CatalogIter, error) {
	if v.level != 0 {
		return CatalogIter{}, corrupt("catalog level")
	}
	return CatalogIter{view: v, at: CatalogHeaderBytes}, nil
}

// Next advances to the next entry. Each entry's Prefix borrows the backing
// page slice until the caller releases the page.
func (it *CatalogIter) Next() (CatalogEntry, bool, error) {
	if it.idx >= it.view.count {
		return CatalogEntry{}, false, nil
	}
	entry, next, ok := it.view.readEntry(it.at, it.prev)
	if !ok {
		return CatalogEntry{}, false, corrupt("catalog entry")
	}
	it.prev = entry.Leaf
	it.at = next
	it.idx++
	return entry, true, nil
}

// ForEachEntry streams a validated level-0 page's entries in order. Each
// entry's Prefix borrows the backing page slice for the duration of fn.
func (v CatalogView) ForEachEntry(fn func(entry CatalogEntry) error) error {
	it, err := v.Iter()
	if err != nil {
		return err
	}
	for {
		entry, ok, err := it.Next()
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		if err := fn(entry); err != nil {
			return err
		}
	}
}

func readCatalogPageRef(raw []byte, at int) (storeframe.PageRef, int, bool) {
	if len(raw)-at < storeframe.PageRefSize || !storeframe.PageRefReservedZero(raw[at:at+storeframe.PageRefSize]) {
		return storeframe.PageRef{}, at, false
	}
	return storeframe.DecodePageRef(raw[at : at+storeframe.PageRefSize]), at + storeframe.PageRefSize, true
}

func (v CatalogView) readEntry(at int, prev storeframe.PageRef) (CatalogEntry, int, bool) {
	var entry CatalogEntry
	raw := v.payload
	shared := raw[5] == 1
	entry.LegacyCuts = raw[6] == 0
	if !shared {
		var ok bool
		if entry.Leaf, at, ok = readCatalogPageRef(raw, at); !ok {
			return entry, at, false
		}
	}
	if len(raw)-at < 8 {
		return entry, at, false
	}
	entry.FirstTile = binary.LittleEndian.Uint32(raw[at:])
	entry.Flags = raw[at+4]
	n := int(raw[at+5])
	entry.Member = binary.LittleEndian.Uint16(raw[at+6:])
	at += 8
	if n > CatalogPrefixBytes || n > len(raw)-at {
		return entry, at, false
	}
	entry.Prefix = raw[at : at+n : at+n]
	at += n
	if shared {
		if entry.Flags&CatalogRepeatPack != 0 {
			if prev.Kind != storeframe.PagePrimaryExactPack {
				return entry, at, false
			}
			entry.Leaf = prev
			entry.Flags &^= CatalogRepeatPack
		} else {
			var ok bool
			if entry.Leaf, at, ok = readCatalogPageRef(raw, at); !ok {
				return entry, at, false
			}
		}
	}
	return entry, at, entry.Flags&^catalogFlags == 0
}

// PostingStripe abstracts a validated compact primary stripe for posting-row
// visitation without coupling primaryexact to storage-layer stripe types.
// Dense stripes return an empty slice from ExplicitSlots and use rank directly
// as the posting slot ID.
type PostingStripe interface {
	Len() int
	ExplicitSlots() []byte
	PostingSlot(rank int) (uint8, bool)
	RankAtSlot(slot uint8) (int, bool)
	AppendKey(dst []byte, rank int) ([]byte, bool)
	AppendRawValue(dst []byte, rank int) ([]byte, bool, bool)
}

// VisitPostingRows visits every row of stripe in lexical rank order, invoking
// fn with the posting slot ID, key, raw value, and overflow flag.
func VisitPostingRows[S PostingStripe](
	stripe S, maxSlots int, scratch []byte,
	fn func(slot uint8, key, raw []byte, overflow bool) error,
) ([]byte, error) {
	n := stripe.Len()
	if n < 0 || n > maxSlots {
		return scratch, corrupt("compact indexed leaf")
	}
	var err error
	for rank := range n {
		slot, ok := stripe.PostingSlot(rank)
		if !ok {
			return scratch, corrupt("compact posting slot")
		}
		scratch, err = visitPostingRow(stripe, rank, slot, scratch, fn)
		if err != nil {
			return scratch, err
		}
	}
	return scratch, nil
}

const (
	selectedSlotModeDone uint8 = iota
	selectedSlotModeDense
	selectedSlotModeSingle
	selectedSlotModeExplicit
)

// SelectedSlotIter enumerates the (rank, slot) pairs selected by a 256-bit
// slot bitmap in lexical rank order with zero heap allocations, zero generic
// dispatch, and zero closure escapes.
type SelectedSlotIter struct {
	selected      [4]uint64
	explicitSlots []byte
	stripeLen     int
	wordIdx       int
	rank          int
	singleSlot    uint8
	mode          uint8
}

// NewSelectedSlotIter prepares a zero-allocation iterator over the ranks
// selected by selected inside a stripe of length stripeLen. When explicitSlots
// is empty, ranks map directly to slots (dense fast path). When explicitSlots
// is non-empty and selected has a single set bit, Next performs one IndexByte
// lookup (singleton fast path).
func NewSelectedSlotIter(selected [4]uint64, explicitSlots []byte, stripeLen int) SelectedSlotIter {
	if stripeLen <= 0 {
		return SelectedSlotIter{mode: selectedSlotModeDone}
	}
	if len(explicitSlots) == 0 {
		return SelectedSlotIter{
			selected:  selected,
			stripeLen: stripeLen,
			mode:      selectedSlotModeDense,
		}
	}
	if len(explicitSlots) < stripeLen {
		stripeLen = len(explicitSlots)
	}
	slot := -1
	for i, word := range selected {
		if word == 0 {
			continue
		}
		if slot >= 0 || word&(word-1) != 0 {
			return SelectedSlotIter{
				selected:      selected,
				explicitSlots: explicitSlots[:stripeLen],
				stripeLen:     stripeLen,
				mode:          selectedSlotModeExplicit,
			}
		}
		slot = i*64 + bits.TrailingZeros64(word)
	}
	if slot < 0 {
		return SelectedSlotIter{mode: selectedSlotModeDone}
	}
	rank := bytes.IndexByte(explicitSlots[:stripeLen], uint8(slot))
	if rank < 0 {
		return SelectedSlotIter{mode: selectedSlotModeDone}
	}
	return SelectedSlotIter{
		rank:       rank,
		singleSlot: uint8(slot),
		mode:       selectedSlotModeSingle,
	}
}

// Next returns the next selected (rank, slot) pair in lexical rank order, or
// ok=false once exhausted.
func (it *SelectedSlotIter) Next() (rank int, slot uint8, ok bool) {
	switch it.mode {
	case selectedSlotModeDense:
		for it.wordIdx < 4 {
			word := it.selected[it.wordIdx]
			if word == 0 {
				it.wordIdx++
				continue
			}
			it.selected[it.wordIdx] = word & (word - 1)
			r := it.wordIdx*64 + bits.TrailingZeros64(word)
			if r >= it.stripeLen {
				it.mode = selectedSlotModeDone
				return 0, 0, false
			}
			return r, uint8(r), true
		}
		it.mode = selectedSlotModeDone
		return 0, 0, false
	case selectedSlotModeSingle:
		it.mode = selectedSlotModeDone
		return it.rank, it.singleSlot, true
	case selectedSlotModeExplicit:
		for it.rank < it.stripeLen {
			r := it.rank
			it.rank++
			s := it.explicitSlots[r]
			if it.selected[s>>6]&(uint64(1)<<uint(s&63)) != 0 {
				return r, s, true
			}
		}
		it.mode = selectedSlotModeDone
		return 0, 0, false
	default:
		return 0, 0, false
	}
}

// VisitSelectedPostingRows materializes only the stable slots named by
// selected in lexical rank order. Dense stripes iterate only set bits;
// singleton selections on explicit stripes perform a single rank lookup.
func VisitSelectedPostingRows[S PostingStripe](
	stripe S, maxSlots int, selected [4]uint64, scratch []byte,
	fn func(slot uint8, key, raw []byte, overflow bool) error,
) ([]byte, error) {
	n := stripe.Len()
	if n < 0 || n > maxSlots {
		return scratch, corrupt("compact indexed leaf")
	}
	slots := stripe.ExplicitSlots()
	if len(slots) == 0 {
		for i, word := range selected {
			for ; word != 0; word &= word - 1 {
				rank := i*64 + bits.TrailingZeros64(word)
				if rank >= n {
					return scratch, nil
				}
				var err error
				scratch, err = visitPostingRow(stripe, rank, uint8(rank), scratch, fn)
				if err != nil {
					return scratch, err
				}
			}
		}
		return scratch, nil
	}
	slot := -1
	for i, word := range selected {
		if word == 0 {
			continue
		}
		if slot >= 0 || word&(word-1) != 0 {
			slot = -2
			break
		}
		slot = i*64 + bits.TrailingZeros64(word)
	}
	if slot == -1 {
		return scratch, nil
	}
	if slot >= 0 {
		rank, ok := stripe.RankAtSlot(uint8(slot))
		if !ok {
			return scratch, nil
		}
		return visitPostingRow(stripe, rank, uint8(slot), scratch, fn)
	}
	for rank, id := range slots {
		if selected[id>>6]&(uint64(1)<<(id&63)) == 0 {
			continue
		}
		var err error
		scratch, err = visitPostingRow(stripe, rank, id, scratch, fn)
		if err != nil {
			return scratch, err
		}
	}
	return scratch, nil
}

func visitPostingRow[S PostingStripe](
	stripe S, rank int, id uint8, scratch []byte,
	fn func(uint8, []byte, []byte, bool) error,
) ([]byte, error) {
	scratch, ok := stripe.AppendKey(scratch[:0], rank)
	if !ok {
		return scratch, corrupt("compact posting key")
	}
	end := len(scratch)
	scratch, overflow, ok := stripe.AppendRawValue(scratch, rank)
	if !ok {
		return scratch, corrupt("compact posting row")
	}
	return scratch, fn(id, scratch[:end], scratch[end:], overflow)
}
