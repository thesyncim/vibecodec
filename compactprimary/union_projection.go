package compactprimary

import (
	"bytes"

	"github.com/thesyncim/vibecodec/compactstream"
	"github.com/thesyncim/vibecodec/tabledict"
)

// ColumnSpan addresses a dense projected value slice [Start, End) in a column
// block buffer.
type ColumnSpan struct {
	Start uint32
	End   uint32
}

// Sentinel hole indices used during shape and union projection.
const (
	// HoleAbsent indicates the path is absent across every row of the shape.
	HoleAbsent = -1
	// HoleContainer indicates the path resolves to a container or requires a
	// KV-bag / generic fallback.
	HoleContainer = -2
)

// UnionColumnLocator identifies a resolved top-level key inside a UnionView.
type UnionColumnLocator struct {
	Found           bool
	Always          bool
	Col             int
	VarIdx          int
	Stream          compactstream.View
	AfterStreamsRaw []byte
}

// FindCanonicalObjectMember locates target among the top-level members of a
// canonical JSON object without allocating.
func FindCanonicalObjectMember(src, target []byte) (val []byte, found, valid bool) {
	if len(src) < 2 || src[0] != '{' || src[len(src)-1] != '}' {
		return nil, false, false
	}
	if len(src) == 2 {
		return nil, false, true
	}
	var keyBuf [256]byte
	pos, end := 1, len(src)-1
	for {
		m, next, ok := nextCanonicalObjectMember(src, pos, end)
		if !ok {
			return nil, false, false
		}
		unquoted, ok := UnquoteUnionKey(src[m.KeyStart:m.KeyEnd], keyBuf[:0])
		if !ok {
			return nil, false, false
		}
		if bytes.Equal(unquoted, target) {
			val = src[m.ValStart:m.ValEnd]
			found = true
		}
		if next == end {
			return val, found, true
		}
		if src[next] != ',' {
			return nil, false, false
		}
		pos = next + 1
	}
}

// LocateUnionColumn searches u's sorted column key directory for target,
// returning its admitted stream and dense variable index (when !Always), or
// AfterStreamsRaw positioned at the KV-bag trailer when not found.
func LocateUnionColumn(
	u *UnionView,
	dict *tabledict.TableDict,
	target []byte,
	keyScratch []byte,
) (loc UnionColumnLocator, outKeyScratch []byte, ok bool) {
	if u == nil {
		return UnionColumnLocator{}, keyScratch, false
	}
	keyCursor := 0
	streamRaw := u.StreamRaw
	varIdx := 0
	for col := range u.Cols {
		quoted, nextKey, valid := u.NextKey(keyCursor)
		if !valid {
			return UnionColumnLocator{}, keyScratch, false
		}
		keyCursor = nextKey
		unquoted, valid := UnquoteUnionKey(quoted, keyScratch[:0])
		if !valid {
			return UnionColumnLocator{}, keyScratch, false
		}
		keyScratch = unquoted
		always := u.ColAlways(col)
		stream, admitted := compactstream.AdmittedWithDict(streamRaw, dict)
		if !admitted {
			return UnionColumnLocator{}, keyScratch, false
		}
		streamRaw = streamRaw[stream.Encoded():]
		if bytes.Equal(unquoted, target) {
			return UnionColumnLocator{
				Found:  true,
				Always: always,
				Col:    col,
				VarIdx: varIdx,
				Stream: stream,
			}, keyScratch, true
		}
		if !always {
			varIdx++
		}
	}
	return UnionColumnLocator{AfterStreamsRaw: streamRaw}, keyScratch, true
}

// ProjectUnionColumnDense decodes rows [start, end) of a located union column
// directly into dstData, dstSpans, and dstNulls (where set bit = absent).
// Returns missing=true when zero rows in [start, end) contain the column.
func ProjectUnionColumnDense(
	u *UnionView,
	loc *UnionColumnLocator,
	start, end int,
	dstData []byte,
	dstSpans []ColumnSpan,
	dstNulls []uint64,
) (data []byte, spans []ColumnSpan, nulls []uint64, denseCount int, missing, ok bool) {
	if u == nil || loc == nil || !loc.Found || start < 0 || end < start || end > u.Rows {
		return dstData, dstSpans, dstNulls, 0, false, false
	}
	rows := end - start
	words := (rows + 63) / 64
	denseCount = rows
	firstDense := start
	if !loc.Always {
		if cap(dstNulls) < words {
			dstNulls = make([]uint64, words)
		} else {
			dstNulls = dstNulls[:words]
		}
		clear(dstNulls)
		firstDense = u.DenseOrdinal(start, loc.VarIdx)
		byteOff := loc.VarIdx >> 3
		bit := byte(1) << uint(loc.VarIdx&7)
		denseCount = 0
		for r := range rows {
			if u.RowMask(start + r)[byteOff]&bit != 0 {
				denseCount++
			} else {
				dstNulls[r>>6] |= uint64(1) << uint(r&63)
			}
		}
		if denseCount == 0 {
			return dstData[:0], dstSpans[:0], dstNulls, 0, true, true
		}
		if denseCount == rows {
			dstNulls = nil
		}
	} else {
		dstNulls = nil
	}
	dstData = dstData[:0]
	if cap(dstSpans) < denseCount {
		dstSpans = make([]ColumnSpan, 0, denseCount)
	} else {
		dstSpans = dstSpans[:0]
	}
	var state compactstream.SeqState
	state.SetNext(-1)
	for d := range denseCount {
		vStart := len(dstData)
		var appOK bool
		dstData, appOK = state.AppendValue(dstData, &loc.Stream, firstDense+d)
		if !appOK {
			return dstData, dstSpans, dstNulls, 0, false, false
		}
		dstSpans = append(dstSpans, ColumnSpan{Start: uint32(vStart), End: uint32(len(dstData))})
	}
	return dstData, dstSpans, dstNulls, denseCount, false, true
}

// ProjectUnionKVColumn searches a union shape's trailing KV bag trailer for
// target over rows [start, end) without reconstructing JSON documents.
func ProjectUnionKVColumn(
	kv *UnionKVView,
	rowsTotal, start, end int,
	target []byte,
	keyScratch []byte,
	dstData []byte,
	dstSpans []ColumnSpan,
	dstNulls []uint64,
) (data []byte, spans []ColumnSpan, nulls []uint64, outKey []byte, denseCount int, missing, ok bool) {
	if kv == nil || start < 0 || end < start || end > rowsTotal {
		return dstData, dstSpans, dstNulls, keyScratch, 0, false, false
	}
	rows := end - start
	words := (rows + 63) / 64
	if cap(dstNulls) < words {
		dstNulls = make([]uint64, words)
	} else {
		dstNulls = dstNulls[:words]
	}
	clear(dstNulls)
	dstData = dstData[:0]
	dstSpans = dstSpans[:0]
	var cBuf [32]byte
	var kBuf [256]byte
	pos, _, okRange := kv.RowRange(start)
	if !okRange {
		return dstData, dstSpans, dstNulls, keyScratch, 0, false, false
	}
	for r := range rows {
		c, cOK := kv.CountAt(start+r, &cBuf)
		if !cOK {
			return dstData, dstSpans, dstNulls, keyScratch, 0, false, false
		}
		found := false
		for j := range c {
			kq, valid := kv.Keys.AppendValue(kBuf[:0], pos+j)
			if !valid {
				return dstData, dstSpans, dstNulls, keyScratch, 0, false, false
			}
			ku, valid := UnquoteUnionKey(kq, keyScratch[:0])
			if !valid {
				return dstData, dstSpans, dstNulls, keyScratch, 0, false, false
			}
			keyScratch = ku
			if bytes.Equal(ku, target) {
				vStart := len(dstData)
				dstData, valid = kv.Vals.AppendValue(dstData, pos+j)
				if !valid {
					return dstData, dstSpans, dstNulls, keyScratch, 0, false, false
				}
				dstSpans = append(dstSpans, ColumnSpan{Start: uint32(vStart), End: uint32(len(dstData))})
				denseCount++
				found = true
				break
			}
		}
		if !found {
			dstNulls[r>>6] |= uint64(1) << uint(r&63)
		}
		pos += c
	}
	if denseCount == 0 {
		return dstData, dstSpans, dstNulls, keyScratch, 0, true, true
	}
	if denseCount == rows {
		dstNulls = nil
	}
	return dstData, dstSpans, dstNulls, keyScratch, denseCount, false, true
}

// UnionProjectionFieldSpec maps one projection output slot to a union column
// stream. Hole encodes HoleAbsent, HoleContainer, 0 (always-present), or
// varIdx+1 (variable column).
type UnionProjectionFieldSpec struct {
	Hole   int
	Stream compactstream.View
}

// PrepareUnionProjectionColumns resolves all first-segment field lookups
// against a union shape in a single pass over its sorted keys and streams.
func PrepareUnionProjectionColumns(
	u *UnionView,
	dict *tabledict.TableDict,
	firstSegments [][]byte,
	out []UnionProjectionFieldSpec,
	keyScratch []byte,
) (outKeyScratch []byte, ok bool) {
	if u == nil || len(out) < len(firstSegments) {
		return keyScratch, false
	}
	for field := range firstSegments {
		if len(firstSegments[field]) == 0 {
			return keyScratch, false
		}
		out[field] = UnionProjectionFieldSpec{Hole: HoleAbsent}
	}
	keyCursor := 0
	streamRaw := u.StreamRaw
	varIdx := 0
	for col := range u.Cols {
		quoted, nextKey, valid := u.NextKey(keyCursor)
		if !valid {
			return keyScratch, false
		}
		keyCursor = nextKey
		always := u.ColAlways(col)
		stream, admitted := compactstream.AdmittedWithDict(streamRaw, dict)
		if !admitted {
			return keyScratch, false
		}
		streamRaw = streamRaw[stream.Encoded():]
		unquoted, valid := UnquoteUnionKey(quoted, keyScratch[:0])
		if !valid {
			return keyScratch, false
		}
		keyScratch = unquoted
		for field := range firstSegments {
			if bytes.Equal(unquoted, firstSegments[field]) {
				if always {
					out[field].Hole = 0
				} else {
					out[field].Hole = varIdx + 1
				}
				out[field].Stream = stream
			}
		}
		if !always {
			varIdx++
		}
	}
	if u.HasKV {
		for field := range firstSegments {
			if out[field].Hole == HoleAbsent {
				out[field].Hole = HoleContainer
			}
		}
	}
	return keyScratch, true
}

// ProjectCanonicalObjectField renders rowOrdinal from stream into a bounded
// 1024-byte stack buffer, traverses segments[firstSeg:], and appends the
// resolved scalar JSON spelling to valueScratch without growing valueScratch's
// backing array.
func ProjectCanonicalObjectField(
	stream *compactstream.View,
	rowOrdinal int,
	segments [][]byte,
	firstSeg int,
	valueScratch []byte,
) (out, jsonVal []byte, missing, ok bool) {
	if stream == nil || firstSeg < 0 || firstSeg > len(segments) {
		return valueScratch, nil, false, false
	}
	var rawBuf [1024]byte
	cur, rendered := stream.AppendValue(rawBuf[:0], rowOrdinal)
	if !rendered || len(cur) > len(rawBuf) {
		return valueScratch, nil, false, false
	}
	start := len(valueScratch)
	for segIdx := firstSeg; segIdx < len(segments); segIdx++ {
		if len(cur) < 2 || cur[0] != '{' || cur[len(cur)-1] != '}' {
			return valueScratch, nil, true, true
		}
		var found, valid bool
		cur, found, valid = FindCanonicalObjectMember(cur, segments[segIdx])
		if !valid {
			return valueScratch, nil, false, false
		}
		if !found {
			return valueScratch, nil, true, true
		}
	}
	if len(cur) > 0 && (cur[0] == '{' || cur[0] == '[') {
		return valueScratch, nil, false, false
	}
	if len(cur) > cap(valueScratch)-start {
		return valueScratch, nil, false, false
	}
	valueScratch = append(valueScratch, cur...)
	return valueScratch, valueScratch[start:], false, true
}
