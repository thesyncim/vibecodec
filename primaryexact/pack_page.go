package primaryexact

import (
	"encoding/binary"
	"fmt"

	"github.com/thesyncim/vibecodec/storeframe"
	"github.com/thesyncim/vibecodec/vxp1"
)

const (
	// PackMaxDecodedBytes is the hard ceiling for an enveloped VXP1 pack page.
	PackMaxDecodedBytes = vxp1.MaxDecodedBytes
	// PackHeaderBytes is the fixed plain VXP1 header width.
	PackHeaderBytes = vxp1.HeaderBytes
	// PackMemberBytes is the fixed width of one VXP1 directory entry.
	PackMemberBytes = vxp1.MemberBytes
	// PackEnvelopeBytes is the combined SJPAGE00 header and trailer overhead.
	PackEnvelopeBytes = vxp1.EnvelopeBytes
	// PackMaxPayloadBytes is the maximum VXP1 payload fitting in PackMaxDecodedBytes.
	PackMaxPayloadBytes = vxp1.MaxPayloadBytes
	// PackMaxMembers is the maximum member count fitting in one VXP1 pack.
	PackMaxMembers = vxp1.MaxMembers

	// InventoryHeaderBytes is the fixed header width of a PagePrimaryExactInventory payload.
	InventoryHeaderBytes = 48
	// InventoryEntryBytes is the fixed width of one inventory PageRef entry.
	InventoryEntryBytes = storeframe.PageRefSize
)

// PackMember aliases vxp1.Member.
type PackMember = vxp1.Member

// PackEncoder aliases vxp1.Encoder.
type PackEncoder = vxp1.Encoder

// PackDecoder aliases vxp1.Decoder.
type PackDecoder = vxp1.Decoder

// PackHasRoom reports whether a pack holding members leaves occupying used bytes
// can accept another leaf of length leaf under a combined leaf budget of leafCap.
func PackHasRoom(members, used, leaf, leafCap int) bool {
	return vxp1.HasRoom(members, used, leaf, leafCap)
}

// PackRoundUp rounds non-negative n up to the next multiple of power-of-two q.
func PackRoundUp(n, q int) (int, bool) {
	return vxp1.RoundUp(n, q)
}

// ValidPackFraming checks the plain VXP1 header invariants without decompressing.
func ValidPackFraming(pack []byte) bool {
	return vxp1.ValidFraming(pack)
}

// EncodePackPage seals one raw or LZ4 VXP1 pack payload in the common SJPAGE00
// envelope without re-decompressing or re-checksumming the decoded frame.
func EncodePackPage(
	dst []byte, storeID [16]byte, generation, logicalID uint64, pack []byte,
) ([]byte, error) {
	if !vxp1.ValidFraming(pack) {
		return nil, fmt.Errorf("%w: exact pack payload", ErrInvalidWrite)
	}
	if len(dst) > vxp1.MaxDecodedBytes || len(pack) > len(dst)-storeframe.PageHeaderSize-storeframe.PageTrailerSize {
		return nil, fmt.Errorf("%w: exact pack extent", ErrInvalidWrite)
	}
	return copyAndSealPage(dst, storeID, generation, logicalID, storeframe.PagePrimaryExactPack, pack)
}

// OpenPackPage validates the SJPAGE00 envelope and opens the pack into decoder.
// Member views follow decoder's borrow lifetime.
func OpenPackPage(
	src []byte, expected storeframe.PageRef, bounds Bounds, decoder *vxp1.Decoder,
) error {
	if decoder == nil || expected.Length > vxp1.MaxDecodedBytes {
		return corrupt("pack reference")
	}
	header, payload, err := openPage(src, expected, storeframe.PagePrimaryExactPack, bounds, "pack")
	if err != nil {
		return err
	}
	return ValidatePackPageLoaded(header, payload, expected, bounds, decoder)
}

// ValidatePackPageLoaded validates an already CRC-verified exact pack payload
// using the caller's prepared decoder.
func ValidatePackPageLoaded(
	header storeframe.PageHeader, payload []byte, expected storeframe.PageRef,
	bounds Bounds, decoder *vxp1.Decoder,
) error {
	if decoder == nil || expected.Length > vxp1.MaxDecodedBytes {
		return corrupt("pack reference")
	}
	if err := checkLoaded(header, payload, expected, storeframe.PagePrimaryExactPack, bounds, "pack"); err != nil {
		return err
	}
	if !header.Matches(bounds.StoreID, expected) {
		return corrupt("pack envelope")
	}
	if err := decoder.Open(payload); err != nil {
		return corrupt("pack payload")
	}
	return nil
}

// InventoryView is one validated page in the authoritative sorted physical pack
// inventory. Each page independently proves sorted, non-overlapping pack refs.
type InventoryView struct {
	payload []byte
	next    storeframe.PageRef
	count   uint32
}

// EncodeInventoryPage seals one sorted, non-overlapping inventory page of pack
// references with an optional next inventory page link.
func EncodeInventoryPage(
	dst []byte, storeID [16]byte, generation, logicalID uint64,
	next storeframe.PageRef, refs []storeframe.PageRef,
) ([]byte, error) {
	payloadBytes := InventoryHeaderBytes + len(refs)*InventoryEntryBytes
	if len(refs) == 0 ||
		payloadBytes > len(dst)-storeframe.PageHeaderSize-storeframe.PageTrailerSize ||
		(next != (storeframe.PageRef{}) && next.Kind != storeframe.PagePrimaryExactInventory) {
		return nil, fmt.Errorf("%w: exact inventory size", ErrInvalidWrite)
	}
	var previousEnd uint64
	for i, ref := range refs {
		if ref.Kind != storeframe.PagePrimaryExactPack ||
			(i != 0 && ref.Offset < previousEnd) ||
			uint64(ref.Length) > ^uint64(0)-ref.Offset {
			return nil, fmt.Errorf("%w: exact inventory order", ErrInvalidWrite)
		}
		previousEnd = ref.Offset + uint64(ref.Length)
	}
	payload, err := storeframe.InitPage(dst, storeframe.PageHeader{
		StoreID: storeID, Generation: generation, LogicalID: logicalID,
		PageSize: uint32(len(dst)), PayloadLength: uint32(payloadBytes),
		Kind: storeframe.PagePrimaryExactInventory,
	})
	if err != nil {
		return nil, err
	}
	binary.LittleEndian.PutUint32(payload[0:], Version)
	binary.LittleEndian.PutUint32(payload[4:], uint32(len(refs)))
	storeframe.EncodePageRef(payload[8:8+storeframe.PageRefSize], next)
	clear(payload[8+storeframe.PageRefSize : InventoryHeaderBytes])
	for i, ref := range refs {
		storeframe.EncodePageRef(payload[InventoryHeaderBytes+i*storeframe.PageRefSize:], ref)
	}
	if _, err := storeframe.SealInitializedPage(dst); err != nil {
		return nil, err
	}
	return dst, nil
}

// OpenInventoryPage validates the SJPAGE00 envelope and returns an InventoryView
// borrowing src.
func OpenInventoryPage(
	src []byte, expected storeframe.PageRef, bounds Bounds,
) (InventoryView, error) {
	header, payload, err := openPage(src, expected, storeframe.PagePrimaryExactInventory, bounds, "inventory")
	if err != nil {
		return InventoryView{}, err
	}
	return openInventoryPagePayload(header, payload, expected, bounds)
}

// ValidateInventoryPageLoaded validates an already CRC-verified exact inventory payload.
func ValidateInventoryPageLoaded(
	header storeframe.PageHeader, payload []byte, expected storeframe.PageRef, bounds Bounds,
) error {
	if err := checkLoaded(header, payload, expected, storeframe.PagePrimaryExactInventory, bounds, "inventory"); err != nil {
		return err
	}
	_, err := openInventoryPagePayload(header, payload, expected, bounds)
	return err
}

func openInventoryPagePayload(
	header storeframe.PageHeader, payload []byte, expected storeframe.PageRef, bounds Bounds,
) (InventoryView, error) {
	if !header.Matches(bounds.StoreID, expected) ||
		len(payload) < InventoryHeaderBytes ||
		binary.LittleEndian.Uint32(payload) != Version ||
		!storeframe.AllZero(payload[8+storeframe.PageRefSize:InventoryHeaderBytes]) {
		return InventoryView{}, corrupt("inventory envelope")
	}
	count := binary.LittleEndian.Uint32(payload[4:])
	if count == 0 || uint64(InventoryHeaderBytes)+uint64(count)*storeframe.PageRefSize != uint64(len(payload)) {
		return InventoryView{}, corrupt("inventory count")
	}
	if !storeframe.PageRefReservedZero(payload[8 : 8+storeframe.PageRefSize]) {
		return InventoryView{}, corrupt("inventory next")
	}
	next := storeframe.DecodePageRef(payload[8 : 8+storeframe.PageRefSize])
	if next != (storeframe.PageRef{}) &&
		(!bounds.ValidRef(next, storeframe.PagePrimaryExactInventory) ||
			next.Offset == expected.Offset || next.LogicalID == expected.LogicalID) {
		return InventoryView{}, corrupt("inventory next")
	}
	view := InventoryView{payload: payload, next: next, count: count}
	var previousEnd uint64
	for i := uint32(0); i < count; i++ {
		ref, ok := view.Entry(i)
		if !ok || !bounds.ValidRef(ref, storeframe.PagePrimaryExactPack) ||
			(i != 0 && ref.Offset < previousEnd) {
			return InventoryView{}, corrupt("inventory order")
		}
		previousEnd = ref.Offset + uint64(ref.Length)
	}
	return view, nil
}

// Len returns the number of pack entries in v.
func (v InventoryView) Len() int { return int(v.count) }

// Next returns the next inventory page reference, or the zero PageRef at the tail.
func (v InventoryView) Next() storeframe.PageRef { return v.next }

// Entry returns the i-th pack reference in sorted offset order.
func (v InventoryView) Entry(i uint32) (storeframe.PageRef, bool) {
	if i >= v.count {
		return storeframe.PageRef{}, false
	}
	refBytes := v.payload[InventoryHeaderBytes+int(i)*storeframe.PageRefSize:]
	if !storeframe.PageRefReservedZero(refBytes[:storeframe.PageRefSize]) {
		return storeframe.PageRef{}, false
	}
	ref := storeframe.DecodePageRef(refBytes[:storeframe.PageRefSize])
	if ref.Kind != storeframe.PagePrimaryExactPack || ref.Length == 0 || uint64(ref.Length) > ^uint64(0)-ref.Offset {
		return storeframe.PageRef{}, false
	}
	return ref, true
}
