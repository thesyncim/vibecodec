package compactleaf

import (
	"encoding/binary"
	"github.com/thesyncim/vibecodec/compactstream"
)

// appendValueOrdinalVCC1 renders a shape containing compactstream.KindCrossDelta or
// compactstream.KindCrossFD streams using O(1) stack-cached reference values/IDs.
func (v *StripeView) appendValueOrdinalVCC1(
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
		dst = append(dst, static[previous:end]...)
		previous = end
		stream, admitted := compactstream.AdmittedWithDict(streamRaw, v.Dict)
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

func vcc1HoleLength(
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
		if len(stream.Data()) < compactstream.VCCCrossDeltaHeaderBytes {
			return 0, false
		}
		refHole := int(binary.LittleEndian.Uint16(stream.Data()[0:]))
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
		if len(stream.Data()) < compactstream.VCCCrossFDHeaderBytes {
			return 0, false
		}
		refHole := int(binary.LittleEndian.Uint16(stream.Data()[0:]))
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
		var tmp [64]byte
		out, ok := stream.AppendValue(tmp[:0], stream.ShapeCoordinate(row, ordinal))
		return len(out), ok
	}
}

// appendStreamHoleWithOldRefs decodes row from oldStream using pre-opened
// oldRefs for any CrossDelta/CrossFD reference.
func appendStreamHoleWithOldRefs(
	dst []byte,
	oldStream compactstream.View,
	hole, coord int,
	oldRefs *[compactstream.VCCMaxRefHoles]compactstream.View,
) ([]byte, bool) {
	return appendStreamHoleWithCoords(dst, oldStream, hole, coord, coord, oldRefs)
}

func appendStreamHoleWithCoords(
	dst []byte,
	oldStream compactstream.View,
	hole, rank, ord int,
	oldRefs *[compactstream.VCCMaxRefHoles]compactstream.View,
) ([]byte, bool) {
	coord := oldStream.ShapeCoordinate(rank, ord)
	switch oldStream.Kind() {
	case compactstream.KindCrossDelta:
		if len(oldStream.Data()) < compactstream.VCCCrossDeltaHeaderBytes {
			return dst, false
		}
		refHole := int(binary.LittleEndian.Uint16(oldStream.Data()[0:]))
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
		if len(oldStream.Data()) < compactstream.VCCCrossFDHeaderBytes {
			return dst, false
		}
		refHole := int(binary.LittleEndian.Uint16(oldStream.Data()[0:]))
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

func decodeVCC1PointCell(
	stream compactstream.View,
	hole, rank, ord int,
	vccRefs *[compactstream.VCCMaxRefHoles]compactstream.View,
	valueBuf *[]byte,
	keepRaw bool,
) (compactstream.PointValue, bool) {
	coord := stream.ShapeCoordinate(rank, ord)
	if stream.Kind() == compactstream.KindCrossDelta && len(stream.Data()) >= compactstream.VCCCrossDeltaHeaderBytes && stream.Data()[3]&compactstream.VCCStreamFlagDate == 0 {
		refHole := int(binary.LittleEndian.Uint16(stream.Data()[0:]))
		if refHole < hole && refHole < compactstream.VCCMaxRefHoles {
			refCoord := vccRefs[refHole].ShapeCoordinate(rank, ord)
			if refVal, ok := vccRefs[refHole].VCCIntAt(refCoord); ok {
				if iv, _, ok := stream.DecodeCrossDeltaAt(coord, refVal); ok {
					return compactstream.PointValue{Kind: compactstream.PointInt64, IntVal: iv}, true
				}
			}
		}
		return compactstream.PointValue{}, false
	}
	start := len(*valueBuf)
	out, ok := appendStreamHoleWithCoords(*valueBuf, stream, hole, rank, ord, vccRefs)
	if !ok {
		return compactstream.PointValue{}, false
	}
	*valueBuf = out
	return parseCompactPointScalar(out[start:], keepRaw)
}
