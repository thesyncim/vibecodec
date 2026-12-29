package compactleaf

import (
	"bytes"
	"encoding/binary"
	"math"
	"math/bits"
	"unicode/utf8"

	"github.com/thesyncim/vibecodec/compactstream"
	"github.com/thesyncim/vibecodec/tabledict"
	"github.com/thesyncim/vibejson"
	"github.com/thesyncim/vibejson/document"
)

const (
	compactPrimaryShapeHeader = 16
	compactPrimaryHasVCC1     = 1 << 5
	compactShapeUnion         = 1
	compactShapeDictTpl       = 2
	compactShapeUnionDictTpl  = 3

	unionMaskRaw        = 0
	unionMaskDict       = 1
	unionMaskAllPresent = 2
	unionFlagHasKV      = 0x80
	unionKVThreshold    = 4
	compactUnionMaxCols = 4096
)

// TemplateView is a read-only view over a shape template's static skeleton and
// hole-end offsets.
type TemplateView struct {
	Raw    []byte
	Holes  int
	Ends   []byte
	Static []byte
}

// ShapeView describes one standard shape inside a StripeView.
type ShapeView struct {
	Rows      int
	Template  TemplateView
	StreamRaw []byte
	Dict      *tabledict.TableDict
}

// UnionView describes one union-template shape inside a StripeView.
type UnionView struct {
	rows         int
	cols         int
	maskMode     uint8
	hasKV        bool
	varCols      int
	varMaskBytes int
	dictCount    int
	dictWidth    int
	keyData      []byte
	always       []byte
	dictTable    []byte
	maskCodes    []byte
	streamRaw    []byte
}

// StripeView is a storage-independent, read-only view over the columnar
// payload of a VCS1 compact primary stripe. Callers construct it from already
// validated page payloads without exposing PageRef, BucketID, or storeID.
type StripeView struct {
	Payload      []byte
	Rows         int
	ShapeCount   int
	ShapeWidth   int
	ShapeCodes   []byte
	RankTable    []byte
	ShapeDir     []byte
	ShapeData    []byte
	Overflow     []byte
	HasUnion     bool
	HasTableDict bool
	Dict         *tabledict.TableDict
}

func (v *StripeView) shapeRawSlice(shape int) ([]byte, bool) {
	if v == nil || shape < 0 || shape >= v.ShapeCount {
		return nil, false
	}
	start := uint32(0)
	if shape != 0 {
		start = binary.LittleEndian.Uint32(v.ShapeDir[(shape-1)*4:])
	}
	end := binary.LittleEndian.Uint32(v.ShapeDir[shape*4:])
	if end <= start || uint64(end) > uint64(len(v.ShapeData)) {
		return nil, false
	}
	return v.ShapeData[start:end], true
}

func validateTemplateEnds(holes int, ends, static []byte) bool {
	if len(ends) < (holes+1)*4 {
		return false
	}
	previous := uint32(0)
	for segment := 0; segment <= holes; segment++ {
		value := binary.LittleEndian.Uint32(ends[segment*4:])
		if value < previous || uint64(value) > uint64(len(static)) {
			return false
		}
		previous = value
	}
	return int(previous) == len(static)
}

func (v *StripeView) shapeEntry(shape int) (ShapeView, bool) {
	raw, ok := v.shapeRawSlice(shape)
	if !ok || len(raw) < compactPrimaryShapeHeader || (raw[6] != 0 && raw[6] != compactShapeDictTpl) || raw[7] != 0 {
		return ShapeView{}, false
	}
	rows := int(binary.LittleEndian.Uint32(raw))
	holes := int(binary.LittleEndian.Uint16(raw[4:]))
	templateBytes := int(binary.LittleEndian.Uint32(raw[8:]))
	streamBytes := int(binary.LittleEndian.Uint32(raw[12:]))
	if holes < 1 || compactPrimaryShapeHeader+templateBytes+streamBytes != len(raw) {
		return ShapeView{}, false
	}
	var template []byte
	if raw[6] == compactShapeDictTpl {
		if !v.HasTableDict || v.Dict == nil || templateBytes != 2 {
			return ShapeView{}, false
		}
		tplID := binary.LittleEndian.Uint16(raw[compactPrimaryShapeHeader : compactPrimaryShapeHeader+2])
		var found bool
		template, found = v.Dict.Template(tplID)
		if !found || len(template) < 8+(holes+1)*4 {
			return ShapeView{}, false
		}
	} else {
		if templateBytes < 8+(holes+1)*4 {
			return ShapeView{}, false
		}
		template = raw[compactPrimaryShapeHeader : compactPrimaryShapeHeader+templateBytes]
	}
	if int(binary.LittleEndian.Uint16(template)) != holes || template[2] != 0 || template[3] != 0 {
		return ShapeView{}, false
	}
	staticBytes := int(binary.LittleEndian.Uint32(template[4:]))
	endsBytes := (holes + 1) * 4
	if 8+endsBytes+staticBytes != len(template) {
		return ShapeView{}, false
	}
	ends := template[8 : 8+endsBytes]
	static := template[8+endsBytes:]
	if !validateTemplateEnds(holes, ends, static) {
		return ShapeView{}, false
	}
	return ShapeView{
		Rows:      rows,
		Template:  TemplateView{Raw: template, Holes: holes, Ends: ends, Static: static},
		StreamRaw: raw[compactPrimaryShapeHeader+templateBytes:],
		Dict:      v.Dict,
	}, true
}

func (v *StripeView) rowShape(row int) int {
	if v == nil || row < 0 || row >= v.Rows {
		return -1
	}
	if v.ShapeCount == 1 && len(v.Overflow) == 0 {
		return 0
	}
	return int(compactstream.ReadBits(v.ShapeCodes, row*v.ShapeWidth, v.ShapeWidth))
}

func (v *StripeView) shapeOrdinal(row, shape int) int {
	if v.ShapeCount == 1 && len(v.Overflow) == 0 {
		return row
	}
	block := row / compactstream.RestartRows
	ordinal := int(binary.LittleEndian.Uint16(v.RankTable[(block*v.ShapeCount+shape)*2:]))
	if v.ShapeWidth == 2 {
		return ordinal + compactCountTwoBitShapePrefix(
			v.ShapeCodes, block*compactstream.RestartRows, row%compactstream.RestartRows, shape,
		)
	}
	for at := block * compactstream.RestartRows; at < row; at++ {
		if v.rowShape(at) == shape {
			ordinal++
		}
	}
	return ordinal
}

func compactCountTwoBitShapePrefix(codes []byte, startRow, count, shape int) int {
	if count <= 0 {
		return 0
	}
	packed := codes[startRow/4:]
	target := byte(shape) * 0x55
	matched := 0
	whole := count / 4
	if whole >= 8 {
		const lanes = uint64(0x5555555555555555)
		different := binary.LittleEndian.Uint64(packed) ^ uint64(shape)*lanes
		matched += bits.OnesCount64(^(different | different>>1) & lanes)
		if whole == 16 {
			different = binary.LittleEndian.Uint64(packed[8:]) ^ uint64(shape)*lanes
			matched += bits.OnesCount64(^(different | different>>1) & lanes)
			packed = packed[16:]
			whole = 0
		} else {
			packed = packed[8:]
			whole -= 8
		}
	}
	for i := range whole {
		different := packed[i] ^ target
		matched += bits.OnesCount8(^(different | different>>1) & 0x55)
	}
	if rem := count & 3; rem != 0 {
		different := packed[whole] ^ target
		mask := byte(0x55) & ((1 << (rem * 2)) - 1)
		matched += bits.OnesCount8(^(different | different>>1) & mask)
	}
	return matched
}

func (v *StripeView) isUnionShape(shape int) bool {
	if !v.HasUnion {
		return false
	}
	raw, ok := v.shapeRawSlice(shape)
	return ok && len(raw) >= compactPrimaryShapeHeader &&
		(raw[6] == compactShapeUnion || raw[6] == compactShapeUnionDictTpl)
}

func (v *StripeView) unionShapeEntry(shape int) (UnionView, bool) {
	if !v.HasUnion {
		return UnionView{}, false
	}
	raw, ok := v.shapeRawSlice(shape)
	if !ok || len(raw) < compactPrimaryShapeHeader || (raw[6] != compactShapeUnion && raw[6] != compactShapeUnionDictTpl) {
		return UnionView{}, false
	}
	rows := int(binary.LittleEndian.Uint32(raw))
	cols := int(binary.LittleEndian.Uint16(raw[4:]))
	maskMode := raw[7] & 0x7f
	hasKV := raw[7]&unionFlagHasKV != 0
	templateBytes := int(binary.LittleEndian.Uint32(raw[8:]))
	streamBytes := int(binary.LittleEndian.Uint32(raw[12:]))
	if rows < 1 || cols > compactUnionMaxCols || maskMode > unionMaskAllPresent ||
		uint64(compactPrimaryShapeHeader)+uint64(templateBytes)+uint64(streamBytes) != uint64(len(raw)) {
		return UnionView{}, false
	}
	tmpl := raw[compactPrimaryShapeHeader : compactPrimaryShapeHeader+templateBytes]
	allMaskBytes := (cols + 7) / 8
	var keyData, always, rest []byte
	if raw[6] == compactShapeUnionDictTpl {
		if !v.HasTableDict || v.Dict == nil || len(tmpl) < 2 {
			return UnionView{}, false
		}
		tplID := binary.LittleEndian.Uint16(tmpl[:2])
		shared, found := v.Dict.Template(tplID)
		if !found || len(shared) < 4 {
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
		rows:         rows,
		cols:         cols,
		maskMode:     maskMode,
		hasKV:        hasKV,
		varCols:      varCols,
		varMaskBytes: varMaskBytes,
		keyData:      keyData,
		always:       always,
		streamRaw:    raw[compactPrimaryShapeHeader+templateBytes:],
	}
	switch maskMode {
	case unionMaskAllPresent:
		if varCols != 0 || len(rest) != 0 {
			return UnionView{}, false
		}
	case unionMaskRaw:
		want := rows * varMaskBytes
		if varCols == 0 || len(rest) != want {
			return UnionView{}, false
		}
		u.maskCodes = rest
	case unionMaskDict:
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
		u.dictCount = dictCount
		u.dictWidth = dictWidth
		u.dictTable = rest[2 : 2+dictBytes]
		u.maskCodes = rest[2+dictBytes:]
	default:
		return UnionView{}, false
	}
	return u, true
}

func (u *UnionView) rowMask(row int) []byte {
	switch u.maskMode {
	case unionMaskRaw:
		off := row * u.varMaskBytes
		return u.maskCodes[off : off+u.varMaskBytes]
	case unionMaskDict:
		code := int(compactstream.ReadBits(u.maskCodes, row*u.dictWidth, u.dictWidth))
		off := code * u.varMaskBytes
		return u.dictTable[off : off+u.varMaskBytes]
	default:
		return nil
	}
}

func (u *UnionView) colAlways(col int) bool {
	return u.always[col>>3]&(byte(1)<<uint(col&7)) != 0
}

func (u *UnionView) bitAt(mask []byte, varIdx int) bool {
	return mask[varIdx>>3]&(byte(1)<<uint(varIdx&7)) != 0
}

func (u *UnionView) denseOrdinal(row, varIdx int) int {
	byteOff := varIdx >> 3
	bit := byte(1) << uint(varIdx&7)
	count := 0
	if u.maskMode == unionMaskRaw {
		stride := u.varMaskBytes
		off := byteOff
		for range row {
			if u.maskCodes[off]&bit != 0 {
				count++
			}
			off += stride
		}
		return count
	}
	for r := range row {
		if u.rowMask(r)[byteOff]&bit != 0 {
			count++
		}
	}
	return count
}

// LeafMayHaveKey reports whether key may appear in any shape of v using the
// table dictionary template key index when available.
func (v *StripeView) LeafMayHaveKey(key []byte) bool {
	if v == nil || !v.HasTableDict || v.Dict == nil || v.ShapeCount == 0 {
		return true
	}
	for shape := range v.ShapeCount {
		start := uint32(0)
		if shape != 0 {
			start = binary.LittleEndian.Uint32(v.ShapeDir[(shape-1)*4:])
		}
		end := binary.LittleEndian.Uint32(v.ShapeDir[shape*4:])
		if end <= start || uint64(end) > uint64(len(v.ShapeData)) || end-start < compactPrimaryShapeHeader {
			return true
		}
		raw := v.ShapeData[start:end]
		kind := raw[6]
		if kind == compactShapeDictTpl {
			tplBytes := int(binary.LittleEndian.Uint32(raw[8:]))
			if tplBytes != 2 || compactPrimaryShapeHeader+2 > len(raw) {
				return true
			}
			tplID := binary.LittleEndian.Uint16(raw[compactPrimaryShapeHeader : compactPrimaryShapeHeader+2])
			present, exact := v.Dict.TemplateHasKey(tplID, key)
			if !exact || present {
				return true
			}
			continue
		}
		if kind == compactShapeUnionDictTpl {
			if raw[7]&unionFlagHasKV != 0 {
				return true
			}
			tplBytes := int(binary.LittleEndian.Uint32(raw[8:]))
			if tplBytes < 2 || compactPrimaryShapeHeader+2 > len(raw) {
				return true
			}
			tplID := binary.LittleEndian.Uint16(raw[compactPrimaryShapeHeader : compactPrimaryShapeHeader+2])
			present, exact := v.Dict.TemplateHasKey(tplID, key)
			if !exact || present {
				return true
			}
			continue
		}
		return true
	}
	return false
}

func (u *UnionView) nextKey(keyCursor int) (quoted []byte, next int, ok bool) {
	length, n, valid := compactstream.ReadUvarint(u.keyData[keyCursor:])
	if !valid || n <= 0 || n > len(u.keyData)-keyCursor || length > uint64(len(u.keyData)-keyCursor-n) {
		return nil, 0, false
	}
	start := keyCursor + n
	end := start + int(length)
	quoted = u.keyData[start:end]
	if len(quoted) < 2 || quoted[0] != '"' || quoted[len(quoted)-1] != '"' {
		return nil, 0, false
	}
	return quoted, end, true
}

type unionKVView struct {
	total  int
	counts compactstream.View
	keys   compactstream.View
	vals   compactstream.View
}

func openUnionKVWithDict(raw []byte, rows int, dict *tabledict.TableDict) (unionKVView, bool) {
	if len(raw) < 4 {
		return unionKVView{}, false
	}
	total := int(binary.LittleEndian.Uint32(raw))
	if total < unionKVThreshold {
		return unionKVView{}, false
	}
	rest := raw[4:]
	counts, ok := compactstream.AdmittedWithDict(rest, dict)
	if !ok || counts.Count() != rows || counts.Kind() == compactstream.KindRankAffine {
		return unionKVView{}, false
	}
	rest = rest[counts.Encoded():]
	keys, ok := compactstream.AdmittedWithDict(rest, dict)
	if !ok || keys.Count() != total || keys.Kind() == compactstream.KindRankAffine {
		return unionKVView{}, false
	}
	rest = rest[keys.Encoded():]
	vals, ok := compactstream.AdmittedWithDict(rest, dict)
	if !ok || vals.Count() != total || vals.Kind() == compactstream.KindRankAffine {
		return unionKVView{}, false
	}
	if len(rest[vals.Encoded():]) != 0 {
		return unionKVView{}, false
	}
	return unionKVView{total: total, counts: counts, keys: keys, vals: vals}, true
}

func (kv *unionKVView) countAt(row int, buf *[32]byte) (int, bool) {
	b, valid := kv.counts.AppendValue(buf[:0], row)
	if !valid {
		return 0, false
	}
	c, ok := parseASCIIUint(b)
	return c, ok && c >= 0
}

func (kv *unionKVView) rowRange(row int) (start, count int, ok bool) {
	var buf [32]byte
	for r := range row {
		c, valid := kv.countAt(r, &buf)
		if !valid {
			return 0, 0, false
		}
		start += c
	}
	count, ok = kv.countAt(row, &buf)
	return start, count, ok && start+count <= kv.total
}

func parseASCIIUint(b []byte) (int, bool) {
	if len(b) == 0 {
		return 0, false
	}
	n := 0
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0, false
		}
		d := int(c - '0')
		if n > (math.MaxInt-d)/10 {
			return 0, false
		}
		n = n*10 + d
	}
	return n, true
}

func compactProjectionStreamAt(entry ShapeView, hole, leafRows int) (compactstream.View, bool) {
	if hole < 0 || hole >= entry.Template.Holes {
		return compactstream.View{}, false
	}
	streamRaw := entry.StreamRaw
	for at := 0; at < hole; at++ {
		encLen, okLen := compactstream.EncodedLen(streamRaw)
		if !okLen {
			return compactstream.View{}, false
		}
		streamRaw = streamRaw[encLen:]
	}
	stream, admitted := compactstream.AdmittedWithDict(streamRaw, entry.Dict)
	if !admitted || !stream.MatchesShapeRows(entry.Rows, leafRows) {
		return compactstream.View{}, false
	}
	return stream, true
}

func compactProjectionTemplateIndex(
	entry TemplateView,
	skeleton []byte,
	tape []vibejson.IndexEntry,
) (filled []byte, index vibejson.Index, ok bool) {
	if entry.Holes < 0 || len(entry.Static) == 0 || len(entry.Static) > len(skeleton) ||
		entry.Holes > (len(skeleton)-len(entry.Static))/4 ||
		entry.Holes >= len(entry.Ends)/4 {
		return nil, vibejson.Index{}, false
	}
	filled = skeleton[:0]
	previous := 0
	for segment := 0; segment <= entry.Holes; segment++ {
		end := int(binary.LittleEndian.Uint32(entry.Ends[segment*4:]))
		if end < previous || end > len(entry.Static) {
			return nil, vibejson.Index{}, false
		}
		if segment > 0 {
			filled = append(filled, "null"...)
		}
		filled = append(filled, entry.Static[previous:end]...)
		previous = end
	}
	index, err := vibejson.BuildIndex(filled, tape)
	if err != nil {
		return nil, vibejson.Index{}, false
	}
	return filled, index, true
}

func compactProjectionKeyBytes(src []byte, key *vibejson.IndexEntry, scratch []byte) ([]byte, bool) {
	if key == nil || key.Start >= key.End || uint64(key.End) > uint64(len(src)) {
		return nil, false
	}
	raw := src[key.Start:key.End]
	if key.Flags()&document.TapeFlagEscaped == 0 {
		if len(raw) < 2 {
			return nil, false
		}
		return raw[1 : len(raw)-1], true
	}
	if len(raw) > cap(scratch) {
		return nil, false
	}
	scratch = scratch[:0]
	node := vibejson.Node{Src: &src[0], Entry: key}
	scratch, _ = node.AppendText(scratch)
	return scratch, true
}

func compactProjectionSubtreeHoles(entries []vibejson.IndexEntry, i int) (int, bool) {
	if i < 0 || i >= len(entries) {
		return 0, false
	}
	e := &entries[i]
	kind := e.Kind()
	if kind != document.Array && kind != document.Object {
		return 1, e.Next == 1
	}
	count := int(e.Count())
	child := i + 1
	total := 0
	for range count {
		value := child
		if kind == document.Object {
			if child < 0 || child+1 >= len(entries) {
				return 0, false
			}
			value = child + 1
		}
		n, ok := compactProjectionSubtreeHoles(entries, value)
		if !ok || n > int(^uint(0)>>1)-total {
			return 0, false
		}
		total += n
		if value < 0 || value >= len(entries) {
			return 0, false
		}
		step := int(entries[value].Next)
		if step <= 0 || step > len(entries)-value {
			return 0, false
		}
		child = value + step
	}
	return total, true
}

func unquoteUnionKey(quoted, dst []byte) ([]byte, bool) {
	if len(quoted) < 2 || quoted[0] != '"' || quoted[len(quoted)-1] != '"' {
		return nil, false
	}
	inner := quoted[1 : len(quoted)-1]
	if bytes.IndexByte(inner, '\\') < 0 {
		return inner, utf8.Valid(inner)
	}
	out, ok := unescapeJSONStringInto(inner, dst, false)
	if !ok || !utf8.Valid(out[len(dst):]) {
		return nil, false
	}
	return out, true
}

func unescapeJSONStringInto(inner, dst []byte, rejectControl bool) ([]byte, bool) {
	out := dst
	for i := 0; i < len(inner); i++ {
		c := inner[i]
		if rejectControl && c < 0x20 {
			return nil, false
		}
		if c != '\\' {
			out = append(out, c)
			continue
		}
		i++
		if i >= len(inner) {
			return nil, false
		}
		switch inner[i] {
		case '"', '\\', '/':
			out = append(out, inner[i])
		case 'b':
			out = append(out, '\b')
		case 'f':
			out = append(out, '\f')
		case 'n':
			out = append(out, '\n')
		case 'r':
			out = append(out, '\r')
		case 't':
			out = append(out, '\t')
		case 'u':
			if i+4 >= len(inner) {
				return nil, false
			}
			r1, ok := parseHex4(inner[i+1 : i+5])
			if !ok {
				return nil, false
			}
			i += 4
			if r1 >= 0xD800 && r1 <= 0xDBFF {
				if i+6 >= len(inner) || inner[i+1] != '\\' || inner[i+2] != 'u' {
					return nil, false
				}
				r2, ok := parseHex4(inner[i+3 : i+7])
				if !ok || r2 < 0xDC00 || r2 > 0xDFFF {
					return nil, false
				}
				i += 6
				r1 = 0x10000 + ((r1 - 0xD800) << 10) + (r2 - 0xDC00)
			} else if r1 >= 0xDC00 && r1 <= 0xDFFF {
				return nil, false
			}
			out = utf8.AppendRune(out, r1)
		default:
			return nil, false
		}
	}
	return out, true
}

func parseHex4(b []byte) (rune, bool) {
	if len(b) != 4 {
		return 0, false
	}
	var v rune
	for _, c := range b {
		v <<= 4
		switch {
		case c >= '0' && c <= '9':
			v |= rune(c - '0')
		case c >= 'a' && c <= 'f':
			v |= rune(c-'a') + 10
		case c >= 'A' && c <= 'F':
			v |= rune(c-'A') + 10
		default:
			return 0, false
		}
	}
	return v, true
}

// ParseCompactPointScalar parses a raw scalar cell from a compact stream.
func parseCompactPointScalar(raw []byte, keepRaw bool) (compactstream.PointValue, bool) {
	if len(raw) == 0 {
		return compactstream.PointValue{}, false
	}
	switch raw[0] {
	case '"':
		if len(raw) < 2 || raw[len(raw)-1] != '"' {
			return compactstream.PointValue{}, false
		}
		inner := raw[1 : len(raw)-1]
		i := 0
		for ; i+8 <= len(inner); i += 8 {
			w := binary.LittleEndian.Uint64(inner[i : i+8])
			xq := w ^ 0x2222222222222222
			xb := w ^ 0x5c5c5c5c5c5c5c5c
			bad := (((w - 0x2020202020202020) &^ w) |
				((xq - 0x0101010101010101) &^ xq) |
				((xb - 0x0101010101010101) &^ xb)) & 0x8080808080808080
			if bad != 0 {
				if keepRaw {
					return compactstream.PointValue{Kind: compactstream.PointRaw, Raw: raw}, true
				}
				return compactstream.PointValue{}, false
			}
		}
		for ; i < len(inner); i++ {
			c := inner[i]
			if c == '\\' || c < 0x20 || c == '"' {
				if keepRaw {
					return compactstream.PointValue{Kind: compactstream.PointRaw, Raw: raw}, true
				}
				return compactstream.PointValue{}, false
			}
		}
		return compactstream.PointValue{Kind: compactstream.PointString, Text: inner, Raw: raw}, true
	case 't':
		if len(raw) == 4 && raw[1] == 'r' && raw[2] == 'u' && raw[3] == 'e' {
			return compactstream.PointValue{Kind: compactstream.PointBool, BoolVal: true, Raw: raw}, true
		}
	case 'f':
		if len(raw) == 5 && raw[1] == 'a' && raw[2] == 'l' && raw[3] == 's' && raw[4] == 'e' {
			return compactstream.PointValue{Kind: compactstream.PointBool, BoolVal: false, Raw: raw}, true
		}
	case 'n':
		if len(raw) == 4 && raw[1] == 'u' && raw[2] == 'l' && raw[3] == 'l' {
			return compactstream.PointValue{Kind: compactstream.PointNull, Raw: raw}, true
		}
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		if v, ok := compactstream.CanonicalIntValue(raw); ok {
			return compactstream.PointValue{Kind: compactstream.PointInt64, IntVal: v, Raw: raw}, true
		}
	}
	if keepRaw {
		return compactstream.PointValue{Kind: compactstream.PointRaw, Raw: raw}, true
	}
	return compactstream.PointValue{}, false
}
