package primaryleaf

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"

	"github.com/thesyncim/vibecodec/compactprimary"
	"github.com/thesyncim/vibecodec/storeframe"
	"github.com/thesyncim/vibekit/binaryblit"
	"github.com/thesyncim/vibekit/keyhash"
)

// This is the common-page form of the adaptive ordered primary leaf.
// PagePrimaryLeaf is its only durable discriminator. The payload does not carry
// a second magic, version, identity, generation, or class: common framing and
// the selecting PageRef already bind them.
//
// Stable hash slots and lexical ranks are independent. Normal slots use two
// bounded keyed-hash groups. Narrow stash misses are rejected by a compact
// filter; Wide uses a 50%-loaded exact-confirmation directory. Record
// boundaries are succinct and the record heap is physically lexical.
const (
	CommonPrimaryLeafNarrowBytes = 4 << 10
	CommonPrimaryLeafWideBytes   = 8 << 10
	// CommonPrimaryLeafMaxExtentBytes is the largest physical extent a common
	// primary leaf or its owned raw mutation workspace may occupy.
	CommonPrimaryLeafMaxExtentBytes = 64 << 10

	CommonPrimaryLeafNormalSlots = 192
	CommonPrimaryLeafWideSlots   = 256
	CommonPrimaryLeafMaxKeyBytes = 256

	// Overflow values carry the complete durable PageRef used by the existing
	// overflow chain.
	CommonPrimaryLeafOverflowBytes = storeframe.PageRefSize

	CommonPrimaryLeafLeafLogicalIDBase     = PrimaryLeafLogicalIDBase
	CommonPrimaryLeafLeafLogicalIDLimit    = PrimaryLeafLogicalIDLimit
	CommonPrimaryLeafFirstDynamicLogicalID = PrimaryFirstDynamicLogicalID

	commonPrimaryLeafPayloadHeader = 3
	commonPrimaryLeafGroupSize     = 16
	commonPrimaryLeafGroupCount    = CommonPrimaryLeafNormalSlots /
		commonPrimaryLeafGroupSize
	commonPrimaryLeafLowerBits    = 8
	commonPrimaryLeafWideHash     = 128
	commonPrimaryLeafEscapeLength = 127
	commonPrimaryLeafPageKind     = storeframe.PagePrimaryLeaf
)

var (
	// ErrCommonPrimaryLeafCorrupt reports that a leaf image failed checksum or
	// structural admission and must not be read.
	ErrCommonPrimaryLeafCorrupt = errors.New(
		"primaryleaf: corrupt common primary leaf",
	)
	// ErrCommonPrimaryLeafNotFound reports that a key is absent from the leaf.
	ErrCommonPrimaryLeafNotFound = errors.New(
		"primaryleaf: common primary leaf key not found",
	)
	// ErrCommonPrimaryLeafFull reports that the current slot class has no room
	// for another record; the caller must split.
	ErrCommonPrimaryLeafFull = errors.New(
		"primaryleaf: common primary leaf class is full",
	)
	// ErrCommonPrimaryLeafNeedsWide reports that the rows exceed the narrow
	// budget and must be re-encoded in the wide class.
	ErrCommonPrimaryLeafNeedsWide = errors.New(
		"primaryleaf: common primary leaf needs wide class",
	)
	// ErrPrimaryLeafStampUnsupported refuses a stamped record in a leaf class
	// that stores no stamps.
	ErrPrimaryLeafStampUnsupported = errors.New(
		"primaryleaf: primary leaf class stores no row stamps",
	)
)

// CommonPrimaryLeafClass is the encoded class byte. Production durable primary
// leaves use CommonPrimaryLeafCompact. The other classes remain decodable
// development or internal raw-envelope geometries used by placement and
// structural mutation.
type CommonPrimaryLeafClass uint8

const (
	// CommonPrimaryLeafWide is the succinct raw-envelope geometry used by
	// placement and structural mutation.
	CommonPrimaryLeafWide CommonPrimaryLeafClass = 2
	// CommonPrimaryLeafCompact is the production compact-stripe format.
	CommonPrimaryLeafCompact CommonPrimaryLeafClass = 6
	// CommonPrimaryLeafColumnar is the native "VCLF" typed columnar leaf format.
	CommonPrimaryLeafColumnar CommonPrimaryLeafClass = 7
)

// Slots returns the total slot capacity of class (0 for non-slotted classes).
func (class CommonPrimaryLeafClass) Slots() int {
	if class == CommonPrimaryLeafWide {
		return CommonPrimaryLeafWideSlots
	}
	return 0
}

// StashSlots returns the stash slot capacity of class.
func (class CommonPrimaryLeafClass) StashSlots() int {
	if class.Slots() == 0 {
		return 0
	}
	return class.Slots() - CommonPrimaryLeafNormalSlots
}

// CommonPrimaryLeafBounds are the selecting state-root bounds needed
// to admit physical PageRefs embedded in overflow records.
type CommonPrimaryLeafBounds struct {
	FileEnd           uint64
	NextLogicalID     uint64
	AllocationQuantum uint32
}

// CommonPrimaryLeafHeader is a leaf's stable identity: the store it belongs to,
// the generation that sealed it, and the BucketID it holds. PageSize is carried
// here too because a leaf's physical extent is independent of its slot class.
type CommonPrimaryLeafHeader struct {
	StoreID    [16]byte
	Generation uint64
	Bucket     BucketID
	// PageSize is independent of the stable-slot class. Tiny values can use a
	// 4 KiB extent while representative inline JSON can use 32 or 64 KiB
	// without changing BucketID, slots, postings, or lookup geometry.
	PageSize uint32
}

// CommonPrimaryLeafValue has exactly one representation. Inline
// borrows caller/page memory. Overflow is the complete first-page reference.
type CommonPrimaryLeafValue struct {
	Inline   []byte
	Overflow storeframe.PageRef
}

// IsOverflow reports whether the value is stored out of line, so the caller
// must follow Overflow rather than read Inline.
func (v CommonPrimaryLeafValue) IsOverflow() bool {
	return len(v.Inline) == 0 && v.Overflow.LogicalID != 0
}

// DecodePrimaryOverflowRef decodes the borrowed 32-byte out-of-line value
// descriptor a raw or posting-row scan yields for an overflow record into its
// chain-head PageRef. It returns the zero PageRef for a wrong-length input; the
// selecting snapshot bounds still gate the reference when the chain is opened.
func DecodePrimaryOverflowRef(raw []byte) storeframe.PageRef {
	if len(raw) != storeframe.PageRefSize {
		return storeframe.PageRef{}
	}
	return storeframe.DecodePageRef(raw)
}

// CommonPrimaryLeafRecord is one key/value together with its stable slot. It is
// the build-and-mutate spelling: the slot is authoritative so an update or
// delete lands on the same physical slot the key already occupies. Key and
// Value.Inline are borrowed until the encoder returns.
//
// The row's version (see RowStamp) is split across StampLogical, which sits in
// the padding after Slot, and StampWall at the end, so the record stays 96
// bytes on 64-bit targets; Stamp and SetStamp read and write it as one value.
// Only the compact stripe stores stamps; every other leaf class refuses a
// stamped record rather than drop its version.
type CommonPrimaryLeafRecord struct {
	Slot         uint8
	StampLogical int32
	Key          []byte
	Value        CommonPrimaryLeafValue
	StampWall    int64
}

// Stamp returns the record's row version, zero when unversioned.
func (r *CommonPrimaryLeafRecord) Stamp() RowStamp {
	return RowStamp{Wall: r.StampWall, Logical: r.StampLogical}
}

// SetStamp sets the record's row version.
func (r *CommonPrimaryLeafRecord) SetStamp(stamp RowStamp) {
	r.StampWall, r.StampLogical = stamp.Wall, stamp.Logical
}

// RowStamp is the version of one stored row: the hybrid-logical commit clock
// of the replicated entry that last wrote it. The zero stamp means the row
// carries no version.
type RowStamp struct {
	Wall    int64
	Logical int32
}

// IsZero reports whether s is the absent stamp.
func (s RowStamp) IsZero() bool { return s.Wall == 0 && s.Logical == 0 }

// Valid reports whether s is a storable stamp: zero, or a non-negative wall
// time and logical counter.
func (s RowStamp) Valid() bool { return s.Wall >= 0 && s.Logical >= 0 }

// StampedPrimaryRecords reports whether any record carries a stamp.
func StampedPrimaryRecords(records []CommonPrimaryLeafRecord) bool {
	for i := range records {
		if records[i].StampWall != 0 || records[i].StampLogical != 0 {
			return true
		}
	}
	return false
}

// CommonPrimaryLeafRow is one key/value pair yielded by iteration, without the
// stable slot readers do not need. Both fields borrow the page image.
type CommonPrimaryLeafRow struct {
	Key   []byte
	Value CommonPrimaryLeafValue
}

// CommonPrimaryLeafLayout describes the byte offsets of a raw slotted leaf
// payload.
type CommonPrimaryLeafLayout struct {
	ControlStart     int
	NormalRankStart  int
	StashBitmap      int
	StashBitmapLen   int
	StashRankStart   int
	StashTagStart    int
	StashTagLen      int
	StashHashStart   int
	StashHashLen     int
	FilterStart      int
	FilterLen        int
	KeyLengthStart   int
	OverflowStart    int
	LowStart         int
	HighStart        int
	HighBytes        int
	CheckpointStart  int
	CheckpointCount  int
	CheckpointStride int
	CheckpointWidth  int
	HeapStart        int
}

// LayoutFor computes the raw-envelope byte layout for class, live row count,
// and physical extent size. A zero HeapStart signals invalid arguments.
func LayoutFor(
	class CommonPrimaryLeafClass, live, extent int,
) CommonPrimaryLeafLayout {
	if class.Slots() == 0 || live < 0 || live > class.Slots() ||
		extent < CommonPrimaryLeafNarrowBytes ||
		extent > CommonPrimaryLeafMaxExtentBytes || extent&(extent-1) != 0 {
		return CommonPrimaryLeafLayout{}
	}
	stashSlots := class.StashSlots()
	boundaries := live + 1
	layout := CommonPrimaryLeafLayout{
		ControlStart:     commonPrimaryLeafPayloadHeader,
		HighBytes:        (boundaries + extent/(1<<commonPrimaryLeafLowerBits) + 7) / 8,
		CheckpointStride: 8,
		CheckpointWidth:  2,
	}
	if extent == CommonPrimaryLeafNarrowBytes {
		// 4 KiB offsets have at most four high bits. Adding a maximum lexical
		// rank of 240 still fits one byte, halving the select table.
		layout.CheckpointWidth = 1
	}
	layout.StashBitmapLen = (stashSlots + 7) / 8
	layout.StashHashLen = commonPrimaryLeafWideHash
	layout.CheckpointCount = (boundaries + layout.CheckpointStride - 1) /
		layout.CheckpointStride
	layout.NormalRankStart = layout.ControlStart + CommonPrimaryLeafNormalSlots
	layout.StashBitmap = layout.NormalRankStart + CommonPrimaryLeafNormalSlots
	layout.StashRankStart = layout.StashBitmap + layout.StashBitmapLen
	layout.StashTagStart = layout.StashRankStart + stashSlots
	layout.StashTagLen = 0
	layout.StashHashStart = layout.StashTagStart + layout.StashTagLen
	layout.FilterStart = layout.StashHashStart + layout.StashHashLen
	layout.KeyLengthStart = layout.FilterStart + layout.FilterLen
	layout.OverflowStart = layout.KeyLengthStart + (live*7+7)/8
	layout.LowStart = layout.OverflowStart + (live+7)/8
	layout.HighStart = layout.LowStart + boundaries
	layout.CheckpointStart = layout.HighStart + layout.HighBytes
	layout.HeapStart = layout.CheckpointStart +
		layout.CheckpointCount*layout.CheckpointWidth
	return layout
}

// CommonPrimaryLeafStructuralBytes includes common framing and exact
// persistent leaf metadata, but excludes live keys, values, and physical slack.
func CommonPrimaryLeafStructuralBytes(
	class CommonPrimaryLeafClass, live, extent int,
) int {
	if class == CommonPrimaryLeafCompact {
		return storeframe.PageHeaderSize + compactprimary.StripeHeaderBytes + storeframe.PageTrailerSize
	}
	layout := LayoutFor(class, live, extent)
	if layout.HeapStart == 0 {
		return 0
	}
	return storeframe.PageHeaderSize + layout.HeapStart + storeframe.PageTrailerSize
}

// CommonPrimaryLeafLogicalID derives the collision-free leaf identity
// shared by the tablet router and secondary posting coordinates.
func CommonPrimaryLeafLogicalID(bucket BucketID) (uint64, bool) {
	if uint32(bucket) >= PrimaryBucketIDLimit {
		return 0, false
	}
	return CommonPrimaryLeafLeafLogicalIDBase + uint64(bucket), true
}

type commonPrimaryLeafPlacer struct {
	homes    [CommonPrimaryLeafWideSlots][2]uint8
	owner    [CommonPrimaryLeafNormalSlots]int16
	assigned [CommonPrimaryLeafWideSlots]uint8
	visited  [commonPrimaryLeafGroupCount]uint16
}

// PlaceCommonPrimaryLeafRecords assigns each record its stable slot for the
// given class and seed, writing the slot back into records in place. It is the
// deterministic placement check used by planners and structural splits, and it
// fails closed when the records cannot be placed within the class.
func PlaceCommonPrimaryLeafRecords(
	class CommonPrimaryLeafClass,
	seed [16]byte,
	records []CommonPrimaryLeafRecord,
) error {
	_, err := PlaceCommonPrimaryPrefix(class, seed, records, false)
	return err
}

// PlaceCommonPrimaryPrefix processes records in order. A failed augmenting
// search changes no assignments, so a full stash also proves the maximum
// prefix. When allowPrefix is false, whole-leaf callers leave all input slots
// intact on failure.
func PlaceCommonPrimaryPrefix(class CommonPrimaryLeafClass, seed [16]byte, records []CommonPrimaryLeafRecord, allowPrefix bool) (int, error) {
	limit := class.Slots()
	if limit == 0 || seed == ([16]byte{}) || len(records) > limit {
		return 0, fmt.Errorf("%w: placement class/count", ErrInvalidWrite)
	}
	var p commonPrimaryLeafPlacer
	for i := range p.owner {
		p.owner[i] = -1
	}
	nextStash := CommonPrimaryLeafNormalSlots
	count := len(records)
	for index := range records {
		key := records[index].Key
		if len(key) == 0 || len(key) > CommonPrimaryLeafMaxKeyBytes {
			return 0, fmt.Errorf("%w: placement key", ErrInvalidWrite)
		}
		// Once all normal slots are occupied, no displacement can succeed.
		if index < nextStash {
			hash := LeafHash(seed, key)
			p.homes[index] = [2]uint8{
				LeafCandidate(hash, 0),
				LeafCandidate(hash, commonPrimaryLeafGroupSize),
			}
			clear(p.visited[:])
			if p.place(index) {
				continue
			}
		}
		if nextStash >= limit {
			if allowPrefix {
				count = index
				break
			}
			return 0, ErrCommonPrimaryLeafFull
		}
		p.assigned[index] = uint8(nextStash)
		nextStash++
	}
	for i := range count {
		records[i].Slot = p.assigned[i]
	}
	return count, nil
}

func (p *commonPrimaryLeafPlacer) place(index int) bool {
	// Each group has 16 slots. Rotate the unvisited bits into candidate
	// order, then skip already explored slots in one trailing-zero count.
	// Recursive searches share the mask, so reload it after every miss.
	for _, home := range p.homes[index] {
		group := home / commonPrimaryLeafGroupSize
		for p.visited[group] != 0xffff {
			available := bits.RotateLeft16(^p.visited[group], -int(home))
			pos := (home + uint8(bits.TrailingZeros16(available))) & (commonPrimaryLeafGroupSize - 1)
			slot := group*commonPrimaryLeafGroupSize + pos
			p.visited[group] |= 1 << pos
			previous := p.owner[slot]
			if previous < 0 || p.place(int(previous)) {
				p.owner[slot] = int16(index)
				p.assigned[index] = slot
				return true
			}
		}
	}
	return false
}

// LeafGroups returns the two distinct candidate groups for hash.
func LeafGroups(hash uint64) (uint8, uint8) {
	first := uint8(hash) % commonPrimaryLeafGroupCount
	second := uint8(hash>>8) % commonPrimaryLeafGroupCount
	if second == first {
		second = (second + 1) % commonPrimaryLeafGroupCount
	}
	return first, second
}

// LeafCandidate returns the ordinal-th candidate slot for hash.
func LeafCandidate(hash uint64, ordinal int) uint8 {
	first, second := LeafGroups(hash)
	group := first
	home := uint8(hash>>16) & (commonPrimaryLeafGroupSize - 1)
	if ordinal >= commonPrimaryLeafGroupSize {
		group = second
		home = uint8(hash>>20) & (commonPrimaryLeafGroupSize - 1)
		ordinal -= commonPrimaryLeafGroupSize
	}
	return group*commonPrimaryLeafGroupSize +
		(home+uint8(ordinal))&(commonPrimaryLeafGroupSize-1)
}

// LeafNormalCandidate reports whether slot lies in one of hash's two candidate groups.
func LeafNormalCandidate(hash uint64, slot uint8) bool {
	if int(slot) >= CommonPrimaryLeafNormalSlots {
		return false
	}
	first, second := LeafGroups(hash)
	group := slot / commonPrimaryLeafGroupSize
	return group == first || group == second
}

// LeafHash computes SipHash-1-3 with an unrolled 8-byte fast path matching
// vibekit/keyhash.KeyHashBytes.
func LeafHash(seed [16]byte, key []byte) uint64 {
	if len(key) != 8 {
		return keyhash.KeyHashBytes(seed, key)
	}
	k0 := binary.LittleEndian.Uint64(seed[0:8])
	k1 := binary.LittleEndian.Uint64(seed[8:16])
	v0 := k0 ^ 0x736f6d6570736575
	v1 := k1 ^ 0x646f72616e646f6d
	v2 := k0 ^ 0x6c7967656e657261
	v3 := k1 ^ 0x7465646279746573
	message := binary.LittleEndian.Uint64(key)
	v3 ^= message
	sipFront(&v0, &v1, &v2, &v3)
	sipBack(&v0, &v1, &v2, &v3)
	v0 ^= message
	last := uint64(8) << 56
	v3 ^= last
	sipFront(&v0, &v1, &v2, &v3)
	sipBack(&v0, &v1, &v2, &v3)
	v0 ^= last
	v2 ^= 0xff
	for range 3 {
		sipFront(&v0, &v1, &v2, &v3)
		sipBack(&v0, &v1, &v2, &v3)
	}
	return v0 ^ v1 ^ v2 ^ v3
}

func sipFront(v0, v1, v2, v3 *uint64) {
	*v0 += *v1
	*v1 = bits.RotateLeft64(*v1, 13)
	*v1 ^= *v0
	*v0 = bits.RotateLeft64(*v0, 32)
	*v2 += *v3
	*v3 = bits.RotateLeft64(*v3, 16)
	*v3 ^= *v2
}

func sipBack(v0, v1, v2, v3 *uint64) {
	*v0 += *v3
	*v3 = bits.RotateLeft64(*v3, 21)
	*v3 ^= *v0
	*v2 += *v1
	*v1 = bits.RotateLeft64(*v1, 17)
	*v1 ^= *v2
	*v2 = bits.RotateLeft64(*v2, 32)
}

// ValidateBounds checks that bounds describe a valid aligned file range and
// dynamic logical-ID ceiling.
func ValidateBounds(bounds CommonPrimaryLeafBounds) bool {
	if !storeframe.ValidPhysicalPageSize(bounds.AllocationQuantum) ||
		bounds.NextLogicalID < CommonPrimaryLeafFirstDynamicLogicalID {
		return false
	}
	layout, err := storeframe.MutableStoreLayout(bounds.AllocationQuantum)
	return err == nil && bounds.FileEnd >= layout.DataStart &&
		bounds.FileEnd <= storeframe.MaxFileOffset &&
		bounds.FileEnd%uint64(bounds.AllocationQuantum) == 0
}

// RefInBounds checks alignment, extent limits, kind, and generation bounds for ref.
func RefInBounds(
	ref storeframe.PageRef,
	bounds CommonPrimaryLeafBounds,
	minLen, maxLen uint32,
	kind storeframe.PageKind,
	maxGen uint64,
) bool {
	return ref.Offset%uint64(bounds.AllocationQuantum) == 0 &&
		ref.Offset <= storeframe.MaxFileOffset &&
		ref.FitsIn(bounds.FileEnd) &&
		ref.Generation != 0 && ref.Generation < uint64(1)<<48 &&
		ref.Generation <= maxGen && ref.Kind == kind &&
		ref.Length >= minLen && ref.Length <= maxLen &&
		storeframe.ValidPageExtentSize(kind, ref.Length)
}

// ValidateOverflow checks that ref is a valid overflow chain head for a leaf
// at leafLogicalID sealed at leafGeneration.
func ValidateOverflow(
	ref storeframe.PageRef,
	leafLogicalID, leafGeneration uint64,
	bounds CommonPrimaryLeafBounds,
) bool {
	if !ValidateBounds(bounds) {
		return false
	}
	layout, _ := storeframe.MutableStoreLayout(bounds.AllocationQuantum)
	return ref.Offset >= layout.DataStart &&
		ref.LogicalID >= CommonPrimaryLeafFirstDynamicLogicalID &&
		ref.LogicalID < bounds.NextLogicalID && ref.LogicalID != leafLogicalID &&
		ref.Length%bounds.AllocationQuantum == 0 &&
		RefInBounds(ref, bounds, bounds.AllocationQuantum, ^uint32(0), storeframe.PageOverflow, leafGeneration)
}

// ValidateExpectedRef checks that ref is a valid primary leaf reference for
// bucket under selectingGeneration and bounds.
func ValidateExpectedRef(
	ref storeframe.PageRef,
	bucket BucketID,
	selectingGeneration uint64,
	bounds CommonPrimaryLeafBounds,
) bool {
	logicalID, ok := CommonPrimaryLeafLogicalID(bucket)
	if !ok || selectingGeneration == 0 ||
		selectingGeneration >= uint64(1)<<48 ||
		!ValidateBounds(bounds) {
		return false
	}
	return ref.Offset != 0 && ref.LogicalID == logicalID &&
		RefInBounds(ref, bounds, CommonPrimaryLeafNarrowBytes, CommonPrimaryLeafMaxExtentBytes, commonPrimaryLeafPageKind, selectingGeneration)
}

// BytesOverlap reports whether dst and src share backing memory.
func BytesOverlap(dst, src []byte) bool {
	return binaryblit.BytesOverlap(dst, src)
}
