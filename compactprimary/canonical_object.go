package compactprimary

import (
	"bytes"
	"math"
	"unicode/utf8"
)

// UnionMember records byte spans of a top-level "key":value pair inside a
// canonical JSON object.
type UnionMember struct {
	KeyStart, KeyEnd uint32
	ValStart, ValEnd uint32
}

// ParseASCIIUint parses a non-empty unsigned decimal ASCII byte slice without
// allocating or overflowing int.
func ParseASCIIUint(b []byte) (int, bool) {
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

// UnescapeJSONStringInto decodes the body of a JSON string (without surrounding
// quotes) and appends the UTF-8 bytes onto dst. When rejectControl is true,
// unescaped bytes < 0x20 are rejected. Lone UTF-16 surrogates are rejected.
func UnescapeJSONStringInto(inner, dst []byte, rejectControl bool) ([]byte, bool) {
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

// UnquoteUnionKey returns the unquoted UTF-8 bytes of a canonical JSON string.
// For clean keys without backslashes it borrows quoted[1:len-1] directly.
func UnquoteUnionKey(quoted, dst []byte) ([]byte, bool) {
	if len(quoted) < 2 || quoted[0] != '"' || quoted[len(quoted)-1] != '"' {
		return nil, false
	}
	inner := quoted[1 : len(quoted)-1]
	if bytes.IndexByte(inner, '\\') < 0 {
		return inner, utf8.Valid(inner)
	}
	out, ok := UnescapeJSONStringInto(inner, dst, false)
	if !ok || !utf8.Valid(out[len(dst):]) {
		return nil, false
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

// SkipJSONWS advances pos past ASCII JSON whitespace bytes.
func SkipJSONWS(src []byte, pos int) int {
	if pos < len(src) && src[pos] > ' ' {
		return pos
	}
	for pos < len(src) {
		switch src[pos] {
		case ' ', '\t', '\r', '\n':
			pos++
		default:
			return pos
		}
	}
	return pos
}

// ScanJSONString scans a JSON string literal starting at src[pos] == '"' within
// src[:end]. It returns the index immediately after the closing quote, whether
// any backslash escape was encountered, and whether the string is well-formed.
func ScanJSONString(src []byte, pos, end int, rejectControl bool) (next int, hasEsc, ok bool) {
	if pos >= end || src[pos] != '"' {
		return -1, false, false
	}
	pos++
	for pos < end {
		c := src[pos]
		if c == '"' {
			return pos + 1, hasEsc, true
		}
		if c == '\\' {
			hasEsc = true
			pos += 2
			if rejectControl && pos > end {
				return -1, true, false
			}
			continue
		}
		if rejectControl && c < 0x20 {
			return -1, hasEsc, false
		}
		pos++
	}
	return -1, hasEsc, false
}

// SkipJSONValue advances past one JSON value within src[:end]. When allowWS is
// true, leading whitespace is skipped and raw control bytes inside strings are
// rejected; otherwise canonical (whitespace-free) framing is assumed.
func SkipJSONValue(src []byte, pos, end int, allowWS bool) int {
	if allowWS {
		pos = SkipJSONWS(src, pos)
	}
	if pos >= end {
		return -1
	}
	switch src[pos] {
	case '"':
		next, _, ok := ScanJSONString(src, pos, end, allowWS)
		if !ok {
			return -1
		}
		return next
	case '{', '[':
		depth := 1
		pos++
		for pos < end {
			switch src[pos] {
			case '"':
				next, _, ok := ScanJSONString(src, pos, end, allowWS)
				if !ok {
					return -1
				}
				pos = next
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return pos + 1
				}
			}
			pos++
		}
		return -1
	default:
		start := pos
		for pos < end {
			c := src[pos]
			if c == ',' || c == '}' || c == ']' || (allowWS && (c == ' ' || c == '\t' || c == '\n' || c == '\r')) {
				break
			}
			pos++
		}
		if allowWS && pos == start {
			return -1
		}
		return pos
	}
}

func nextCanonicalObjectMember(src []byte, pos, end int) (m UnionMember, nextPos int, ok bool) {
	if pos >= end || src[pos] != '"' {
		return m, -1, false
	}
	keyStart := pos
	next, _, ok := ScanJSONString(src, pos, end, false)
	if !ok || next >= end || src[next] != ':' {
		return m, -1, false
	}
	keyEnd := next
	valStart := next + 1
	valEnd := SkipJSONValue(src, valStart, end, false)
	if valEnd < 0 {
		return m, -1, false
	}
	return UnionMember{
		KeyStart: uint32(keyStart), KeyEnd: uint32(keyEnd),
		ValStart: uint32(valStart), ValEnd: uint32(valEnd),
	}, valEnd, true
}

// ScanCanonicalObjectMembers parses top-level "key":value pairs of a canonical
// JSON object without allocating. Returns ok=false for non-objects or
// malformed input.
func ScanCanonicalObjectMembers(src []byte, out []UnionMember) ([]UnionMember, bool) {
	if len(src) < 2 || src[0] != '{' || src[len(src)-1] != '}' {
		return out, false
	}
	if len(src) == 2 {
		return out, true
	}
	pos, end := 1, len(src)-1
	for {
		m, next, ok := nextCanonicalObjectMember(src, pos, end)
		if !ok {
			return out, false
		}
		out = append(out, m)
		if next == end {
			return out, true
		}
		if src[next] != ',' {
			return out, false
		}
		pos = next + 1
	}
}

// fnv1a64 hashes b with 64-bit FNV-1a for internal ephemeral hash buckets.
func fnv1a64(b []byte) uint64 {
	const offset64 = 14695981039346656037
	const prime64 = 1099511628211
	h := uint64(offset64)
	for _, c := range b {
		h ^= uint64(c)
		h *= prime64
	}
	return h
}
