package compactprimary

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"

	"github.com/thesyncim/vibejson"
	"github.com/thesyncim/vibejson/document"
)

const (
	// SummaryMaxKeyBytes bounds one canonical scalar extremum.
	// Longer values simply make that stripe/path unprunable.
	SummaryMaxKeyBytes = 256
	// SummaryMaxBytes is the complete trailing metadata ceiling per stripe,
	// including entry headers.
	SummaryMaxBytes = 4 << 10
	// SummaryHeaderBytes is the fixed header length of one summary entry.
	SummaryHeaderBytes = 8
	// SummaryValidFlag marks an enabled summary entry with valid min/max bounds.
	SummaryValidFlag = byte(1)
	// SummaryMaxSourceBytes bounds raw scalar JSON spellings considered for
	// ordered-key summary encoding.
	SummaryMaxSourceBytes = 2 * SummaryMaxKeyBytes
	// SummaryProbeBytes is the recommended scratch probe capacity covering
	// ordered-key tag, exponent, escaping, and terminator overhead.
	SummaryProbeBytes = 4 * SummaryMaxKeyBytes
)

var summaryNullBytes = []byte("null")

// SummaryTermCodec supplies ordered scalar term encoding and validation so
// summary framing stays independent of any specific index-term package.
type SummaryTermCodec struct {
	// Append encodes raw JSON scalar value (Null/Bool/Number/String) into dst.
	// Returns ok=false if the scalar cannot be encoded as a summary term.
	Append func(dst []byte, raw vibejson.RawValue) ([]byte, bool)
	// Valid reports whether term is a valid encoded summary key.
	Valid func(term []byte) bool
}

// SummaryState holds reusable caller-owned min/max extrema accumulators for
// building or widening VCS1 stripe summaries.
type SummaryState struct {
	Min   [][]byte
	Max   [][]byte
	Valid []bool
	Probe []byte
}

// Resize ensures s holds capacity for count summary slots.
func (s *SummaryState) Resize(count int) {
	if cap(s.Min) < count {
		next := make([][]byte, count)
		copy(next, s.Min[:cap(s.Min)])
		s.Min = next
	}
	s.Min = s.Min[:count]
	if cap(s.Max) < count {
		next := make([][]byte, count)
		copy(next, s.Max[:cap(s.Max)])
		s.Max = next
	}
	s.Max = s.Max[:count]
	if cap(s.Valid) < count {
		next := make([]bool, count)
		copy(next, s.Valid[:cap(s.Valid)])
		s.Valid = next
	}
	s.Valid = s.Valid[:count]
}

// Reset clears accumulated bounds and marks all slots valid.
func (s *SummaryState) Reset() {
	for i := range s.Valid {
		s.Min[i] = s.Min[i][:0]
		s.Max[i] = s.Max[i][:0]
		s.Valid[i] = true
	}
}

// Invalidate marks all summary slots invalid.
func (s *SummaryState) Invalidate() {
	clear(s.Valid)
}

// UpdateTerm evaluates pointer on raw, encodes the resulting scalar with
// codec.Append (treating missing fields as JSON null), and widens slot i.
func (s *SummaryState) UpdateTerm(
	i int,
	pointer vibejson.CompiledPointer,
	raw []byte,
	codec SummaryTermCodec,
) error {
	if codec.Append == nil {
		s.Valid[i] = false
		return nil
	}
	value, found, err := pointer.GetRawTrusted(raw)
	if err != nil {
		return err
	}
	if !found {
		value = vibejson.RawValue{Src: summaryNullBytes}
	}
	if len(value.Bytes()) > SummaryMaxSourceBytes || !IsSummaryScalarKind(value.Kind()) {
		s.Valid[i] = false
		return nil
	}
	term, ok := codec.Append(s.Probe[:0], value)
	if !ok || len(term) == 0 || len(term) > SummaryMaxKeyBytes {
		s.Valid[i] = false
		return nil
	}
	s.Probe = term
	if len(s.Min[i]) == 0 || bytes.Compare(term, s.Min[i]) < 0 {
		s.Min[i] = append(s.Min[i][:0], term...)
	}
	if len(s.Max[i]) == 0 || bytes.Compare(term, s.Max[i]) > 0 {
		s.Max[i] = append(s.Max[i][:0], term...)
	}
	return nil
}

// AddRow updates every still-valid summary slot from one canonical row.
func (s *SummaryState) AddRow(
	pointers []vibejson.CompiledPointer,
	raw []byte,
	codec SummaryTermCodec,
) error {
	for i, pointer := range pointers {
		if !s.Valid[i] {
			continue
		}
		if err := s.UpdateTerm(i, pointer, raw, codec); err != nil {
			return err
		}
	}
	return nil
}

// IsSummaryScalarKind reports whether kind is eligible for stripe summaries.
func IsSummaryScalarKind(kind document.Kind) bool {
	switch kind {
	case document.Null, document.Bool, document.Number, document.String:
		return true
	default:
		return false
	}
}

// WriteSummaryEntry encodes a single summary entry into entry, zero-filling
// unused bytes and setting the entry length header.
func WriteSummaryEntry(entry, minTerm, maxTerm []byte, valid bool) {
	clear(entry)
	binary.LittleEndian.PutUint16(entry[2:], uint16(len(entry)))
	if !valid {
		return
	}
	entry[0] = SummaryValidFlag
	binary.LittleEndian.PutUint16(entry[4:], uint16(len(minTerm)))
	binary.LittleEndian.PutUint16(entry[6:], uint16(len(maxTerm)))
	cursor := SummaryHeaderBytes
	cursor += copy(entry[cursor:], minTerm)
	copy(entry[cursor:], maxTerm)
}

// AppendPreparedSummaries appends count serialized summary entries from s to
// dst, enforcing SummaryMaxBytes by disabling entries that would overflow.
func AppendPreparedSummaries(dst []byte, s *SummaryState, count, rowCount int) []byte {
	start := len(dst)
	for i := range count {
		valid := rowCount != 0 && s != nil && i < len(s.Valid) && s.Valid[i] &&
			len(s.Min[i]) != 0 && len(s.Max[i]) != 0
		entryBytes := SummaryHeaderBytes
		if valid {
			entryBytes += len(s.Min[i]) + len(s.Max[i])
		}
		if len(dst)-start+entryBytes > SummaryMaxBytes ||
			entryBytes > int(^uint16(0)) {
			valid = false
			entryBytes = SummaryHeaderBytes
		}
		entry := len(dst)
		dst = slices.Grow(dst, entryBytes)[:entry+entryBytes]
		var minTerm, maxTerm []byte
		if valid {
			minTerm, maxTerm = s.Min[i], s.Max[i]
		}
		WriteSummaryEntry(dst[entry:], minTerm, maxTerm, valid)
	}
	return dst
}

// ValidateSummaries strictly validates raw as count contiguous VCS1 summary
// entries within SummaryMaxBytes. If validTerm is non-nil it validates each
// min/max term key.
func ValidateSummaries(raw []byte, count int, validTerm func([]byte) bool) error {
	if count < 0 || len(raw) > SummaryMaxBytes {
		return fmt.Errorf("%w: compact summary size", ErrCorrupt)
	}
	cursor := 0
	for i := 0; i < count; i++ {
		if len(raw)-cursor < SummaryHeaderBytes {
			return fmt.Errorf("%w: compact summary header", ErrCorrupt)
		}
		flags := raw[cursor]
		entryBytes := int(binary.LittleEndian.Uint16(raw[cursor+2:]))
		minBytes := int(binary.LittleEndian.Uint16(raw[cursor+4:]))
		maxBytes := int(binary.LittleEndian.Uint16(raw[cursor+6:]))
		if (flags != 0 && flags != SummaryValidFlag) ||
			raw[cursor+1] != 0 ||
			entryBytes < SummaryHeaderBytes ||
			entryBytes > len(raw)-cursor ||
			minBytes+maxBytes > entryBytes-SummaryHeaderBytes {
			return fmt.Errorf("%w: compact summary geometry", ErrCorrupt)
		}
		body := raw[cursor+SummaryHeaderBytes : cursor+entryBytes]
		if flags == 0 {
			if minBytes != 0 || maxBytes != 0 || !AllZero(body) {
				return fmt.Errorf("%w: compact summary disabled entry", ErrCorrupt)
			}
		} else {
			if minBytes == 0 || maxBytes == 0 || !AllZero(body[minBytes+maxBytes:]) {
				return fmt.Errorf("%w: compact summary bounds", ErrCorrupt)
			}
			minTerm := body[:minBytes]
			maxTerm := body[minBytes : minBytes+maxBytes]
			if (validTerm != nil && (!validTerm(minTerm) || !validTerm(maxTerm))) ||
				bytes.Compare(minTerm, maxTerm) > 0 {
				return fmt.Errorf("%w: compact summary term", ErrCorrupt)
			}
		}
		cursor += entryBytes
	}
	if cursor != len(raw) {
		return fmt.Errorf("%w: compact summary tail", ErrCorrupt)
	}
	return nil
}

// SummaryAt returns the min and max encoded terms for summary slot index, or
// valid=false if disabled or malformed.
func SummaryAt(raw []byte, index int) (minTerm, maxTerm []byte, valid bool) {
	_, _, minTerm, maxTerm, valid = SummaryEntryAt(raw, index)
	return minTerm, maxTerm, valid
}

// SummaryEntryAt locates summary slot index within raw and returns its offset,
// total entry size, min/max terms, and validity flag.
func SummaryEntryAt(
	raw []byte,
	index int,
) (offset, entryBytes int, minTerm, maxTerm []byte, valid bool) {
	if index < 0 {
		return 0, 0, nil, nil, false
	}
	cursor := 0
	for i := 0; i <= index; i++ {
		if len(raw)-cursor < SummaryHeaderBytes {
			return 0, 0, nil, nil, false
		}
		eb := int(binary.LittleEndian.Uint16(raw[cursor+2:]))
		if eb < SummaryHeaderBytes || eb > len(raw)-cursor {
			return 0, 0, nil, nil, false
		}
		if i == index {
			if raw[cursor] != SummaryValidFlag {
				return cursor, eb, nil, nil, false
			}
			minBytes := int(binary.LittleEndian.Uint16(raw[cursor+4:]))
			maxBytes := int(binary.LittleEndian.Uint16(raw[cursor+6:]))
			body := raw[cursor+SummaryHeaderBytes : cursor+eb]
			if minBytes == 0 || maxBytes == 0 || minBytes+maxBytes > len(body) {
				return 0, 0, nil, nil, false
			}
			return cursor, eb,
				body[:minBytes], body[minBytes : minBytes+maxBytes], true
		}
		cursor += eb
	}
	return 0, 0, nil, nil, false
}

// PrepareSummaryWiden derives a conservative after-replacement summary image
// without rescanning untouched rows. Returns ok=false when a widened entry
// exceeds its existing slot capacity and a full rebuild is required.
func PrepareSummaryWiden(
	summaryRaw []byte,
	summaryCount int,
	s *SummaryState,
	pointers []vibejson.CompiledPointer,
	replacementValues [][]byte,
	codec SummaryTermCodec,
) (bool, error) {
	if summaryCount == 0 {
		return true, nil
	}
	if s == nil || len(pointers) != summaryCount {
		return false, nil
	}
	s.Resize(summaryCount)
	for summary := 0; summary < summaryCount; summary++ {
		_, entryBytes, minimum, maximum, valid := SummaryEntryAt(summaryRaw, summary)
		s.Valid[summary] = valid
		s.Min[summary] = s.Min[summary][:0]
		s.Max[summary] = s.Max[summary][:0]
		if !valid {
			continue
		}
		s.Min[summary] = append(s.Min[summary], minimum...)
		s.Max[summary] = append(s.Max[summary], maximum...)
		pointer := pointers[summary]
		for _, val := range replacementValues {
			if err := s.UpdateTerm(summary, pointer, val, codec); err != nil {
				return false, err
			}
			if !s.Valid[summary] {
				break
			}
		}
		if s.Valid[summary] &&
			len(s.Min[summary])+len(s.Max[summary]) > entryBytes-SummaryHeaderBytes {
			return false, nil
		}
	}
	return true, nil
}

// RewriteSummaries overwrites dst (which must match the original summary
// section size and entry geometry) using widened bounds from s.
func RewriteSummaries(dst []byte, summaryCount int, s *SummaryState) bool {
	if s == nil || len(s.Valid) < summaryCount {
		return false
	}
	for summary := 0; summary < summaryCount; summary++ {
		offset, entryBytes, _, _, _ := SummaryEntryAt(dst, summary)
		if entryBytes < SummaryHeaderBytes || offset+entryBytes > len(dst) {
			return false
		}
		entry := dst[offset : offset+entryBytes]
		if s.Valid[summary] {
			minimum, maximum := s.Min[summary], s.Max[summary]
			if len(minimum) == 0 || len(maximum) == 0 ||
				len(minimum)+len(maximum) > entryBytes-SummaryHeaderBytes {
				return false
			}
			WriteSummaryEntry(entry, minimum, maximum, true)
			continue
		}
		WriteSummaryEntry(entry, nil, nil, false)
	}
	return true
}
