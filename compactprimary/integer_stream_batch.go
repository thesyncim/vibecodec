package compactprimary

import (
	"encoding/binary"

	"github.com/thesyncim/vibecodec/compactstream"
)

type integerStreamFastKind uint8

const (
	intFastGeneric integerStreamFastKind = iota
	intFastZero
	intFastRankAffine
	intFastFOR
	intFastDict
	intFastDelta
	intFastDeltaPack
)

// IntegerStreamFastDecoder pre-decodes dictionary spellings once per leaf and
// unpacks packed bit widths in 32-row SIMD/reservoir batches with zero heap
// allocations.
type IntegerStreamFastDecoder struct {
	kind      integerStreamFastKind
	width     uint8
	base      int64
	step      int64
	data      []byte
	stream    compactstream.View
	dictCount int
	dict      [256]int64
	// Sequential cursor state for Delta / DeltaPack (restart block size is 64).
	deltaRow    int
	deltaCursor int
	deltaValue  int64
	deltaPacked []byte
	deltaWidth  int
	deltaBlock  int
}

// Prepare validates v and initializes d for 32-row batched decoding.
func (d *IntegerStreamFastDecoder) Prepare(v compactstream.View) bool {
	d.stream = v
	if v.Kind() == compactstream.KindPrefixInt {
		if first, step, ok := v.BarePrefixIntegerArithmetic(); ok {
			d.kind, d.base, d.step = intFastRankAffine, first, step
			return true
		}
	}
	if v.Kind() == compactstream.KindRankAffine {
		if !v.RankAffineIsNumber() {
			return false
		}
		data := v.Data()
		if len(data) < 18 {
			return false
		}
		d.kind = intFastRankAffine
		d.base = int64(binary.LittleEndian.Uint64(data[2:]))
		d.step = int64(binary.LittleEndian.Uint64(data[10:]))
		return true
	}
	if v.Count() < 0 {
		return false
	}
	if v.Count() == 0 {
		d.kind = intFastZero
		return true
	}
	switch v.Kind() {
	case compactstream.KindFOR:
		base, ok := ValidOrderedIntegerFOR(v)
		if !ok {
			return false
		}
		d.kind = intFastFOR
		d.width = v.Width()
		d.base = base
		d.data = v.Data()[8:]
		return true
	case compactstream.KindDictionary:
		var dstDict *[256]int64
		if v.DictCount() <= len(d.dict) {
			dstDict = &d.dict
		}
		valid, allExact := ExactDict(v, dstDict)
		if !valid {
			return false
		}
		if dstDict != nil && allExact {
			d.kind = intFastDict
			d.width = v.Width()
			d.data = v.Data()
			d.dictCount = v.DictCount()
			return true
		}
		d.kind = intFastGeneric
		return true
	case compactstream.KindDelta, compactstream.KindDeltaPack:
		packed := v.Kind() == compactstream.KindDeltaPack
		if !ExactDeltaKind(v, packed) {
			return false
		}
		d.kind = intFastDelta
		if packed {
			d.kind = intFastDeltaPack
		}
		d.data = v.Data()
		d.deltaRow = -1
		return true
	default:
		if !Exact(v) {
			return false
		}
		d.kind = intFastGeneric
		return true
	}
}

func unpackReservoir(dst *[32]int64, base int64, dict *[256]int64, data []byte, cursor, w, n int) {
	mask := uint64(1)<<uint(w) - 1
	var reservoir uint64
	available := 0
	for i := range n {
		for available < w {
			reservoir |= uint64(data[cursor]) << uint(available)
			cursor++
			available += 8
		}
		code := reservoir & mask
		if dict != nil {
			dst[i] = dict[code]
		} else {
			dst[i] = base + int64(code)
		}
		reservoir >>= uint(w)
		available -= w
	}
}

func unpack7x32(dst *[32]int64, base int64, dict *[256]int64, data []byte, byteOff int) {
	var u0, u1 [16]uint16
	unpackPacked7x16SIMD(&u0, (*[16]uint8)(data[byteOff:]))
	unpackPacked7x16SIMD(&u1, (*[16]uint8)(data[byteOff+14:]))
	for i := range 16 {
		if dict != nil {
			dst[i] = dict[u0[i]]
			dst[16+i] = dict[u1[i]]
		} else {
			dst[i] = base + int64(u0[i])
			dst[16+i] = base + int64(u1[i])
		}
	}
}

func unpack7Batch(dst *[32]int64, base int64, dict *[256]int64, data []byte, row, n int) {
	byteOff := (row >> 3) * 7
	if n == 32 && byteOff+30 <= len(data) {
		unpack7x32(dst, base, dict, data, byteOff)
		return
	}
	unpackReservoir(dst, base, dict, data, byteOff, 7, n)
}

func unpack4Tail(dst *[32]int64, base int64, dict *[256]int64, src []byte, n int) {
	for i := range n {
		b := src[i>>1]
		if i&1 != 0 {
			b >>= 4
		}
		if dict != nil {
			dst[i] = dict[b&0x0f]
		} else {
			dst[i] = base + int64(b&0x0f)
		}
	}
}

// DecodeBatch fills dst[:n] for rows [row, row+n). row must be a multiple of
// 32 (guaranteeing byte alignment for every packed bit width) and 1 <= n <= 32.
func (d *IntegerStreamFastDecoder) DecodeBatch(row, n int, dst *[32]int64) bool {
	if row < 0 || n < 0 || n > 32 {
		return false
	}
	switch d.kind {
	case intFastZero:
		return n == 0
	case intFastRankAffine:
		val := d.base + d.step*int64(row)
		for i := range n {
			dst[i] = val
			val += d.step
		}
		return true
	case intFastDict:
		dict := &d.dict
		w := int(d.width)
		switch w {
		case 0:
			for i := range n {
				dst[i] = dict[0]
			}
		case 1:
			src := d.data[row>>3:]
			for i := range n {
				dst[i] = dict[(src[i>>3]>>uint(i&7))&1]
			}
		case 2:
			src := d.data[row>>2:]
			for i := range n {
				dst[i] = dict[(src[i>>2]>>uint((i&3)*2))&3]
			}
		case 4:
			if n == 32 {
				var codes [32]uint8
				unpackPacked4x32SIMD(&codes, (*[16]uint8)(d.data[row>>1:]))
				for i := range 32 {
					dst[i] = dict[codes[i]]
				}
				return true
			}
			unpack4Tail(dst, 0, dict, d.data[row>>1:], n)
		case 7:
			unpack7Batch(dst, 0, dict, d.data, row, n)
		case 8:
			src := d.data[row : row+n]
			for i, b := range src {
				dst[i] = dict[b]
			}
		default:
			unpackReservoir(dst, 0, dict, d.data, (row*w)>>3, w, n)
		}
		return true
	case intFastFOR:
		base := d.base
		w := int(d.width)
		switch w {
		case 0:
			for i := range n {
				dst[i] = base
			}
		case 4:
			if n == 32 {
				unpackFOR4x32SIMD(dst, (*[16]uint8)(d.data[row>>1:]), base)
				return true
			}
			unpack4Tail(dst, base, nil, d.data[row>>1:], n)
		case 7:
			unpack7Batch(dst, base, nil, d.data, row, n)
		case 8:
			if n == 32 {
				unpackFOR8x32SIMD(dst, (*[32]uint8)(d.data[row:row+32]), base)
				return true
			}
			for i, b := range d.data[row : row+n] {
				dst[i] = base + int64(b)
			}
		case 10:
			byteOff := (row >> 2) * 5
			if n == 32 {
				unpackFOR10x32SIMD(dst, (*[40]uint8)(d.data[byteOff:]), base)
				return true
			}
			unpackReservoir(dst, base, nil, d.data, byteOff, 10, n)
		case 16:
			if n == 32 {
				unpackFOR16x32SIMD(dst, (*[64]uint8)(d.data[row*2:(row+32)*2]), base)
				return true
			}
			src := d.data[row*2 : (row+n)*2]
			for i := range n {
				dst[i] = base + int64(binary.LittleEndian.Uint16(src[i*2:]))
			}
		case 32:
			src := d.data[row*4 : (row+n)*4]
			for i := range n {
				dst[i] = base + int64(binary.LittleEndian.Uint32(src[i*4:]))
			}
		default:
			if w <= 56 {
				unpackReservoir(dst, base, nil, d.data, (row*w)>>3, w, n)
				return true
			}
			for i := range n {
				dst[i] = base + int64(compactstream.ReadBits(d.data, (row+i)*w, w))
			}
		}
		return true
	case intFastDelta:
		cursor, value, i := d.deltaCursor, d.deltaValue, 0
		if row&63 == 0 || d.deltaRow != row {
			block := row / compactstream.RestartRows
			cursor = int(binary.LittleEndian.Uint32(d.data[block*4:]))
			value = int64(binary.LittleEndian.Uint64(d.data[cursor:]))
			cursor += 8
			for at := block * compactstream.RestartRows; at < row; at++ {
				u, k, ok := compactstream.ReadUvarint(d.data[cursor:])
				if !ok || k <= 0 {
					return false
				}
				cursor += k
				value += ZigzagDecode(u)
			}
			dst[0] = value
			i = 1
		}
		for ; i < n; i++ {
			u, k, ok := compactstream.ReadUvarint(d.data[cursor:])
			if !ok || k <= 0 {
				return false
			}
			cursor += k
			value += ZigzagDecode(u)
			dst[i] = value
		}
		d.deltaRow = row + n
		d.deltaCursor = cursor
		d.deltaValue = value
		return true
	case intFastDeltaPack:
		i := 0
		if row&63 == 0 || d.deltaRow != row {
			block := row / compactstream.RestartRows
			cursor := int(binary.LittleEndian.Uint32(d.data[block*4:]))
			value := int64(binary.LittleEndian.Uint64(d.data[cursor:]))
			width := int(d.data[cursor+8])
			packed := d.data[cursor+9:]
			start := block * compactstream.RestartRows
			for at := start; at < row; at++ {
				value += ZigzagDecode(compactstream.ReadBits(packed, (at-start)*width, width))
			}
			dst[0] = value
			d.deltaValue = value
			d.deltaPacked = packed
			d.deltaWidth = width
			d.deltaBlock = start
			i = 1
		}
		value, packed, width, start := d.deltaValue, d.deltaPacked, d.deltaWidth, d.deltaBlock
		for ; i < n; i++ {
			value += ZigzagDecode(compactstream.ReadBits(packed, (row+i-start-1)*width, width))
			dst[i] = value
		}
		d.deltaRow = row + n
		d.deltaValue = value
		return true
	default:
		for i := range n {
			val, ok := IntegerStreamValue(d.stream, row+i)
			if !ok {
				return false
			}
			dst[i] = val
		}
		return true
	}
}
