package primaryleaf

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/thesyncim/vibejson"
	"github.com/thesyncim/vibejson/document"
)

// The scan/filter lanes and SQL column probe consume rows without rendering
// them: a row is (templateID, token stream), a template resolves a field path
// to a hole ordinal once per (leaf, template), and a hole read is a walk of at
// most a dozen one-byte tags plus lengths. Every returned slice borrows the
// admitted page under the caller's lease/epoch rules.

// UnifiedRowTokenKind classifies one decoded hole token.
type UnifiedRowTokenKind uint8

const (
	UnifiedRowTokenLiteral UnifiedRowTokenKind = iota
	UnifiedRowTokenTrue
	UnifiedRowTokenFalse
	UnifiedRowTokenNull
	UnifiedRowTokenInt
)

// Hole resolution results below the valid ordinals. Resolution is per
// (template, path), cached by the caller, and amortized over the leaf's rows.
const (
	// UnifiedHoleAbsent: the path names no value in this template's shape.
	// Every row of the template shares the shape, so the field is absent from
	// every one of its rows — no per-row work is ever needed.
	UnifiedHoleAbsent = -1
	// UnifiedHoleContainer: the path resolves to a non-empty object or array,
	// which spans multiple holes and skeleton segments. Consumers take the
	// render path for these rows.
	UnifiedHoleContainer = -2
)

// UnifiedHoleResolver resolves a fixed field path against unified-leaf
// templates and against rendered canonical documents. It owns all scratch the
// resolutions need (skeleton fill buffer, tape storage, decoded-key scratch),
// so a warmed resolver allocates nothing. A resolver is single-consumer.
//
// Path syntax is a JSON-pointer-style "/a/b" chain of object member names;
// a segment of decimal digits additionally matches that array element index.
// Path segments use RFC 6901 decoding, including empty member names and ~0/~1
// escapes, so a storage-native filter addresses exactly the same fields as the
// query compiler's canonical pointer spelling.
type UnifiedHoleResolver struct {
	path       []byte
	segments   [][2]int32
	filled     []byte
	entries    []vibejson.IndexEntry
	keyScratch []byte
}

// SetPath parses and retains the target path. It must be called before any
// resolution and may be called again to retarget the resolver.
func (r *UnifiedHoleResolver) SetPath(path []byte) error {
	if len(path) < 2 || path[0] != '/' {
		return fmt.Errorf("%w: unified field path %q", ErrInvalidWrite, path)
	}
	r.path = r.path[:0]
	r.segments = r.segments[:0]
	for rawStart := 1; ; {
		rawEnd := rawStart
		for rawEnd < len(path) && path[rawEnd] != '/' {
			rawEnd++
		}
		start := len(r.path)
		for i := rawStart; i < rawEnd; i++ {
			if path[i] != '~' {
				r.path = append(r.path, path[i])
				continue
			}
			if i+1 >= rawEnd || (path[i+1] != '0' && path[i+1] != '1') {
				return fmt.Errorf("%w: invalid unified field path escape in %q", ErrInvalidWrite, path)
			}
			i++
			if path[i] == '0' {
				r.path = append(r.path, '~')
			} else {
				r.path = append(r.path, '/')
			}
		}
		r.segments = append(r.segments, [2]int32{int32(start), int32(len(r.path))})
		if rawEnd == len(path) {
			return nil
		}
		rawStart = rawEnd + 1
	}
}

// Segment returns the decoded bytes of path segment i.
func (r *UnifiedHoleResolver) Segment(i int) []byte {
	s := r.segments[i]
	return r.path[s[0]:s[1]]
}

// SegmentCount returns the number of decoded path segments.
func (r *UnifiedHoleResolver) SegmentCount() int {
	if r == nil {
		return 0
	}
	return len(r.segments)
}

// TopLevelSegment exposes the decoded member name for the flat projection
// fast path. A path with more than one segment stays on the general LAST
// walker, so callers cannot accidentally treat a nested pointer as a root
// object member.
func (r *UnifiedHoleResolver) TopLevelSegment() ([]byte, bool) {
	if r == nil || len(r.segments) != 1 {
		return nil, false
	}
	return r.Segment(0), true
}

// SegmentIndex parses segment i as a canonical decimal array index (no sign,
// no leading zero except "0" itself), returning -1 when it is not one.
func (r *UnifiedHoleResolver) SegmentIndex(i int) int {
	seg := r.Segment(i)
	if len(seg) == 0 {
		return -1
	}
	if len(seg) > 1 && seg[0] == '0' {
		return -1
	}
	n := 0
	for _, c := range seg {
		if c < '0' || c > '9' {
			return -1
		}
		n = n*10 + int(c-'0')
		// An index beyond any representable arity cannot match; the cap also
		// bounds the accumulator against overflow on absurd digit strings.
		if n > 1<<20 {
			return -1
		}
	}
	return n
}

// KeyEquals compares a tape key entry's decoded spelling to target. Unescaped
// keys compare as source aliases; escaped keys decode once into the reusable
// scratch.
func (r *UnifiedHoleResolver) KeyEquals(src []byte, ke *vibejson.IndexEntry, target []byte) bool {
	if ke.Flags()&document.TapeFlagEscaped == 0 {
		return bytes.Equal(src[ke.Start+1:ke.End-1], target)
	}
	r.keyScratch = r.keyScratch[:0]
	node := vibejson.Node{Src: &src[0], Entry: ke}
	r.keyScratch, _ = node.AppendText(r.keyScratch)
	return bytes.Equal(r.keyScratch, target)
}

// BuildIndex builds a tape over src into the resolver's reusable entry
// storage, growing it on ErrIndexFull.
func (r *UnifiedHoleResolver) BuildIndex(src []byte) (vibejson.Index, error) {
	for {
		index, err := vibejson.BuildIndex(src, r.entries[:cap(r.entries)])
		if err == nil {
			r.entries = index.Entries
			return index, nil
		}
		if !errors.Is(err, document.ErrIndexFull) {
			return vibejson.Index{}, err
		}
		grown := cap(r.entries) * 2
		if grown < 64 {
			grown = 64
		}
		r.entries = make([]vibejson.IndexEntry, 0, grown)
	}
}

// ResolveTemplate resolves r's path against a template defined by its hole
// count, little-endian u32 cumulative static segment ends, and static bytes.
// It returns a non-negative hole ordinal, UnifiedHoleAbsent, or
// UnifiedHoleContainer.
func (r *UnifiedHoleResolver) ResolveTemplate(holes int, ends, static []byte) int {
	if holes < 0 || len(ends) < (holes+1)*4 {
		return UnifiedHoleContainer
	}
	r.filled = r.filled[:0]
	previous := 0
	for segment := 0; segment <= holes; segment++ {
		end := int(ReadUint32(ends[segment*4:]))
		if end < previous || end > len(static) {
			return UnifiedHoleContainer
		}
		if segment > 0 {
			r.filled = append(r.filled, "null"...)
		}
		r.filled = append(r.filled, static[previous:end]...)
		previous = end
	}
	index, err := r.BuildIndex(r.filled)
	if err != nil {
		return UnifiedHoleContainer
	}
	_, result, done := r.ResolveWalk(r.filled, index.Entries, 0, 0, true, 0)
	if !done {
		return UnifiedHoleAbsent
	}
	return result
}

// FillTemplate fills a template skeleton with "null" placeholders into r's
// reusable buffer and builds its structural tape.
func (r *UnifiedHoleResolver) FillTemplate(holes int, ends, static []byte) ([]byte, vibejson.Index, bool) {
	if holes < 0 || len(ends) < (holes+1)*4 {
		return nil, vibejson.Index{}, false
	}
	r.filled = r.filled[:0]
	previous := 0
	for segment := 0; segment <= holes; segment++ {
		end := int(ReadUint32(ends[segment*4:]))
		if end < previous || end > len(static) {
			return nil, vibejson.Index{}, false
		}
		if segment > 0 {
			r.filled = append(r.filled, "null"...)
		}
		r.filled = append(r.filled, static[previous:end]...)
		previous = end
	}
	index, err := r.BuildIndex(r.filled)
	if err != nil {
		return nil, vibejson.Index{}, false
	}
	return r.filled, index, true
}

// ResolveWalk walks the filled skeleton's tape in document order, counting
// holes (every entry with Next == 1 is a hole: the filler nulls stand exactly
// where the encoder extracted spans). onPath means the path to this
// value equals segments[:seg]. It returns the hole count after the subtree,
// plus the decided result once the target's fate is known.
// Duplicate keys are resolved to the first member in canonical order.
func (r *UnifiedHoleResolver) ResolveWalk(
	src []byte, entries []vibejson.IndexEntry, i, seg int, onPath bool, hole int,
) (nextHole, result int, done bool) {
	e := &entries[i]
	if e.Next == 1 {
		if onPath {
			if seg == len(r.segments) {
				return hole + 1, hole, true
			}
			// The path descends below a scalar leaf: absent in this shape.
			return hole + 1, UnifiedHoleAbsent, true
		}
		return hole + 1, 0, false
	}
	if onPath && seg == len(r.segments) {
		return hole, UnifiedHoleContainer, true
	}
	switch e.Kind() {
	case document.Array:
		count := int(e.Count())
		target := -1
		if onPath {
			target = r.SegmentIndex(seg)
			if target < 0 || target >= count {
				return hole, UnifiedHoleAbsent, true
			}
		}
		child := i + 1
		for m := 0; m < count; m++ {
			childOnPath := onPath && m == target
			nextSeg := seg
			if childOnPath {
				nextSeg++
			}
			hole, result, done = r.ResolveWalk(src, entries, child, nextSeg, childOnPath, hole)
			if done {
				return hole, result, true
			}
			child += int(entries[child].Next)
		}
		return hole, 0, false
	case document.Object:
		count := int(e.Count())
		matched := false
		key := i + 1
		for m := 0; m < count; m++ {
			ke := &entries[key]
			childOnPath := false
			if onPath && !matched && r.KeyEquals(src, ke, r.Segment(seg)) {
				// Duplicate keys are retained at rest: the first member in
				// canonical order wins, deterministically.
				childOnPath = true
				matched = true
			}
			value := key + 1
			nextSeg := seg
			if childOnPath {
				nextSeg++
			}
			hole, result, done = r.ResolveWalk(src, entries, value, nextSeg, childOnPath, hole)
			if done {
				return hole, result, true
			}
			key = value + int(entries[value].Next)
		}
		if onPath {
			return hole, UnifiedHoleAbsent, true
		}
		return hole, 0, false
	default:
		// A non-container with Next != 1 cannot appear in a valid tape.
		return hole, UnifiedHoleAbsent, true
	}
}

// ResolveWalkLast is the projection lane's SQL path resolver. Unlike
// ResolveWalk, it inspects every member with a matching key because query
// paths use the last duplicate key. It also carries the hole count through
// every matched subtree: an earlier container or array may contain holes
// before a later duplicate scalar, and the later value must get the later
// ordinal.
func (r *UnifiedHoleResolver) ResolveWalkLast(
	src []byte, entries []vibejson.IndexEntry, i, seg, hole int,
) (nextHole, result int, matched, ok bool) {
	if r == nil || i < 0 || i >= len(entries) {
		return hole, UnifiedHoleAbsent, false, false
	}
	e := &entries[i]
	kind := e.Kind()
	if kind != document.Array && kind != document.Object {
		if e.Next != 1 {
			return hole, UnifiedHoleAbsent, false, false
		}
		if seg == len(r.segments) {
			return hole + 1, hole, true, true
		}
		return hole + 1, UnifiedHoleAbsent, true, true
	}
	if seg == len(r.segments) {
		count, ok := SubtreeHoles(entries, i)
		if !ok {
			return hole, UnifiedHoleAbsent, false, false
		}
		return hole + count, UnifiedHoleContainer, true, true
	}
	switch kind {
	case document.Array:
		count := int(e.Count())
		target := r.SegmentIndex(seg)
		if target < 0 || target >= count {
			n, ok := SubtreeHoles(entries, i)
			if !ok {
				return hole, UnifiedHoleAbsent, false, false
			}
			return hole + n, UnifiedHoleAbsent, true, true
		}
		child := i + 1
		var resultValue int
		for m := 0; m < count; m++ {
			if child < 0 || child >= len(entries) {
				return hole, UnifiedHoleAbsent, false, false
			}
			value := child
			if m == target {
				var childMatched bool
				next, candidate, found, childOK := r.ResolveWalkLast(
					src, entries, value, seg+1, hole,
				)
				if !childOK {
					return hole, UnifiedHoleAbsent, false, false
				}
				hole, resultValue, childMatched = next, candidate, found
				if !childMatched {
					return hole, UnifiedHoleAbsent, false, false
				}
			} else {
				n, childOK := SubtreeHoles(entries, value)
				if !childOK {
					return hole, UnifiedHoleAbsent, false, false
				}
				hole += n
			}
			step := int(entries[value].Next)
			if step <= 0 || step > len(entries)-value {
				return hole, UnifiedHoleAbsent, false, false
			}
			child = value + step
		}
		return hole, resultValue, true, true

	case document.Object:
		count := int(e.Count())
		child := i + 1
		foundKey := false
		resultValue := UnifiedHoleAbsent
		for range count {
			if child < 0 || child+1 >= len(entries) {
				return hole, UnifiedHoleAbsent, false, false
			}
			key := &entries[child]
			value := child + 1
			if key.Flags()&document.TapeFlagKey == 0 {
				return hole, UnifiedHoleAbsent, false, false
			}
			if r.KeyEquals(src, key, r.Segment(seg)) {
				next, candidate, found, childOK := r.ResolveWalkLast(
					src, entries, value, seg+1, hole,
				)
				if !childOK || !found {
					return hole, UnifiedHoleAbsent, false, false
				}
				hole, resultValue, foundKey = next, candidate, true
			} else {
				n, childOK := SubtreeHoles(entries, value)
				if !childOK {
					return hole, UnifiedHoleAbsent, false, false
				}
				hole += n
			}
			step := int(entries[value].Next)
			if step <= 0 || step > len(entries)-value {
				return hole, UnifiedHoleAbsent, false, false
			}
			child = value + step
		}
		if !foundKey {
			resultValue = UnifiedHoleAbsent
		}
		return hole, resultValue, true, true
	}
	return hole, UnifiedHoleAbsent, false, false
}

// SubtreeHoles counts scalar holes in one tape subtree. It is deliberately
// independent of path matching so a duplicate resolver can continue after a
// matched container and retain the correct ordinal for a later duplicate value.
func SubtreeHoles(entries []vibejson.IndexEntry, i int) (int, bool) {
	if i < 0 || i >= len(entries) {
		return 0, false
	}
	e := &entries[i]
	kind := e.Kind()
	if kind != document.Array && kind != document.Object {
		return 1, e.Next == 1
	}
	count := int(e.Count())
	child := i + 1
	total := 0
	for range count {
		value := child
		if kind == document.Object {
			if child < 0 || child+1 >= len(entries) {
				return 0, false
			}
			value = child + 1
		}
		n, ok := SubtreeHoles(entries, value)
		if !ok || n > int(^uint(0)>>1)-total {
			return 0, false
		}
		total += n
		if value < 0 || value >= len(entries) {
			return 0, false
		}
		step := int(entries[value].Next)
		if step <= 0 || step > len(entries)-value {
			return 0, false
		}
		child = value + step
	}
	return total, true
}

// PathSpanOf resolves the resolver's path against an arbitrary rendered
// document and returns the value's spelling span within doc. Missing paths
// report found == false; malformed documents report an error.
func (r *UnifiedHoleResolver) PathSpanOf(doc []byte) (start, end uint32, found bool, err error) {
	index, err := r.BuildIndex(doc)
	if err != nil {
		return 0, 0, false, err
	}
	entries := index.Entries
	i := 0
	for seg := range r.segments {
		e := &entries[i]
		switch e.Kind() {
		case document.Object:
			count := int(e.Count())
			key := i + 1
			next := -1
			for m := 0; m < count; m++ {
				if r.KeyEquals(doc, &entries[key], r.Segment(seg)) {
					next = key + 1
					break
				}
				key += 1 + int(entries[key+1].Next)
			}
			if next < 0 {
				return 0, 0, false, nil
			}
			i = next
		case document.Array:
			target := r.SegmentIndex(seg)
			if target < 0 || target >= int(e.Count()) {
				return 0, 0, false, nil
			}
			child := i + 1
			for m := 0; m < target; m++ {
				child += int(entries[child].Next)
			}
			i = child
		default:
			return 0, 0, false, nil
		}
	}
	return entries[i].Start, entries[i].End, true, nil
}

// ReadUint32 decodes a little-endian uint32 from b.
func ReadUint32(b []byte) uint32 {
	_ = b[3]
	return uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | uint32(b[3])<<24
}
