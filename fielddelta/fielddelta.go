// Package fielddelta implements pure-stdlib, zero-allocation canonical JSON
// top-level integer field parsing, strict int64 arithmetic, and in-place
// field-delta splicing.
//
// Operation codes match vjw1.FieldDeltaOpAddInt64 / vjw1.FieldDeltaOpSetInt64
// with optional signed bit-width limits encoded above bit 0.
package fielddelta

import (
	"bytes"
	"math"
	"strconv"
)

const (
	// OpAddInt64 adds operand to the existing integer field using checked int64 arithmetic.
	OpAddInt64 uint8 = 0
	// OpSetInt64 replaces the existing integer field with operand.
	OpSetInt64 uint8 = 1
	// BitsShift locates the optional signed bit-width limit encoded above bit 0.
	BitsShift = 1
)

// OpWithin constrains op so results outside signed bits-wide range are rejected.
func OpWithin(op uint8, bits int) uint8 {
	if bits >= 64 {
		return op
	}
	return op | uint8(bits)<<BitsShift
}

// FieldNameFromKeyToken strips the surrounding quote and trailing colon from a
// canonical JSON key token formatted as `"name":`.
func FieldNameFromKeyToken(fieldKey []byte) []byte {
	if len(fieldKey) >= 4 && fieldKey[0] == '"' && fieldKey[len(fieldKey)-1] == ':' && fieldKey[len(fieldKey)-2] == '"' {
		return fieldKey[1 : len(fieldKey)-2]
	}
	return nil
}

// ApplyInt64 applies op and operand to oldVal using checked signed int64
// arithmetic and any optional signed bit-width encoded by OpWithin.
func ApplyInt64(oldVal int64, op uint8, operand int64) (int64, bool) {
	newVal := operand
	if op&OpSetInt64 == 0 {
		newVal += oldVal
		if (oldVal^newVal)&(operand^newVal) < 0 {
			return 0, false
		}
	}
	if bits := op >> BitsShift; bits != 0 {
		if spare := 64 - bits; newVal<<spare>>spare != newVal {
			return 0, false
		}
	}
	return newVal, true
}

// SkipJSONWS advances past ASCII JSON whitespace bytes starting at pos.
func SkipJSONWS(src []byte, pos int) int {
	for pos < len(src) {
		switch src[pos] {
		case ' ', '\t', '\n', '\r':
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
// rejected; otherwise canonical whitespace-free framing is assumed.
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

// FindCanonicalJSONIntFieldSpan locates top-level fieldKey (formatted `"name":`)
// inside a canonical whitespace-free JSON object and returns the value byte
// span and parsed strict int64 value.
func FindCanonicalJSONIntFieldSpan(doc, fieldKey []byte) (valStart, valEnd int, oldVal int64, ok bool) {
	n := len(doc)
	if n < 2 || doc[0] != '{' || doc[n-1] != '}' {
		return 0, 0, 0, false
	}
	i := 1
	for i < n-1 {
		keyEnd, _, valid := ScanJSONString(doc, i, n, false)
		if !valid || keyEnd >= n || doc[keyEnd] != ':' {
			return 0, 0, 0, false
		}
		valStart = keyEnd + 1
		if bytes.Equal(doc[i:valStart], fieldKey) {
			valEnd = valStart
			if valEnd >= n {
				return 0, 0, 0, false
			}
			if doc[valEnd] == '-' {
				valEnd++
			}
			digitsStart := valEnd
			for valEnd < n && doc[valEnd] >= '0' && doc[valEnd] <= '9' {
				valEnd++
			}
			if valEnd == digitsStart || valEnd >= n {
				return 0, 0, 0, false
			}
			if doc[valEnd] != ',' && doc[valEnd] != '}' {
				return 0, 0, 0, false
			}
			if valEnd-digitsStart > 1 && doc[digitsStart] == '0' {
				return 0, 0, 0, false
			}
			oldVal, ok = ParseStrictInt64ASCII(doc[valStart:valEnd])
			if !ok {
				return 0, 0, 0, false
			}
			return valStart, valEnd, oldVal, true
		}
		next := SkipJSONValue(doc, valStart, n, false)
		if next < 0 || next >= n {
			return 0, 0, 0, false
		}
		if doc[next] == ',' {
			i = next + 1
			continue
		}
		return 0, 0, 0, false
	}
	return 0, 0, 0, false
}

// ParseCanonicalJSONIntFieldValue parses a top-level strict int64 field from a
// canonical JSON object.
func ParseCanonicalJSONIntFieldValue(doc, fieldKey []byte) (int64, bool) {
	_, _, oldVal, ok := FindCanonicalJSONIntFieldSpan(doc, fieldKey)
	return oldVal, ok
}

// SpliceCanonicalJSONIntField locates top-level fieldKey (formatted `"name":`)
// inside a canonical JSON object, applies op to its base-10 signed int64 token,
// and appends the updated canonical object into dst with zero allocations when
// dst has spare capacity. It returns spliced=false for any non-object, nested
// key collision, non-integer literal, malformed escape, or checked overflow.
func SpliceCanonicalJSONIntField(
	dst, doc, fieldKey []byte,
	op uint8,
	operand int64,
) (out []byte, newVal int64, unchanged bool, spliced bool) {
	valStart, valEnd, oldVal, ok := FindCanonicalJSONIntFieldSpan(doc, fieldKey)
	if !ok {
		return dst, 0, false, false
	}
	if newVal, ok = ApplyInt64(oldVal, op, operand); !ok {
		return dst, 0, false, false
	}
	if newVal == oldVal {
		return dst, newVal, true, true
	}
	dst = append(dst, doc[:valStart]...)
	dst = strconv.AppendInt(dst, newVal, 10)
	dst = append(dst, doc[valEnd:]...)
	return dst, newVal, false, true
}

// ParseStrictInt64ASCII parses a base-10 signed int64 without whitespace,
// signs other than leading '-', or overflow.
func ParseStrictInt64ASCII(b []byte) (int64, bool) {
	if len(b) == 0 {
		return 0, false
	}
	neg := false
	i := 0
	if b[0] == '-' {
		neg = true
		i = 1
		if len(b) == 1 {
			return 0, false
		}
	}
	var u uint64
	const maxPos = uint64(math.MaxInt64)
	const maxNeg = uint64(math.MaxInt64) + 1
	for ; i < len(b); i++ {
		d := b[i] - '0'
		if d > 9 {
			return 0, false
		}
		if u > (maxNeg-uint64(d))/10 {
			return 0, false
		}
		u = u*10 + uint64(d)
	}
	if neg {
		if u > maxNeg {
			return 0, false
		}
		if u == maxNeg {
			return math.MinInt64, true
		}
		return -int64(u), true
	}
	if u > maxPos {
		return 0, false
	}
	return int64(u), true
}
