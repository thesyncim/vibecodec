package compactprimary

import (
	"bytes"
	"encoding/binary"

	"github.com/thesyncim/vibecodec/compactstream"
)

// MaskSubfieldKind identifies how a nested subfield resolves against a cached
// shape template.
const (
	MaskSubNone uint8 = iota
	MaskSubMissing
	MaskSubConst
	MaskSubDirectHole
)

// MaxMaskProjectMembers caps the number of top-level JSON members parsed from a
// single shape template.
const MaxMaskProjectMembers = 256

// MaskSubfieldSpec selects one nested top-level key inside a projected column.
type MaskSubfieldSpec struct {
	ColIdx int
	SubKey string
}

// MaskProjectMember describes one top-level member inside a parsed JSON shape template.
type MaskProjectMember struct {
	KeyStart  uint32
	KeyEnd    uint32
	ValStart  uint32
	ValEnd    uint32
	HoleStart uint16
	HoleEnd   uint16
	IsDirect  bool
}

// MaskShapeTemplate caches the parsed top-level JSON member layout and
// projected column/subfield mappings for one compact shape template.
type MaskShapeTemplate struct {
	Static      []byte
	Ends        []byte
	Holes       int
	MemberCount int
	KeyArena    []byte
	Members     []MaskProjectMember

	WhereKey    string
	WhereMember int
	ProjValid   bool
	ProjCount   int
	ProjKeys    [MaxPointCols]string
	ProjMembers [MaxPointCols]int
	MaxHole     int
	Needed      [MaxPointCols]uint8
	SubValid    bool
	SubCount    int
	SubSpecs    [MaxMaskSubfields]MaskSubfieldSpec
	SubKind     [MaxPointCols]uint8
	SubConst    [MaxPointCols]PointValue
	SubHole     [MaxPointCols]uint16
	Valid       bool
}

// LookupMaskTemplateCache returns the index of tpl in cache, parsing it into
// the ring slot at *next on a cache miss. Returns -1 if tpl is unsupported.
func LookupMaskTemplateCache(cache []MaskShapeTemplate, next *int, tpl *TemplateView) int {
	for i := range cache {
		c := &cache[i]
		if c.Valid && c.Holes == tpl.Holes &&
			bytes.Equal(c.Static, tpl.Static) &&
			bytes.Equal(c.Ends, tpl.Ends) {
			return i
		}
	}
	idx := *next
	*next = (idx + 1) % len(cache)
	if !cache[idx].Parse(tpl) {
		cache[idx].Valid = false
		return -1
	}
	return idx
}

// ResolveTemplateSubfield looks up top-level member subKey inside a nested
// JSON object template span static[m.ValStart:m.ValEnd) over holes
// [m.HoleStart, m.HoleEnd). Returns MaskSubNone on any non-object, escape,
// duplicate key, or dynamic/nested value.
func ResolveTemplateSubfield(static, ends []byte, m *MaskProjectMember, subKey string) (uint8, PointValue, uint16) {
	pos := SkipJSONWS(static, int(m.ValStart))
	end := int(m.ValEnd)
	if pos >= end || static[pos] != '{' {
		return MaskSubNone, PointValue{}, 0
	}
	pos++
	h := int(m.HoleStart)
	hEnd := int(m.HoleEnd)
	found := false
	foundKind := MaskSubNone
	var foundConst PointValue
	var foundHole uint16
	for {
		pos = SkipJSONWS(static, pos)
		if pos >= end {
			return MaskSubNone, PointValue{}, 0
		}
		if static[pos] == '}' {
			if h != hEnd || SkipJSONWS(static, pos+1) != end {
				return MaskSubNone, PointValue{}, 0
			}
			if !found {
				return MaskSubMissing, PointValue{}, 0
			}
			return foundKind, foundConst, foundHole
		}
		kStart, kEnd, vPos, ok := scanMaskMemberKey(static, ends, pos, end, h, hEnd)
		if !ok {
			return MaskSubNone, PointValue{}, 0
		}
		keyMatch := string(static[kStart:kEnd]) == subKey
		vHoleStart := h
		var vStart, vEnd int
		var isDirect bool
		vStart, vEnd, pos, h, isDirect, ok = scanMaskMemberValue(static, ends, vPos, end, h, hEnd)
		if !ok {
			return MaskSubNone, PointValue{}, 0
		}
		if keyMatch {
			if found {
				return MaskSubNone, PointValue{}, 0
			}
			if isDirect {
				found = true
				foundKind = MaskSubDirectHole
				foundHole = uint16(vHoleStart)
			} else if h != vHoleStart {
				return MaskSubNone, PointValue{}, 0
			} else {
				parsed, pok := compactstream.ParsePointScalar(static[SkipJSONWS(static, vStart):vEnd], true)
				if !pok {
					return MaskSubNone, PointValue{}, 0
				}
				found = true
				foundKind = MaskSubConst
				foundConst = parsed
			}
		}
		if static[pos] == ',' {
			pos++
			continue
		}
		if static[pos] == '}' {
			if h != hEnd || SkipJSONWS(static, pos+1) != end {
				return MaskSubNone, PointValue{}, 0
			}
			if !found {
				return MaskSubMissing, PointValue{}, 0
			}
			return foundKind, foundConst, foundHole
		}
		return MaskSubNone, PointValue{}, 0
	}
}

// Parse parses top-level JSON members from tpl's static bytes and hole ends.
// It rejects escaped or duplicate keys, holes inside strings or keys, and
// non-object roots.
func (dst *MaskShapeTemplate) Parse(tpl *TemplateView) bool {
	dst.Valid = false
	dst.ProjValid = false
	if tpl.Holes < 0 || len(tpl.Static) == 0 || len(tpl.Ends) < (tpl.Holes+1)*4 {
		return false
	}
	static := tpl.Static
	ends := tpl.Ends
	holes := tpl.Holes

	pos := SkipJSONWS(static, 0)
	if pos >= len(static) || static[pos] != '{' {
		return false
	}
	pos++
	h := 0
	dst.KeyArena = dst.KeyArena[:0]
	dst.Members = dst.Members[:0]

	for {
		pos = SkipJSONWS(static, pos)
		if pos >= len(static) {
			return false
		}
		if static[pos] == '}' {
			if h != holes {
				return false
			}
			break
		}
		if len(dst.Members) >= MaxMaskProjectMembers {
			return false
		}
		keyStart, keyEnd, vPos, ok := scanMaskMemberKey(static, ends, pos, len(static), h, holes)
		if !ok {
			return false
		}
		holeStart := h
		var valStart, valEnd int
		var isDirect bool
		valStart, valEnd, pos, h, isDirect, ok = scanMaskMemberValue(static, ends, vPos, len(static), h, holes)
		if !ok {
			return false
		}
		kBytes := static[keyStart:keyEnd]
		for prev := range dst.Members {
			if bytes.Equal(dst.KeyArena[dst.Members[prev].KeyStart:dst.Members[prev].KeyEnd], kBytes) {
				return false
			}
		}
		ks := uint32(len(dst.KeyArena))
		dst.KeyArena = append(dst.KeyArena, kBytes...)
		ke := uint32(len(dst.KeyArena))
		dst.Members = append(dst.Members, MaskProjectMember{
			KeyStart:  ks,
			KeyEnd:    ke,
			ValStart:  uint32(valStart),
			ValEnd:    uint32(valEnd),
			HoleStart: uint16(holeStart),
			HoleEnd:   uint16(h),
			IsDirect:  isDirect,
		})
		if static[pos] == ',' {
			pos++
			continue
		}
		if static[pos] == '}' {
			if h != holes {
				return false
			}
			break
		}
		return false
	}

	dst.Static = append(dst.Static[:0], static...)
	dst.Ends = append(dst.Ends[:0], ends...)
	dst.Holes = holes
	dst.MemberCount = len(dst.Members)
	dst.Valid = true
	return true
}

func scanMaskMemberKey(static, ends []byte, pos, end, h, hEnd int) (kStart, kEnd, valPos int, ok bool) {
	if h < hEnd && int(binary.LittleEndian.Uint32(ends[h*4:])) <= pos {
		return 0, 0, 0, false
	}
	if static[pos] != '"' {
		return 0, 0, 0, false
	}
	kStart = pos + 1
	pos++
	for pos < end {
		if h < hEnd && int(binary.LittleEndian.Uint32(ends[h*4:])) <= pos {
			return 0, 0, 0, false
		}
		ch := static[pos]
		if ch == '\\' || ch < 0x20 {
			return 0, 0, 0, false
		}
		if ch == '"' {
			break
		}
		pos++
	}
	if pos >= end || static[pos] != '"' {
		return 0, 0, 0, false
	}
	kEnd = pos
	pos = SkipJSONWS(static, pos+1)
	if pos >= end || static[pos] != ':' {
		return 0, 0, 0, false
	}
	return kStart, kEnd, pos + 1, true
}

func scanMaskNestedValue(static, ends []byte, pos, end, h, hEnd int) (nextPos, nextH int, ok bool) {
	depth := 0
	for pos < end {
		for h < hEnd && int(binary.LittleEndian.Uint32(ends[h*4:])) == pos {
			if depth == 0 {
				return 0, 0, false
			}
			h++
		}
		if h < hEnd && int(binary.LittleEndian.Uint32(ends[h*4:])) < pos {
			return 0, 0, false
		}
		switch static[pos] {
		case '"':
			pos++
			for pos < end {
				if h < hEnd && int(binary.LittleEndian.Uint32(ends[h*4:])) <= pos {
					return 0, 0, false
				}
				sc := static[pos]
				if sc == '\\' {
					pos += 2
					continue
				}
				if sc == '"' {
					pos++
					break
				}
				pos++
			}
		case '{', '[':
			depth++
			pos++
		case '}', ']':
			if depth == 0 {
				return pos, h, true
			}
			depth--
			pos++
		case ',':
			if depth == 0 {
				return pos, h, true
			}
			pos++
		default:
			pos++
		}
	}
	return 0, 0, false
}

func scanMaskMemberValue(static, ends []byte, pos, end, h, hEnd int) (valStart, valEnd, nextPos, nextH int, isDirect, ok bool) {
	valStart = pos
	if h < hEnd && int(binary.LittleEndian.Uint32(ends[h*4:])) == pos {
		afterWS := SkipJSONWS(static, pos)
		if afterWS >= end || (static[afterWS] != ',' && static[afterWS] != '}') {
			return 0, 0, 0, 0, false, false
		}
		return valStart, pos, afterWS, h + 1, true, true
	}
	nextPos, nextH, ok = scanMaskNestedValue(static, ends, pos, end, h, hEnd)
	if !ok || (static[nextPos] != ',' && static[nextPos] != '}') {
		return 0, 0, 0, 0, false, false
	}
	valEnd = nextPos
	for valEnd > valStart && isMaskWS(static[valEnd-1]) {
		valEnd--
	}
	if valEnd == valStart && nextH == h {
		return 0, 0, 0, 0, false, false
	}
	return valStart, valEnd, nextPos, nextH, false, true
}

func isMaskWS(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}
