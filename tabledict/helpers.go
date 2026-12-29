package tabledict

import (
	"encoding/binary"
	"unicode/utf8"

	"github.com/thesyncim/vibecodec/structural"
	"github.com/thesyncim/vibecodec/structuralfsst"
	"github.com/thesyncim/vibejson"
	"github.com/thesyncim/vibejson/document"
	"github.com/thesyncim/vibekit/crc32c"
)

const (
	// FSSTColMagic identifies a non-canonical TableDict FSST column ("VFD1").
	FSSTColMagic = tableDictFSSTColMagic
	// FSSTColCanonicalMagic identifies a canonical greedy TableDict FSST column ("VFC1").
	FSSTColCanonicalMagic = tableDictFSSTColCanonicalMagic
	// FSSTColHeaderBytes is the fixed header size of a VFD1/VFC1 column.
	FSSTColHeaderBytes = tableDictFSSTColHeaderBytes

	fsstEscapeCode      = structuralfsst.EscapeCode
	fsstMaxSymbols      = structuralfsst.MaxSymbols
	fsstMaxSymLen       = structuralfsst.MaxSymLen
	compactUnionMaxCols = 256
	OffsetBlockRows     = structural.OffsetBlockRows
)

func fsstMask(l uint8) uint64     { return structuralfsst.Mask(l) }
func loadUpTo8(src []byte) uint64 { return structuralfsst.LoadUpTo8(src) }

type rawOffsetIndex = structural.RawOffsetIndex
type fsstTable = structuralfsst.Table
type fsstScratch = structuralfsst.Scratch

// FSSTDecoder is a compact, pointer-free pre-parsed FSST symbol table stored
// inside a TableDict.
type FSSTDecoder struct {
	symCnt int
	syms   [256]uint64
	lens   [256]uint8
}

// SymCount returns the number of active symbols in d.
func (d *FSSTDecoder) SymCount() int { return d.symCnt }

// Syms returns the little-endian packed symbol values table.
func (d *FSSTDecoder) Syms() *[256]uint64 { return &d.syms }

// Lens returns the symbol byte-length table.
func (d *FSSTDecoder) Lens() *[256]uint8 { return &d.lens }

// Decode decompresses src into dst using d's symbol tables.
func (d *FSSTDecoder) Decode(dst, src []byte) []byte {
	return structuralfsst.DecodeWithTables(dst, src, &d.syms, &d.lens)
}

// DecodedLen returns the exact decoded byte length of src using d's length
// table without allocating.
func (d *FSSTDecoder) DecodedLen(src []byte) int {
	return structuralfsst.DecodedLenWithTables(src, &d.lens)
}

func (d *FSSTDecoder) decodedLen(src []byte) int {
	return d.DecodedLen(src)
}

type fsstDecoder = FSSTDecoder

func PageChecksum(b []byte) uint32 {
	return crc32c.Checksum(b)
}

func cascadeFNV1a(b []byte) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	for _, c := range b {
		h ^= uint64(c)
		h *= prime64
	}
	return h
}

func encodeRawOffsetsFromLens(dst []byte, lens []int) []byte {
	return structural.EncodeRawOffsetsFromLens(dst, lens)
}

func parseRawOffsets(src []byte, rows int) (rawOffsetIndex, []byte, error) {
	return structural.ParseRawOffsets(src, rows)
}

func fsstSymbolHeaderSize(body []byte) int {
	return structuralfsst.SymbolHeaderSize(body)
}

func buildFSSTSampleInto(dst, rows [][]byte) [][]byte {
	return structuralfsst.BuildSampleInto(dst, rows)
}

func readCompactUvarint(src []byte) (uint64, int, bool) {
	if len(src) == 0 {
		return 0, 0, false
	}
	b0 := src[0]
	if b0 < 0x80 {
		return uint64(b0), 1, true
	}
	if len(src) < 2 {
		return 0, 0, false
	}
	b1 := src[1]
	value := uint64(b0&0x7f) | uint64(b1&0x7f)<<7
	if b1 < 0x80 {
		return value, 2, true
	}
	limit := min(len(src), 10)
	for i := 2; i < limit; i++ {
		b := src[i]
		if i == 9 && b > 1 {
			return 0, 0, false
		}
		value |= uint64(b&0x7f) << uint(7*i)
		if b < 0x80 {
			return value, i + 1, true
		}
	}
	return 0, 0, false
}

func validateFSSTOffsets(idx rawOffsetIndex, data []byte, symCnt int) error {
	fidx := structuralfsst.NewOffsetIndex(idx.LenWidth(), idx.Rows(), idx.Bases(), idx.Lens())
	if err := structuralfsst.ValidateOffsets(fidx, data, symCnt); err != nil {
		return ErrTableDictCorrupt
	}
	return nil
}

func unquoteUnionKey(quoted, dst []byte) ([]byte, bool) {
	if len(quoted) < 2 || quoted[0] != '"' || quoted[len(quoted)-1] != '"' {
		return nil, false
	}
	inner := quoted[1 : len(quoted)-1]
	hasEsc := false
	for _, b := range inner {
		if b == '\\' {
			hasEsc = true
			break
		}
	}
	if !hasEsc {
		return inner, utf8.Valid(inner)
	}
	out, ok := unescapeJSONStringInto(inner, dst)
	if !ok || !utf8.Valid(out[len(dst):]) {
		return nil, false
	}
	return out, true
}

func unescapeJSONStringInto(src, dst []byte) ([]byte, bool) {
	out := dst
	for i := 0; i < len(src); i++ {
		b := src[i]
		if b != '\\' {
			out = append(out, b)
			continue
		}
		i++
		if i >= len(src) {
			return nil, false
		}
		switch src[i] {
		case '"', '\\', '/':
			out = append(out, src[i])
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
			if i+4 >= len(src) {
				return nil, false
			}
			r, ok := parseHex4(src[i+1 : i+5])
			if !ok {
				return nil, false
			}
			i += 4
			if r >= 0xD800 && r <= 0xDBFF {
				if i+6 >= len(src) || src[i+1] != '\\' || src[i+2] != 'u' {
					return nil, false
				}
				r2, ok := parseHex4(src[i+3 : i+7])
				if !ok || r2 < 0xDC00 || r2 > 0xDFFF {
					return nil, false
				}
				i += 6
				r = 0x10000 + ((r - 0xD800) << 10) + (r2 - 0xDC00)
			} else if r >= 0xDC00 && r <= 0xDFFF {
				return nil, false
			}
			out = utf8.AppendRune(out, r)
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
	var r rune
	for _, c := range b {
		r <<= 4
		switch {
		case c >= '0' && c <= '9':
			r |= rune(c - '0')
		case c >= 'a' && c <= 'f':
			r |= rune(c-'a') + 10
		case c >= 'A' && c <= 'F':
			r |= rune(c-'A') + 10
		default:
			return 0, false
		}
	}
	return r, true
}

type compactPrimaryTemplateView struct {
	raw    []byte
	holes  int
	ends   []byte
	static []byte
}

func compactProjectionTemplateIndex(
	entry compactPrimaryTemplateView,
	skeleton []byte,
	tape []vibejson.IndexEntry,
) (filled []byte, index vibejson.Index, ok bool) {
	if entry.holes < 0 || len(entry.static) == 0 || len(entry.static) > len(skeleton) ||
		entry.holes > (len(skeleton)-len(entry.static))/4 ||
		entry.holes >= len(entry.ends)/4 {
		return nil, vibejson.Index{}, false
	}
	filled = skeleton[:0]
	previous := 0
	for segment := 0; segment <= entry.holes; segment++ {
		end := int(binary.LittleEndian.Uint32(entry.ends[segment*4:]))
		if end < previous || end > len(entry.static) {
			return nil, vibejson.Index{}, false
		}
		if segment > 0 {
			filled = append(filled, "null"...)
		}
		filled = append(filled, entry.static[previous:end]...)
		previous = end
	}
	index, err := vibejson.BuildIndex(filled, tape)
	if err != nil {
		return nil, vibejson.Index{}, false
	}
	return filled, index, true
}

func compactProjectionKeyBytes(
	src []byte,
	key *vibejson.IndexEntry,
	scratch []byte,
) ([]byte, bool) {
	if key == nil || key.Start >= key.End || uint64(key.End) > uint64(len(src)) {
		return nil, false
	}
	raw := src[key.Start:key.End]
	if len(raw) < 2 {
		return nil, false
	}
	if key.Flags()&document.TapeFlagEscaped == 0 {
		return raw[1 : len(raw)-1], true
	}
	if len(raw) > cap(scratch) {
		return nil, false
	}
	out, ok := unescapeJSONStringInto(raw[1:len(raw)-1], scratch[:0])
	if !ok {
		return nil, false
	}
	return out, true
}
