package compactprimary

import (
	"bytes"
	"encoding/binary"
	"math/bits"
	"slices"

	"github.com/thesyncim/vibecodec/compactstream"
	"github.com/thesyncim/vibecodec/tabledict"
)

// StripeExtentClass quantizes a compact leaf's required byte size into
// 4 KiB-aligned size classes (4, 8, 12, 16, 24, 32, 48, 64 KiB). Sizes above
// 64 KiB round up to the next 4 KiB physical quantum.
func StripeExtentClass(need int) int {
	const (
		quantum   = 4 << 10
		maxExtent = 64 << 10
	)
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
	case need <= maxExtent:
		return maxExtent
	default:
		return (need + quantum - 1) &^ (quantum - 1)
	}
}

// CompactShapeWidth returns the bit width needed to encode outShapeCount
// standard shapes plus an optional overflow sentinel code.
func CompactShapeWidth(outShapeCount int, hasOverflow bool) int {
	if hasOverflow {
		return bits.Len(uint(outShapeCount))
	}
	if outShapeCount != 0 {
		return bits.Len(uint(outShapeCount - 1))
	}
	return 0
}

// PackShapeCodesAndOrder packs per-row shape codes into shapeCodes and groups
// non-overflow row indices into shapeOrder segmented by shapeEnds.
func PackShapeCodesAndOrder(
	counts, shapeEnds, shapeOrder []uint16,
	shapeCodes []byte,
	rowCount, outShapeCount, shapeWidth int,
	rowShape func(row int) int,
) (countsOut, endsOut, orderOut []uint16, codesOut []byte) {
	shapeCodeBytes := (rowCount*shapeWidth + 7) / 8
	counts = slices.Grow(counts[:0], outShapeCount)[:outShapeCount]
	clear(counts)
	shapeCodes = slices.Grow(shapeCodes[:0], shapeCodeBytes)[:shapeCodeBytes]
	clear(shapeCodes)
	for row := range rowCount {
		s := rowShape(row)
		if s < 0 {
			compactstream.CompactPutBits(shapeCodes, row*shapeWidth, shapeWidth, uint64(outShapeCount))
			continue
		}
		compactstream.CompactPutBits(shapeCodes, row*shapeWidth, shapeWidth, uint64(s))
		counts[s]++
	}
	shapeEnds = slices.Grow(shapeEnds[:0], outShapeCount)[:outShapeCount]
	rowsWithShape := uint16(0)
	for s := range outShapeCount {
		rowsWithShape += counts[s]
		shapeEnds[s] = rowsWithShape
	}
	shapeOrder = slices.Grow(shapeOrder[:0], int(rowsWithShape))[:rowsWithShape]
	for s := range outShapeCount {
		if s == 0 {
			counts[s] = 0
		} else {
			counts[s] = shapeEnds[s-1]
		}
	}
	for row := range rowCount {
		s := rowShape(row)
		if s >= 0 {
			shapeOrder[counts[s]] = uint16(row)
			counts[s]++
		}
	}
	return counts, shapeEnds, shapeOrder, shapeCodes
}

// AppendShapeRankTable appends the little-endian uint16 restart-block rank
// checkpoint table for shapeCodes.
func AppendShapeRankTable(
	payload []byte,
	counts []uint16,
	shapeCodes []byte,
	rowCount, outShapeCount, shapeWidth, restarts int,
) []byte {
	clear(counts)
	for block := range restarts {
		for s := range outShapeCount {
			var enc [2]byte
			binary.LittleEndian.PutUint16(enc[:], counts[s])
			payload = append(payload, enc[:]...)
		}
		first := block * compactstream.RestartRows
		last := min(first+compactstream.RestartRows, rowCount)
		for row := first; row < last; row++ {
			s := int(compactstream.ReadBits(shapeCodes, row*shapeWidth, shapeWidth))
			if s < outShapeCount {
				counts[s]++
			}
		}
	}
	return payload
}

// AppendZeroBytes grows dst by n zeroed bytes and returns the extended slice.
func AppendZeroBytes(dst []byte, n int) []byte {
	start := len(dst)
	dst = slices.Grow(dst, n)[:start+n]
	clear(dst[start:])
	return dst
}

// AppendCanonicalFromTemplate renders one canonical JSON document by interleaving
// template's static segments with spans sliced from heap.
func AppendCanonicalFromTemplate(dst, template, heap []byte, spans []TokenSpan) []byte {
	holes := int(binary.LittleEndian.Uint16(template))
	ends := template[8 : 8+(holes+1)*4]
	static := template[8+(holes+1)*4:]
	prev := uint32(0)
	for i := range holes {
		end := binary.LittleEndian.Uint32(ends[i*4:])
		dst = append(dst, static[prev:end]...)
		dst = append(dst, heap[spans[i].Start:spans[i].End]...)
		prev = end
	}
	end := binary.LittleEndian.Uint32(ends[holes*4:])
	return append(dst, static[prev:end]...)
}

// MaybeDictTemplate replaces the inline template at payload[templateStart:]
// with a 2-byte table-dictionary template ID when dict contains an exact match.
func MaybeDictTemplate(
	payload []byte,
	entryStart, templateStart int,
	dictFlag byte,
	dict *tabledict.TableDict,
	hasTableDict *bool,
) []byte {
	if dict != nil {
		if tplID, ok := dict.LookupTemplate(payload[templateStart:]); ok {
			payload = payload[:templateStart]
			payload[entryStart+6] = dictFlag
			payload = binary.LittleEndian.AppendUint16(payload, tplID)
			if hasTableDict != nil {
				*hasTableDict = true
			}
		}
	}
	return payload
}

// SetFSSTHint stores hdr as the reusable FSST symbol-table hint for hole.
func SetFSSTHint(hints *[][]byte, hole int, hdr []byte) {
	for len(*hints) <= hole {
		*hints = append(*hints, nil)
	}
	if !bytes.Equal((*hints)[hole], hdr) {
		(*hints)[hole] = append((*hints)[hole][:0], hdr...)
	}
}

// BulkShapeFSSTCache caches per-hole FSST symbol-table headers and skip masks
// for a single template during bulk sorted ingest.
type BulkShapeFSSTCache struct {
	Template []byte
	SkipMask uint64
	Hints    [][]byte
}

// Clear resets c without releasing its backing buffers.
func (c *BulkShapeFSSTCache) Clear() {
	c.Template = c.Template[:0]
	c.SkipMask = 0
	for hi := range c.Hints {
		c.Hints[hi] = c.Hints[hi][:0]
	}
}

// VCCCrossMinHeader returns the minimum stream payload header size for a
// CrossDelta or CrossFD stream kind.
func VCCCrossMinHeader(kind uint8) int {
	if kind == compactstream.KindCrossFD {
		return compactstream.VCCCrossFDHeaderBytes
	}
	return compactstream.VCCCrossDeltaHeaderBytes
}

// LoadVCC1RefStreams admits up to VCCMaxRefHoles streams from entry and
// validates acyclic CrossDelta/CrossFD reference declarations.
func LoadVCC1RefStreams(
	entry ShapeView,
	leafRows int,
	refs *[compactstream.VCCMaxRefHoles]compactstream.View,
	refCount *int,
) bool {
	n := entry.Template.Holes
	if n > compactstream.VCCMaxRefHoles {
		n = compactstream.VCCMaxRefHoles
	}
	raw := entry.StreamRaw
	for h := range n {
		st, admitted := compactstream.AdmittedWithDict(raw, entry.Dict)
		if !admitted || !st.MatchesShapeRows(entry.Rows, leafRows) {
			*refCount = 0
			return false
		}
		data := st.Data()
		switch st.Kind() {
		case compactstream.KindCrossDelta:
			if len(data) < compactstream.VCCCrossDeltaHeaderBytes {
				*refCount = 0
				return false
			}
			refHole := int(binary.LittleEndian.Uint16(data[0:]))
			if refHole >= h || refHole >= compactstream.VCCMaxRefHoles {
				*refCount = 0
				return false
			}
			ref := &refs[refHole]
			if data[3]&compactstream.VCCStreamFlagDate != 0 {
				if ref.Kind() != compactstream.KindDate {
					*refCount = 0
					return false
				}
			} else if !compactstream.IsVCCIntBaseKind(ref.Kind()) {
				*refCount = 0
				return false
			}
		case compactstream.KindCrossFD:
			if len(data) < compactstream.VCCCrossFDHeaderBytes || st.DictCount() == 0 {
				*refCount = 0
				return false
			}
			refHole := int(binary.LittleEndian.Uint16(data[0:]))
			refDictCount := int(binary.LittleEndian.Uint16(data[2:]))
			if refHole >= h || refHole >= compactstream.VCCMaxRefHoles {
				*refCount = 0
				return false
			}
			ref := &refs[refHole]
			if ref.Kind() != compactstream.KindDictionary || ref.DictCount() != refDictCount {
				*refCount = 0
				return false
			}
		}
		refs[h] = st
		raw = raw[st.Encoded():]
	}
	*refCount = n
	return true
}

// WalkVCC1Chain follows a CrossDelta or CrossFD reference chain back to its
// base independent stream hole without allocating.
func WalkVCC1Chain(
	refs *[compactstream.VCCMaxRefHoles]compactstream.View,
	refCount, hole int,
	depKind uint8,
	minHdr int,
	chain *[compactstream.VCCMaxRefHoles]int,
) (base, depth int, ok bool) {
	if hole < 0 || hole >= refCount || hole >= compactstream.VCCMaxRefHoles {
		return 0, 0, false
	}
	cur := hole
	for {
		st := &refs[cur]
		if st.Kind() != depKind {
			return cur, depth, true
		}
		data := st.Data()
		if depth >= compactstream.VCCMaxRefHoles || len(data) < minHdr {
			return 0, 0, false
		}
		refHole := int(binary.LittleEndian.Uint16(data[0:]))
		if refHole >= cur || refHole >= refCount {
			return 0, 0, false
		}
		chain[depth] = cur
		depth++
		cur = refHole
	}
}

// ResolveVCC1IntAt decodes the integer or date ordinal value at row for hole,
// following any CrossDelta reference chain.
func ResolveVCC1IntAt(
	refs *[compactstream.VCCMaxRefHoles]compactstream.View,
	refCount, hole, row int,
) (val int64, isDate, ok bool) {
	var chain [compactstream.VCCMaxRefHoles]int
	base, depth, ok := WalkVCC1Chain(
		refs, refCount, hole, compactstream.KindCrossDelta, compactstream.VCCCrossDeltaHeaderBytes, &chain,
	)
	if !ok {
		return 0, false, false
	}
	val, ok = refs[base].VCCIntAt(row)
	if !ok {
		return 0, false, false
	}
	isDate = refs[base].Kind() == compactstream.KindDate
	for i := depth - 1; i >= 0; i-- {
		if val, isDate, ok = refs[chain[i]].DecodeCrossDeltaAt(row, val); !ok {
			return 0, false, false
		}
	}
	return val, isDate, true
}

// ResolveVCC1DictIDAt decodes the dictionary code at row for hole, following
// any CrossFD reference chain.
func ResolveVCC1DictIDAt(
	refs *[compactstream.VCCMaxRefHoles]compactstream.View,
	refCount, hole, row int,
) (uint32, bool) {
	var chain [compactstream.VCCMaxRefHoles]int
	base, depth, ok := WalkVCC1Chain(
		refs, refCount, hole, compactstream.KindCrossFD, compactstream.VCCCrossFDHeaderBytes, &chain,
	)
	if !ok {
		return 0, false
	}
	refID, ok := refs[base].VCCDictIDAt(row)
	if !ok {
		return 0, false
	}
	for i := depth - 1; i >= 0; i-- {
		bID, bOK := refs[chain[i]].CrossFDIDAt(row, refID)
		if !bOK {
			return 0, false
		}
		refID = uint32(bID)
	}
	return refID, true
}

// DecodeCrossDeltaValueAt decodes row of a CrossDelta stream using refs.
func DecodeCrossDeltaValueAt(
	st *compactstream.View,
	refs *[compactstream.VCCMaxRefHoles]compactstream.View,
	refCount, row int,
) (val int64, isDate, ok bool) {
	data := st.Data()
	if st.Kind() != compactstream.KindCrossDelta || len(data) < compactstream.VCCCrossDeltaHeaderBytes {
		return 0, false, false
	}
	refHole := int(binary.LittleEndian.Uint16(data[0:]))
	refVal, _, refOK := ResolveVCC1IntAt(refs, refCount, refHole, row)
	if !refOK {
		return 0, false, false
	}
	return st.DecodeCrossDeltaAt(row, refVal)
}

// DecodeCrossFDValueIDAt decodes the dependent dictionary ID at row of a CrossFD
// stream using refs.
func DecodeCrossFDValueIDAt(
	st *compactstream.View,
	refs *[compactstream.VCCMaxRefHoles]compactstream.View,
	refCount, row int,
) (int, bool) {
	data := st.Data()
	if st.Kind() != compactstream.KindCrossFD || len(data) < compactstream.VCCCrossFDHeaderBytes {
		return 0, false
	}
	refHole := int(binary.LittleEndian.Uint16(data[0:]))
	refID, refOK := ResolveVCC1DictIDAt(refs, refCount, refHole, row)
	if !refOK {
		return 0, false
	}
	return st.CrossFDIDAt(row, refID)
}
