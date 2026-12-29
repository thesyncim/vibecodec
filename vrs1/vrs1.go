// Package vrs1 implements the schema-compiled VRS1 typed columnar stripe
// codec (Const, FOR, DeltaFOR, BoolPack, UUIDRaw, ALP, Structural, and inline
// TextDict) with Castagnoli CRC-32C framing and zero-allocation warm encode,
// decode, and column projection.
package vrs1

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"math/bits"
	"slices"

	"github.com/thesyncim/vibecodec/alp"
	"github.com/thesyncim/vibecodec/structural"
	"github.com/thesyncim/vibecodec/swar"
	"github.com/thesyncim/vibekit/crc32c"
)

const (
	stripeMagic       = "VRS1"
	stripeVersion     = 1
	stripeHeaderBytes = 12
	stripeCRCBytes    = 4
	tupleHeaderBytes  = 8

	// MaxStripeColumns caps columns per VRS1 stripe.
	MaxStripeColumns = 1024
	// MaxStripeRows caps rows per VRS1 stripe.
	MaxStripeRows = 1 << 20
	// maxDictEntries caps the inline low-cardinality text dictionary.
	maxDictEntries = 256
)

var (
	stripeCRCTable = crc32c.Table

	// ErrCorrupt reports malformed, truncated, CRC-invalid, or non-canonical VRS1 bytes.
	ErrCorrupt = errors.New("vrs1: corrupt compact typed stripe")
	// ErrSchema reports an invalid or mismatched VRS1 schema.
	ErrSchema = errors.New("vrs1: invalid typed stripe schema")
	// ErrType reports a column type mismatch on encode or projection.
	ErrType = errors.New("vrs1: column type mismatch")
)

// ColumnKind names a fixed-schema VRS1 column type.
type ColumnKind uint8

const (
	ColInvalid ColumnKind = iota
	ColInt64
	ColFloat64
	ColBool
	ColText
	ColTimestamp // int64 Unix nanoseconds
	ColUUID      // 16 raw bytes
)

// ColumnSpec describes one column in a VRS1 schema.
type ColumnSpec struct {
	Name string
	Kind ColumnKind
}

type colLayout struct {
	kind   ColumnKind
	offset uint32
	size   uint32
}

// Schema is the immutable compiled schema shared by VRS1 stripes.
type Schema struct {
	cols        []colLayout
	bitmapBytes int
	fixedStart  int
	fixedBytes  int
	varCount    int
	varOffStart int
	varDataOff  int
}

func fixedWidth(kind ColumnKind) (uint32, bool) {
	switch kind {
	case ColInt64, ColFloat64, ColTimestamp:
		return 8, true
	case ColBool:
		return 1, true
	case ColUUID:
		return 16, true
	case ColText:
		return 0, true
	default:
		return 0, false
	}
}

// CompileSchema compiles column layout metadata once per schema.
func CompileSchema(specs []ColumnSpec) (*Schema, error) {
	if len(specs) == 0 || len(specs) > MaxStripeColumns {
		return nil, fmt.Errorf("%w: column count %d out of [1,%d]", ErrSchema, len(specs), MaxStripeColumns)
	}
	cols := make([]colLayout, len(specs))
	var fixedBytes uint32
	varCount := 0
	for i, s := range specs {
		w, ok := fixedWidth(s.Kind)
		if !ok {
			return nil, fmt.Errorf("%w: column %d invalid kind %d", ErrSchema, i, s.Kind)
		}
		if s.Kind == ColText {
			cols[i] = colLayout{kind: s.Kind, offset: uint32(varCount)}
			varCount++
			continue
		}
		cols[i] = colLayout{kind: s.Kind, offset: fixedBytes, size: w}
		fixedBytes += w
	}
	bitmapBytes := (len(specs) + 7) / 8
	fixedStart := tupleHeaderBytes + bitmapBytes
	varOffStart := fixedStart + int(fixedBytes)
	varDataOff := varOffStart + varCount*4
	return &Schema{
		cols:        cols,
		bitmapBytes: bitmapBytes,
		fixedStart:  fixedStart,
		fixedBytes:  int(fixedBytes),
		varCount:    varCount,
		varOffStart: varOffStart,
		varDataOff:  varDataOff,
	}, nil
}

// ColumnCount returns the column count in s.
func (s *Schema) ColumnCount() int {
	if s == nil {
		return 0
	}
	return len(s.cols)
}

// ColumnKind returns the kind of column col.
func (s *Schema) ColumnKind(col int) (ColumnKind, error) {
	if s == nil || col < 0 || col >= len(s.cols) {
		return ColInvalid, ErrSchema
	}
	return s.cols[col].kind, nil
}

// ColumnCodec identifies the encoding selected for one VRS1 column block.
type ColumnCodec uint8

const (
	codecConst      ColumnCodec = 0
	codecFOR        ColumnCodec = 1
	codecDeltaFOR   ColumnCodec = 2
	codecBoolPack   ColumnCodec = 3
	codecUUIDRaw    ColumnCodec = 4
	codecALP        ColumnCodec = 5
	codecStructural ColumnCodec = 6
	codecTextDict   ColumnCodec = 7
)

// ColumnInput supplies one column's dense typed slice plus optional NULL bitmap
// ((rows+7)/8 bytes, bit i == 1 means row i is NULL).
type ColumnInput struct {
	Kind   ColumnKind
	Nulls  []byte
	Ints   []int64
	Floats []float64
	Bools  []bool
	Texts  [][]byte
	UUIDs  [][16]byte
}

// Scratch owns reusable buffers so warm encode, decode, and column projection
// perform zero heap allocations.
type Scratch struct {
	ints       []int64
	floats     []float64
	texts      [][]byte
	packed     []byte
	dictBuf    []byte
	dictOffs   []uint32
	dictEnds   []uint32
	dictCodes  []byte
	dictSlots  [512]uint16
	altBuf     []byte
	alp        alp.ALPScratch
	alpView    alp.ALPView
	structural structural.StructuralScratch
	structCol  structural.StructuralColumn
	colDir     []uint32
}

// ClearBorrowed drops borrowed views into index and input buffers while keeping
// owned scratch slices for zero-allocation reuse.
func (s *Scratch) ClearBorrowed() {
	if s == nil {
		return
	}
	clear(s.texts[:cap(s.texts)])
	s.texts = s.texts[:0]
	s.alpView = alp.ALPView{}
	s.structCol = structural.StructuralColumn{}
	s.structural.ClearBorrowed()
}

// RetainedBytes reports the approximate capacity held by owned scratch slices
// so callers can enforce pool retention budgets.
func (s *Scratch) RetainedBytes() int {
	if s == nil {
		return 0
	}
	return 8*(cap(s.ints)+cap(s.floats)) +
		24*cap(s.texts) +
		cap(s.packed) + cap(s.dictBuf) + cap(s.dictCodes) + cap(s.altBuf) +
		4*(cap(s.dictOffs)+cap(s.dictEnds)+cap(s.colDir)) +
		s.alp.RetainedBytes() +
		s.structural.RetainedBytes()
}

// Stripe is a validated zero-copy reader over a VRS1 stripe.
type Stripe struct {
	src      []byte
	schema   *Schema
	rowCount int
	dirOff   int
}

func packedBytes(count, width int) int { return (count*width + 7) / 8 }

func readBits(src []byte, bit, width int) uint64 {
	return swar.ReadBits(src, bit, width)
}

func keyHash(key []byte) uint64 {
	const (
		offset64 = uint64(14695981039346656037)
		prime64  = uint64(1099511628211)
	)
	h := offset64
	i := 0
	for ; i+8 <= len(key); i += 8 {
		h ^= binary.LittleEndian.Uint64(key[i:])
		h *= prime64
	}
	for ; i < len(key); i++ {
		h ^= uint64(key[i])
		h *= prime64
	}
	h ^= h >> 33
	h *= 0xff51afd7ed558ccd
	h ^= h >> 33
	return h
}

func ensureSlice[T any](dst []T, n int) []T {
	if cap(dst) < n {
		return make([]T, n)
	}
	return dst[:n]
}

func bitmapBytes(rows int) int {
	return packedBytes(rows, 1)
}

func unusedBitmapBitsZero(bitmap []byte, rows int) bool {
	if rem := rows & 7; rem != 0 && len(bitmap) > 0 {
		return (bitmap[len(bitmap)-1] >> rem) == 0
	}
	return true
}

func growBytes(dst []byte, extra int) []byte {
	need := len(dst) + extra
	return slices.Grow(dst, extra)[:need]
}

func encodeIntColumn(dst []byte, vals []int64, nulls []byte, hasNulls bool, scratch *Scratch) []byte {
	n := len(vals)
	if n == 0 {
		return append(dst, byte(codecConst<<1))
	}
	firstSet := false
	var minV, maxV int64
	for i, v := range vals {
		if hasNulls && (nulls[i>>3]&(1<<(uint(i)&7))) != 0 {
			continue
		}
		if !firstSet {
			minV, maxV = v, v
			firstSet = true
		} else {
			if v < minV {
				minV = v
			}
			if v > maxV {
				maxV = v
			}
		}
	}
	flag := byte(0)
	if hasNulls {
		flag = 1
	}
	if !firstSet || minV == maxV {
		dst = append(dst, flag|byte(codecConst<<1))
		if hasNulls {
			dst = append(dst, nulls[:bitmapBytes(n)]...)
		}
		return binary.LittleEndian.AppendUint64(dst, uint64(minV))
	}

	forRange := uint64(maxV) - uint64(minV)
	forWidth := uint8(bits.Len64(forRange))
	forSize := 8 + 1 + packedBytes(n, int(forWidth))

	var firstVal int64
	firstNonNull := -1
	var minD, maxD int64
	prev := int64(0)
	haveDelta := false
	for i, v := range vals {
		if hasNulls && (nulls[i>>3]&(1<<(uint(i)&7))) != 0 {
			continue
		}
		if firstNonNull < 0 {
			firstNonNull = i
			firstVal = v
			prev = v
			continue
		}
		d := v - prev
		prev = v
		if !haveDelta {
			minD, maxD = d, d
			haveDelta = true
		} else {
			if d < minD {
				minD = d
			}
			if d > maxD {
				maxD = d
			}
		}
	}
	deltaCount := n - 1 - firstNonNull
	deltaRange := uint64(maxD) - uint64(minD)
	deltaWidth := uint8(bits.Len64(deltaRange))
	deltaSize := 8 + 8 + 1 + packedBytes(deltaCount, int(deltaWidth))

	if haveDelta && deltaSize < forSize {
		dst = append(dst, flag|byte(codecDeltaFOR<<1))
		if hasNulls {
			dst = append(dst, nulls[:bitmapBytes(n)]...)
		}
		dst = binary.LittleEndian.AppendUint64(dst, uint64(firstVal))
		dst = binary.LittleEndian.AppendUint64(dst, uint64(minD))
		dst = append(dst, deltaWidth)
		if deltaWidth == 0 {
			return dst
		}
		scratch.ints = ensureSlice(scratch.ints, deltaCount)
		prev = firstVal
		out := 0
		for i := firstNonNull + 1; i < n; i++ {
			if hasNulls && (nulls[i>>3]&(1<<(uint(i)&7))) != 0 {
				scratch.ints[out] = 0
				out++
				continue
			}
			d := vals[i] - prev
			prev = vals[i]
			scratch.ints[out] = int64(uint64(d) - uint64(minD))
			out++
		}
		return packInt64s(dst, scratch.ints[:out], deltaWidth)
	}

	dst = append(dst, flag|byte(codecFOR<<1))
	if hasNulls {
		dst = append(dst, nulls[:bitmapBytes(n)]...)
	}
	dst = binary.LittleEndian.AppendUint64(dst, uint64(minV))
	dst = append(dst, forWidth)
	scratch.ints = ensureSlice(scratch.ints, n)
	for i, v := range vals {
		if hasNulls && (nulls[i>>3]&(1<<(uint(i)&7))) != 0 {
			scratch.ints[i] = 0
			continue
		}
		scratch.ints[i] = int64(uint64(v) - uint64(minV))
	}
	return packInt64s(dst, scratch.ints[:n], forWidth)
}

func packInt64s(dst []byte, vals []int64, width uint8) []byte {
	need := packedBytes(len(vals), int(width))
	start := len(dst)
	dst = growBytes(dst, need)
	out := dst[start : start+need]
	clear(out)
	if width == 0 || len(vals) == 0 {
		return dst
	}
	if width == 64 {
		for i, v := range vals {
			binary.LittleEndian.PutUint64(out[i*8:], uint64(v))
		}
		return dst
	}
	mask := (uint64(1) << width) - 1
	var acc uint64
	var accBits uint8
	byteIdx := 0
	for _, sv := range vals {
		v := uint64(sv) & mask
		acc |= v << accBits
		tot := accBits + width
		if tot >= 64 {
			binary.LittleEndian.PutUint64(out[byteIdx:], acc)
			byteIdx += 8
			consumed := uint8(64) - accBits
			acc = v >> consumed
			accBits = width - consumed
			continue
		}
		accBits = tot
	}
	for accBits > 0 {
		out[byteIdx] = byte(acc)
		acc >>= 8
		byteIdx++
		if accBits >= 8 {
			accBits -= 8
		} else {
			accBits = 0
		}
	}
	return dst
}

func tryEncodeTextDict(dst []byte, texts [][]byte, nulls []byte, hasNulls bool, scratch *Scratch) ([]byte, bool) {
	n := len(texts)
	if n < 8 {
		return dst, false
	}
	clear(scratch.dictSlots[:])
	scratch.dictBuf = scratch.dictBuf[:0]
	scratch.dictOffs = scratch.dictOffs[:0]
	scratch.dictEnds = scratch.dictEnds[:0]
	scratch.dictCodes = ensureSlice(scratch.dictCodes, n)
	const slotMask = uint64(len(scratch.dictSlots) - 1)
	maxDict := min(maxDictEntries, max(1, n/2))
	for i, s := range texts {
		if hasNulls && (nulls[i>>3]&(1<<(uint(i)&7))) != 0 {
			scratch.dictCodes[i] = 0
			continue
		}
		h := keyHash(s) & slotMask
		found := -1
		for {
			slot := scratch.dictSlots[h]
			if slot == 0 {
				break
			}
			idx := int(slot - 1)
			if bytes.Equal(scratch.dictBuf[scratch.dictOffs[idx]:scratch.dictEnds[idx]], s) {
				found = idx
				break
			}
			h = (h + 1) & slotMask
		}
		if found < 0 {
			if len(scratch.dictOffs) >= maxDict {
				return dst, false
			}
			found = len(scratch.dictOffs)
			off := uint32(len(scratch.dictBuf))
			scratch.dictBuf = append(scratch.dictBuf, s...)
			scratch.dictOffs = append(scratch.dictOffs, off)
			scratch.dictEnds = append(scratch.dictEnds, uint32(len(scratch.dictBuf)))
			scratch.dictSlots[h] = uint16(found + 1)
		}
		scratch.dictCodes[i] = byte(found)
	}
	if len(scratch.dictOffs) == 0 {
		return dst, false
	}
	dst = binary.LittleEndian.AppendUint16(dst, uint16(len(scratch.dictOffs)))
	for _, end := range scratch.dictEnds {
		dst = binary.LittleEndian.AppendUint32(dst, end)
	}
	dst = append(dst, scratch.dictBuf...)
	dst = append(dst, scratch.dictCodes[:n]...)
	return dst, true
}

func encodeTextColumn(dst []byte, texts [][]byte, nulls []byte, hasNulls bool, scratch *Scratch) []byte {
	n := len(texts)
	flag := byte(0)
	if hasNulls {
		flag = 1
	}
	encodeRows := texts
	if hasNulls {
		scratch.texts = ensureSlice(scratch.texts, n)
		for i, s := range texts {
			if (nulls[i>>3] & (1 << (uint(i) & 7))) != 0 {
				scratch.texts[i] = nil
			} else {
				scratch.texts[i] = s
			}
		}
		encodeRows = scratch.texts[:n]
	}

	scratch.altBuf, _ = structural.EncodeStructuralStringsInto(scratch.altBuf[:0], encodeRows, &scratch.structural)
	scratch.packed = scratch.packed[:0]
	var dictOK bool
	scratch.packed, dictOK = tryEncodeTextDict(scratch.packed, encodeRows, nulls, hasNulls, scratch)
	dictBytes := scratch.packed

	if dictOK && len(dictBytes) < len(scratch.altBuf) {
		dst = append(dst, flag|byte(codecTextDict<<1))
		if hasNulls {
			dst = append(dst, nulls[:bitmapBytes(n)]...)
		}
		return append(dst, dictBytes...)
	}
	dst = append(dst, flag|byte(codecStructural<<1))
	if hasNulls {
		dst = append(dst, nulls[:bitmapBytes(n)]...)
	}
	return append(dst, scratch.altBuf...)
}

func anyNull(nulls []byte, rows int) bool {
	if len(nulls) == 0 || rows == 0 {
		return false
	}
	nb := bitmapBytes(rows)
	for i := range nb {
		if nulls[i] != 0 {
			return true
		}
	}
	return false
}

// EncodeInto encodes column vectors directly into a canonical, CRC-32C-verified
// VRS1 stripe. Warm calls perform zero heap allocations.
func EncodeInto(dst []byte, schema *Schema, rows int, cols []ColumnInput, scratch *Scratch) ([]byte, error) {
	if schema == nil || len(cols) != len(schema.cols) {
		return nil, ErrSchema
	}
	if rows < 0 || rows > MaxStripeRows {
		return nil, fmt.Errorf("%w: row count %d out of [0,%d]", ErrCorrupt, rows, MaxStripeRows)
	}
	if scratch == nil {
		scratch = &Scratch{}
	}
	freshDst := dst == nil
	for i, c := range schema.cols {
		in := cols[i]
		if in.Kind != c.kind {
			return nil, fmt.Errorf("%w: col %d got %d want %d", ErrType, i, in.Kind, c.kind)
		}
		if len(in.Nulls) != 0 {
			nb := bitmapBytes(rows)
			if len(in.Nulls) < nb {
				return nil, fmt.Errorf("%w: col %d short NULL bitmap", ErrCorrupt, i)
			}
			if !unusedBitmapBitsZero(in.Nulls[:nb], rows) {
				return nil, fmt.Errorf("%w: col %d non-zero unused NULL bitmap bits", ErrCorrupt, i)
			}
		}
		switch c.kind {
		case ColInt64, ColTimestamp:
			if len(in.Ints) != rows {
				return nil, fmt.Errorf("%w: col %d int len %d != %d", ErrCorrupt, i, len(in.Ints), rows)
			}
		case ColFloat64:
			if len(in.Floats) != rows {
				return nil, fmt.Errorf("%w: col %d float len %d != %d", ErrCorrupt, i, len(in.Floats), rows)
			}
		case ColBool:
			if len(in.Bools) != rows {
				return nil, fmt.Errorf("%w: col %d bool len %d != %d", ErrCorrupt, i, len(in.Bools), rows)
			}
		case ColText:
			if len(in.Texts) != rows {
				return nil, fmt.Errorf("%w: col %d text len %d != %d", ErrCorrupt, i, len(in.Texts), rows)
			}
		case ColUUID:
			if len(in.UUIDs) != rows {
				return nil, fmt.Errorf("%w: col %d uuid len %d != %d", ErrCorrupt, i, len(in.UUIDs), rows)
			}
		}
	}

	dirLen := len(schema.cols) * 8
	start := len(dst)
	dst = growBytes(dst, stripeHeaderBytes+dirLen)
	hdr := dst[start : start+stripeHeaderBytes]
	hdr[0] = stripeMagic[0]
	hdr[1] = stripeMagic[1]
	hdr[2] = stripeMagic[2]
	hdr[3] = stripeMagic[3]
	hdr[4] = stripeVersion
	hdr[5] = 0
	binary.LittleEndian.PutUint16(hdr[6:8], uint16(len(schema.cols)))
	binary.LittleEndian.PutUint32(hdr[8:12], uint32(rows))

	dirNeed := len(schema.cols) * 2
	scratch.colDir = ensureSlice(scratch.colDir, dirNeed)

	for i, c := range schema.cols {
		in := cols[i]
		hasNulls := anyNull(in.Nulls, rows)
		flag := byte(0)
		if hasNulls {
			flag = 1
		}
		blockStart := len(dst) - start
		switch c.kind {
		case ColInt64, ColTimestamp:
			dst = encodeIntColumn(dst, in.Ints, in.Nulls, hasNulls, scratch)
		case ColFloat64:
			dst = append(dst, flag|byte(codecALP<<1))
			if hasNulls {
				dst = append(dst, in.Nulls[:bitmapBytes(rows)]...)
			}
			floats := in.Floats
			if hasNulls {
				scratch.floats = ensureSlice(scratch.floats, rows)
				for r, v := range in.Floats {
					if (in.Nulls[r>>3] & (1 << (uint(r) & 7))) != 0 {
						scratch.floats[r] = 0
					} else {
						scratch.floats[r] = v
					}
				}
				floats = scratch.floats[:rows]
			}
			dst, _ = alp.EncodeALPFloat64Into(dst, floats, false, &scratch.alp)
		case ColBool:
			dst = append(dst, flag|byte(codecBoolPack<<1))
			if hasNulls {
				dst = append(dst, in.Nulls[:bitmapBytes(rows)]...)
			}
			nb := bitmapBytes(rows)
			off := len(dst)
			dst = growBytes(dst, nb)
			packed := dst[off : off+nb]
			clear(packed)
			for r, b := range in.Bools {
				if b && !(hasNulls && (in.Nulls[r>>3]&(1<<(uint(r)&7))) != 0) {
					packed[r>>3] |= 1 << (uint(r) & 7)
				}
			}
		case ColUUID:
			allSame := true
			var first [16]byte
			have := false
			for r, u := range in.UUIDs {
				if hasNulls && (in.Nulls[r>>3]&(1<<(uint(r)&7))) != 0 {
					continue
				}
				if !have {
					first = u
					have = true
				} else if u != first {
					allSame = false
					break
				}
			}
			if allSame {
				dst = append(dst, flag|byte(codecConst<<1))
				if hasNulls {
					dst = append(dst, in.Nulls[:bitmapBytes(rows)]...)
				}
				dst = append(dst, first[:]...)
			} else {
				dst = append(dst, flag|byte(codecUUIDRaw<<1))
				if hasNulls {
					dst = append(dst, in.Nulls[:bitmapBytes(rows)]...)
				}
				off := len(dst)
				dst = growBytes(dst, rows*16)
				raw := dst[off : off+rows*16]
				for r, u := range in.UUIDs {
					if hasNulls && (in.Nulls[r>>3]&(1<<(uint(r)&7))) != 0 {
						clear(raw[r*16 : r*16+16])
						continue
					}
					copy(raw[r*16:r*16+16], u[:])
				}
			}
		case ColText:
			dst = encodeTextColumn(dst, in.Texts, in.Nulls, hasNulls, scratch)
		}
		blockEnd := len(dst) - start
		if uint64(blockEnd) > math.MaxUint32 {
			return nil, fmt.Errorf("%w: stripe exceeds 4 GiB", ErrCorrupt)
		}
		scratch.colDir[i*2] = uint32(blockStart)
		scratch.colDir[i*2+1] = uint32(blockEnd - blockStart)
	}

	dirSlice := dst[start+stripeHeaderBytes : start+stripeHeaderBytes+dirLen]
	for i := range schema.cols {
		binary.LittleEndian.PutUint32(dirSlice[i*8:], scratch.colDir[i*2])
		binary.LittleEndian.PutUint32(dirSlice[i*8+4:], scratch.colDir[i*2+1])
	}
	crc := crc32.Checksum(dst[start:], stripeCRCTable)
	dst = binary.LittleEndian.AppendUint32(dst, crc)
	if freshDst && cap(dst) > len(dst)+len(dst)/8 {
		trimmed := make([]byte, len(dst))
		copy(trimmed, dst)
		return trimmed, nil
	}
	return dst, nil
}
