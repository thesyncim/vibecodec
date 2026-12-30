package primaryleaf

import (
	"errors"
	"fmt"

	"github.com/thesyncim/vibejson"
	"github.com/thesyncim/vibejson/x/canonical"
)

// CanonicalWorkspace aliases github.com/thesyncim/vibejson/x/canonical.Workspace.
type CanonicalWorkspace = canonical.Workspace

// NewCanonicalWorkspace delegates to vibejson/x/canonical.NewWorkspace.
func NewCanonicalWorkspace(memberCapacity, scratchCapacity int) CanonicalWorkspace {
	return canonical.NewWorkspace(memberCapacity, scratchCapacity)
}

// CanonicalSpanIndex certifies a canonical JSON document alongside the ordered
// scalar token spans within it. It aliases
// github.com/thesyncim/vibejson/x/canonical.SpanIndex so callers across
// packages share one zero-overhead representation without a split alias.
type CanonicalSpanIndex = canonical.SpanIndex

// AppendCanonicalIndexed renders index in canonical JSON form into dst.
func AppendCanonicalIndexed(dst []byte, index vibejson.Index, ws *CanonicalWorkspace) ([]byte, error) {
	out, err := canonical.AppendIndexed(dst, index, ws)
	if errors.Is(err, canonical.ErrEmptyTape) {
		return out, fmt.Errorf("%w: canonical render of empty tape", ErrInvalidWrite)
	}
	return out, err
}

// CanonicalSpanIndexOf returns a scalar-span certificate when index already
// names a canonical document.
func CanonicalSpanIndexOf(
	index vibejson.Index,
	ws *CanonicalWorkspace,
	spanStorage []UnifiedTokenSpan,
) (CanonicalSpanIndex, bool) {
	return canonical.SpanIndexOf(index, ws, spanStorage)
}

// AppendCanonicalIndexedSpans renders index in canonical JSON form and returns
// its scalar-hole certificate.
func AppendCanonicalIndexedSpans(
	dst []byte,
	index vibejson.Index,
	ws *CanonicalWorkspace,
	spanStorage []UnifiedTokenSpan,
) ([]byte, CanonicalSpanIndex, error) {
	out, c, err := canonical.AppendIndexedSpans(dst, index, ws, spanStorage)
	if errors.Is(err, canonical.ErrEmptyTape) {
		return out, CanonicalSpanIndex{}, fmt.Errorf("%w: canonical render of empty tape", ErrInvalidWrite)
	}
	if err != nil {
		return out, CanonicalSpanIndex{}, err
	}
	return out, c, nil
}

// AppendFastASCIISpans delegates to vibejson/x/canonical.AppendFastASCIISpans,
// returning a CanonicalSpanIndex on success.
func AppendFastASCIISpans(
	dst, src []byte,
	spanStorage []UnifiedTokenSpan,
	maxDepth int,
) ([]byte, CanonicalSpanIndex, bool) {
	return canonical.AppendFastASCIISpans(dst, src, spanStorage, maxDepth)
}

// AppendFastCanonicalASCII delegates to vibejson/x/canonical.AppendFastASCII.
func AppendFastCanonicalASCII(dst, src []byte, maxDepth int) (out []byte, isCanon, ok bool) {
	return canonical.AppendFastASCII(dst, src, maxDepth)
}

// ScanPlainASCIIString delegates to vibejson/x/canonical.ScanPlainASCIIString.
func ScanPlainASCIIString(src []byte, pos int) (int, bool) {
	return canonical.ScanPlainASCIIString(src, pos)
}

// ScanASCIINumber delegates to vibejson/x/canonical.ScanASCIINumber.
func ScanASCIINumber(src []byte, pos int) (int, bool) {
	return canonical.ScanASCIINumber(src, pos)
}

// IndexIsCanonical reports whether index already names a canonical JSON document.
func IndexIsCanonical(index vibejson.Index, ws *CanonicalWorkspace) bool {
	return canonical.IndexIsCanonical(index, ws)
}

// IndexIsCanonicalValidatedTape reports whether a previously validated tape
// already names a canonical JSON document without repeating raw UTF-8 checks
// over unescaped strings.
func IndexIsCanonicalValidatedTape(index vibejson.Index, ws *CanonicalWorkspace) bool {
	return canonical.IndexIsCanonicalValidatedTape(index, ws)
}
