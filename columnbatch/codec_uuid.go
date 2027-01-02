package columnbatch

import (
	"bytes"
	"encoding/binary"
	"math/bits"
)

// EncUUID wire format for TypeBytes RFC-4122 canonical 36-char ASCII UUIDs:
//
//	byte 0: case flag (uuidFlagAllLower=0, uuidFlagAllUpper=1, uuidFlagMixedCase=2)
//	optional ceil(nonNull/8)-byte uppercase-row bitmask (present iff flag == uuidFlagMixedCase;
//	  bit k = 1 iff non-null row k contains uppercase hex letters; unused tail bits MUST be 0)
//	nonNull * 16 raw UUID bytes (big-endian hi/lo).
//
// Each row must be all-lowercase or all-uppercase hex (digits-only rows have no
// case bits and match either case); mixed case within a single row declines
// EncUUID so decode round-trips 100% byte-for-byte identically.
const (
	uuidTextLen       = 36
	uuidRawLen        = 16
	uuidFlagAllLower  = uint8(0)
	uuidFlagAllUpper  = uint8(1)
	uuidFlagMixedCase = uint8(2)

	uuidHexLower = "0123456789abcdef"
	uuidHexUpper = "0123456789ABCDEF"

	uuidLUTLower = uint8(0x10)
	uuidLUTUpper = uint8(0x20)
	uuidLUTBad   = uint8(0x80)
)

var uuidHexLUT = func() [256]uint8 {
	var t [256]uint8
	for i := range t {
		t[i] = uuidLUTBad
	}
	for c := '0'; c <= '9'; c++ {
		t[c] = uint8(c - '0')
	}
	for c := 'a'; c <= 'f'; c++ {
		t[c] = uuidLUTLower | uint8(c-'a'+10)
	}
	for c := 'A'; c <= 'F'; c++ {
		t[c] = uuidLUTUpper | uint8(c-'A'+10)
	}
	return t
}()

func looksLikeUUIDShape(b []byte) bool {
	return len(b) == uuidTextLen && b[8] == '-' && b[13] == '-' && b[18] == '-' && b[23] == '-'
}

// parseUUIDCanonical parses a 36-char canonical RFC-4122 UUID into big-endian
// (hi, lo) uint64s plus whether lowercase / uppercase hex letters were seen.
// Returns ok=false if b is invalid or contains mixed case within the row.
func parseUUIDCanonical(b []byte) (hi, lo uint64, hasLower, hasUpper, ok bool) {
	if len(b) != uuidTextLen || b[8] != '-' || b[13] != '-' || b[18] != '-' || b[23] != '-' {
		return 0, 0, false, false, false
	}
	_ = b[35]
	d0 := uuidHexLUT[b[0]]
	d1 := uuidHexLUT[b[1]]
	d2 := uuidHexLUT[b[2]]
	d3 := uuidHexLUT[b[3]]
	d4 := uuidHexLUT[b[4]]
	d5 := uuidHexLUT[b[5]]
	d6 := uuidHexLUT[b[6]]
	d7 := uuidHexLUT[b[7]]
	flags := d0 | d1 | d2 | d3 | d4 | d5 | d6 | d7
	hi = uint64(d0&0xF)<<60 | uint64(d1&0xF)<<56 | uint64(d2&0xF)<<52 | uint64(d3&0xF)<<48 |
		uint64(d4&0xF)<<44 | uint64(d5&0xF)<<40 | uint64(d6&0xF)<<36 | uint64(d7&0xF)<<32

	d8 := uuidHexLUT[b[9]]
	d9 := uuidHexLUT[b[10]]
	d10 := uuidHexLUT[b[11]]
	d11 := uuidHexLUT[b[12]]
	flags |= d8 | d9 | d10 | d11
	hi |= uint64(d8&0xF)<<28 | uint64(d9&0xF)<<24 | uint64(d10&0xF)<<20 | uint64(d11&0xF)<<16

	d12 := uuidHexLUT[b[14]]
	d13 := uuidHexLUT[b[15]]
	d14 := uuidHexLUT[b[16]]
	d15 := uuidHexLUT[b[17]]
	flags |= d12 | d13 | d14 | d15
	hi |= uint64(d12&0xF)<<12 | uint64(d13&0xF)<<8 | uint64(d14&0xF)<<4 | uint64(d15&0xF)

	d16 := uuidHexLUT[b[19]]
	d17 := uuidHexLUT[b[20]]
	d18 := uuidHexLUT[b[21]]
	d19 := uuidHexLUT[b[22]]
	flags |= d16 | d17 | d18 | d19
	lo = uint64(d16&0xF)<<60 | uint64(d17&0xF)<<56 | uint64(d18&0xF)<<52 | uint64(d19&0xF)<<48

	d20 := uuidHexLUT[b[24]]
	d21 := uuidHexLUT[b[25]]
	d22 := uuidHexLUT[b[26]]
	d23 := uuidHexLUT[b[27]]
	d24 := uuidHexLUT[b[28]]
	d25 := uuidHexLUT[b[29]]
	d26 := uuidHexLUT[b[30]]
	d27 := uuidHexLUT[b[31]]
	d28 := uuidHexLUT[b[32]]
	d29 := uuidHexLUT[b[33]]
	d30 := uuidHexLUT[b[34]]
	d31 := uuidHexLUT[b[35]]
	flags |= d20 | d21 | d22 | d23 | d24 | d25 | d26 | d27 | d28 | d29 | d30 | d31
	lo |= uint64(d20&0xF)<<44 | uint64(d21&0xF)<<40 | uint64(d22&0xF)<<36 | uint64(d23&0xF)<<32 |
		uint64(d24&0xF)<<28 | uint64(d25&0xF)<<24 | uint64(d26&0xF)<<20 | uint64(d27&0xF)<<16 |
		uint64(d28&0xF)<<12 | uint64(d29&0xF)<<8 | uint64(d30&0xF)<<4 | uint64(d31&0xF)

	if flags&uuidLUTBad != 0 || flags&(uuidLUTLower|uuidLUTUpper) == (uuidLUTLower|uuidLUTUpper) {
		return 0, 0, false, false, false
	}
	return hi, lo, flags&uuidLUTLower != 0, flags&uuidLUTUpper != 0, true
}

func formatUUIDCanonical(dst []byte, hi, lo uint64, isUpper bool) {
	tbl := uuidHexLower
	if isUpper {
		tbl = uuidHexUpper
	}
	_ = dst[35]
	dst[0] = tbl[(hi>>60)&0xF]
	dst[1] = tbl[(hi>>56)&0xF]
	dst[2] = tbl[(hi>>52)&0xF]
	dst[3] = tbl[(hi>>48)&0xF]
	dst[4] = tbl[(hi>>44)&0xF]
	dst[5] = tbl[(hi>>40)&0xF]
	dst[6] = tbl[(hi>>36)&0xF]
	dst[7] = tbl[(hi>>32)&0xF]
	dst[8] = '-'
	dst[9] = tbl[(hi>>28)&0xF]
	dst[10] = tbl[(hi>>24)&0xF]
	dst[11] = tbl[(hi>>20)&0xF]
	dst[12] = tbl[(hi>>16)&0xF]
	dst[13] = '-'
	dst[14] = tbl[(hi>>12)&0xF]
	dst[15] = tbl[(hi>>8)&0xF]
	dst[16] = tbl[(hi>>4)&0xF]
	dst[17] = tbl[hi&0xF]
	dst[18] = '-'
	dst[19] = tbl[(lo>>60)&0xF]
	dst[20] = tbl[(lo>>56)&0xF]
	dst[21] = tbl[(lo>>52)&0xF]
	dst[22] = tbl[(lo>>48)&0xF]
	dst[23] = '-'
	dst[24] = tbl[(lo>>44)&0xF]
	dst[25] = tbl[(lo>>40)&0xF]
	dst[26] = tbl[(lo>>36)&0xF]
	dst[27] = tbl[(lo>>32)&0xF]
	dst[28] = tbl[(lo>>28)&0xF]
	dst[29] = tbl[(lo>>24)&0xF]
	dst[30] = tbl[(lo>>20)&0xF]
	dst[31] = tbl[(lo>>16)&0xF]
	dst[32] = tbl[(lo>>12)&0xF]
	dst[33] = tbl[(lo>>8)&0xF]
	dst[34] = tbl[(lo>>4)&0xF]
	dst[35] = tbl[lo&0xF]
}

// FormatUUIDInto appends the canonical 36-byte RFC-4122 ASCII representation of
// (hi, lo) in lower or upper case onto dst with zero allocations when dst has cap.
func FormatUUIDInto(dst []byte, hi, lo uint64, upper bool) []byte {
	start := len(dst)
	if cap(dst)-start >= uuidTextLen {
		dst = dst[:start+uuidTextLen]
	} else {
		var buf [uuidTextLen]byte
		formatUUIDCanonical(buf[:], hi, lo, upper)
		return append(dst, buf[:]...)
	}
	formatUUIDCanonical(dst[start:start+uuidTextLen], hi, lo, upper)
	return dst
}

func formatUUIDFromRaw(dst, raw []byte, isUpper bool) {
	hi := binary.BigEndian.Uint64(raw[0:8])
	lo := binary.BigEndian.Uint64(raw[8:16])
	formatUUIDCanonical(dst, hi, lo, isUpper)
}

func (e *StripeEncoder) tryEncodeUUID(col *Column, rows int, sizeLimit int) ([]byte, bool) {
	refs := col.Refs[:rows]
	arena := col.Arena
	hasNulls := col.hasNulls
	nulls := col.Nulls

	nonNull := countNonNullFromNulls(nulls, hasNulls, rows)
	if nonNull == 0 {
		return nil, false
	}
	minNeed := 1 + nonNull*uuidRawLen
	if minNeed >= sizeLimit {
		return nil, false
	}
	maxMaskLen := (nonNull + 7) >> 3
	scratchNeed := minNeed + maxMaskLen
	if cap(e.uuidScratch) < scratchNeed {
		e.uuidScratch = make([]byte, scratchNeed)
	} else {
		e.uuidScratch = e.uuidScratch[:scratchNeed]
	}
	out := e.uuidScratch
	mask := out[1 : 1+maxMaskLen]
	clear(mask)
	rawStart := 1 + maxMaskLen
	rawOff := rawStart

	anyLower := false
	anyUpper := false
	k := 0
	for i := 0; i < rows; i++ {
		if hasNulls && (nulls[i>>6]>>(uint(i)&63))&1 != 0 {
			continue
		}
		ref := refs[i]
		off := int(ref >> refOffBits)
		l := int(ref & refLenMask)
		hi, lo, hl, hu, ok := parseUUIDCanonical(arena[off : off+l])
		if !ok {
			return nil, false
		}
		if hl {
			anyLower = true
		}
		if hu {
			anyUpper = true
			mask[k>>3] |= 1 << uint(k&7)
		}
		binary.BigEndian.PutUint64(out[rawOff:rawOff+8], hi)
		binary.BigEndian.PutUint64(out[rawOff+8:rawOff+16], lo)
		rawOff += uuidRawLen
		k++
	}
	if anyLower && anyUpper {
		if scratchNeed >= sizeLimit {
			return nil, false
		}
		out[0] = uuidFlagMixedCase
		return out[:scratchNeed], true
	}
	if anyUpper {
		out[0] = uuidFlagAllUpper
	} else {
		out[0] = uuidFlagAllLower
	}
	copy(out[1:], out[rawStart:rawOff])
	return out[:minNeed], true
}

// UUIDCaseFlag identifies the ASCII hex letter-case encoding of an EncUUID column.
type UUIDCaseFlag uint8

const (
	UUIDCaseAllLower  UUIDCaseFlag = UUIDCaseFlag(uuidFlagAllLower)
	UUIDCaseAllUpper  UUIDCaseFlag = UUIDCaseFlag(uuidFlagAllUpper)
	UUIDCaseMixedCase UUIDCaseFlag = UUIDCaseFlag(uuidFlagMixedCase)
)

// UUIDView exposes zero-copy access to a validated EncUUID column inside a
// VerifiedStripe. Raw holds NonNull*16 big-endian UUID bytes (hi:8, lo:8).
// All byte slices borrow the immutable stripe backing buffer.
type UUIDView struct {
	Rows     int
	NonNull  int
	Flag     UUIDCaseFlag
	HasNulls bool
	AllNull  bool
	NullData []byte // raw LE uint64 null words when HasNulls && !AllNull
	Mask     []byte // ceil(NonNull/8) bytes when Flag == UUIDCaseMixedCase (bit k = uppercase)
	Raw      []byte // NonNull * 16 raw big-endian UUID bytes
}

// Clear drops all borrowed slices from v.
func (v *UUIDView) Clear() { *v = UUIDView{} }

// IsNull reports whether physical row is null.
func (v *UUIDView) IsNull(row int) bool {
	if v.AllNull {
		return true
	}
	if !v.HasNulls {
		return false
	}
	word := binary.LittleEndian.Uint64(v.NullData[(row>>6)*8 : (row>>6)*8+8])
	return (word>>(uint(row)&63))&1 != 0
}

// IsUpperAt reports whether non-null entry nonNullIdx uses uppercase hex letters.
func (v *UUIDView) IsUpperAt(nonNullIdx int) bool {
	switch v.Flag {
	case UUIDCaseAllUpper:
		return true
	case UUIDCaseMixedCase:
		return (v.Mask[nonNullIdx>>3]>>uint(nonNullIdx&7))&1 != 0
	default:
		return false
	}
}

// UUIDAt returns the big-endian (hi, lo) uint64 pair for non-null entry nonNullIdx.
func (v *UUIDView) UUIDAt(nonNullIdx int) (hi, lo uint64) {
	off := nonNullIdx * uuidRawLen
	return binary.BigEndian.Uint64(v.Raw[off : off+8]), binary.BigEndian.Uint64(v.Raw[off+8 : off+16])
}

// FormatUUIDAtInto appends the canonical 36-byte RFC-4122 ASCII UUID for
// non-null entry nonNullIdx onto dst, preserving exact lower/upper/mixed case.
// Zero allocations when dst has >= 36 bytes of spare capacity.
func (v *UUIDView) FormatUUIDAtInto(dst []byte, nonNullIdx int) ([]byte, error) {
	if v == nil || nonNullIdx < 0 || nonNullIdx >= v.NonNull {
		return dst, ErrBoundsExceeded
	}
	hi, lo := v.UUIDAt(nonNullIdx)
	return FormatUUIDInto(dst, hi, lo, v.IsUpperAt(nonNullIdx)), nil
}

// OpenUUIDView binds a validated EncUUID column from an already-verified stripe
// into dst with zero allocations and without re-running CRC32C.
// Returns (false, nil) when colIdx is not a TypeBytes EncUUID column.
// Fails closed with ErrColUnverified / ErrBoundsExceeded / ErrInvalidBatch if
// colIdx has not been CRC-verified on vs, or ErrCorruptStream on malformed payload.
func (vs *VerifiedStripe) OpenUUIDView(colIdx int, dst *UUIDView) (bool, error) {
	if dst == nil {
		return false, ErrInvalidBatch
	}
	*dst = UUIDView{}
	if err := vs.checkColVerified(colIdx); err != nil {
		return false, err
	}
	ci := vs.column(colIdx)
	if ci.colType != TypeBytes || ci.enc != EncUUID {
		return false, nil
	}
	if ci.rows == 0 || ci.allNull {
		*dst = UUIDView{
			Rows:     ci.rows,
			HasNulls: ci.hasNulls,
			AllNull:  ci.allNull,
			NullData: ci.nullData,
		}
		return true, nil
	}
	nonNull := int(ci.nonNullInRange(0, ci.rows))
	pv, err := parseUUIDMeta(ci.data, nonNull)
	if err != nil {
		return false, err
	}
	*dst = UUIDView{
		Rows:     ci.rows,
		NonNull:  pv.nonNull,
		Flag:     UUIDCaseFlag(pv.flag),
		HasNulls: ci.hasNulls,
		AllNull:  false,
		NullData: ci.nullData,
		Mask:     pv.mask[:len(pv.mask):len(pv.mask)],
		Raw:      pv.raw[:len(pv.raw):len(pv.raw)],
	}
	return true, nil
}

type uuidPayloadView struct {
	flag    uint8
	nonNull int
	mask    []byte
	raw     []byte
}

func parseUUIDMeta(data []byte, nonNull int) (uuidPayloadView, error) {
	var v uuidPayloadView
	if nonNull <= 0 || len(data) < 1 {
		return v, ErrCorruptStream
	}
	flag := data[0]
	if flag > uuidFlagMixedCase {
		return v, ErrCorruptStream
	}
	maskLen := 0
	if flag == uuidFlagMixedCase {
		maskLen = (nonNull + 7) >> 3
	}
	want := uint64(1) + uint64(maskLen) + uint64(nonNull)*uuidRawLen
	if want != uint64(len(data)) {
		return v, ErrCorruptStream
	}
	var mask []byte
	if maskLen > 0 {
		mask = data[1 : 1+maskLen]
		if rem := nonNull & 7; rem != 0 {
			allow := byte((1 << uint(rem)) - 1)
			if mask[maskLen-1]&^allow != 0 {
				return v, ErrCorruptStream
			}
		}
	}
	return uuidPayloadView{
		flag:    flag,
		nonNull: nonNull,
		mask:    mask,
		raw:     data[1+maskLen:],
	}, nil
}

func (v uuidPayloadView) isUpperAt(k int) bool {
	switch v.flag {
	case uuidFlagAllUpper:
		return true
	case uuidFlagMixedCase:
		return (v.mask[k>>3]>>uint(k&7))&1 != 0
	default:
		return false
	}
}

func countNonNullFromNulls(nulls []uint64, hasNulls bool, rows int) int {
	if !hasNulls {
		return rows
	}
	nonNull := rows
	for _, w := range nulls {
		nonNull -= bits.OnesCount64(w)
	}
	return nonNull
}

func countNonNullFromRaw(nullData []byte, hasNulls bool, rows int) int {
	if !hasNulls {
		return rows
	}
	nw := NullWords(rows)
	nonNull := rows
	for w := 0; w < nw; w++ {
		word := binary.LittleEndian.Uint64(nullData[w*8 : w*8+8])
		if w == nw-1 && (rows&63) != 0 {
			word &= (uint64(1) << uint(rows&63)) - 1
		}
		nonNull -= bits.OnesCount64(word)
	}
	return nonNull
}

func countNonNullBefore(nullData []byte, hasNulls bool, rowIdx int) int {
	if !hasNulls {
		return rowIdx
	}
	fullWords := rowIdx >> 6
	nulls := 0
	for w := 0; w < fullWords; w++ {
		word := binary.LittleEndian.Uint64(nullData[w*8 : w*8+8])
		nulls += bits.OnesCount64(word)
	}
	if rem := uint(rowIdx & 63); rem != 0 {
		word := binary.LittleEndian.Uint64(nullData[fullWords*8 : fullWords*8+8])
		word &= (uint64(1) << rem) - 1
		nulls += bits.OnesCount64(word)
	}
	return rowIdx - nulls
}

func (col *Column) decodeUUIDColumn(rows int, data []byte) error {
	col.DictRefs = col.DictRefs[:0]
	col.DictCodes = col.DictCodes[:0]
	nonNull := countNonNullFromNulls(col.Nulls, col.hasNulls, rows)
	v, err := parseUUIDMeta(data, nonNull)
	if err != nil {
		return err
	}
	if uint64(nonNull)*uuidTextLen > stripeMaxArenaSize {
		return ErrBoundsExceeded
	}
	col.resizeRefs(rows)
	col.resizeArena(nonNull * uuidTextLen)
	k := 0
	for i := 0; i < rows; i++ {
		if col.hasNulls && (col.Nulls[i>>6]>>(uint(i)&63))&1 != 0 {
			col.Refs[i] = 0
			continue
		}
		aOff := k * uuidTextLen
		formatUUIDFromRaw(col.Arena[aOff:aOff+uuidTextLen], v.raw[k*uuidRawLen:(k+1)*uuidRawLen], v.isUpperAt(k))
		col.Refs[i] = PackRef(aOff, uuidTextLen)
		k++
	}
	return nil
}

func (col *Column) decodeUUIDRow(colFlags uint8, fullPayload []byte, rows, rowIdx int, data []byte) error {
	hasNulls := colFlags == 0
	var nullData []byte
	if hasNulls {
		nullData = fullPayload[:NullWords(rows)*8]
	}
	nonNull := countNonNullFromRaw(nullData, hasNulls, rows)
	v, err := parseUUIDMeta(data, nonNull)
	if err != nil {
		return err
	}
	k := countNonNullBefore(nullData, hasNulls, rowIdx)
	if k < 0 || k >= nonNull {
		return ErrCorruptStream
	}
	var buf [uuidTextLen]byte
	formatUUIDFromRaw(buf[:], v.raw[k*uuidRawLen:(k+1)*uuidRawLen], v.isUpperAt(k))
	col.AppendBytes(buf[:])
	return nil
}

func (col *Column) decodeSelectedUUID(rows int, sel []uint32, hasNulls bool, nullData, data []byte) error {
	nonNull := countNonNullFromRaw(nullData, hasNulls, rows)
	v, err := parseUUIDMeta(data, nonNull)
	if err != nil {
		return err
	}
	var buf [uuidTextLen]byte
	arena := col.Arena[:0]
	// Track running non-null index monotonically across strictly ascending sel.
	prevRow := 0
	k := 0
	for i, rU32 := range sel {
		r := int(rU32)
		if hasNulls {
			k += countNonNullRange(nullData, prevRow, r)
		} else {
			k = r
		}
		prevRow = r
		if selRowIsNull(hasNulls, nullData, r) {
			col.markSelNull(i)
			col.Refs[i] = 0
			continue
		}
		if k >= nonNull {
			return ErrCorruptStream
		}
		formatUUIDFromRaw(buf[:], v.raw[k*uuidRawLen:(k+1)*uuidRawLen], v.isUpperAt(k))
		start := len(arena)
		arena = append(arena, buf[:]...)
		col.Refs[i] = PackRef(start, uuidTextLen)
		k++
		prevRow = r + 1
	}
	col.Arena = arena
	return nil
}

func countNonNullRange(nullData []byte, start, end int) int {
	if start >= end {
		return 0
	}
	var nulls int
	pos := start
	for pos < end {
		w := pos >> 6
		lo := uint(pos & 63)
		rem := 64 - int(lo)
		take := end - pos
		if take > rem {
			take = rem
		}
		nullW := binary.LittleEndian.Uint64(nullData[w*8:w*8+8]) >> lo
		if take < 64 {
			nullW &= (uint64(1) << uint(take)) - 1
		}
		nulls += bits.OnesCount64(nullW)
		pos += take
	}
	return (end - start) - nulls
}

func (ci *stripeColInfo) matchUUIDEq(needle []byte, dst []uint32) ([]uint32, bool, error) {
	nonNull := int(ci.nonNullInRange(0, ci.rows))
	v, err := parseUUIDMeta(ci.data, nonNull)
	if err != nil {
		return dst, false, err
	}
	tHi, tLo, hasLower, hasUpper, ok := parseUUIDCanonical(needle)
	if !ok {
		return dst, true, nil
	}
	// If target has only digits (!hasLower && !hasUpper), any case flag matches.
	anyCase := !hasLower && !hasUpper
	if !anyCase {
		if v.flag == uuidFlagAllLower && hasUpper {
			return dst, true, nil
		}
		if v.flag == uuidFlagAllUpper && hasLower {
			return dst, true, nil
		}
	}
	var target [uuidRawLen]byte
	binary.BigEndian.PutUint64(target[0:8], tHi)
	binary.BigEndian.PutUint64(target[8:16], tLo)
	w0 := binary.NativeEndian.Uint64(target[0:8])
	w1 := binary.NativeEndian.Uint64(target[8:16])
	raw := v.raw
	checkCase := !anyCase && v.flag == uuidFlagMixedCase
	if !ci.hasNulls {
		k := 0
		if !checkCase {
			for ; k+1 < nonNull; k += 2 {
				p := raw[k*uuidRawLen : (k+2)*uuidRawLen]
				if binary.NativeEndian.Uint64(p[0:8]) == w0 &&
					binary.NativeEndian.Uint64(p[8:16]) == w1 {
					dst = append(dst, uint32(k))
				}
				if binary.NativeEndian.Uint64(p[16:24]) == w0 &&
					binary.NativeEndian.Uint64(p[24:32]) == w1 {
					dst = append(dst, uint32(k+1))
				}
			}
			if k < nonNull {
				p := raw[k*uuidRawLen : (k+1)*uuidRawLen]
				if binary.NativeEndian.Uint64(p[0:8]) == w0 &&
					binary.NativeEndian.Uint64(p[8:16]) == w1 {
					dst = append(dst, uint32(k))
				}
			}
		} else {
			for ; k+1 < nonNull; k += 2 {
				p := raw[k*uuidRawLen : (k+2)*uuidRawLen]
				if binary.NativeEndian.Uint64(p[0:8]) == w0 &&
					binary.NativeEndian.Uint64(p[8:16]) == w1 &&
					v.isUpperAt(k) == hasUpper {
					dst = append(dst, uint32(k))
				}
				if binary.NativeEndian.Uint64(p[16:24]) == w0 &&
					binary.NativeEndian.Uint64(p[24:32]) == w1 &&
					v.isUpperAt(k+1) == hasUpper {
					dst = append(dst, uint32(k+1))
				}
			}
			if k < nonNull {
				p := raw[k*uuidRawLen : (k+1)*uuidRawLen]
				if binary.NativeEndian.Uint64(p[0:8]) == w0 &&
					binary.NativeEndian.Uint64(p[8:16]) == w1 &&
					v.isUpperAt(k) == hasUpper {
					dst = append(dst, uint32(k))
				}
			}
		}
		return dst, true, nil
	}
	k := 0
	for pos := 0; pos < ci.rows; pos += 64 {
		bRows := min(ci.rows-pos, 64)
		valid := ^ci.nullWord(pos>>6, bRows)
		if bRows < 64 {
			valid &= (uint64(1) << uint(bRows)) - 1
		}
		for valid != 0 {
			bit := bits.TrailingZeros64(valid)
			valid &= valid - 1
			p := raw[k*uuidRawLen : (k+1)*uuidRawLen]
			if binary.NativeEndian.Uint64(p[0:8]) == w0 &&
				binary.NativeEndian.Uint64(p[8:16]) == w1 {
				if !checkCase || v.isUpperAt(k) == hasUpper {
					dst = append(dst, uint32(pos+bit))
				}
			}
			k++
		}
	}
	return dst, true, nil
}

// uuidBound describes a monotonic threshold in big-endian (hi, lo) space for
// canonical UUIDs of a fixed letter case (isUpper).
type uuidBound struct {
	hi, lo     uint64
	includeEq  bool
	impossible bool
	allMatch   bool
}

func cmpU128(aHi, aLo, bHi, bLo uint64) int {
	if aHi != bHi {
		if aHi < bHi {
			return -1
		}
		return 1
	}
	if aLo != bLo {
		if aLo < bLo {
			return -1
		}
		return 1
	}
	return 0
}

func setUUIDNibble(hi, lo uint64, idx int, nib uint64) (uint64, uint64) {
	if idx < 16 {
		shift := uint((15 - idx) * 4)
		hi |= nib << shift
	} else {
		shift := uint((31 - idx) * 4)
		lo |= nib << shift
	}
	return hi, lo
}

func addUUIDPrefix(hi, lo uint64, nibsDone int) (uint64, uint64, bool) {
	if nibsDone == 0 {
		return 0, 0, false
	}
	if nibsDone <= 16 {
		shift := uint((16 - nibsDone) * 4)
		inc := uint64(1) << shift
		nh := hi + inc
		if nh < hi {
			return 0, 0, false
		}
		return nh, 0, true
	}
	shift := uint((32 - nibsDone) * 4)
	inc := uint64(1) << shift
	nl := lo + inc
	if nl < lo {
		nh := hi + 1
		if nh < hi {
			return 0, 0, false
		}
		return nh, 0, true
	}
	return hi, nl, true
}

func subUUIDPrefix(hi, lo uint64, nibsDone int) (uint64, uint64, bool) {
	if nibsDone == 0 {
		return 0, 0, false
	}
	// Fill remaining nibbles with 0xF after decrementing the committed prefix.
	var fillLo uint64 = ^uint64(0)
	var fillHi uint64
	if nibsDone <= 16 {
		shift := uint((16 - nibsDone) * 4)
		dec := uint64(1) << shift
		if hi < dec {
			return 0, 0, false
		}
		hi -= dec
		fillHi = dec - 1
		return hi | fillHi, fillLo, true
	}
	shift := uint((32 - nibsDone) * 4)
	dec := uint64(1) << shift
	if lo < dec {
		if hi == 0 {
			return 0, 0, false
		}
		hi--
	}
	lo -= dec
	fillLo = dec - 1
	return hi, lo | fillLo, true
}

// computeUUIDLowerBound computes the exact (hi, lo) threshold matching
// uuid(isUpper, x) >= target (or > target when strict is true).
func computeUUIDLowerBound(target []byte, isUpper, strict bool) uuidBound {
	if len(target) == 0 {
		return uuidBound{allMatch: true}
	}
	tbl := uuidHexLower
	if isUpper {
		tbl = uuidHexUpper
	}
	var hi, lo uint64
	nibs := 0
	for i := 0; i < uuidTextLen; i++ {
		if i == len(target) {
			return uuidBound{hi: hi, lo: lo, includeEq: true}
		}
		b := target[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if b < '-' {
				return uuidBound{hi: hi, lo: lo, includeEq: true}
			}
			if b > '-' {
				nh, nl, ok := addUUIDPrefix(hi, lo, nibs)
				if !ok {
					return uuidBound{impossible: true}
				}
				return uuidBound{hi: nh, lo: nl, includeEq: true}
			}
			continue
		}
		// Find smallest nibble n in 0..15 with tbl[n] >= b.
		found := -1
		for n := 0; n < 16; n++ {
			if tbl[n] >= b {
				found = n
				break
			}
		}
		if found < 0 {
			nh, nl, ok := addUUIDPrefix(hi, lo, nibs)
			if !ok {
				return uuidBound{impossible: true}
			}
			return uuidBound{hi: nh, lo: nl, includeEq: true}
		}
		hi, lo = setUUIDNibble(hi, lo, nibs, uint64(found))
		nibs++
		if tbl[found] > b {
			return uuidBound{hi: hi, lo: lo, includeEq: true}
		}
	}
	if len(target) > uuidTextLen {
		return uuidBound{hi: hi, lo: lo, includeEq: false}
	}
	return uuidBound{hi: hi, lo: lo, includeEq: !strict}
}

// computeUUIDUpperBound computes the exact (hi, lo) threshold matching
// uuid(isUpper, x) <= target (or < target when strict is true).
func computeUUIDUpperBound(target []byte, isUpper, strict bool) uuidBound {
	if len(target) == 0 {
		return uuidBound{impossible: true}
	}
	tbl := uuidHexLower
	if isUpper {
		tbl = uuidHexUpper
	}
	var hi, lo uint64
	nibs := 0
	for i := 0; i < uuidTextLen; i++ {
		if i == len(target) {
			// target is a proper prefix of every matching UUID -> all matching UUIDs are > target.
			nh, nl, ok := subUUIDPrefix(hi, lo, nibs)
			if !ok {
				return uuidBound{impossible: true}
			}
			return uuidBound{hi: nh, lo: nl, includeEq: true}
		}
		b := target[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if b > '-' {
				// Fill remaining nibbles with 0xF.
				_, _ = hi, lo
				for ni := nibs; ni < 32; ni++ {
					hi, lo = setUUIDNibble(hi, lo, ni, 0xF)
				}
				return uuidBound{hi: hi, lo: lo, includeEq: true}
			}
			if b < '-' {
				nh, nl, ok := subUUIDPrefix(hi, lo, nibs)
				if !ok {
					return uuidBound{impossible: true}
				}
				return uuidBound{hi: nh, lo: nl, includeEq: true}
			}
			continue
		}
		found := -1
		for n := 15; n >= 0; n-- {
			if tbl[n] <= b {
				found = n
				break
			}
		}
		if found < 0 {
			nh, nl, ok := subUUIDPrefix(hi, lo, nibs)
			if !ok {
				return uuidBound{impossible: true}
			}
			return uuidBound{hi: nh, lo: nl, includeEq: true}
		}
		hi, lo = setUUIDNibble(hi, lo, nibs, uint64(found))
		nibs++
		if tbl[found] < b {
			for ni := nibs; ni < 32; ni++ {
				hi, lo = setUUIDNibble(hi, lo, ni, 0xF)
			}
			return uuidBound{hi: hi, lo: lo, includeEq: true}
		}
	}
	if len(target) > uuidTextLen {
		return uuidBound{hi: hi, lo: lo, includeEq: true}
	}
	return uuidBound{hi: hi, lo: lo, includeEq: !strict}
}

func (b uuidBound) matchLo(hi, lo uint64) bool {
	if b.allMatch {
		return true
	}
	if b.impossible {
		return false
	}
	c := cmpU128(hi, lo, b.hi, b.lo)
	if b.includeEq {
		return c >= 0
	}
	return c > 0
}

func (b uuidBound) matchHi(hi, lo uint64) bool {
	if b.allMatch {
		return true
	}
	if b.impossible {
		return false
	}
	c := cmpU128(hi, lo, b.hi, b.lo)
	if b.includeEq {
		return c <= 0
	}
	return c < 0
}

func (ci *stripeColInfo) filterUUIDRangeStrict(
	lo, hi []byte,
	hasLo, hasHi, strictLo, strictHi bool,
	dst []uint32,
) ([]uint32, bool, error) {
	nonNull := int(ci.nonNullInRange(0, ci.rows))
	v, err := parseUUIDMeta(ci.data, nonNull)
	if err != nil {
		return dst, false, err
	}
	var loLower, hiLower, loUpper, hiUpper uuidBound
	loLower.allMatch, hiLower.allMatch = true, true
	loUpper.allMatch, hiUpper.allMatch = true, true
	if hasLo {
		loLower = computeUUIDLowerBound(lo, false, strictLo)
		loUpper = computeUUIDLowerBound(lo, true, strictLo)
	}
	if hasHi {
		hiLower = computeUUIDUpperBound(hi, false, strictHi)
		hiUpper = computeUUIDUpperBound(hi, true, strictHi)
	}
	// Early out if impossible for all present cases.
	lowerPossible := !loLower.impossible && !hiLower.impossible
	upperPossible := !loUpper.impossible && !hiUpper.impossible
	switch v.flag {
	case uuidFlagAllLower:
		if !lowerPossible {
			return dst, true, nil
		}
	case uuidFlagAllUpper:
		if !upperPossible {
			return dst, true, nil
		}
	default:
		if !lowerPossible && !upperPossible {
			return dst, true, nil
		}
	}
	raw := v.raw
	match := func(k int) bool {
		off := k * uuidRawLen
		rHi := binary.BigEndian.Uint64(raw[off : off+8])
		rLo := binary.BigEndian.Uint64(raw[off+8 : off+16])
		if v.isUpperAt(k) {
			return loUpper.matchLo(rHi, rLo) && hiUpper.matchHi(rHi, rLo)
		}
		return loLower.matchLo(rHi, rLo) && hiLower.matchHi(rHi, rLo)
	}
	if !ci.hasNulls {
		for k := 0; k < nonNull; k++ {
			if match(k) {
				dst = append(dst, uint32(k))
			}
		}
		return dst, true, nil
	}
	k := 0
	for pos := 0; pos < ci.rows; pos += 64 {
		bRows := min(ci.rows-pos, 64)
		valid := ^ci.nullWord(pos>>6, bRows)
		if bRows < 64 {
			valid &= (uint64(1) << uint(bRows)) - 1
		}
		for valid != 0 {
			bit := bits.TrailingZeros64(valid)
			valid &= valid - 1
			if match(k) {
				dst = append(dst, uint32(pos+bit))
			}
			k++
		}
	}
	return dst, true, nil
}

func (ci *stripeColInfo) minMaxUUID(dstMin, dstMax []byte) (minOut, maxOut []byte, found bool, err error) {
	nonNull := int(ci.nonNullInRange(0, ci.rows))
	if nonNull == 0 {
		return dstMin[:0], dstMax[:0], false, nil
	}
	v, err := parseUUIDMeta(ci.data, nonNull)
	if err != nil {
		return dstMin[:0], dstMax[:0], false, err
	}
	raw := v.raw
	var hasL, hasU bool
	var minLHi, minLLo, maxLHi, maxLLo uint64
	var minUHi, minULo, maxUHi, maxULo uint64
	for k := 0; k < nonNull; k++ {
		off := k * uuidRawLen
		rHi := binary.BigEndian.Uint64(raw[off : off+8])
		rLo := binary.BigEndian.Uint64(raw[off+8 : off+16])
		if v.isUpperAt(k) {
			if !hasU {
				minUHi, minULo, maxUHi, maxULo, hasU = rHi, rLo, rHi, rLo, true
			} else {
				if cmpU128(rHi, rLo, minUHi, minULo) < 0 {
					minUHi, minULo = rHi, rLo
				}
				if cmpU128(rHi, rLo, maxUHi, maxULo) > 0 {
					maxUHi, maxULo = rHi, rLo
				}
			}
		} else {
			if !hasL {
				minLHi, minLLo, maxLHi, maxLLo, hasL = rHi, rLo, rHi, rLo, true
			} else {
				if cmpU128(rHi, rLo, minLHi, minLLo) < 0 {
					minLHi, minLLo = rHi, rLo
				}
				if cmpU128(rHi, rLo, maxLHi, maxLLo) > 0 {
					maxLHi, maxLLo = rHi, rLo
				}
			}
		}
	}
	var minBufL, minBufU, maxBufL, maxBufU [uuidTextLen]byte
	var winMin, winMax []byte
	if hasL {
		formatUUIDCanonical(minBufL[:], minLHi, minLLo, false)
		formatUUIDCanonical(maxBufL[:], maxLHi, maxLLo, false)
		winMin, winMax = minBufL[:], maxBufL[:]
	}
	if hasU {
		formatUUIDCanonical(minBufU[:], minUHi, minULo, true)
		formatUUIDCanonical(maxBufU[:], maxUHi, maxULo, true)
		if winMin == nil || bytes.Compare(minBufU[:], winMin) < 0 {
			winMin = minBufU[:]
		}
		if winMax == nil || bytes.Compare(maxBufU[:], winMax) > 0 {
			winMax = maxBufU[:]
		}
	}
	minOut = append(dstMin[:0], winMin...)
	maxOut = append(dstMax[:0], winMax...)
	return minOut, maxOut, true, nil
}
