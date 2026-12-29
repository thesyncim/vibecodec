package compactprimary

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/bits"

	"github.com/thesyncim/vibecodec/compactstream"
	"github.com/thesyncim/vibecodec/tabledict"
)

// UnionView is a validated zero-copy view over one union-template shape entry.
type UnionView struct {
	Rows         int
	Cols         int
	MaskMode     uint8
	HasKV        bool
	VarCols      int
	VarMaskBytes int
	DictCount    int
	DictWidth    int
	KeyData      []byte
	Always       []byte
	DictTable    []byte
	MaskCodes    []byte // raw masks when MaskMode==UnionMaskRaw; packed codes when UnionMaskDict
	StreamRaw    []byte
}

// UnionKVView is a decoded view over a union shape's trailing singleton KV bag.
type UnionKVView struct {
	Total  int
	Counts compactstream.View
	Keys   compactstream.View
	Vals   compactstream.View
}

// OpenUnionShape parses the header, key directory, always-present mask, and
// variable-column presence masks of a single union shape raw slice.
func OpenUnionShape(raw []byte, dict *tabledict.TableDict, hasTableDict bool) (UnionView, bool) {
	if len(raw) < ShapeHeaderBytes || (raw[6] != ShapeUnion && raw[6] != ShapeUnionDictTpl) {
		return UnionView{}, false
	}
	rows := int(binary.LittleEndian.Uint32(raw))
	cols := int(binary.LittleEndian.Uint16(raw[4:]))
	maskMode := raw[7] & 0x7f
	hasKV := raw[7]&UnionFlagHasKV != 0
	templateBytes := int(binary.LittleEndian.Uint32(raw[8:]))
	streamBytes := int(binary.LittleEndian.Uint32(raw[12:]))
	if rows < 1 || cols > UnionMaxCols || maskMode > UnionMaskAllPresent ||
		uint64(ShapeHeaderBytes)+uint64(templateBytes)+uint64(streamBytes) != uint64(len(raw)) {
		return UnionView{}, false
	}
	tmpl := raw[ShapeHeaderBytes : ShapeHeaderBytes+templateBytes]
	allMaskBytes := (cols + 7) / 8
	var keyData, always, rest []byte
	if raw[6] == ShapeUnionDictTpl {
		if !hasTableDict || dict == nil || len(tmpl) < 2 {
			return UnionView{}, false
		}
		tplID := binary.LittleEndian.Uint16(tmpl[:2])
		shared, ok := dict.Template(tplID)
		if !ok || len(shared) < 4 {
			return UnionView{}, false
		}
		keyLen := int(binary.LittleEndian.Uint32(shared))
		if keyLen < 0 || 4+keyLen+allMaskBytes != len(shared) {
			return UnionView{}, false
		}
		keyData = shared[4 : 4+keyLen]
		always = shared[4+keyLen:]
		rest = tmpl[2:]
	} else {
		if templateBytes < 4 {
			return UnionView{}, false
		}
		keyLen := int(binary.LittleEndian.Uint32(tmpl))
		if keyLen < 0 || 4+keyLen > len(tmpl) {
			return UnionView{}, false
		}
		keyData = tmpl[4 : 4+keyLen]
		rest = tmpl[4+keyLen:]
		if len(rest) < allMaskBytes {
			return UnionView{}, false
		}
		always = rest[:allMaskBytes]
		rest = rest[allMaskBytes:]
	}
	if cols&7 != 0 && always[len(always)-1]>>uint(cols&7) != 0 {
		return UnionView{}, false
	}
	alwaysCount := 0
	for _, b := range always {
		alwaysCount += bits.OnesCount8(b)
	}
	varCols := cols - alwaysCount
	varMaskBytes := (varCols + 7) / 8
	u := UnionView{
		Rows:         rows,
		Cols:         cols,
		MaskMode:     maskMode,
		HasKV:        hasKV,
		VarCols:      varCols,
		VarMaskBytes: varMaskBytes,
		KeyData:      keyData,
		Always:       always,
		StreamRaw:    raw[ShapeHeaderBytes+templateBytes:],
	}
	switch maskMode {
	case UnionMaskAllPresent:
		if varCols != 0 || len(rest) != 0 {
			return UnionView{}, false
		}
	case UnionMaskRaw:
		want := rows * varMaskBytes
		if varCols == 0 || len(rest) != want {
			return UnionView{}, false
		}
		u.MaskCodes = rest
	case UnionMaskDict:
		if varCols == 0 || len(rest) < 2 {
			return UnionView{}, false
		}
		dictCount := int(binary.LittleEndian.Uint16(rest))
		if dictCount < 2 || dictCount > rows {
			return UnionView{}, false
		}
		dictWidth := bits.Len(uint(dictCount - 1))
		dictBytes := dictCount * varMaskBytes
		codeBytes := (rows*dictWidth + 7) / 8
		if 2+dictBytes+codeBytes != len(rest) {
			return UnionView{}, false
		}
		u.DictCount = dictCount
		u.DictWidth = dictWidth
		u.DictTable = rest[2 : 2+dictBytes]
		u.MaskCodes = rest[2+dictBytes:]
	default:
		return UnionView{}, false
	}
	return u, true
}

// RowMask returns the variable-column presence bitmap slice for row, or nil
// when MaskMode is UnionMaskAllPresent.
func (u *UnionView) RowMask(row int) []byte {
	switch u.MaskMode {
	case UnionMaskRaw:
		off := row * u.VarMaskBytes
		return u.MaskCodes[off : off+u.VarMaskBytes]
	case UnionMaskDict:
		code := int(compactstream.ReadBits(u.MaskCodes, row*u.DictWidth, u.DictWidth))
		off := code * u.VarMaskBytes
		return u.DictTable[off : off+u.VarMaskBytes]
	default:
		return nil
	}
}

// ColAlways reports whether column col is present in every row.
func (u *UnionView) ColAlways(col int) bool {
	return u.Always[col>>3]&(byte(1)<<uint(col&7)) != 0
}

// BitAt reports whether variable column varIdx is set in mask.
func (u *UnionView) BitAt(mask []byte, varIdx int) bool {
	return mask[varIdx>>3]&(byte(1)<<uint(varIdx&7)) != 0
}

// NextKey decodes the length-prefixed quoted JSON key starting at keyCursor.
func (u *UnionView) NextKey(keyCursor int) (quoted []byte, next int, ok bool) {
	length, n, valid := compactstream.ReadUvarint(u.KeyData[keyCursor:])
	if !valid || n <= 0 || n > len(u.KeyData)-keyCursor || length > uint64(len(u.KeyData)-keyCursor-n) {
		return nil, 0, false
	}
	start := keyCursor + n
	end := start + int(length)
	quoted = u.KeyData[start:end]
	if len(quoted) < 2 || quoted[0] != '"' || quoted[len(quoted)-1] != '"' {
		return nil, 0, false
	}
	return quoted, end, true
}

// DenseOrdinal counts how many rows before row have variable column varIdx set.
func (u *UnionView) DenseOrdinal(row, varIdx int) int {
	byteOff := varIdx >> 3
	bit := byte(1) << uint(varIdx&7)
	count := 0
	if u.MaskMode == UnionMaskRaw {
		stride := u.VarMaskBytes
		off := byteOff
		for range row {
			if u.MaskCodes[off]&bit != 0 {
				count++
			}
			off += stride
		}
		return count
	}
	for r := range row {
		if u.RowMask(r)[byteOff]&bit != 0 {
			count++
		}
	}
	return count
}

// ValidUnionStreamFlags checks that stream kind flags are permitted by stripeFlags.
func ValidUnionStreamFlags(kind, stripeFlags uint8) bool {
	if kind == compactstream.KindStructural && stripeFlags&FlagHasStructural == 0 {
		return false
	}
	if kind == compactstream.KindDictFSST && stripeFlags&FlagHasTableDict == 0 {
		return false
	}
	return true
}

// OpenUnionKVWithDict opens a union shape's trailing singleton KV bag.
func OpenUnionKVWithDict(raw []byte, rows int, dict *tabledict.TableDict) (UnionKVView, bool) {
	if len(raw) < 4 {
		return UnionKVView{}, false
	}
	total := int(binary.LittleEndian.Uint32(raw))
	if total < UnionKVThreshold {
		return UnionKVView{}, false
	}
	rest := raw[4:]
	counts, ok := compactstream.AdmittedWithDict(rest, dict)
	if !ok || counts.Count() != rows || counts.Kind() == compactstream.KindRankAffine {
		return UnionKVView{}, false
	}
	rest = rest[counts.Encoded():]
	keys, ok := compactstream.AdmittedWithDict(rest, dict)
	if !ok || keys.Count() != total || keys.Kind() == compactstream.KindRankAffine {
		return UnionKVView{}, false
	}
	rest = rest[keys.Encoded():]
	vals, ok := compactstream.AdmittedWithDict(rest, dict)
	if !ok || vals.Count() != total || vals.Kind() == compactstream.KindRankAffine {
		return UnionKVView{}, false
	}
	if len(rest[vals.Encoded():]) != 0 {
		return UnionKVView{}, false
	}
	return UnionKVView{Total: total, Counts: counts, Keys: keys, Vals: vals}, true
}

// CountAt decodes the KV pair count for row into buf.
func (kv *UnionKVView) CountAt(row int, buf *[32]byte) (int, bool) {
	b, valid := kv.Counts.AppendValue(buf[:0], row)
	if !valid {
		return 0, false
	}
	c, ok := ParseASCIIUint(b)
	return c, ok && c >= 0
}

// RowRange returns the starting KV offset and pair count for row.
func (kv *UnionKVView) RowRange(row int) (start, count int, ok bool) {
	var buf [32]byte
	for r := range row {
		c, valid := kv.CountAt(r, &buf)
		if !valid {
			return 0, 0, false
		}
		start += c
	}
	count, ok = kv.CountAt(row, &buf)
	return start, count, ok && start+count <= kv.Total
}

// ValidateUnionShape strictly validates a union shape raw slice against
// expectedRows, stripeFlags, and dict.
func ValidateUnionShape(raw []byte, expectedRows int, stripeFlags uint8, dict *tabledict.TableDict) error {
	corrupt := func(what string) error {
		return fmt.Errorf("%w: compact union stripe %s", ErrCorrupt, what)
	}
	hasTableDict := stripeFlags&FlagHasTableDict != 0
	u, ok := OpenUnionShape(raw, dict, hasTableDict)
	if !ok || u.Rows != expectedRows {
		return corrupt("header")
	}
	var prevUnquoted []byte
	var prevBuf, curBuf [256]byte
	keyCursor := 0
	for col := range u.Cols {
		quoted, next, valid := u.NextKey(keyCursor)
		if !valid {
			return corrupt("key")
		}
		keyCursor = next
		unquoted, valid := UnquoteUnionKey(quoted, curBuf[:0])
		if !valid {
			return corrupt("key escape")
		}
		if col > 0 && bytes.Compare(prevUnquoted, unquoted) >= 0 {
			return corrupt("key order")
		}
		if len(unquoted) <= len(prevBuf) {
			prevUnquoted = prevBuf[:copy(prevBuf[:], unquoted)]
		} else {
			prevUnquoted = bytes.Clone(unquoted)
		}
	}
	if keyCursor != len(u.KeyData) {
		return corrupt("key length")
	}
	tailShift := uint(u.VarCols & 7)
	switch u.MaskMode {
	case UnionMaskRaw:
		if tailShift != 0 {
			for r := range u.Rows {
				if u.MaskCodes[r*u.VarMaskBytes+u.VarMaskBytes-1]>>tailShift != 0 {
					return corrupt("raw mask tail")
				}
			}
		}
	case UnionMaskDict:
		if tailShift != 0 {
			for d := range u.DictCount {
				if u.DictTable[d*u.VarMaskBytes+u.VarMaskBytes-1]>>tailShift != 0 {
					return corrupt("dict mask tail")
				}
			}
		}
		for r := range u.Rows {
			if code := int(compactstream.ReadBits(u.MaskCodes, r*u.DictWidth, u.DictWidth)); code >= u.DictCount {
				return corrupt("dict mask code")
			}
		}
		if usedBits := u.Rows * u.DictWidth; usedBits&7 != 0 {
			if u.MaskCodes[len(u.MaskCodes)-1]>>uint(usedBits&7) != 0 {
				return corrupt("dict code tail")
			}
		}
	}
	streamRaw := u.StreamRaw
	varIdx := 0
	for col := range u.Cols {
		pop := u.Rows
		if !u.ColAlways(col) {
			pop = 0
			for r := range u.Rows {
				if u.BitAt(u.RowMask(r), varIdx) {
					pop++
				}
			}
			varIdx++
		}
		if pop < 1 || pop > u.Rows {
			return corrupt("column popcount")
		}
		stream, err := compactstream.OpenWithDict(streamRaw, dict)
		if err != nil || stream.Count() != pop || stream.Kind() == compactstream.KindRankAffine ||
			!ValidUnionStreamFlags(stream.Kind(), stripeFlags) {
			return corrupt("column stream")
		}
		streamRaw = streamRaw[stream.Encoded():]
	}
	if varIdx != u.VarCols {
		return corrupt("stream length")
	}
	if !u.HasKV {
		if len(streamRaw) != 0 {
			return corrupt("stream length")
		}
		return nil
	}
	kv, ok := OpenUnionKVWithDict(streamRaw, u.Rows, dict)
	if !ok {
		return corrupt("kv bag")
	}
	if !ValidUnionStreamFlags(kv.Counts.Kind(), stripeFlags) ||
		!ValidUnionStreamFlags(kv.Keys.Kind(), stripeFlags) ||
		!ValidUnionStreamFlags(kv.Vals.Kind(), stripeFlags) {
		return corrupt("kv stream header flag")
	}
	var countBuf [32]byte
	var keyBuf, unqBuf [256]byte
	pos := 0
	for r := range u.Rows {
		cnt, ok := kv.CountAt(r, &countBuf)
		if !ok || pos+cnt > kv.Total {
			return corrupt("kv count bounds")
		}
		var prevUnq []byte
		for j := range cnt {
			kq, valid := kv.Keys.AppendValue(keyBuf[:0], pos+j)
			if !valid {
				return corrupt("kv key")
			}
			ku, valid := UnquoteUnionKey(kq, unqBuf[:0])
			if !valid {
				return corrupt("kv key escape")
			}
			if j > 0 && bytes.Compare(prevUnq, ku) >= 0 {
				return corrupt("kv key order")
			}
			if len(ku) <= len(prevBuf) {
				prevUnq = prevBuf[:copy(prevBuf[:], ku)]
			} else {
				prevUnq = bytes.Clone(ku)
			}
		}
		pos += cnt
	}
	if pos != kv.Total {
		return corrupt("kv total mismatch")
	}
	return nil
}

// AppendValue renders row ordinal of u into dst as a canonical JSON object.
func (u *UnionView) AppendValue(dst []byte, ordinal int, dict *tabledict.TableDict) ([]byte, bool) {
	if ordinal < 0 || ordinal >= u.Rows {
		return dst, false
	}
	start := len(dst)
	var kv UnionKVView
	var kvStart, kvCount int
	var kvKeyBuf, kvUnqBuf, colUnqBuf [256]byte
	kvAt := 0
	var kvQuoted, kvUnq []byte
	loadKV := func() bool {
		if kvAt >= kvCount {
			kvQuoted, kvUnq = nil, nil
			return true
		}
		var valid bool
		kvQuoted, valid = kv.Keys.AppendValue(kvKeyBuf[:0], kvStart+kvAt)
		if !valid {
			return false
		}
		kvUnq, valid = UnquoteUnionKey(kvQuoted, kvUnqBuf[:0])
		return valid
	}
	emitKV := func() bool {
		if len(dst) > start+1 {
			dst = append(dst, ',')
		}
		dst = append(dst, kvQuoted...)
		dst = append(dst, ':')
		var valid bool
		dst, valid = kv.Vals.AppendValue(dst, kvStart+kvAt)
		if !valid {
			return false
		}
		kvAt++
		return loadKV()
	}
	if u.HasKV {
		kvRaw := u.StreamRaw
		for range u.Cols {
			stream, admitted := compactstream.AdmittedWithDict(kvRaw, dict)
			if !admitted {
				return dst[:start], false
			}
			kvRaw = kvRaw[stream.Encoded():]
		}
		var ok bool
		if kv, ok = OpenUnionKVWithDict(kvRaw, u.Rows, dict); !ok {
			return dst[:start], false
		}
		if kvStart, kvCount, ok = kv.RowRange(ordinal); !ok || !loadKV() {
			return dst[:start], false
		}
	}
	dst = append(dst, '{')
	mask := u.RowMask(ordinal)
	keyCursor := 0
	streamRaw := u.StreamRaw
	varIdx := 0
	for col := range u.Cols {
		quoted, nextKey, valid := u.NextKey(keyCursor)
		if !valid {
			return dst[:start], false
		}
		keyCursor = nextKey
		stream, admitted := compactstream.AdmittedWithDict(streamRaw, dict)
		if !admitted {
			return dst[:start], false
		}
		streamRaw = streamRaw[stream.Encoded():]
		always := u.ColAlways(col)
		if always || u.BitAt(mask, varIdx) {
			if kvAt < kvCount {
				colUnq, valid := UnquoteUnionKey(quoted, colUnqBuf[:0])
				if !valid {
					return dst[:start], false
				}
				for kvAt < kvCount && bytes.Compare(kvUnq, colUnq) < 0 {
					if !emitKV() {
						return dst[:start], false
					}
				}
			}
			denseOrd := ordinal
			if !always {
				denseOrd = u.DenseOrdinal(ordinal, varIdx)
			}
			if len(dst) > start+1 {
				dst = append(dst, ',')
			}
			dst = append(dst, quoted...)
			dst = append(dst, ':')
			dst, valid = stream.AppendValue(dst, denseOrd)
			if !valid {
				return dst[:start], false
			}
		}
		if !always {
			varIdx++
		}
	}
	for kvAt < kvCount {
		if !emitKV() {
			return dst[:start], false
		}
	}
	return append(dst, '}'), true
}

// ValueLength computes the exact rendered JSON byte length of row ordinal.
func (u *UnionView) ValueLength(ordinal int, dict *tabledict.TableDict) (int, bool) {
	if ordinal < 0 || ordinal >= u.Rows {
		return 0, false
	}
	mask := u.RowMask(ordinal)
	keyCursor := 0
	streamRaw := u.StreamRaw
	varIdx := 0
	length := 2 // '{' and '}'
	wrote := 0
	for col := range u.Cols {
		quoted, nextKey, valid := u.NextKey(keyCursor)
		if !valid {
			return 0, false
		}
		keyCursor = nextKey
		stream, admitted := compactstream.AdmittedWithDict(streamRaw, dict)
		if !admitted {
			return 0, false
		}
		streamRaw = streamRaw[stream.Encoded():]
		always := u.ColAlways(col)
		present := always
		if !always {
			present = u.BitAt(mask, varIdx)
		}
		if present {
			denseOrd := ordinal
			if !always {
				denseOrd = u.DenseOrdinal(ordinal, varIdx)
			}
			if wrote > 0 {
				length++
			}
			length += len(quoted) + 1
			valLen, valid := streamValueLen(stream, denseOrd)
			if !valid {
				return 0, false
			}
			length += valLen
			wrote++
		}
		if !always {
			varIdx++
		}
	}
	if u.HasKV {
		kv, valid := OpenUnionKVWithDict(streamRaw, u.Rows, dict)
		if !valid {
			return 0, false
		}
		kvStart, kvCount, valid := kv.RowRange(ordinal)
		if !valid {
			return 0, false
		}
		for j := range kvCount {
			if wrote > 0 {
				length++
			}
			kl, okK := streamValueLen(kv.Keys, kvStart+j)
			vl, okV := streamValueLen(kv.Vals, kvStart+j)
			if !okK || !okV {
				return 0, false
			}
			length += kl + 1 + vl
			wrote++
		}
	}
	return length, true
}
