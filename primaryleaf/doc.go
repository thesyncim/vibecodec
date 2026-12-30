// Package primaryleaf implements storage-independent primary-leaf identity,
// canonical JSON form/integer helpers, RFC 6901 scalar-hole resolution,
// common primary leaf placement/geometry/bounds validation, row stamps,
// and unified primary leaf extraction and packing planners.
//
// It layers directly on:
//   - github.com/thesyncim/vibecodec/storeframe for SJPAGE00 framing and PageRef
//   - github.com/thesyncim/vibecodec/compactprimary for VCS1 framing constants
//   - github.com/thesyncim/vibecodec/compactstream for canonical integer/varint codecs
//   - github.com/thesyncim/vibejson and vibejson/x/canonical for canonical JSON tapes
//   - github.com/thesyncim/vibekit/{binaryblit,bytemap,keyhash}
//   - github.com/thesyncim/vibemem/memlife for bounded slice reuse pools
//
// All code in this package is pure Go with zero CGO, zero unsafe.Pointer
// (unsafe.Sizeof is used solely for scratch capacity accounting), and zero
// vibedb imports.
package primaryleaf

import "errors"

// ErrInvalidWrite reports invalid caller input or geometry supplied to a
// primary-leaf planner, resolver, or placement routine.
var ErrInvalidWrite = errors.New("primaryleaf: invalid write")
