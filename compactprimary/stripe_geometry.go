package compactprimary

import (
	"encoding/binary"
	"math/bits"

	"github.com/thesyncim/vibecodec/compactstream"
	"github.com/thesyncim/vibecodec/tabledict"
)

// AllZero reports whether every byte in b is zero.
func AllZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

// ValidateTemplateEnds checks that a shape template's segment end-offset table
// is monotonically non-decreasing and terminates exactly at len(static).
func ValidateTemplateEnds(holes int, ends, static []byte) bool {
	if holes < 0 || len(ends) < (holes+1)*4 {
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

// OpenShapeEntry parses a single standard (or dict-template) VCS1 shape entry.
func OpenShapeEntry(raw []byte, dict *tabledict.TableDict, hasTableDict bool) (ShapeView, bool) {
	if len(raw) < ShapeHeaderBytes || (raw[6] != ShapeStandard && raw[6] != ShapeDictTpl) || raw[7] != 0 {
		return ShapeView{}, false
	}
	rows := int(binary.LittleEndian.Uint32(raw))
	holes := int(binary.LittleEndian.Uint16(raw[4:]))
	templateBytes := int(binary.LittleEndian.Uint32(raw[8:]))
	streamBytes := int(binary.LittleEndian.Uint32(raw[12:]))
	if holes < 1 || uint64(ShapeHeaderBytes)+uint64(templateBytes)+uint64(streamBytes) != uint64(len(raw)) {
		return ShapeView{}, false
	}
	var template []byte
	if raw[6] == ShapeDictTpl {
		if !hasTableDict || dict == nil || templateBytes != 2 {
			return ShapeView{}, false
		}
		tplID := binary.LittleEndian.Uint16(raw[ShapeHeaderBytes : ShapeHeaderBytes+2])
		var ok bool
		template, ok = dict.Template(tplID)
		if !ok || len(template) < 8+(holes+1)*4 {
			return ShapeView{}, false
		}
	} else {
		if templateBytes < 8+(holes+1)*4 {
			return ShapeView{}, false
		}
		template = raw[ShapeHeaderBytes : ShapeHeaderBytes+templateBytes]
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
	if !ValidateTemplateEnds(holes, ends, static) {
		return ShapeView{}, false
	}
	return ShapeView{
		Rows:      rows,
		Template:  TemplateView{Raw: template, Holes: holes, Ends: ends, Static: static},
		StreamRaw: raw[ShapeHeaderBytes+templateBytes:],
		Dict:      dict,
	}, true
}

// StreamAtHole sequentially admits streams from streamRaw and returns the
// stream view at zero-based hole index target.
func StreamAtHole(streamRaw []byte, dict *tabledict.TableDict, target int) (compactstream.View, bool) {
	if target < 0 {
		return compactstream.View{}, false
	}
	raw := streamRaw
	for i := 0; i <= target; i++ {
		s, ok := compactstream.AdmittedWithDict(raw, dict)
		if !ok {
			return compactstream.View{}, false
		}
		if i == target {
			return s, true
		}
		raw = raw[s.Encoded():]
	}
	return compactstream.View{}, false
}

// StripeShapeGeometry holds zero-copy shape code and restart rank-table
// slices for a validated VCS1 stripe.
type StripeShapeGeometry struct {
	Rows       int
	ShapeCount int
	ShapeWidth int
	ShapeCodes []byte
	RankTable  []byte
	Overflow   []byte
}

// HasOverflowRows reports whether the stripe contains any overflow row bitmap.
func (g *StripeShapeGeometry) HasOverflowRows() bool {
	return g != nil && len(g.Overflow) != 0
}

// IsOverflow reports whether physical row is marked as an overflow row.
func (g *StripeShapeGeometry) IsOverflow(row int) bool {
	return g != nil && row >= 0 && row < g.Rows && len(g.Overflow) != 0 &&
		row>>3 < len(g.Overflow) && g.Overflow[row>>3]&(byte(1)<<uint(row&7)) != 0
}

// RowShape returns the shape ID stored for physical row, or -1 if out of range.
func (g *StripeShapeGeometry) RowShape(row int) int {
	if g == nil || row < 0 || row >= g.Rows {
		return -1
	}
	if g.ShapeCount == 1 && len(g.Overflow) == 0 {
		return 0
	}
	return int(compactstream.ReadBits(g.ShapeCodes, row*g.ShapeWidth, g.ShapeWidth))
}

// ShapeOrdinal returns the shape-local ordinal of physical row within shape.
func (g *StripeShapeGeometry) ShapeOrdinal(row, shape int) int {
	if g == nil || row < 0 || row >= g.Rows || shape < 0 || shape >= g.ShapeCount {
		return -1
	}
	if g.ShapeCount == 1 && len(g.Overflow) == 0 {
		return row
	}
	block := row / compactstream.RestartRows
	off := (block*g.ShapeCount + shape) * 2
	if off+2 > len(g.RankTable) {
		return -1
	}
	ordinal := int(binary.LittleEndian.Uint16(g.RankTable[off:]))
	if g.ShapeWidth == 2 {
		return ordinal + CountTwoBitShapePrefix(
			g.ShapeCodes, block*compactstream.RestartRows, row%compactstream.RestartRows, shape,
		)
	}
	for at := block * compactstream.RestartRows; at < row; at++ {
		if g.RowShape(at) == shape {
			ordinal++
		}
	}
	return ordinal
}

// CountTwoBitShapePrefix counts occurrences of shape in count consecutive
// 2-bit shape codes starting at startRow (aligned to a 4-row byte boundary).
func CountTwoBitShapePrefix(codes []byte, startRow, count, shape int) int {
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
		packed = packed[8:]
		whole -= 8
	}
	for _, value := range packed[:whole] {
		different := value ^ target
		matched += bits.OnesCount8(^(different | different>>1) & 0x55)
	}
	if trailing := count & 3; trailing != 0 {
		mask := byte(1<<uint(trailing*2)) - 1
		different := (packed[whole] ^ target) & mask
		matched += bits.OnesCount8(^(different | different>>1) & 0x55 & mask)
	}
	return matched
}
