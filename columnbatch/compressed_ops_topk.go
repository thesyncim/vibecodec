package columnbatch

import (
	"bytes"
	"encoding/binary"
	"math"
	"slices"
)

// cmpFloat64PG compares floats using PostgreSQL ordering:
// -0.0 == +0.0 and NaN == NaN > +Inf > finite > -Inf.
func cmpFloat64PG(a, b float64) int {
	aNaN, bNaN := math.IsNaN(a), math.IsNaN(b)
	if aNaN {
		if bNaN {
			return 0
		}
		return 1
	}
	if bNaN {
		return -1
	}
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

// orderedNullCmp returns <0 if a precedes b, >0 if a follows b, 0 if both null.
func orderedNullCmp(aNull, bNull, nullsFirst bool) (cmp int, handled bool) {
	if !aNull && !bNull {
		return 0, false
	}
	if aNull && bNull {
		return 0, true
	}
	if aNull == nullsFirst {
		return -1, true
	}
	return 1, true
}

func cmpInt64Order(a int64, aNull bool, b int64, bNull bool, desc, nullsFirst bool) int {
	if c, h := orderedNullCmp(aNull, bNull, nullsFirst); h {
		return c
	}
	var c int
	if a < b {
		c = -1
	} else if a > b {
		c = 1
	}
	if desc {
		return -c
	}
	return c
}

func cmpFloat64Order(a float64, aNull bool, b float64, bNull bool, desc, nullsFirst bool) int {
	if c, h := orderedNullCmp(aNull, bNull, nullsFirst); h {
		return c
	}
	c := cmpFloat64PG(a, b)
	if desc {
		return -c
	}
	return c
}

func cmpBytesOrder(a, b []byte, desc bool) int {
	c := bytes.Compare(a, b)
	if desc {
		return -c
	}
	return c
}

func cmpRankOrder(a uint32, aNull bool, b uint32, bNull bool, nullsFirst bool) int {
	if c, h := orderedNullCmp(aNull, bNull, nullsFirst); h {
		return c
	}
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

// topKI64Heap stores at most k winning rows as a max-heap where index 0 is the
// WORST winner (evicted first). Smaller key (or smaller rowIdx on tie) is better.
type topKI64Heap struct {
	rows       []uint32
	vals       []int64
	nulls      []uint8
	k          int
	desc       bool
	nullsFirst bool
}

func newTopKI64Heap(sc *CompressedOpScratch, k int, desc, nullsFirst bool) topKI64Heap {
	if cap(sc.topKRows) < k {
		sc.topKRows = make([]uint32, 0, k)
	} else {
		sc.topKRows = sc.topKRows[:0]
	}
	if cap(sc.topKI64) < k {
		sc.topKI64 = make([]int64, 0, k)
	} else {
		sc.topKI64 = sc.topKI64[:0]
	}
	if cap(sc.topKNulls) < k {
		sc.topKNulls = make([]uint8, 0, k)
	} else {
		sc.topKNulls = sc.topKNulls[:0]
	}
	return topKI64Heap{rows: sc.topKRows, vals: sc.topKI64, nulls: sc.topKNulls, k: k, desc: desc, nullsFirst: nullsFirst}
}

func (h *topKI64Heap) save(sc *CompressedOpScratch) {
	sc.topKRows, sc.topKI64, sc.topKNulls = h.rows, h.vals, h.nulls
}

func (h *topKI64Heap) worse(i, j int) bool {
	c := cmpInt64Order(h.vals[i], h.nulls[i] != 0, h.vals[j], h.nulls[j] != 0, h.desc, h.nullsFirst)
	if c != 0 {
		return c > 0
	}
	return h.rows[i] > h.rows[j]
}

func (h *topKI64Heap) swap(i, j int) {
	h.rows[i], h.rows[j] = h.rows[j], h.rows[i]
	h.vals[i], h.vals[j] = h.vals[j], h.vals[i]
	h.nulls[i], h.nulls[j] = h.nulls[j], h.nulls[i]
}

func (h *topKI64Heap) push(row uint32, val int64, isNull bool) {
	var nb uint8
	if isNull {
		nb = 1
	}
	if len(h.rows) < h.k {
		h.rows = append(h.rows, row)
		h.vals = append(h.vals, val)
		h.nulls = append(h.nulls, nb)
		i := len(h.rows) - 1
		for i > 0 {
			p := (i - 1) >> 1
			if !h.worse(i, p) {
				break
			}
			h.swap(i, p)
			i = p
		}
		return
	}
	c := cmpInt64Order(val, isNull, h.vals[0], h.nulls[0] != 0, h.desc, h.nullsFirst)
	if c > 0 || (c == 0 && row >= h.rows[0]) {
		return
	}
	h.rows[0], h.vals[0], h.nulls[0] = row, val, nb
	h.siftDown(0)
}

func (h *topKI64Heap) siftDown(i int) {
	n := len(h.rows)
	for {
		l := (i << 1) + 1
		if l >= n {
			break
		}
		w := l
		if r := l + 1; r < n && h.worse(r, l) {
			w = r
		}
		if !h.worse(w, i) {
			break
		}
		h.swap(i, w)
		i = w
	}
}

func (h *topKI64Heap) finish(dst []uint32) []uint32 {
	out := append(dst[:0], h.rows...)
	slices.Sort(out)
	return out
}

func canDoDBlockBeat(bMin, bMax int64, allNull bool, nullWord uint64, desc, nullsFirst, boundIsNull bool, boundVal int64) bool {
	if boundIsNull {
		if nullsFirst {
			return false
		}
		return !allNull
	}
	if nullsFirst && nullWord != 0 {
		return true
	}
	if allNull {
		return false
	}
	if desc {
		return bMax > boundVal
	}
	return bMin < boundVal
}

func topKAllNullRows(rows int, sel []uint32, hasSel bool, k int, nullsFirst, hasThresh, threshIsNull bool, dst []uint32) []uint32 {
	out := dst[:0]
	if hasThresh && (!nullsFirst || threshIsNull) {
		return out
	}
	total := rows
	if hasSel {
		total = len(sel)
	}
	take := min(k, total)
	if hasSel {
		return append(out, sel[:take]...)
	}
	for r := range take {
		out = append(out, uint32(r))
	}
	return out
}

// TopKEncodedInt64Into evaluates Top-K over a single encoded TypeInt64 or
// TypeDecimal column without decoding payload columns, returning at most k
// winning row indices sorted ascending in dst.
//
// When hasThresh is true, only rows strictly better than (thresh, threshIsNull)
// qualify.
func (vs *VerifiedStripe) TopKEncodedInt64Into(
	colIdx int,
	sel []uint32,
	hasSel bool,
	k int,
	desc bool,
	nullsFirst bool,
	hasThresh bool,
	threshIsNull bool,
	thresh int64,
	dst []uint32,
	sc *CompressedOpScratch,
) (winners []uint32, unpacked uint64, ok bool, err error) {
	if err := vs.checkColVerified(colIdx); err != nil {
		return dst[:0], 0, false, err
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	ci := vs.column(colIdx)
	if ci.colType != TypeInt64 && ci.colType != TypeDecimal {
		return dst[:0], 0, false, nil
	}
	if k <= 0 || ci.rows == 0 || (hasSel && len(sel) == 0) {
		return dst[:0], 0, true, nil
	}
	if hasSel {
		for _, pr := range sel {
			if int(pr) >= ci.rows {
				return dst[:0], 0, false, ErrBoundsExceeded
			}
		}
	}
	if ci.allNull {
		return topKAllNullRows(ci.rows, sel, hasSel, k, nullsFirst, hasThresh, threshIsNull, dst), 0, true, nil
	}

	h := newTopKI64Heap(sc, k, desc, nullsFirst)
	defer h.save(sc)
	count := ci.rows
	if hasSel {
		count = len(sel)
	}
	addRow := func(pr int, val int64, isNull bool) {
		if hasThresh && cmpInt64Order(val, isNull, thresh, threshIsNull, desc, nullsFirst) >= 0 {
			return
		}
		h.push(uint32(pr), val, isNull)
	}

	switch ci.enc {
	case EncConst:
		if len(ci.data) != 8 {
			return dst[:0], 0, false, ErrCorruptStream
		}
		cv := int64(binary.LittleEndian.Uint64(ci.data))
		valOK := !hasThresh || cmpInt64Order(cv, false, thresh, threshIsNull, desc, nullsFirst) < 0
		nullOK := ci.hasNulls && (!hasThresh || cmpInt64Order(0, true, thresh, threshIsNull, desc, nullsFirst) < 0)
		if !valOK && !nullOK {
			return dst[:0], 0, true, nil
		}
		unpacked = 1
		if !ci.hasNulls {
			take := min(k, count)
			out := dst[:0]
			if hasSel {
				return append(out, sel[:take]...), 1, true, nil
			}
			for r := range take {
				out = append(out, uint32(r))
			}
			return out, 1, true, nil
		}
		for i := range count {
			pr := i
			if hasSel {
				pr = int(sel[i])
			}
			if ci.isNull(pr) {
				if nullOK {
					h.push(uint32(pr), 0, true)
				}
			} else if valOK {
				h.push(uint32(pr), cv, false)
			}
			if len(h.rows) == k && ((nullsFirst && h.nulls[0] != 0) || (!nullsFirst && h.nulls[0] == 0)) {
				break
			}
		}
		return h.finish(dst), unpacked, true, nil

	case EncRLE:
		runs := numericRunCount(ci.data, ci.rows)
		if runs == 0 {
			return dst[:0], 0, false, ErrCorruptStream
		}
		row, off, si := 0, 4, 0
		for range runs {
			runLen := int(binary.LittleEndian.Uint16(ci.data[off : off+2]))
			rv := int64(binary.LittleEndian.Uint64(ci.data[off+2 : off+10]))
			off += 10
			if runLen == 0 || row+runLen > ci.rows {
				return dst[:0], 0, false, ErrCorruptStream
			}
			runEnd := row + runLen
			bIsNull, bVal, bounded := threshIsNull, thresh, hasThresh
			if len(h.rows) == k {
				if !bounded || cmpInt64Order(h.vals[0], h.nulls[0] != 0, bVal, bIsNull, desc, nullsFirst) < 0 {
					bounded, bVal, bIsNull = true, h.vals[0], h.nulls[0] != 0
				}
			}
			canVal := !bounded || cmpInt64Order(rv, false, bVal, bIsNull, desc, nullsFirst) < 0
			canNull := ci.hasNulls && (!bounded || cmpInt64Order(0, true, bVal, bIsNull, desc, nullsFirst) < 0)
			if !canVal && !canNull {
				if hasSel {
					for si < len(sel) && int(sel[si]) < runEnd {
						si++
					}
				}
				row = runEnd
				continue
			}
			unpacked++
			if hasSel {
				for si < len(sel) && int(sel[si]) < runEnd {
					pr := int(sel[si])
					si++
					isNull := ci.isNull(pr)
					if (isNull && canNull) || (!isNull && canVal) {
						addRow(pr, rv, isNull)
					}
				}
			} else {
				for pr := row; pr < runEnd; pr++ {
					isNull := ci.isNull(pr)
					if (isNull && canNull) || (!isNull && canVal) {
						addRow(pr, rv, isNull)
						if !ci.hasNulls && len(h.rows) == k && h.rows[0] == uint32(pr) && !canNull {
							// Remaining identical rows in this run have larger rowIdx.
							break
						}
					}
				}
			}
			row = runEnd
		}
		if row != ci.rows {
			return dst[:0], 0, false, ErrCorruptStream
		}
		return h.finish(dst), unpacked, true, nil

	case EncDoD:
		dv, dok := vs.RawDoDCol(colIdx)
		if !dok {
			return dst[:0], 0, false, nil
		}
		var tmp [dodMiniBlockRows]int64
		si := 0
		for b := range dv.NumBlocks {
			rowStart, blockRows, bMin, bMax, allNull, herr := dv.BlockHeader(b)
			if herr != nil {
				return dst[:0], 0, false, herr
			}
			blockEnd := rowStart + blockRows
			bStartSI := si
			if hasSel {
				for si < len(sel) && int(sel[si]) < blockEnd {
					si++
				}
				if bStartSI == si {
					continue
				}
			}
			nullWord := dv.BlockNullWord(b)
			// Check global threshold first.
			if hasThresh && !canDoDBlockBeat(bMin, bMax, allNull, nullWord, desc, nullsFirst, threshIsNull, thresh) {
				continue
			}
			// Check full stripe heap root.
			if len(h.rows) == k && !canDoDBlockBeat(bMin, bMax, allNull, nullWord, desc, nullsFirst, h.nulls[0] != 0, h.vals[0]) {
				continue
			}
			if allNull {
				if hasSel {
					for m := bStartSI; m < si; m++ {
						addRow(int(sel[m]), 0, true)
						if len(h.rows) == k && h.nulls[0] != 0 && nullsFirst {
							break
						}
					}
				} else {
					for pr := rowStart; pr < blockEnd; pr++ {
						addRow(pr, 0, true)
						if len(h.rows) == k && h.nulls[0] != 0 && nullsFirst {
							break
						}
					}
				}
				continue
			}
			if derr := dv.DecodeBlockInto(b, tmp[:blockRows]); derr != nil {
				return dst[:0], 0, false, derr
			}
			unpacked += uint64(blockRows)
			if hasSel {
				for m := bStartSI; m < si; m++ {
					pr := int(sel[m])
					local := pr - rowStart
					if (nullWord>>uint(local))&1 != 0 {
						addRow(pr, 0, true)
					} else {
						addRow(pr, tmp[local], false)
					}
				}
			} else {
				for local := range blockRows {
					pr := rowStart + local
					if (nullWord>>uint(local))&1 != 0 {
						addRow(pr, 0, true)
					} else {
						addRow(pr, tmp[local], false)
					}
				}
			}
		}
		return h.finish(dst), unpacked, true, nil

	case EncDeltaFOR:
		fv, fok := vs.RawFORCol(colIdx)
		if !fok {
			if len(ci.data) < 10 {
				return dst[:0], 0, false, nil
			}
			mode := ci.data[0]
			bw := int(ci.data[1])
			if bw > 64 {
				return dst[:0], 0, false, ErrCorruptStream
			}
			base := int64(binary.LittleEndian.Uint64(ci.data[2:10]))
			vals := sc.ensureI64(ci.rows)
			switch mode {
			case 1:
				if len(ci.data) < 18 {
					return dst[:0], 0, false, ErrCorruptStream
				}
				minDelta := int64(binary.LittleEndian.Uint64(ci.data[10:18]))
				packed := ci.data[18:]
				if len(packed) != packedByteLen(ci.rows-1, bw) {
					return dst[:0], 0, false, ErrCorruptStream
				}
				unpackDeltaInt64(vals, packed, base, minDelta, bw)
			case 2:
				packed := ci.data[10:]
				if len(packed) != packedByteLen(ci.rows-1, bw) {
					return dst[:0], 0, false, ErrCorruptStream
				}
				unpackZigZagDeltaInt64(vals, packed, base, bw)
			default:
				return dst[:0], 0, false, nil
			}
			unpacked = uint64(ci.rows)
			for i := range count {
				pr := i
				if hasSel {
					pr = int(sel[i])
				}
				if ci.isNull(pr) {
					addRow(pr, 0, true)
				} else {
					addRow(pr, vals[pr], false)
				}
			}
			return h.finish(dst), unpacked, true, nil
		}
		if hasSel && len(sel)*4 <= ci.rows {
			for _, prU32 := range sel {
				pr := int(prU32)
				if ci.isNull(pr) {
					addRow(pr, 0, true)
					continue
				}
				v := fv.Base + int64(unpackBitWidthAt(fv.Packed, pr, int(fv.BitWidth)))
				unpacked++
				addRow(pr, v, false)
			}
			return h.finish(dst), unpacked, true, nil
		}
		vals := sc.ensureI64(ci.rows)
		UnpackFORInt64(vals, fv.Packed, fv.Base, int(fv.BitWidth))
		unpacked = uint64(ci.rows)
		if !hasSel && !ci.hasNulls {
			for pr := range ci.rows {
				v := vals[pr]
				if len(h.rows) == k {
					if desc && v <= h.vals[0] {
						continue
					}
					if !desc && v >= h.vals[0] {
						continue
					}
				}
				addRow(pr, v, false)
			}
		} else {
			for i := range count {
				pr := i
				if hasSel {
					pr = int(sel[i])
				}
				if ci.isNull(pr) {
					addRow(pr, 0, true)
				} else {
					addRow(pr, vals[pr], false)
				}
			}
		}
		return h.finish(dst), unpacked, true, nil

	case EncDict:
		dv, derr := parseDictInt64Meta(ci.data, ci.rows)
		if derr != nil {
			return dst[:0], 0, false, derr
		}
		nullOK := ci.hasNulls && (!hasThresh || cmpInt64Order(0, true, thresh, threshIsNull, desc, nullsFirst) < 0)
		anyValOK := false
		if !hasThresh {
			anyValOK = dv.dictCount > 0
		} else {
			for c := range dv.dictCount {
				if cmpInt64Order(dv.valueAt(c), false, thresh, threshIsNull, desc, nullsFirst) < 0 {
					anyValOK = true
					break
				}
			}
		}
		if !anyValOK && !nullOK {
			return dst[:0], uint64(dv.dictCount), true, nil
		}
		for i := range count {
			pr := i
			if hasSel {
				pr = int(sel[i])
			}
			if ci.isNull(pr) {
				if nullOK {
					h.push(uint32(pr), 0, true)
				}
				continue
			}
			code := int(unpackBitWidthAt(dv.packed, pr, dv.bw))
			if uint(code) >= uint(dv.dictCount) {
				return dst[:0], 0, false, ErrCorruptStream
			}
			addRow(pr, dv.valueAt(code), false)
		}
		return h.finish(dst), uint64(dv.dictCount), true, nil

	case EncRaw:
		if len(ci.data) != ci.rows*8 {
			return dst[:0], 0, false, ErrCorruptStream
		}
		for i := range count {
			pr := i
			if hasSel {
				pr = int(sel[i])
			}
			if ci.isNull(pr) {
				addRow(pr, 0, true)
			} else {
				v := int64(binary.LittleEndian.Uint64(ci.data[pr*8 : pr*8+8]))
				unpacked++
				addRow(pr, v, false)
			}
		}
		return h.finish(dst), unpacked, true, nil

	default:
		return dst[:0], 0, false, nil
	}
}

type topKF64Heap struct {
	rows       []uint32
	vals       []float64
	nulls      []uint8
	k          int
	desc       bool
	nullsFirst bool
}

func newTopKF64Heap(sc *CompressedOpScratch, k int, desc, nullsFirst bool) topKF64Heap {
	if cap(sc.topKRows) < k {
		sc.topKRows = make([]uint32, 0, k)
	} else {
		sc.topKRows = sc.topKRows[:0]
	}
	if cap(sc.topKF64) < k {
		sc.topKF64 = make([]float64, 0, k)
	} else {
		sc.topKF64 = sc.topKF64[:0]
	}
	if cap(sc.topKNulls) < k {
		sc.topKNulls = make([]uint8, 0, k)
	} else {
		sc.topKNulls = sc.topKNulls[:0]
	}
	return topKF64Heap{rows: sc.topKRows, vals: sc.topKF64, nulls: sc.topKNulls, k: k, desc: desc, nullsFirst: nullsFirst}
}

func (h *topKF64Heap) save(sc *CompressedOpScratch) {
	sc.topKRows, sc.topKF64, sc.topKNulls = h.rows, h.vals, h.nulls
}

func (h *topKF64Heap) worse(i, j int) bool {
	c := cmpFloat64Order(h.vals[i], h.nulls[i] != 0, h.vals[j], h.nulls[j] != 0, h.desc, h.nullsFirst)
	if c != 0 {
		return c > 0
	}
	return h.rows[i] > h.rows[j]
}

func (h *topKF64Heap) swap(i, j int) {
	h.rows[i], h.rows[j] = h.rows[j], h.rows[i]
	h.vals[i], h.vals[j] = h.vals[j], h.vals[i]
	h.nulls[i], h.nulls[j] = h.nulls[j], h.nulls[i]
}

func (h *topKF64Heap) push(row uint32, val float64, isNull bool) {
	var nb uint8
	if isNull {
		nb = 1
	}
	if len(h.rows) < h.k {
		h.rows = append(h.rows, row)
		h.vals = append(h.vals, val)
		h.nulls = append(h.nulls, nb)
		i := len(h.rows) - 1
		for i > 0 {
			p := (i - 1) >> 1
			if !h.worse(i, p) {
				break
			}
			h.swap(i, p)
			i = p
		}
		return
	}
	c := cmpFloat64Order(val, isNull, h.vals[0], h.nulls[0] != 0, h.desc, h.nullsFirst)
	if c > 0 || (c == 0 && row >= h.rows[0]) {
		return
	}
	h.rows[0], h.vals[0], h.nulls[0] = row, val, nb
	h.siftDown(0)
}

func (h *topKF64Heap) siftDown(i int) {
	n := len(h.rows)
	for {
		l := (i << 1) + 1
		if l >= n {
			break
		}
		w := l
		if r := l + 1; r < n && h.worse(r, l) {
			w = r
		}
		if !h.worse(w, i) {
			break
		}
		h.swap(i, w)
		i = w
	}
}

func (h *topKF64Heap) finish(dst []uint32) []uint32 {
	out := append(dst[:0], h.rows...)
	slices.Sort(out)
	return out
}

// TopKEncodedFloat64Into evaluates Top-K over a single encoded TypeFloat64
// column using exact PostgreSQL float64 ordering (NaN == NaN > +Inf > finite > -Inf),
// returning at most k winning row indices sorted ascending in dst.
func (vs *VerifiedStripe) TopKEncodedFloat64Into(
	colIdx int,
	sel []uint32,
	hasSel bool,
	k int,
	desc bool,
	nullsFirst bool,
	hasThresh bool,
	threshIsNull bool,
	thresh float64,
	dst []uint32,
	sc *CompressedOpScratch,
) (winners []uint32, unpacked uint64, ok bool, err error) {
	if err := vs.checkColVerified(colIdx); err != nil {
		return dst[:0], 0, false, err
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	ci := vs.column(colIdx)
	if ci.colType != TypeFloat64 {
		return dst[:0], 0, false, nil
	}
	if k <= 0 || ci.rows == 0 || (hasSel && len(sel) == 0) {
		return dst[:0], 0, true, nil
	}
	if hasSel {
		for _, pr := range sel {
			if int(pr) >= ci.rows {
				return dst[:0], 0, false, ErrBoundsExceeded
			}
		}
	}
	if ci.allNull {
		return topKAllNullRows(ci.rows, sel, hasSel, k, nullsFirst, hasThresh, threshIsNull, dst), 0, true, nil
	}

	h := newTopKF64Heap(sc, k, desc, nullsFirst)
	defer h.save(sc)
	count := ci.rows
	if hasSel {
		count = len(sel)
	}
	addRow := func(pr int, val float64, isNull bool) {
		if hasThresh && cmpFloat64Order(val, isNull, thresh, threshIsNull, desc, nullsFirst) >= 0 {
			return
		}
		h.push(uint32(pr), val, isNull)
	}

	switch ci.enc {
	case EncConst:
		if len(ci.data) != 8 {
			return dst[:0], 0, false, ErrCorruptStream
		}
		cv := math.Float64frombits(binary.LittleEndian.Uint64(ci.data))
		valOK := !hasThresh || cmpFloat64Order(cv, false, thresh, threshIsNull, desc, nullsFirst) < 0
		nullOK := ci.hasNulls && (!hasThresh || cmpFloat64Order(0, true, thresh, threshIsNull, desc, nullsFirst) < 0)
		if !valOK && !nullOK {
			return dst[:0], 0, true, nil
		}
		if !ci.hasNulls {
			take := min(k, count)
			out := dst[:0]
			if hasSel {
				return append(out, sel[:take]...), 1, true, nil
			}
			for r := range take {
				out = append(out, uint32(r))
			}
			return out, 1, true, nil
		}
		for i := range count {
			pr := i
			if hasSel {
				pr = int(sel[i])
			}
			if ci.isNull(pr) {
				if nullOK {
					h.push(uint32(pr), 0, true)
				}
			} else if valOK {
				h.push(uint32(pr), cv, false)
			}
			if len(h.rows) == k && ((nullsFirst && h.nulls[0] != 0) || (!nullsFirst && h.nulls[0] == 0)) {
				break
			}
		}
		return h.finish(dst), 1, true, nil

	case EncRLE:
		runs := numericRunCount(ci.data, ci.rows)
		if runs == 0 {
			return dst[:0], 0, false, ErrCorruptStream
		}
		row, off, si := 0, 4, 0
		for range runs {
			runLen := int(binary.LittleEndian.Uint16(ci.data[off : off+2]))
			rv := math.Float64frombits(binary.LittleEndian.Uint64(ci.data[off+2 : off+10]))
			off += 10
			if runLen == 0 || row+runLen > ci.rows {
				return dst[:0], 0, false, ErrCorruptStream
			}
			runEnd := row + runLen
			bIsNull, bVal, bounded := threshIsNull, thresh, hasThresh
			if len(h.rows) == k {
				if !bounded || cmpFloat64Order(h.vals[0], h.nulls[0] != 0, bVal, bIsNull, desc, nullsFirst) < 0 {
					bounded, bVal, bIsNull = true, h.vals[0], h.nulls[0] != 0
				}
			}
			canVal := !bounded || cmpFloat64Order(rv, false, bVal, bIsNull, desc, nullsFirst) < 0
			canNull := ci.hasNulls && (!bounded || cmpFloat64Order(0, true, bVal, bIsNull, desc, nullsFirst) < 0)
			if !canVal && !canNull {
				if hasSel {
					for si < len(sel) && int(sel[si]) < runEnd {
						si++
					}
				}
				row = runEnd
				continue
			}
			unpacked++
			if hasSel {
				for si < len(sel) && int(sel[si]) < runEnd {
					pr := int(sel[si])
					si++
					isNull := ci.isNull(pr)
					if (isNull && canNull) || (!isNull && canVal) {
						addRow(pr, rv, isNull)
					}
				}
			} else {
				for pr := row; pr < runEnd; pr++ {
					isNull := ci.isNull(pr)
					if (isNull && canNull) || (!isNull && canVal) {
						addRow(pr, rv, isNull)
						if !ci.hasNulls && len(h.rows) == k && h.rows[0] == uint32(pr) && !canNull {
							break
						}
					}
				}
			}
			row = runEnd
		}
		if row != ci.rows {
			return dst[:0], 0, false, ErrCorruptStream
		}
		return h.finish(dst), unpacked, true, nil

	case EncALP:
		m, merr := parseALPMeta(ci.data, ci.rows)
		if merr != nil {
			return dst[:0], 0, false, merr
		}
		mant := sc.ensureI64(ci.rows)
		m.unpackMantissas(mant)
		vals := sc.ensureF64(ci.rows)
		for i, mv := range mant {
			vals[i] = alpDequantize(mv, m.exp, m.fac)
		}
		for idxE := range m.excCount {
			idx := int(binary.LittleEndian.Uint32(m.excIdx[idxE*4 : idxE*4+4]))
			b := binary.LittleEndian.Uint64(m.excBits[idxE*8 : idxE*8+8])
			vals[idx] = math.Float64frombits(b)
		}
		unpacked = uint64(ci.rows)
		for i := range count {
			pr := i
			if hasSel {
				pr = int(sel[i])
			}
			if ci.isNull(pr) {
				addRow(pr, 0, true)
			} else {
				addRow(pr, vals[pr], false)
			}
		}
		return h.finish(dst), unpacked, true, nil

	case EncRaw:
		if len(ci.data) != ci.rows*8 {
			return dst[:0], 0, false, ErrCorruptStream
		}
		for i := range count {
			pr := i
			if hasSel {
				pr = int(sel[i])
			}
			if ci.isNull(pr) {
				addRow(pr, 0, true)
			} else {
				v := math.Float64frombits(binary.LittleEndian.Uint64(ci.data[pr*8 : pr*8+8]))
				unpacked++
				addRow(pr, v, false)
			}
		}
		return h.finish(dst), unpacked, true, nil

	default:
		return dst[:0], 0, false, nil
	}
}

type topKRankHeap struct {
	rows       []uint32
	ranks      []uint32
	nulls      []uint8
	k          int
	nullsFirst bool
}

func newTopKRankHeap(sc *CompressedOpScratch, k int, nullsFirst bool) topKRankHeap {
	if cap(sc.topKRows) < k {
		sc.topKRows = make([]uint32, 0, k)
	} else {
		sc.topKRows = sc.topKRows[:0]
	}
	if cap(sc.topKHeapRanks) < k {
		sc.topKHeapRanks = make([]uint32, 0, k)
	} else {
		sc.topKHeapRanks = sc.topKHeapRanks[:0]
	}
	if cap(sc.topKNulls) < k {
		sc.topKNulls = make([]uint8, 0, k)
	} else {
		sc.topKNulls = sc.topKNulls[:0]
	}
	return topKRankHeap{rows: sc.topKRows, ranks: sc.topKHeapRanks, nulls: sc.topKNulls, k: k, nullsFirst: nullsFirst}
}

func (h *topKRankHeap) save(sc *CompressedOpScratch) {
	sc.topKRows, sc.topKHeapRanks, sc.topKNulls = h.rows, h.ranks, h.nulls
}

func (h *topKRankHeap) worse(i, j int) bool {
	c := cmpRankOrder(h.ranks[i], h.nulls[i] != 0, h.ranks[j], h.nulls[j] != 0, h.nullsFirst)
	if c != 0 {
		return c > 0
	}
	return h.rows[i] > h.rows[j]
}

func (h *topKRankHeap) swap(i, j int) {
	h.rows[i], h.rows[j] = h.rows[j], h.rows[i]
	h.ranks[i], h.ranks[j] = h.ranks[j], h.ranks[i]
	h.nulls[i], h.nulls[j] = h.nulls[j], h.nulls[i]
}

func (h *topKRankHeap) push(row, rank uint32, isNull bool) {
	var nb uint8
	if isNull {
		nb = 1
	}
	if len(h.rows) < h.k {
		h.rows = append(h.rows, row)
		h.ranks = append(h.ranks, rank)
		h.nulls = append(h.nulls, nb)
		i := len(h.rows) - 1
		for i > 0 {
			p := (i - 1) >> 1
			if !h.worse(i, p) {
				break
			}
			h.swap(i, p)
			i = p
		}
		return
	}
	c := cmpRankOrder(rank, isNull, h.ranks[0], h.nulls[0] != 0, h.nullsFirst)
	if c > 0 || (c == 0 && row >= h.rows[0]) {
		return
	}
	h.rows[0], h.ranks[0], h.nulls[0] = row, rank, nb
	h.siftDown(0)
}

func (h *topKRankHeap) siftDown(i int) {
	n := len(h.rows)
	for {
		l := (i << 1) + 1
		if l >= n {
			break
		}
		w := l
		if r := l + 1; r < n && h.worse(r, l) {
			w = r
		}
		if !h.worse(w, i) {
			break
		}
		h.swap(i, w)
		i = w
	}
}

func (h *topKRankHeap) finish(dst []uint32) []uint32 {
	out := append(dst[:0], h.rows...)
	slices.Sort(out)
	return out
}

// TopKEncodedDictBytesInto evaluates Top-K over an EncConst, EncRLE, EncDict,
// or allNull TypeBytes column by ranking ONLY unique dictionary entries once
// and scanning integer ranks instead of per-row byte comparisons.
// Returns at most k winning row indices sorted ascending in dst.
func (vs *VerifiedStripe) TopKEncodedDictBytesInto(
	colIdx int,
	sel []uint32,
	hasSel bool,
	k int,
	desc bool,
	nullsFirst bool,
	hasThresh bool,
	threshIsNull bool,
	thresh []byte,
	dst []uint32,
	sc *CompressedOpScratch,
) (winners []uint32, dictEvaluated uint64, ok bool, err error) {
	if err := vs.checkColVerified(colIdx); err != nil {
		return dst[:0], 0, false, err
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	ci := vs.column(colIdx)
	if ci.colType != TypeBytes {
		return dst[:0], 0, false, nil
	}
	if k <= 0 || ci.rows == 0 || (hasSel && len(sel) == 0) {
		return dst[:0], 0, true, nil
	}
	if hasSel {
		for _, pr := range sel {
			if int(pr) >= ci.rows {
				return dst[:0], 0, false, ErrBoundsExceeded
			}
		}
	}
	if ci.allNull {
		return topKAllNullRows(ci.rows, sel, hasSel, k, nullsFirst, hasThresh, threshIsNull, dst), 0, true, nil
	}
	dv, offs, okD, perr := ci.parseDictLikeMeta(sc.dictOffs)
	sc.dictOffs = offs
	if perr != nil || !okD {
		return dst[:0], 0, false, perr
	}
	dc := dv.dictCount
	dictEvaluated = uint64(dc)
	nullOK := ci.hasNulls && (!hasThresh || (nullsFirst && !threshIsNull))

	// Build integer ranks for qualifying dictionary entries (1 = best, 0 = disqualified).
	order := sc.topKOrder[:0]
	ranks := growScratch(sc.topKRanks, dc)
	clear(ranks)
	for c := range dc {
		entry := dv.bytesAt(c)
		if hasThresh {
			if threshIsNull {
				if nullsFirst {
					continue
				}
			} else if cmpBytesOrder(entry, thresh, desc) >= 0 {
				continue
			}
		}
		order = append(order, uint32(c))
	}
	if len(order) == 0 && !nullOK {
		sc.topKOrder = order
		sc.topKRanks = ranks
		return dst[:0], dictEvaluated, true, nil
	}
	slices.SortFunc(order, func(a, b uint32) int {
		return cmpBytesOrder(dv.bytesAt(int(a)), dv.bytesAt(int(b)), desc)
	})
	for i, c := range order {
		ranks[c] = uint32(i + 1)
	}
	sc.topKOrder = order
	sc.topKRanks = ranks

	h := newTopKRankHeap(sc, k, nullsFirst)
	defer h.save(sc)
	count := ci.rows
	if hasSel {
		count = len(sel)
	}

	switch dv.enc {
	case EncConst:
		rk := ranks[0]
		if !ci.hasNulls {
			take := min(k, count)
			out := dst[:0]
			if hasSel {
				return append(out, sel[:take]...), dictEvaluated, true, nil
			}
			for r := range take {
				out = append(out, uint32(r))
			}
			return out, dictEvaluated, true, nil
		}
		for i := range count {
			pr := i
			if hasSel {
				pr = int(sel[i])
			}
			if ci.isNull(pr) {
				if nullOK {
					h.push(uint32(pr), 0, true)
				}
			} else if rk != 0 {
				h.push(uint32(pr), rk, false)
			}
			if len(h.rows) == k && ((nullsFirst && h.nulls[0] != 0) || (!nullsFirst && h.nulls[0] == 0)) {
				break
			}
		}
		return h.finish(dst), dictEvaluated, true, nil

	case EncRLE:
		row, off, si := 0, 0, 0
		for range dv.rleRuns {
			runLen := int(binary.LittleEndian.Uint16(dv.rleData[off : off+2]))
			code := uint32(binary.LittleEndian.Uint16(dv.rleData[off+2 : off+4]))
			off += 4
			if runLen == 0 || row+runLen > ci.rows || code >= uint32(dc) {
				return dst[:0], 0, false, ErrCorruptStream
			}
			runEnd := row + runLen
			rk := ranks[code]
			canVal := rk != 0 && (len(h.rows) < k || cmpRankOrder(rk, false, h.ranks[0], h.nulls[0] != 0, nullsFirst) < 0)
			canNull := nullOK && (len(h.rows) < k || cmpRankOrder(0, true, h.ranks[0], h.nulls[0] != 0, nullsFirst) < 0)
			if !canVal && !canNull {
				if hasSel {
					for si < len(sel) && int(sel[si]) < runEnd {
						si++
					}
				}
				row = runEnd
				continue
			}
			if hasSel {
				for si < len(sel) && int(sel[si]) < runEnd {
					pr := int(sel[si])
					si++
					if ci.isNull(pr) {
						if canNull {
							h.push(uint32(pr), 0, true)
						}
					} else if canVal {
						h.push(uint32(pr), rk, false)
					}
				}
			} else {
				for pr := row; pr < runEnd; pr++ {
					if ci.isNull(pr) {
						if canNull {
							h.push(uint32(pr), 0, true)
						}
					} else if canVal {
						h.push(uint32(pr), rk, false)
						if !ci.hasNulls && len(h.rows) == k && h.rows[0] == uint32(pr) && !canNull {
							break
						}
					}
				}
			}
			row = runEnd
		}
		if row != ci.rows {
			return dst[:0], 0, false, ErrCorruptStream
		}
		return h.finish(dst), dictEvaluated, true, nil

	default: // EncDict
		bw, packed := dv.dictPacked()
		if !hasSel && !ci.hasNulls && bw == 8 {
			for pr := range ci.rows {
				code := uint32(packed[pr])
				if code >= uint32(dc) {
					return dst[:0], 0, false, ErrCorruptStream
				}
				rk := ranks[code]
				if rk == 0 {
					continue
				}
				if len(h.rows) == k && rk >= h.ranks[0] {
					continue
				}
				h.push(uint32(pr), rk, false)
			}
			return h.finish(dst), dictEvaluated, true, nil
		}
		for i := range count {
			pr := i
			if hasSel {
				pr = int(sel[i])
			}
			if ci.isNull(pr) {
				if nullOK {
					h.push(uint32(pr), 0, true)
				}
				continue
			}
			var code uint32
			if bw == 8 {
				code = uint32(packed[pr])
			} else {
				code = uint32(unpackBitWidthAt(packed, pr, bw))
			}
			if code >= uint32(dc) {
				return dst[:0], 0, false, ErrCorruptStream
			}
			rk := ranks[code]
			if rk == 0 {
				continue
			}
			h.push(uint32(pr), rk, false)
		}
		return h.finish(dst), dictEvaluated, true, nil
	}
}
