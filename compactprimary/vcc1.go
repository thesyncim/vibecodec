package compactprimary

import (
	"encoding/binary"

	"github.com/thesyncim/vibecodec/compactstream"
)

// AppendValueOrdinalVCC1 renders a standard shape containing CrossDelta or
// CrossFD streams using O(1) stack-cached reference values and dictionary IDs.
func AppendValueOrdinalVCC1(
	dst []byte,
	entry ShapeView,
	row, ordinal int,
) ([]byte, bool) {
	holes := entry.Template.Holes
	if len(entry.Template.Ends) < (holes+1)*4 {
		return dst, false
	}
	start := len(dst)
	var refInt [compactstream.VCCMaxRefHoles]int64
	var refDict [compactstream.VCCMaxRefHoles]uint32
	var refIntMask, refDictMask uint16
	static, ends, streamRaw, previous := entry.Template.Static, entry.Template.Ends, entry.StreamRaw, uint32(0)
	for hole := range holes {
		end := binary.LittleEndian.Uint32(ends[hole*4:])
		if end < previous || uint64(end) > uint64(len(static)) {
			return dst[:start], false
		}
		dst = append(dst, static[previous:end]...)
		previous = end
		stream, admitted := compactstream.AdmittedWithDict(streamRaw, entry.Dict)
		if !admitted {
			return dst[:start], false
		}
		var ok bool
		dst, ok = compactstream.AppendStreamHoleVCC1(
			dst, stream, hole, stream.ShapeCoordinate(row, ordinal),
			true, &refInt, &refDict, &refIntMask, &refDictMask,
		)
		if !ok {
			return dst[:start], false
		}
		streamRaw = streamRaw[stream.Encoded():]
	}
	return append(dst, static[previous:]...), true
}

// VCC1HoleLength computes the rendered byte length of one hole stream while
// populating stack-local reference caches for downstream CrossDelta/CrossFD holes.
func VCC1HoleLength(
	stream compactstream.View,
	hole, row, ordinal int,
	refInt *[compactstream.VCCMaxRefHoles]int64,
	refDict *[compactstream.VCCMaxRefHoles]uint32,
	refIntMask, refDictMask *uint16,
) (int, bool) {
	switch stream.Kind() {
	case compactstream.KindFOR, compactstream.KindDelta, compactstream.KindDeltaPack, compactstream.KindDate:
		val, decOK := stream.VCCIntAt(ordinal)
		if !decOK {
			return 0, false
		}
		if hole < compactstream.VCCMaxRefHoles {
			refInt[hole] = val
			*refIntMask |= 1 << uint(hole)
		}
		if stream.Kind() == compactstream.KindDate {
			return 12, true
		}
		return compactstream.VCCCanonicalIntLen(val), true
	case compactstream.KindDictionary:
		id, decOK := stream.VCCDictIDAt(ordinal)
		if !decOK {
			return 0, false
		}
		if hole < compactstream.VCCMaxRefHoles {
			refDict[hole] = id
			*refDictMask |= 1 << uint(hole)
		}
		val, entryOK := stream.DictionaryEntry(int(id))
		return len(val), entryOK
	case compactstream.KindCrossDelta:
		data := stream.Data()
		if len(data) < compactstream.VCCCrossDeltaHeaderBytes {
			return 0, false
		}
		refHole := int(binary.LittleEndian.Uint16(data[0:]))
		if refHole >= hole || refHole >= compactstream.VCCMaxRefHoles || *refIntMask&(1<<uint(refHole)) == 0 {
			return 0, false
		}
		val, isDate, decOK := stream.DecodeCrossDeltaAt(ordinal, refInt[refHole])
		if !decOK {
			return 0, false
		}
		if isDate {
			return 12, true
		}
		return compactstream.VCCCanonicalIntLen(val), true
	case compactstream.KindCrossFD:
		data := stream.Data()
		if len(data) < compactstream.VCCCrossFDHeaderBytes {
			return 0, false
		}
		refHole := int(binary.LittleEndian.Uint16(data[0:]))
		if refHole >= hole || refHole >= compactstream.VCCMaxRefHoles || *refDictMask&(1<<uint(refHole)) == 0 {
			return 0, false
		}
		bID, decOK := stream.CrossFDIDAt(ordinal, refDict[refHole])
		if !decOK {
			return 0, false
		}
		val, entryOK := stream.DictionaryEntry(bID)
		return len(val), entryOK
	default:
		return streamValueLen(stream, stream.ShapeCoordinate(row, ordinal))
	}
}

// AppendStreamHoleWithOldRefs decodes coord from oldStream using pre-opened
// oldRefs for any CrossDelta/CrossFD reference.
func AppendStreamHoleWithOldRefs(
	dst []byte,
	oldStream compactstream.View,
	hole, coord int,
	oldRefs *[compactstream.VCCMaxRefHoles]compactstream.View,
) ([]byte, bool) {
	return AppendStreamHoleWithCoords(dst, oldStream, hole, coord, coord, oldRefs)
}

// AppendStreamHoleWithCoords decodes (rank, ord) from oldStream using
// pre-opened oldRefs for any CrossDelta/CrossFD reference.
func AppendStreamHoleWithCoords(
	dst []byte,
	oldStream compactstream.View,
	hole, rank, ord int,
	oldRefs *[compactstream.VCCMaxRefHoles]compactstream.View,
) ([]byte, bool) {
	coord := oldStream.ShapeCoordinate(rank, ord)
	switch oldStream.Kind() {
	case compactstream.KindCrossDelta:
		data := oldStream.Data()
		if len(data) < compactstream.VCCCrossDeltaHeaderBytes {
			return dst, false
		}
		refHole := int(binary.LittleEndian.Uint16(data[0:]))
		if refHole >= hole || refHole >= compactstream.VCCMaxRefHoles {
			return dst, false
		}
		refCoord := oldRefs[refHole].ShapeCoordinate(rank, ord)
		refVal, ok := oldRefs[refHole].VCCIntAt(refCoord)
		if !ok {
			return dst, false
		}
		return oldStream.AppendCrossDeltaAt(dst, coord, refVal)
	case compactstream.KindCrossFD:
		data := oldStream.Data()
		if len(data) < compactstream.VCCCrossFDHeaderBytes {
			return dst, false
		}
		refHole := int(binary.LittleEndian.Uint16(data[0:]))
		if refHole >= hole || refHole >= compactstream.VCCMaxRefHoles {
			return dst, false
		}
		refCoord := oldRefs[refHole].ShapeCoordinate(rank, ord)
		refID, ok := oldRefs[refHole].VCCDictIDAt(refCoord)
		if !ok {
			return dst, false
		}
		return oldStream.AppendCrossFDAt(dst, coord, refID)
	default:
		return oldStream.AppendValue(dst, coord)
	}
}

// DecodeVCC1PointCell decodes a single cell from stream (including CrossDelta
// and CrossFD) into a PointValue, returning native int64 without formatting
// JSON for non-date CrossDelta values.
func DecodeVCC1PointCell(
	stream compactstream.View,
	hole, rank, ord int,
	vccRefs *[compactstream.VCCMaxRefHoles]compactstream.View,
	valueBuf *[]byte,
	keepRaw bool,
) (PointValue, bool) {
	coord := stream.ShapeCoordinate(rank, ord)
	if stream.Kind() == compactstream.KindCrossDelta {
		data := stream.Data()
		if len(data) >= compactstream.VCCCrossDeltaHeaderBytes && data[3]&compactstream.VCCStreamFlagDate == 0 {
			refHole := int(binary.LittleEndian.Uint16(data[0:]))
			if refHole < hole && refHole < compactstream.VCCMaxRefHoles {
				refCoord := vccRefs[refHole].ShapeCoordinate(rank, ord)
				if refVal, ok := vccRefs[refHole].VCCIntAt(refCoord); ok {
					if iv, _, ok := stream.DecodeCrossDeltaAt(coord, refVal); ok {
						return PointValue{Kind: PointInt64, IntVal: iv}, true
					}
				}
			}
			return PointValue{}, false
		}
	}
	start := len(*valueBuf)
	out, ok := AppendStreamHoleWithCoords(*valueBuf, stream, hole, rank, ord, vccRefs)
	if !ok {
		return PointValue{}, false
	}
	*valueBuf = out
	return compactstream.ParsePointScalar(out[start:], keepRaw)
}
