package primaryleaf

// CommonPrimaryUnifiedReplacement is one final same-key overlay value offered
// to the native checkpoint patcher. Key and Value are borrowed for the
// call; Slot is the posting-stable slot already owned by the key.
//
// Stamp is the row's new version. It must be nonzero exactly when the leaf is
// a stamped compact stripe; a same-value rewrite with a new stamp still
// patches the stamp section.
type CommonPrimaryUnifiedReplacement struct {
	Key         []byte
	Value       []byte
	Stamp       RowStamp
	ScalarPatch CommonPrimaryUnifiedScalarPatch
	Slot        uint8
}

const commonPrimaryUnifiedScalarPatchValid = uint8(1 << 7)

// CommonPrimaryUnifiedScalarPatch is a compact, opaque admission certificate
// for either an exact admitted templated row or one dictionary-neutral scalar
// replacement in that row. Its six bytes fit the existing tail padding in a
// durable overlay record. canonicalOffset and canonicalLength always name the
// replacement spelling. The other coordinates are leaf-class-specific: a
// compact stripe records the changed hole ordinal and old scalar spelling
// length. The high bit of bodyLength is the validity bit.
type CommonPrimaryUnifiedScalarPatch struct {
	bodyOffset      uint16
	canonicalOffset uint16
	bodyLength      uint8
	canonicalLength uint8
}

// NewCommonPrimaryUnifiedScalarPatch constructs a validated scalar-patch
// certificate with the validity bit set.
func NewCommonPrimaryUnifiedScalarPatch(
	bodyOffset, canonicalOffset uint16,
	oldBodyLength, canonicalLength uint8,
) CommonPrimaryUnifiedScalarPatch {
	return CommonPrimaryUnifiedScalarPatch{
		bodyOffset:      bodyOffset,
		canonicalOffset: canonicalOffset,
		bodyLength:      (oldBodyLength &^ commonPrimaryUnifiedScalarPatchValid) | commonPrimaryUnifiedScalarPatchValid,
		canonicalLength: canonicalLength,
	}
}

// Valid reports whether c carries the validity bit.
func (c CommonPrimaryUnifiedScalarPatch) Valid() bool {
	return c.bodyLength&commonPrimaryUnifiedScalarPatchValid != 0
}

// Exact reports whether c certifies an exact unchanged templated row.
func (c CommonPrimaryUnifiedScalarPatch) Exact() bool {
	return c.Valid() &&
		c.bodyLength == commonPrimaryUnifiedScalarPatchValid &&
		c.bodyOffset == 0 && c.canonicalOffset == 0 &&
		c.canonicalLength == 0
}

// BodyOffset returns the body offset or hole ordinal recorded in c.
func (c CommonPrimaryUnifiedScalarPatch) BodyOffset() uint16 {
	return c.bodyOffset
}

// CanonicalOffset returns the canonical byte offset recorded in c.
func (c CommonPrimaryUnifiedScalarPatch) CanonicalOffset() uint16 {
	return c.canonicalOffset
}

// CanonicalLength returns the canonical replacement length recorded in c.
func (c CommonPrimaryUnifiedScalarPatch) CanonicalLength() uint8 {
	return c.canonicalLength
}

// OldBodyLength returns the prior token/scalar byte length without the validity bit.
func (c CommonPrimaryUnifiedScalarPatch) OldBodyLength() int {
	return int(c.bodyLength &^ commonPrimaryUnifiedScalarPatchValid)
}

// CanonicalIntRenderedLen returns the exact decimal byte length of value
// formatted as a canonical JSON integer (including leading '-' when negative).
func CanonicalIntRenderedLen(value int64) int {
	sign := 0
	var magnitude uint64
	if value < 0 {
		sign = 1
		magnitude = uint64(-(value + 1)) + 1
	} else {
		magnitude = uint64(value)
	}
	digits := 1
	for magnitude >= 10 {
		magnitude /= 10
		digits++
	}
	return sign + digits
}

// ZigzagVarintLen is the encoded byte length of AppendZigzagVarint(v).
func ZigzagVarintLen(v int64) int {
	u := uint64(v)<<1 ^ uint64(v>>63)
	n := 1
	for u >= 0x80 {
		u >>= 7
		n++
	}
	return n
}

// ScalarPatchValueClass classifies one changed canonical hole in one pass.
// Scalar is exactly the dictionary-neutral int/bool/null set; cost is its
// admitted non-dictionary token width.
func ScalarPatchValueClass(value []byte) (cost int, scalar bool) {
	switch len(value) {
	case 4:
		if string(value) == "true" || string(value) == "null" {
			return 1, true
		}
	case 5:
		if string(value) == "false" {
			return 1, true
		}
	}
	if integer, ok := CanonicalIntValue(value); ok {
		return 1 + ZigzagVarintLen(integer), true
	}
	if len(value) <= unifiedTokenShortMax {
		return 1 + len(value), false
	}
	return 1 + TokenUvarintLen(uint32(len(value))) + len(value), false
}

// PrimaryPatchValueDelta is one dictionary-eligible spelling whose frequency
// a replacement changes.
type PrimaryPatchValueDelta struct {
	Value string
	Delta int
}
