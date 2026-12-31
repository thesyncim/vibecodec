package columnbatch

import (
	"encoding/binary"
	"math/bits"
)

const (
	dodMiniBlockRows   = 64
	dodMiniBlockHdrLen = 8 + 8 + 8 + 8 + 2 // baseVal + firstDelta + minVal + maxVal + bitByteLen
)

// dodBitWriter writes compact variable-length prefix codes into dst without allocations.
type dodBitWriter struct {
	buf     []byte
	acc     uint64
	accBits uint
}

func (w *dodBitWriter) writeBits(val uint64, n uint) {
	if n == 0 {
		return
	}
	mask := ^uint64(0)
	if n < 64 {
		mask = (uint64(1) << n) - 1
	}
	val &= mask
	if w.accBits+n <= 64 {
		w.acc |= val << w.accBits
		w.accBits += n
		for w.accBits >= 8 {
			w.buf = append(w.buf, byte(w.acc))
			w.acc >>= 8
			w.accBits -= 8
		}
		return
	}
	rem := 64 - w.accBits
	w.acc |= val << w.accBits
	w.buf = append(w.buf,
		byte(w.acc), byte(w.acc>>8), byte(w.acc>>16), byte(w.acc>>24),
		byte(w.acc>>32), byte(w.acc>>40), byte(w.acc>>48), byte(w.acc>>56),
	)
	w.acc = val >> rem
	w.accBits = n - rem
	for w.accBits >= 8 {
		w.buf = append(w.buf, byte(w.acc))
		w.acc >>= 8
		w.accBits -= 8
	}
}

func (w *dodBitWriter) flush() {
	for w.accBits >= 8 {
		w.buf = append(w.buf, byte(w.acc))
		w.acc >>= 8
		w.accBits -= 8
	}
	if w.accBits > 0 {
		w.buf = append(w.buf, byte(w.acc))
		w.acc = 0
		w.accBits = 0
	}
}

// dodBitReader reads compact variable-length prefix codes with strict bounds checking.
type dodBitReader struct {
	data    []byte
	pos     int
	acc     uint64
	accBits uint
}

func newDoDBitReader(data []byte) dodBitReader {
	return dodBitReader{data: data}
}

func (r *dodBitReader) refill() {
	for r.accBits <= 56 && r.pos < len(r.data) {
		r.acc |= uint64(r.data[r.pos]) << r.accBits
		r.pos++
		r.accBits += 8
	}
}

func (r *dodBitReader) readBit() (uint64, bool) {
	if r.accBits == 0 {
		if r.pos >= len(r.data) {
			return 0, false
		}
		r.acc = uint64(r.data[r.pos])
		r.pos++
		r.accBits = 8
	}
	b := r.acc & 1
	r.acc >>= 1
	r.accBits--
	return b, true
}

func (r *dodBitReader) readBits(n uint) (uint64, bool) {
	if n == 0 {
		return 0, true
	}
	r.refill()
	if r.accBits >= n {
		mask := ^uint64(0)
		if n < 64 {
			mask = (uint64(1) << n) - 1
		}
		v := r.acc & mask
		r.acc >>= n
		r.accBits -= n
		return v, true
	}
	// Handle n == 64 when accBits was not aligned to 8.
	got := r.acc
	gotBits := r.accBits
	r.acc = 0
	r.accBits = 0
	for gotBits < n {
		if r.pos >= len(r.data) {
			return 0, false
		}
		need := n - gotBits
		b := uint64(r.data[r.pos])
		r.pos++
		if need >= 8 {
			got |= b << gotBits
			gotBits += 8
		} else {
			mask := (uint64(1) << need) - 1
			got |= (b & mask) << gotBits
			r.acc = b >> need
			r.accBits = 8 - need
			return got, true
		}
	}
	return got, true
}

func zigzagEncode64(s int64) uint64 {
	return (uint64(s) << 1) ^ uint64(s>>63)
}

func zigzagDecode64(u uint64) int64 {
	return int64((u >> 1) ^ -(u & 1))
}

// writeDoDCode appends the prefix-coded second-order delta d2 (wrapping uint64).
//
// Prefix codes:
//   - 0              (1 bit) : d2 == 0
//   - 10   + 7 bits  (9 bits): d2 in [-63, 64] (zigzag of s-1 so all 128 non-zero values fit)
//   - 110  + 10 bits (13 bits): d2 in [-512, 511] (zigzag)
//   - 1110 + 14 bits (18 bits): d2 in [-8192, 8191] (zigzag)
//   - 1111 + 64 bits (68 bits): raw uint64 d2 (full 64-bit wrapping range)
func (w *dodBitWriter) writeDoDCode(d2 uint64) {
	if d2 == 0 {
		w.writeBits(0, 1)
		return
	}
	s := int64(d2)
	if s >= -63 && s <= 64 {
		w.writeBits(0b01, 2) // LSB-first: bit0=1, bit1=0
		w.writeBits(zigzagEncode64(s-1), 7)
		return
	}
	if s >= -512 && s <= 511 {
		w.writeBits(0b011, 3) // LSB-first: 1, 1, 0
		w.writeBits(zigzagEncode64(s), 10)
		return
	}
	if s >= -8192 && s <= 8191 {
		w.writeBits(0b0111, 4) // LSB-first: 1, 1, 1, 0
		w.writeBits(zigzagEncode64(s), 14)
		return
	}
	w.writeBits(0b1111, 4)
	w.writeBits(d2, 64)
}

func (r *dodBitReader) readDoDCode() (uint64, bool) {
	b0, ok := r.readBit()
	if !ok {
		return 0, false
	}
	if b0 == 0 {
		return 0, true
	}
	b1, ok := r.readBit()
	if !ok {
		return 0, false
	}
	if b1 == 0 {
		u, ok := r.readBits(7)
		if !ok {
			return 0, false
		}
		return uint64(zigzagDecode64(u)) + 1, true
	}
	b2, ok := r.readBit()
	if !ok {
		return 0, false
	}
	if b2 == 0 {
		u, ok := r.readBits(10)
		if !ok {
			return 0, false
		}
		return uint64(zigzagDecode64(u)), true
	}
	b3, ok := r.readBit()
	if !ok {
		return 0, false
	}
	if b3 == 0 {
		u, ok := r.readBits(14)
		if !ok {
			return 0, false
		}
		return uint64(zigzagDecode64(u)), true
	}
	return r.readBits(64)
}

// dodBlockNullMask returns the 64-bit null mask for mini-block b (1 = NULL).
func dodBlockNullMask(nulls []uint64, hasNulls bool, b, blockRows int) uint64 {
	if !hasNulls {
		return 0
	}
	mask := nulls[b]
	if blockRows < 64 {
		mask &= (uint64(1) << uint(blockRows)) - 1
	}
	return mask
}

// tryEncodeDoD encodes vals (with optional null bitset) into e.dodScratch using
// 64-row mini-block Gorilla/Chimp Delta-of-Delta. Returns (encoded, true) if
// the encoded payload is strictly smaller than sizeLimit.
func (e *StripeEncoder) tryEncodeDoD(col *Column, rows int, sizeLimit int) ([]byte, bool) {
	if rows < 4 || len(col.I64) < rows {
		return nil, false
	}
	vals := col.I64[:rows]
	hasNulls := col.hasNulls
	nulls := col.Nulls
	numBlocks := (rows + dodMiniBlockRows - 1) >> 6

	headerSize := 4 + numBlocks*4
	if headerSize >= sizeLimit {
		return nil, false
	}

	// Reserve space for numBlocks + offset table.
	buf := e.dodScratch[:0]
	if cap(buf) < headerSize+rows*2 {
		buf = make([]byte, headerSize, max(headerSize+rows*2, 256))
	} else {
		buf = buf[:headerSize]
	}
	binary.LittleEndian.PutUint32(buf[0:4], uint32(numBlocks))

	blocksStart := headerSize
	bw := dodBitWriter{buf: buf}

	for b := 0; b < numBlocks; b++ {
		rowStart := b << 6
		blockRows := rows - rowStart
		if blockRows > dodMiniBlockRows {
			blockRows = dodMiniBlockRows
		}
		blockRelOff := len(bw.buf) - blocksStart
		if uint64(blockRelOff) > 0xFFFFFFFF {
			e.dodScratch = bw.buf[:0]
			return nil, false
		}
		binary.LittleEndian.PutUint32(bw.buf[4+b*4:8+b*4], uint32(blockRelOff))

		nullWord := dodBlockNullMask(nulls, hasNulls, b, blockRows)
		validMask := ^uint64(0)
		if blockRows < 64 {
			validMask = (uint64(1) << uint(blockRows)) - 1
		}
		validMask &^= nullWord

		hdrPos := len(bw.buf)
		var hdr [dodMiniBlockHdrLen]byte
		bw.buf = append(bw.buf, hdr[:]...)

		if validMask == 0 {
			// All-null mini-block: zero header, zero bitstream bytes.
			if len(bw.buf) >= sizeLimit {
				e.dodScratch = bw.buf[:0]
				return nil, false
			}
			continue
		}

		// Find first valid value and compute exact non-null min/max.
		firstValidIdx := bits.TrailingZeros64(validMask)
		firstVal := vals[rowStart+firstValidIdx]
		minV := firstVal
		maxV := firstVal
		for m := validMask & (validMask - 1); m != 0; m &= m - 1 {
			idx := bits.TrailingZeros64(m)
			v := vals[rowStart+idx]
			if v < minV {
				minV = v
			}
			if v > maxV {
				maxV = v
			}
		}

		// Forward-fill leading NULLs with firstValidVal and subsequent NULLs with prev.
		baseVal := firstVal
		if (nullWord & 1) == 0 {
			baseVal = vals[rowStart]
		}
		var firstDelta uint64
		if blockRows > 1 {
			v1 := baseVal
			if (nullWord & 2) == 0 {
				v1 = vals[rowStart+1]
			}
			firstDelta = uint64(v1) - uint64(baseVal)

			bitStart := len(bw.buf)
			prevVal := uint64(v1)
			prevDelta := firstDelta
			for i := 2; i < blockRows; i++ {
				curVal := prevVal
				if (nullWord>>uint(i))&1 == 0 {
					curVal = uint64(vals[rowStart+i])
				}
				delta := curVal - prevVal
				d2 := delta - prevDelta
				bw.writeDoDCode(d2)
				prevDelta = delta
				prevVal = curVal
			}
			bw.flush()
			bitByteLen := len(bw.buf) - bitStart
			if bitByteLen > 0xFFFF {
				e.dodScratch = bw.buf[:0]
				return nil, false
			}
			binary.LittleEndian.PutUint16(hdr[32:34], uint16(bitByteLen))
		}

		binary.LittleEndian.PutUint64(hdr[0:8], uint64(baseVal))
		binary.LittleEndian.PutUint64(hdr[8:16], firstDelta)
		binary.LittleEndian.PutUint64(hdr[16:24], uint64(minV))
		binary.LittleEndian.PutUint64(hdr[24:32], uint64(maxV))
		copy(bw.buf[hdrPos:hdrPos+dodMiniBlockHdrLen], hdr[:])

		if len(bw.buf) >= sizeLimit {
			e.dodScratch = bw.buf[:0]
			return nil, false
		}
	}

	e.dodScratch = bw.buf
	return e.dodScratch, true
}

// decodeDoDBlock decodes a single mini-block into dst (length blockRows).
// Returns (minVal, maxVal, nonNullCount, err). All bounds are strictly verified.
func decodeDoDBlock(blockData []byte, blockRows int, nullWord uint64, dst []int64) (minVal, maxVal int64, err error) {
	if blockRows <= 0 || blockRows > dodMiniBlockRows || len(dst) < blockRows {
		return 0, 0, ErrCorruptStream
	}
	if len(blockData) < dodMiniBlockHdrLen {
		return 0, 0, ErrCorruptStream
	}
	baseVal := int64(binary.LittleEndian.Uint64(blockData[0:8]))
	firstDelta := binary.LittleEndian.Uint64(blockData[8:16])
	minVal = int64(binary.LittleEndian.Uint64(blockData[16:24]))
	maxVal = int64(binary.LittleEndian.Uint64(blockData[24:32]))
	bitByteLen := int(binary.LittleEndian.Uint16(blockData[32:34]))
	if dodMiniBlockHdrLen+bitByteLen != len(blockData) {
		return 0, 0, ErrCorruptStream
	}

	validMask := ^uint64(0)
	if blockRows < 64 {
		validMask = (uint64(1) << uint(blockRows)) - 1
	}
	validMask &^= nullWord
	if validMask == 0 {
		if bitByteLen != 0 {
			return 0, 0, ErrCorruptStream
		}
		clear(dst[:blockRows])
		return 0, 0, nil
	}
	if minVal > maxVal {
		return 0, 0, ErrCorruptStream
	}

	dst[0] = baseVal
	if blockRows == 1 {
		if bitByteLen != 0 {
			return 0, 0, ErrCorruptStream
		}
		return minVal, maxVal, nil
	}

	prevVal := uint64(baseVal) + firstDelta
	prevDelta := firstDelta
	dst[1] = int64(prevVal)
	if blockRows == 2 {
		if bitByteLen != 0 {
			return 0, 0, ErrCorruptStream
		}
		return minVal, maxVal, nil
	}

	bitsData := blockData[dodMiniBlockHdrLen:]
	// Fast path: pure constant-stride mini-block (every d2 code bit is 0).
	if bitByteLen == (blockRows-2+7)>>3 {
		allZero := true
		for _, b := range bitsData {
			if b != 0 {
				allZero = false
				break
			}
		}
		if allZero {
			for i := 2; i < blockRows; i++ {
				prevVal += firstDelta
				dst[i] = int64(prevVal)
			}
			return minVal, maxVal, nil
		}
	}

	// Word-at-a-time LSB-first bit accumulator.
	var acc uint64
	var accBits uint
	pos := 0
	for i := 2; i < blockRows; {
		if accBits < 20 && pos < len(bitsData) {
			if pos+8 <= len(bitsData) {
				bytes := (64 - accBits) >> 3
				acc |= binary.LittleEndian.Uint64(bitsData[pos:]) << accBits
				pos += int(bytes)
				accBits += bytes << 3
			} else {
				for accBits <= 56 && pos < len(bitsData) {
					acc |= uint64(bitsData[pos]) << accBits
					pos++
					accBits += 8
				}
			}
		}
		if accBits == 0 {
			return 0, 0, ErrCorruptStream
		}
		if acc&1 == 0 {
			run := bits.TrailingZeros64(acc)
			if run > int(accBits) {
				run = int(accBits)
			}
			if rem := blockRows - i; run > rem {
				run = rem
			}
			acc >>= uint(run)
			accBits -= uint(run)
			for k := 0; k < run; k++ {
				prevVal += prevDelta
				dst[i+k] = int64(prevVal)
			}
			i += run
			continue
		}
		ones := bits.TrailingZeros64(^acc)
		var d2 uint64
		switch ones {
		case 1:
			if accBits < 9 {
				return 0, 0, ErrCorruptStream
			}
			d2 = uint64(zigzagDecode64((acc>>2)&0x7F)) + 1
			acc >>= 9
			accBits -= 9
		case 2:
			if accBits < 13 {
				return 0, 0, ErrCorruptStream
			}
			d2 = uint64(zigzagDecode64((acc >> 3) & 0x3FF))
			acc >>= 13
			accBits -= 13
		case 3:
			if accBits < 18 {
				return 0, 0, ErrCorruptStream
			}
			d2 = uint64(zigzagDecode64((acc >> 4) & 0x3FFF))
			acc >>= 18
			accBits -= 18
		default:
			if accBits < 4 {
				return 0, 0, ErrCorruptStream
			}
			acc >>= 4
			accBits -= 4
			if accBits == 0 {
				if pos+8 > len(bitsData) {
					return 0, 0, ErrCorruptStream
				}
				d2 = binary.LittleEndian.Uint64(bitsData[pos:])
				pos += 8
			} else {
				for accBits <= 56 && pos < len(bitsData) {
					acc |= uint64(bitsData[pos]) << accBits
					pos++
					accBits += 8
				}
				if accBits == 64 {
					d2 = acc
					acc = 0
					accBits = 0
				} else {
					if pos >= len(bitsData) {
						return 0, 0, ErrCorruptStream
					}
					need := 64 - accBits
					b := uint64(bitsData[pos])
					pos++
					mask := (uint64(1) << need) - 1
					d2 = acc | ((b & mask) << accBits)
					acc = b >> need
					accBits = 8 - need
				}
			}
		}
		delta := prevDelta + d2
		prevVal += delta
		dst[i] = int64(prevVal)
		prevDelta = delta
		i++
	}
	if pos != len(bitsData) || accBits >= 8 {
		return 0, 0, ErrCorruptStream
	}
	return minVal, maxVal, nil
}

// decodeDoDRange validates the EncDoD header once and decodes only mini-blocks
// overlapping [rowStart, rowStart+rowCount) into dst[:rowCount]. When hasNulls
// is true, nullData must hold at least NullWords(totalRows)*8 bytes.
func decodeDoDRange(totalRows, rowStart, rowCount int, nullData []byte, hasNulls bool, data []byte, dst []int64) error {
	if rowCount <= 0 {
		return nil
	}
	if rowStart < 0 || rowStart > totalRows || rowCount > totalRows-rowStart || len(dst) < rowCount {
		return ErrBoundsExceeded
	}
	numBlocks, blocksStart, err := validateDoDHeader(data, totalRows)
	if err != nil {
		return err
	}
	firstB := rowStart >> 6
	lastB := (rowStart + rowCount - 1) >> 6
	var tmp [dodMiniBlockRows]int64
	outPos := 0
	for b := firstB; b <= lastB; b++ {
		blockData, err := dodBlockSlice(data, numBlocks, blocksStart, b)
		if err != nil {
			return err
		}
		bStart := b << 6
		bRows := totalRows - bStart
		if bRows > dodMiniBlockRows {
			bRows = dodMiniBlockRows
		}
		var nw uint64
		if hasNulls {
			nw = binary.LittleEndian.Uint64(nullData[b*8 : b*8+8])
			if bRows < 64 {
				nw &= (uint64(1) << uint(bRows)) - 1
			}
		}
		lo := 0
		if bStart < rowStart {
			lo = rowStart - bStart
		}
		hi := bRows
		if bStart+hi > rowStart+rowCount {
			hi = rowStart + rowCount - bStart
		}
		if lo == 0 && hi == bRows {
			if _, _, err := decodeDoDBlock(blockData, bRows, nw, dst[outPos:outPos+bRows]); err != nil {
				return err
			}
			outPos += bRows
		} else {
			if _, _, err := decodeDoDBlock(blockData, bRows, nw, tmp[:bRows]); err != nil {
				return err
			}
			outPos += copy(dst[outPos:], tmp[lo:hi])
		}
	}
	return nil
}

func validateDoDHeader(data []byte, rows int) (numBlocks int, blocksStart int, err error) {
	if rows <= 0 || len(data) < 4 {
		return 0, 0, ErrCorruptStream
	}
	wantBlocks := (rows + dodMiniBlockRows - 1) >> 6
	gotBlocks := binary.LittleEndian.Uint32(data[0:4])
	if gotBlocks != uint32(wantBlocks) {
		return 0, 0, ErrCorruptStream
	}
	blocksStart = 4 + wantBlocks*4
	if len(data) < blocksStart {
		return 0, 0, ErrCorruptStream
	}
	return wantBlocks, blocksStart, nil
}

func dodBlockSlice(data []byte, numBlocks, blocksStart, b int) ([]byte, error) {
	offU32 := binary.LittleEndian.Uint32(data[4+b*4 : 8+b*4])
	blocksLen := uint64(len(data) - blocksStart)
	if uint64(offU32) > blocksLen {
		return nil, ErrCorruptStream
	}
	endU64 := blocksLen
	if b+1 < numBlocks {
		nextU32 := binary.LittleEndian.Uint32(data[4+(b+1)*4 : 8+(b+1)*4])
		if nextU32 < offU32 || uint64(nextU32) > blocksLen {
			return nil, ErrCorruptStream
		}
		endU64 = uint64(nextU32)
	}
	blockData := data[blocksStart+int(offU32) : blocksStart+int(endU64)]
	if len(blockData) < dodMiniBlockHdrLen {
		return nil, ErrCorruptStream
	}
	bitByteLen := int(binary.LittleEndian.Uint16(blockData[32:34]))
	if dodMiniBlockHdrLen+bitByteLen != len(blockData) {
		return nil, ErrCorruptStream
	}
	return blockData, nil
}

func (col *Column) decodeDoD(rows int, data []byte) error {
	numBlocks, blocksStart, err := validateDoDHeader(data, rows)
	if err != nil {
		return err
	}
	col.resizeI64(rows)
	dst := col.I64
	hasNulls := col.hasNulls
	nulls := col.Nulls
	for b := 0; b < numBlocks; b++ {
		blockData, err := dodBlockSlice(data, numBlocks, blocksStart, b)
		if err != nil {
			return err
		}
		rowStart := b << 6
		blockRows := rows - rowStart
		if blockRows > dodMiniBlockRows {
			blockRows = dodMiniBlockRows
		}
		nullWord := dodBlockNullMask(nulls, hasNulls, b, blockRows)
		if _, _, err := decodeDoDBlock(blockData, blockRows, nullWord, dst[rowStart:rowStart+blockRows]); err != nil {
			return err
		}
	}
	return nil
}

func (col *Column) decodeDoDRow(rows, rowIdx int, data []byte) error {
	numBlocks, blocksStart, err := validateDoDHeader(data, rows)
	if err != nil {
		return err
	}
	b := rowIdx >> 6
	blockData, err := dodBlockSlice(data, numBlocks, blocksStart, b)
	if err != nil {
		return err
	}
	rowStart := b << 6
	blockRows := rows - rowStart
	if blockRows > dodMiniBlockRows {
		blockRows = dodMiniBlockRows
	}
	var tmp [dodMiniBlockRows]int64
	nullWord := dodBlockNullMask(col.Nulls, col.hasNulls, b, blockRows)
	if _, _, err := decodeDoDBlock(blockData, blockRows, nullWord, tmp[:blockRows]); err != nil {
		return err
	}
	col.resizeI64(1)
	col.resizeNulls(1)
	col.I64[0] = tmp[rowIdx&63]
	col.Rows = 1
	return nil
}
