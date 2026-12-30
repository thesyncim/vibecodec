// Package compactprimary implements storage-independent wire codecs, SIMD
// batch decoders, stamp sections, union-template shape coding, VCC1
// cross-column hole rendering, typed bulk-ingest encoding, VKL1-accelerated
// key lookup, JSON template subfield resolution, stripe shape geometry,
// strict integer-group visitors, min/max summary framing, conservative scalar
// replacement bounds, column-preserving merge helpers, union column
// projection, and fast scan formatters for VCS1 compact primary stripes.
//
// All code in this package is pure Go and zero-CGO (using unsafe.Sizeof only
// for scratch byte accounting, with zero unsafe.Pointer), building directly on
// compactstream, structuralfsst, tabledict, vkl1, vibejson, and
// vibekit/orderedkey with optional Go 1.27 GOEXPERIMENT=simd (NEON/AVX2)
// kernels and bit-identical scalar fallbacks.
package compactprimary

import (
	"errors"

	"github.com/thesyncim/vibecodec/compactstream"
	"github.com/thesyncim/vibecodec/tabledict"
)

// Framing constants shared by VCS1 compact primary stripes.
const (
	// StripeMaxRows is the maximum number of logical rows in a single VCS1 stripe.
	StripeMaxRows = 4 << 10
	// StripeHeaderBytes is the fixed header length of a VCS1 stripe payload.
	StripeHeaderBytes = 40
	// ShapeHeaderBytes is the fixed header length of a standard or union shape entry.
	ShapeHeaderBytes = 16
	// StripeMagic identifies a VCS1 compact primary stripe payload.
	StripeMagic = "VCS1"

	// MaxKeyBytes bounds a single primary key spelling in compact primary stripes.
	MaxKeyBytes = 1024

	// DefaultPageHeaderBytes and DefaultPageTrailerBytes match the enclosing page envelope
	// used by TypedIngestEncoder when sizing leaf extents.
	DefaultPageHeaderBytes  = 64
	DefaultPageTrailerBytes = 8
	// DefaultMaxExtentBytes is the default maximum leaf extent byte budget.
	DefaultMaxExtentBytes = 64 << 10

	// FlagHasOverflow marks a stripe containing an overflow section.
	FlagHasOverflow uint8 = 1 << 0
	// FlagHasStamps marks a stripe carrying per-row HLC stamps.
	FlagHasStamps uint8 = 1 << 1
	// FlagHasUnion marks a stripe containing at least one union-template shape.
	FlagHasUnion uint8 = 1 << 2
	// FlagHasStructural marks a stripe containing structural-encoded columns.
	FlagHasStructural uint8 = 1 << 3
	// FlagHasTableDict marks a stripe referencing a table dictionary.
	FlagHasTableDict uint8 = 1 << 4
	// FlagHasVCC1 marks a stripe containing VCC1 cross-column streams.
	FlagHasVCC1 uint8 = 1 << 5

	// ShapeStandard is a standard fixed-template shape entry.
	ShapeStandard uint8 = 0
	// ShapeUnion is a union-template shape entry.
	ShapeUnion uint8 = 1
	// ShapeDictTpl is a standard shape whose template lives in the table dictionary.
	ShapeDictTpl uint8 = 2
	// ShapeUnionDictTpl is a union shape whose key/mask header lives in the table dictionary.
	ShapeUnionDictTpl uint8 = 3

	// UnionMaskRaw stores one bitmask per row for variable columns.
	UnionMaskRaw uint8 = 0
	// UnionMaskDict dictionary-compresses repeated variable-column bitmasks.
	UnionMaskDict uint8 = 1
	// UnionMaskAllPresent omits per-row masks when every column is always present.
	UnionMaskAllPresent uint8 = 2
	// UnionFlagHasKV signals that a union shape carries a trailing singleton KV bag.
	UnionFlagHasKV uint8 = 0x80
	// UnionKVThreshold is the minimum total KV pairs required to emit a KV bag.
	UnionKVThreshold = 4
	// UnionMaxCols bounds the number of columns in a single union shape.
	UnionMaxCols = 4096

	// MaxPointCols bounds the number of projected columns or holes cached by
	// template/point helpers.
	MaxPointCols = 64
	// MaxMaskSubfields bounds cached nested subfield specs.
	MaxMaskSubfields = 16
)

var (
	// ErrCorrupt reports malformed, truncated, or non-canonical VCS1 bytes.
	ErrCorrupt = errors.New("compactprimary: corrupt stripe")
	// ErrFull reports that an encoded stripe exceeds the configured extent budget.
	ErrFull = errors.New("compactprimary: leaf full")
	// ErrInvalidWrite reports invalid input arguments to an encoder.
	ErrInvalidWrite = errors.New("compactprimary: invalid write")
)

// TemplateView is a read-only view over a shape template's static skeleton and
// hole-end offsets.
type TemplateView struct {
	Raw    []byte
	Holes  int
	Ends   []byte
	Static []byte
}

// ShapeView describes one standard shape inside a compact primary stripe.
type ShapeView struct {
	Rows      int
	Template  TemplateView
	StreamRaw []byte
	Dict      *tabledict.TableDict
}

// PointKind is an alias for compactstream.PointValueKind.
type PointKind = compactstream.PointValueKind

// PointKind constants matching compactstream.PointValueKind.
const (
	PointNull   = compactstream.PointNull
	PointBool   = compactstream.PointBool
	PointInt64  = compactstream.PointInt64
	PointString = compactstream.PointString
	PointRaw    = compactstream.PointRaw
)

// PointValue holds one decoded scalar point projection value.
type PointValue = compactstream.PointValue

func streamValueLen(stream compactstream.View, row int) (int, bool) {
	var buf [256]byte
	out, ok := stream.AppendValue(buf[:0], row)
	if !ok {
		return 0, false
	}
	return len(out), true
}

// stripeExtentClass rounds a required byte size up to the nearest 4 KiB
// quantum starting at 4 KiB.
func stripeExtentClass(need int) int {
	const quantum = 4 << 10
	if need <= quantum {
		return quantum
	}
	return (need + quantum - 1) &^ (quantum - 1)
}
