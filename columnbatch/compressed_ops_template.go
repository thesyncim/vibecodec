package columnbatch

import (
	"bytes"
	"encoding/binary"
	"math"
	"strconv"
)

var pow10I64 = [19]int64{
	1,
	10,
	100,
	1000,
	10000,
	100000,
	1000000,
	10000000,
	100000000,
	1000000000,
	10000000000,
	100000000000,
	1000000000000,
	10000000000000,
	100000000000000,
	1000000000000000,
	10000000000000000,
	100000000000000000,
	1000000000000000000,
}

func isASCIIDigit(b byte) bool { return b >= '0' && b <= '9' }

// int64DigitBucket returns 0..18 where bucket w holds canonical non-negative
// int64 values with exactly w+1 decimal digits.
func int64DigitBucket(v int64) int {
	if v < 1000000000 { // < 10^9 -> 0..8
		if v < 10000 { // 0..3
			if v < 100 {
				if v < 10 {
					return 0
				}
				return 1
			}
			if v < 1000 {
				return 2
			}
			return 3
		}
		if v < 1000000 {
			if v < 100000 {
				return 4
			}
			return 5
		}
		if v < 10000000 {
			return 6
		}
		if v < 100000000 {
			return 7
		}
		return 8
	}
	if v < 100000000000000 { // 9..13
		if v < 100000000000 {
			if v < 10000000000 {
				return 9
			}
			return 10
		}
		if v < 1000000000000 {
			return 11
		}
		if v < 10000000000000 {
			return 12
		}
		return 13
	}
	if v < 10000000000000000 {
		if v < 1000000000000000 {
			return 14
		}
		return 15
	}
	if v < 100000000000000000 {
		return 16
	}
	if v < 1000000000000000000 {
		return 17
	}
	return 18
}

type i64Range struct{ lo, hi int64 }

// int64PrefixRanges returns up to 19 closed ranges [lo, hi] covering all
// canonical non-negative int64 values whose decimal representation begins with digits.
func int64PrefixRanges(digits []byte) (ranges [19]i64Range, n int) {
	if len(digits) == 0 || !isAllASCIIDigits(digits) {
		return ranges, 0
	}
	if digits[0] == '0' {
		if len(digits) > 1 {
			return ranges, 0
		}
		ranges[0] = i64Range{lo: 0, hi: 0}
		return ranges, 1
	}
	v, ok := isCanonicalNonNegInt64(digits)
	if !ok {
		return ranges, 0
	}
	lo, hi := v, v
	for {
		ranges[n] = i64Range{lo: lo, hi: hi}
		n++
		if lo > math.MaxInt64/10 {
			break
		}
		lo *= 10
		if hi > (math.MaxInt64-9)/10 {
			hi = math.MaxInt64
		} else {
			hi = hi*10 + 9
		}
	}
	return ranges, n
}

func inI64Ranges(v int64, ranges []i64Range) bool {
	for _, r := range ranges {
		if v >= r.lo && v <= r.hi {
			return true
		}
		if v < r.lo {
			return false
		}
	}
	return false
}

// buildTemplateRow appends template td row idx (using already-decoded cols) to dst.
func (td *tplDef) buildRow(dst []byte, cols []Column, idx int) []byte {
	var numBuf [24]byte
	dst = dst[:0]
	for s := 0; s < td.numSlots; s++ {
		dst = append(dst, td.parts[s]...)
		if td.slots[s].colType == TypeInt64 {
			dst = append(dst, strconv.AppendInt(numBuf[:0], cols[s].I64[idx], 10)...)
		} else {
			dst = append(dst, cols[s].Bytes(idx)...)
		}
	}
	dst = append(dst, td.parts[td.numSlots]...)
	return dst
}

// hasNonEmptyTail reports whether td has any guaranteed non-empty byte after part[0].
func (td *tplDef) hasNonEmptyTail() bool {
	for p := 1; p <= td.numSlots; p++ {
		if len(td.parts[p]) > 0 {
			return true
		}
	}
	for s := 0; s < td.numSlots; s++ {
		if td.slots[s].colType == TypeInt64 {
			return true // canonical int64 has at least 1 digit
		}
	}
	return false
}

// decodeInt64Slot decodes a single tplSlotMeta of TypeInt64 into col and returns col.I64[:rows].
func (sc *CompressedOpScratch) decodeTplInt64Slot(slot tplSlotMeta, rows int) ([]int64, error) {
	col := &sc.wideCol
	col.Reset()
	col.Type = TypeInt64
	col.Rows = rows
	if err := sc.wideBatch.decodeColumn(col, slot.enc, colFlagAllValid, rows, slot.data); err != nil {
		return nil, err
	}
	return col.I64[:rows], nil
}

// ---------- Feature 4: Zero-decompress EncTemplate MinMax ----------

func (ci *stripeColInfo) minMaxTemplate(dstMin, dstMax []byte, sc *CompressedOpScratch) (minOut, maxOut []byte, found bool, err error) {
	nonNull := ci.nonNullInRange(0, ci.rows)
	if nonNull == 0 {
		return dstMin[:0], dstMax[:0], false, nil
	}
	v, err := parseTemplateMeta(ci.data, ci.rows, nonNull)
	if err != nil {
		return dstMin[:0], dstMax[:0], false, err
	}

	minOut = dstMin[:0]
	maxOut = dstMax[:0]
	updateMin := func(cand []byte) {
		if !found || bytes.Compare(cand, minOut) < 0 {
			minOut = append(minOut[:0], cand...)
		}
	}
	updateMax := func(cand []byte) {
		if !found || bytes.Compare(cand, maxOut) > 0 {
			maxOut = append(maxOut[:0], cand...)
		}
	}

	for t := 0; t < v.numTemplates; t++ {
		td := &v.tpls[t]
		p0 := td.parts[0]
		// Template-level prefix pruning against current global min/max.
		skipMin := found && bytes.Compare(p0, minOut) > 0
		skipMax := found && bytes.Compare(p0, maxOut) < 0 && !bytes.HasPrefix(maxOut, p0)
		if skipMin && skipMax {
			continue
		}

		if td.numSlots == 0 {
			if !found {
				minOut = append(minOut[:0], p0...)
				maxOut = append(maxOut[:0], p0...)
				found = true
			} else {
				updateMin(p0)
				updateMax(p0)
			}
			continue
		}

		if td.slots[0].colType == TypeInt64 {
			tMin, tMax, err := sc.minMaxTemplateInt64Slot0(td, !skipMin, !skipMax)
			if err != nil {
				return dstMin[:0], dstMax[:0], false, err
			}
			if !found {
				minOut = append(minOut[:0], tMin...)
				maxOut = append(maxOut[:0], tMax...)
				found = true
			} else {
				if !skipMin {
					updateMin(tMin)
				}
				if !skipMax {
					updateMax(tMax)
				}
			}
			continue
		}

		// Fallback for TypeBytes slot 0: reconstruct template rows using scratch.
		sc.wideBatch.Cols = growScratch(sc.wideBatch.Cols, td.numSlots)
		cols := sc.wideBatch.Cols[:td.numSlots]
		if err := td.decodeSlots(&sc.wideBatch, cols); err != nil {
			return dstMin[:0], dstMax[:0], false, err
		}
		// Copy template winners into local stack/scratch buffers before next template overwrites.
		var tMin, tMax []byte
		// Use sc.tmpBytes for row build and keep winners in sc.wideCol.Arena or dst slices directly.
		for r := 0; r < td.rows; r++ {
			row := td.buildRow(sc.tmpBytes, cols, r)
			sc.tmpBytes = row
			if !found {
				minOut = append(minOut[:0], row...)
				maxOut = append(maxOut[:0], row...)
				found = true
				tMin, tMax = minOut, maxOut
			} else {
				if !skipMin && bytes.Compare(row, minOut) < 0 {
					minOut = append(minOut[:0], row...)
					tMin = minOut
				}
				if !skipMax && bytes.Compare(row, maxOut) > 0 {
					maxOut = append(maxOut[:0], row...)
					tMax = maxOut
				}
			}
		}
		_, _ = tMin, tMax
	}

	if v.residualRows > 0 {
		resCI := stripeColInfo{
			rows:    v.residualRows,
			colType: TypeBytes,
			enc:     v.resEnc,
			data:    v.resData,
		}
		rMin, rMax, rFound, rOK, rErr := resCI.minMaxBytes(sc.tplMinBuf[:0], sc.tplMaxBuf[:0], sc)
		sc.tplMinBuf, sc.tplMaxBuf = rMin, rMax
		if rErr != nil {
			return dstMin[:0], dstMax[:0], false, rErr
		}
		if !rOK {
			// Decode residual into sc.wideCol and scan.
			rc := &sc.wideCol
			rc.Reset()
			rc.Type = TypeBytes
			rc.Rows = v.residualRows
			if err := sc.wideBatch.decodeColumn(rc, v.resEnc, colFlagAllValid, v.residualRows, v.resData); err != nil {
				return dstMin[:0], dstMax[:0], false, err
			}
			for i := 0; i < v.residualRows; i++ {
				rb := rc.Bytes(i)
				if !found {
					minOut = append(minOut[:0], rb...)
					maxOut = append(maxOut[:0], rb...)
					found = true
				} else {
					updateMin(rb)
					updateMax(rb)
				}
			}
		} else if rFound {
			if !found {
				minOut = append(minOut[:0], rMin...)
				maxOut = append(maxOut[:0], rMax...)
				found = true
			} else {
				updateMin(rMin)
				updateMax(rMax)
			}
		}
	}

	return minOut, maxOut, found, nil
}

// minMaxTemplateInt64Slot0 computes the exact lexicographical min/max across
// all rows of td when slot[0] is TypeInt64, using 19 power-of-10 digit-width
// buckets so ZERO strconv calls run on non-winning rows.
func (sc *CompressedOpScratch) minMaxTemplateInt64Slot0(td *tplDef, wantMin, wantMax bool) (minRow, maxRow []byte, err error) {
	vals, err := sc.decodeTplInt64Slot(td.slots[0], td.rows)
	if err != nil {
		return nil, nil, err
	}

	var hasB [19]bool
	var bMin [19]int64
	var bMax [19]int64
	for _, x := range vals {
		if x < 0 {
			return nil, nil, ErrCorruptStream
		}
		w := int64DigitBucket(x)
		if !hasB[w] {
			hasB[w], bMin[w], bMax[w] = true, x, x
		} else {
			if x < bMin[w] {
				bMin[w] = x
			}
			if x > bMax[w] {
				bMax[w] = x
			}
		}
	}

	// If part[1] starts with a non-digit byte, comparing decimal(x)+part[1][0]
	// across the <=19 buckets selects a UNIQUE winning value for min and max!
	cleanSep := len(td.parts[1]) > 0 && !isASCIIDigit(td.parts[1][0])
	var winMinVal, winMaxVal int64
	var candMin [19]int64
	var candMax [19]int64
	nMin, nMax := 0, 0
	var numA, numB [25]byte
	if cleanSep {
		sep := td.parts[1][0]
		firstMin, firstMax := true, true
		var bestMin, bestMax [25]byte
		bestMinLen, bestMaxLen := 0, 0
		for w := 0; w < 19; w++ {
			if !hasB[w] {
				continue
			}
			if wantMin {
				b := strconv.AppendInt(numA[:0], bMin[w], 10)
				b = append(b, sep)
				if firstMin || bytes.Compare(b, bestMin[:bestMinLen]) < 0 {
					copy(bestMin[:], b)
					bestMinLen = len(b)
					winMinVal = bMin[w]
					firstMin = false
				}
			}
			if wantMax {
				b := strconv.AppendInt(numB[:0], bMax[w], 10)
				b = append(b, sep)
				if firstMax || bytes.Compare(b, bestMax[:bestMaxLen]) > 0 {
					copy(bestMax[:], b)
					bestMaxLen = len(b)
					winMaxVal = bMax[w]
					firstMax = false
				}
			}
		}
		if wantMin {
			candMin[0] = winMinVal
			nMin = 1
		}
		if wantMax {
			candMax[0] = winMaxVal
			nMax = 1
		}
	} else {
		for w := 0; w < 19; w++ {
			if !hasB[w] {
				continue
			}
			if wantMin {
				candMin[nMin] = bMin[w]
				nMin++
			}
			if wantMax {
				candMax[nMax] = bMax[w]
				nMax++
			}
		}
	}

	// Single-slot shortcut: no need to decode other slots or scan vals again!
	if td.numSlots == 1 {
		var buf [24]byte
		if wantMin {
			minRow = sc.tplMinBuf[:0]
			for i := 0; i < nMin; i++ {
				row := sc.tmpBytes[:0]
				row = append(row, td.parts[0]...)
				row = append(row, strconv.AppendInt(buf[:0], candMin[i], 10)...)
				row = append(row, td.parts[1]...)
				sc.tmpBytes = row
				if i == 0 || bytes.Compare(row, minRow) < 0 {
					minRow = append(minRow[:0], row...)
				}
			}
			sc.tplMinBuf = minRow
		}
		if wantMax {
			maxRow = sc.tplMaxBuf[:0]
			for i := 0; i < nMax; i++ {
				row := sc.tmpBytes[:0]
				row = append(row, td.parts[0]...)
				row = append(row, strconv.AppendInt(buf[:0], candMax[i], 10)...)
				row = append(row, td.parts[1]...)
				sc.tmpBytes = row
				if i == 0 || bytes.Compare(row, maxRow) > 0 {
					maxRow = append(maxRow[:0], row...)
				}
			}
			sc.tplMaxBuf = maxRow
		}
		return minRow, maxRow, nil
	}

	// Multi-slot template: decode slots[1..] and reconstruct ONLY rows whose slot[0]
	// equals one of the winning bucket candidate values (breaking ties accurately).
	// Copy slot[0] vals first because decodeSlots uses sc.wideBatch.
	slot0Vals := sc.ensureI64(td.rows)
	copy(slot0Vals, vals)

	sc.wideBatch.Cols = growScratch(sc.wideBatch.Cols, td.numSlots)
	cols := sc.wideBatch.Cols[:td.numSlots]
	cols[0].I64 = slot0Vals
	cols[0].Type = TypeInt64
	cols[0].Rows = td.rows
	for s := 1; s < td.numSlots; s++ {
		slot, col := &td.slots[s], &cols[s]
		col.Reset()
		col.Type, col.Rows = slot.colType, td.rows
		if err := sc.wideBatch.decodeColumn(col, slot.enc, colFlagAllValid, td.rows, slot.data); err != nil {
			return nil, nil, err
		}
	}

	minDst := sc.tplMinBuf[:0]
	maxDst := sc.tplMaxBuf[:0]
	minSet, maxSet := false, false
	inList := func(x int64, list []int64) bool {
		for _, c := range list {
			if x == c {
				return true
			}
		}
		return false
	}
	for r, x := range slot0Vals {
		hitMin := wantMin && inList(x, candMin[:nMin])
		hitMax := wantMax && inList(x, candMax[:nMax])
		if !hitMin && !hitMax {
			continue
		}
		row := td.buildRow(sc.tmpBytes, cols, r)
		sc.tmpBytes = row
		if hitMin && (!minSet || bytes.Compare(row, minDst) < 0) {
			minDst = append(minDst[:0], row...)
			minSet = true
		}
		if hitMax && (!maxSet || bytes.Compare(row, maxDst) > 0) {
			maxDst = append(maxDst[:0], row...)
			maxSet = true
		}
	}
	sc.tplMinBuf, sc.tplMaxBuf = minDst, maxDst
	return minDst, maxDst, nil
}

// ---------- Feature 5: Strict EncTemplate bytes range ----------

// cmpInt64BucketToTarget describes how values x in digit-width bucket w compare
// to target []byte (relative to decimal(x) + td.parts[1]):
//   - allLess: every x in bucket w is strictly < target
//   - allGreater: every x in bucket w is strictly > target
//   - otherwise: x < thresh -> strictly < target; x > thresh -> strictly > target;
//     x == thresh -> depends on eqCmp (-1: <, 0: ==, +1: >, 2: ambiguous).
type tplBucketBound struct {
	allLess    bool
	allGreater bool
	thresh     int64
	inBucket   bool
	eqCmp      int8 // -1, 0, +1, or 2 (ambiguous)
}

func computeTplBucketBound(td *tplDef, w int, target []byte) tplBucketBound {
	width := w + 1
	bLo := int64(0)
	if w > 0 {
		bLo = pow10I64[w]
	}
	bHi := int64(math.MaxInt64)
	if w < 18 {
		bHi = pow10I64[w+1] - 1
	}
	var t uint64
	for i := 0; i < width; i++ {
		if i >= len(target) || target[i] < '0' {
			if i == 0 {
				// Every canonical non-negative integer starts with '0'..'9',
				// which is strictly greater than an empty target or byte < '0'.
				return tplBucketBound{allGreater: true}
			}
			// Every x < t*10^(width-i) has a strictly smaller digit prefix (< target);
			// every x >= t*10^(width-i) starts with target[:i] and has a digit (or extra digit) > target[i].
			t *= uint64(pow10I64[width-i])
			if t > uint64(bHi) {
				return tplBucketBound{allLess: true}
			}
			if t <= uint64(bLo) {
				return tplBucketBound{allGreater: true}
			}
			return tplBucketBound{thresh: int64(t), inBucket: true, eqCmp: 1}
		}
		if target[i] > '9' {
			if i == 0 {
				// Every canonical non-negative integer starts with '0'..'9',
				// which is strictly less than any byte > '9'.
				return tplBucketBound{allLess: true}
			}
			// Every x < (t+1)*10^(width-i) has prefix <= target[:i] followed by a digit < target[i];
			// every x >= (t+1)*10^(width-i) has a strictly larger digit prefix (> target).
			t = (t + 1) * uint64(pow10I64[width-i])
			if t > uint64(bHi) {
				return tplBucketBound{allLess: true}
			}
			if t <= uint64(bLo) {
				return tplBucketBound{allGreater: true}
			}
			return tplBucketBound{thresh: int64(t), inBucket: true, eqCmp: 1}
		}
		t = t*10 + uint64(target[i]-'0')
	}
	// Check if t falls inside bucket w.
	if t > uint64(bHi) {
		return tplBucketBound{allLess: true}
	}
	if t < uint64(bLo) {
		return tplBucketBound{allGreater: true}
	}
	b := tplBucketBound{thresh: int64(t), inBucket: true}
	rest := target[width:]
	p1 := td.parts[1]
	if len(rest) == 0 {
		if td.numSlots == 1 && len(p1) == 0 {
			b.eqCmp = 0
		} else if len(p1) > 0 {
			b.eqCmp = 1
		} else {
			b.eqCmp = 2
		}
		return b
	}
	c := bytes.Compare(p1, rest)
	if c == 0 {
		if td.numSlots == 1 {
			b.eqCmp = 0
		} else {
			b.eqCmp = 2
		}
	} else if c < 0 {
		if bytes.HasPrefix(rest, p1) && td.numSlots > 1 {
			b.eqCmp = 2
		} else {
			b.eqCmp = -1
		}
	} else {
		if bytes.HasPrefix(p1, rest) && td.numSlots > 1 {
			b.eqCmp = 2
		} else {
			b.eqCmp = 1
		}
	}
	return b
}

func (b tplBucketBound) satisfiesLo(x int64, strict bool) (ok bool, ambiguous bool) {
	if b.allGreater {
		return true, false
	}
	if b.allLess {
		return false, false
	}
	if x > b.thresh {
		return true, false
	}
	if x < b.thresh {
		return false, false
	}
	if b.eqCmp == 2 {
		return false, true
	}
	if strict {
		return b.eqCmp > 0, false
	}
	return b.eqCmp >= 0, false
}

func (b tplBucketBound) satisfiesHi(x int64, strict bool) (ok bool, ambiguous bool) {
	if b.allLess {
		return true, false
	}
	if b.allGreater {
		return false, false
	}
	if x < b.thresh {
		return true, false
	}
	if x > b.thresh {
		return false, false
	}
	if b.eqCmp == 2 {
		return false, true
	}
	if strict {
		return b.eqCmp < 0, false
	}
	return b.eqCmp <= 0, false
}

func (ci *stripeColInfo) filterTemplateRangeStrict(
	lo, hi []byte,
	hasLo, hasHi, strictLo, strictHi bool,
	dst []uint32,
	sc *CompressedOpScratch,
) ([]uint32, bool, error) {
	v, err := parseTemplateMeta(ci.data, ci.rows, ci.nonNullInRange(0, ci.rows))
	if err != nil {
		return dst, false, err
	}

	const (
		tplSkip   uint8 = 0
		tplHitAll uint8 = 1
		tplCheck  uint8 = 2
	)
	var tplState [tplMaxTemplates]uint8
	var loRem [tplMaxTemplates][]byte
	var hiRem [tplMaxTemplates][]byte
	var tplCheckLo [tplMaxTemplates]bool
	var tplCheckHi [tplMaxTemplates]bool

	for t := 0; t < v.numTemplates; t++ {
		td := &v.tpls[t]
		p0 := td.parts[0]
		// Classify lower bound.
		const (
			bNone  uint8 = 0
			bAll   uint8 = 1
			bCheck uint8 = 2
		)
		loSt := bAll
		if hasLo {
			switch {
			case bytes.HasPrefix(p0, lo):
				if len(p0) > len(lo) || !strictLo {
					loSt = bAll
				} else if td.hasNonEmptyTail() {
					loSt = bAll
				} else if td.numSlots == 0 {
					loSt = bNone
				} else {
					loSt = bCheck
					loRem[t] = nil
					tplCheckLo[t] = true
				}
			case bytes.HasPrefix(lo, p0):
				if td.numSlots == 0 {
					loSt = bNone
				} else {
					loSt = bCheck
					loRem[t] = lo[len(p0):]
					tplCheckLo[t] = true
				}
			case bytes.Compare(p0, lo) > 0:
				loSt = bAll
			default:
				loSt = bNone
			}
		}
		if loSt == bNone {
			tplState[t] = tplSkip
			continue
		}
		hiSt := bAll
		if hasHi {
			switch {
			case bytes.HasPrefix(p0, hi):
				if len(p0) > len(hi) {
					hiSt = bNone
				} else if strictHi {
					hiSt = bNone
				} else if td.hasNonEmptyTail() {
					hiSt = bNone
				} else if td.numSlots == 0 {
					hiSt = bAll
				} else {
					hiSt = bCheck
					hiRem[t] = nil
					tplCheckHi[t] = true
				}
			case bytes.HasPrefix(hi, p0):
				if td.numSlots == 0 {
					hiSt = bAll
				} else {
					hiSt = bCheck
					hiRem[t] = hi[len(p0):]
					tplCheckHi[t] = true
				}
			case bytes.Compare(p0, hi) < 0:
				hiSt = bAll
			default:
				hiSt = bNone
			}
		}
		if hiSt == bNone {
			tplState[t] = tplSkip
			continue
		}
		if loSt == bAll && hiSt == bAll {
			tplState[t] = tplHitAll
			continue
		}
		tplState[t] = tplCheck
	}

	needDecode := v.residualRows > 0
	allHit := v.residualRows == 0
	allSkip := v.residualRows == 0
	for t := 0; t < v.numTemplates; t++ {
		switch tplState[t] {
		case tplCheck:
			needDecode = true
			allHit = false
			allSkip = false
		case tplHitAll:
			allSkip = false
		case tplSkip:
			allHit = false
		}
	}
	if allSkip {
		return dst, true, nil
	}
	if allHit {
		return ci.emitAllNonNull(dst), true, nil
	}

	// Reserve total hits bitmap across all tplCheck templates + residual.
	totalHits := 0
	var hits [tplMaxTemplates + 1][]bool
	var hitStart [tplMaxTemplates + 1]int
	for t := 0; t < v.numTemplates; t++ {
		if tplState[t] == tplCheck {
			hitStart[t] = totalHits
			totalHits += v.tpls[t].rows
		}
	}
	if v.residualRows > 0 {
		hitStart[v.numTemplates] = totalHits
		totalHits += v.residualRows
	}
	if needDecode {
		sc.tplMatches = growScratch(sc.tplMatches, totalHits)
		clear(sc.tplMatches)
		for t := 0; t < v.numTemplates; t++ {
			if tplState[t] == tplCheck {
				hits[t] = sc.tplMatches[hitStart[t] : hitStart[t]+v.tpls[t].rows]
			}
		}
		if v.residualRows > 0 {
			hits[v.numTemplates] = sc.tplMatches[hitStart[v.numTemplates] : hitStart[v.numTemplates]+v.residualRows]
		}
	}

	for t := 0; t < v.numTemplates; t++ {
		if tplState[t] != tplCheck {
			continue
		}
		td := &v.tpls[t]
		h := hits[t]
		if td.slots[0].colType == TypeInt64 {
			var loB [19]tplBucketBound
			var hiB [19]tplBucketBound
			for w := 0; w < 19; w++ {
				if tplCheckLo[t] {
					loB[w] = computeTplBucketBound(td, w, loRem[t])
				} else {
					loB[w].allGreater = true
				}
				if tplCheckHi[t] {
					hiB[w] = computeTplBucketBound(td, w, hiRem[t])
				} else {
					hiB[w].allLess = true
				}
			}
			vals, err := sc.decodeTplInt64Slot(td.slots[0], td.rows)
			if err != nil {
				return dst, false, err
			}
			anyAmbig := false
			for i, x := range vals {
				if x < 0 {
					return dst, false, ErrCorruptStream
				}
				w := int64DigitBucket(x)
				okL, ambL := loB[w].satisfiesLo(x, strictLo)
				if ambL {
					anyAmbig = true
					continue
				}
				if !okL {
					continue
				}
				okH, ambH := hiB[w].satisfiesHi(x, strictHi)
				if ambH {
					anyAmbig = true
					continue
				}
				if okH {
					h[i] = true
				}
			}
			if !anyAmbig {
				continue
			}
			// Reconstruct ONLY the rare ambiguous tie rows!
			slot0Copy := sc.ensureI64(td.rows)
			copy(slot0Copy, vals)
			sc.wideBatch.Cols = growScratch(sc.wideBatch.Cols, td.numSlots)
			cols := sc.wideBatch.Cols[:td.numSlots]
			cols[0].I64, cols[0].Type, cols[0].Rows = slot0Copy, TypeInt64, td.rows
			for s := 1; s < td.numSlots; s++ {
				slot, col := &td.slots[s], &cols[s]
				col.Reset()
				col.Type, col.Rows = slot.colType, td.rows
				if err := sc.wideBatch.decodeColumn(col, slot.enc, colFlagAllValid, td.rows, slot.data); err != nil {
					return dst, false, err
				}
			}
			for i, x := range slot0Copy {
				w := int64DigitBucket(x)
				_, ambL := loB[w].satisfiesLo(x, strictLo)
				_, ambH := hiB[w].satisfiesHi(x, strictHi)
				if !ambL && !ambH {
					continue
				}
				row := td.buildRow(sc.tmpBytes, cols, i)
				sc.tmpBytes = row
				if inBytesRangeStrict(row, lo, hi, hasLo, hasHi, strictLo, strictHi) {
					h[i] = true
				}
			}
			continue
		}

		// Fallback for TypeBytes slot 0: reconstruct template rows using scratch.
		sc.wideBatch.Cols = growScratch(sc.wideBatch.Cols, td.numSlots)
		cols := sc.wideBatch.Cols[:td.numSlots]
		if err := td.decodeSlots(&sc.wideBatch, cols); err != nil {
			return dst, false, err
		}
		for i := 0; i < td.rows; i++ {
			row := td.buildRow(sc.tmpBytes, cols, i)
			sc.tmpBytes = row
			if inBytesRangeStrict(row, lo, hi, hasLo, hasHi, strictLo, strictHi) {
				h[i] = true
			}
		}
	}

	if v.residualRows > 0 {
		resCI := stripeColInfo{
			rows:    v.residualRows,
			colType: TypeBytes,
			enc:     v.resEnc,
			data:    v.resData,
		}
		subDst, ok, err := resCI.filterBytesRangeStrict(lo, hi, hasLo, hasHi, strictLo, strictHi, sc.u32b[:0], sc)
		sc.u32b = subDst
		if err != nil {
			return dst, false, err
		}
		h := hits[v.numTemplates]
		if ok {
			for _, idx := range subDst {
				h[idx] = true
			}
		} else {
			rc := &sc.wideCol
			rc.Reset()
			rc.Type, rc.Rows = TypeBytes, v.residualRows
			if err := sc.wideBatch.decodeColumn(rc, v.resEnc, colFlagAllValid, v.residualRows, v.resData); err != nil {
				return dst, false, err
			}
			for i := 0; i < v.residualRows; i++ {
				if inBytesRangeStrict(rc.Bytes(i), lo, hi, hasLo, hasHi, strictLo, strictHi) {
					h[i] = true
				}
			}
		}
	}

	// Unpack template IDs into sc.u32 after nested dict filters finish.
	ids := sc.ensureU32(ci.rows)
	unpackUint32(ids, v.idsPacked, v.idBW)
	var cur [tplMaxTemplates + 1]int
	for row, id := range ids {
		if ci.isNull(row) {
			continue
		}
		if id > uint32(v.numTemplates) {
			return dst, false, ErrCorruptStream
		}
		idI := int(id)
		idx := cur[idI]
		cur[idI]++
		if idI < v.numTemplates {
			switch tplState[idI] {
			case tplSkip:
				continue
			case tplHitAll:
				dst = append(dst, uint32(row))
			case tplCheck:
				if idx >= len(hits[idI]) {
					return dst, false, ErrCorruptStream
				}
				if hits[idI][idx] {
					dst = append(dst, uint32(row))
				}
			}
		} else if v.residualRows > 0 {
			if idx >= len(hits[idI]) {
				return dst, false, ErrCorruptStream
			}
			if hits[idI][idx] {
				dst = append(dst, uint32(row))
			}
		}
	}
	return dst, true, nil
}

// ---------- Direct EncTemplate views ----------

// TemplateSlotDesc describes a single typed slot within a parsed EncTemplate definition.
type TemplateSlotDesc struct {
	Type ColType // TypeInt64 or TypeBytes
	Enc  Encoding
}

// TemplateDefView exposes one parsed template definition inside an EncTemplate column.
// Parts has NumSlots+1 literal fragments borrowed from the immutable VerifiedStripe.
type TemplateDefView struct {
	Rows     int
	NumSlots int
	Parts    [][]byte
	Slots    []TemplateSlotDesc
}

// TemplateView exposes zero-copy parsed EncTemplate definitions, unpacked
// per-row template IDs, and fast-path decoded int64 slot arrays so callers can
// execute GROUP BY, COUNT(DISTINCT), ORDER BY, and JOIN directly on
// (templateID, slot0_int64) without strconv.AppendInt or string rebuilds.
//
// Byte slices borrow the immutable VerifiedStripe; IDs, Defs, Parts, Slots, and
// Slot0I64 borrow internal buffers owned by this TemplateView so repeated warm
// opens achieve 0 allocs/op.
type TemplateView struct {
	Rows          int
	NonNull       int
	NumTemplates  int
	ResidualRows  int
	HasNulls      bool
	AllNull       bool
	NullData      []byte
	IsSingleInt64 bool
	IDs           []uint32
	Defs          []TemplateDefView
	Slot0I64      [tplMaxTemplates][]int64

	idsBuf   []uint32
	i64Buf   []int64
	partsBuf [tplMaxTemplates][tplMaxSlots + 1][]byte
	slotsBuf [tplMaxTemplates][tplMaxSlots]TemplateSlotDesc
	defsBuf  [tplMaxTemplates]TemplateDefView
	raw      tplView
}

// Clear drops all borrowed references and resets v.
func (v *TemplateView) Clear() { *v = TemplateView{} }

func (v *TemplateView) resetReuse() {
	idsBuf := v.idsBuf
	i64Buf := v.i64Buf
	*v = TemplateView{
		idsBuf: idsBuf[:0],
		i64Buf: i64Buf[:0],
	}
}

// IsNull reports whether physical row is null.
func (v *TemplateView) IsNull(row int) bool {
	if v.AllNull {
		return true
	}
	if !v.HasNulls {
		return false
	}
	word := binary.LittleEndian.Uint64(v.NullData[(row>>6)*8 : (row>>6)*8+8])
	return (word>>(uint(row)&63))&1 != 0
}

// HasSingleInt64Slot reports whether template tplIdx has exactly one slot of TypeInt64.
func (v *TemplateView) HasSingleInt64Slot(tplIdx int) bool {
	if v == nil || tplIdx < 0 || tplIdx >= v.NumTemplates {
		return false
	}
	d := &v.Defs[tplIdx]
	return d.NumSlots == 1 && d.Slots[0].Type == TypeInt64
}

// FormatTemplateRowInto appends the materialized bytes for single-int64-slot
// template tplIdx with slot value slotInt64 onto dst without heap allocations
// when dst has sufficient spare capacity.
func (v *TemplateView) FormatTemplateRowInto(dst []byte, tplIdx int, slotInt64 int64) ([]byte, error) {
	if !v.HasSingleInt64Slot(tplIdx) {
		return dst, ErrBoundsExceeded
	}
	var numBuf [24]byte
	num := strconv.AppendInt(numBuf[:0], slotInt64, 10)
	p0 := v.Defs[tplIdx].Parts[0]
	p1 := v.Defs[tplIdx].Parts[1]
	need := len(p0) + len(num) + len(p1)
	if len(dst) > stripeMaxArenaSize || need > stripeMaxArenaSize-len(dst) {
		return dst, ErrBoundsExceeded
	}
	dst = append(dst, p0...)
	dst = append(dst, num...)
	dst = append(dst, p1...)
	return dst, nil
}

// DecodeSlotInt64Into decodes a TypeInt64 slot of template tplIdx into dst
// (reusing capacity for 0 allocs warm) and fails closed on corrupt/negative values.
func (v *TemplateView) DecodeSlotInt64Into(tplIdx, slotIdx int, dst []int64, sc *CompressedOpScratch) ([]int64, error) {
	if v == nil || tplIdx < 0 || tplIdx >= v.NumTemplates {
		return dst[:0], ErrBoundsExceeded
	}
	td := &v.raw.tpls[tplIdx]
	if slotIdx < 0 || slotIdx >= td.numSlots {
		return dst[:0], ErrBoundsExceeded
	}
	slot := td.slots[slotIdx]
	if slot.colType != TypeInt64 {
		return dst[:0], ErrInvalidColumn
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	vals, err := sc.decodeTplInt64Slot(slot, td.rows)
	if err != nil {
		return dst[:0], err
	}
	for _, x := range vals {
		if x < 0 {
			return dst[:0], ErrCorruptStream
		}
	}
	out := growScratch(dst, td.rows)
	copy(out, vals)
	return out, nil
}

// DecodeSlotBytesInto decodes a TypeBytes slot of template tplIdx into dst.
func (v *TemplateView) DecodeSlotBytesInto(tplIdx, slotIdx int, dst *Column, sc *CompressedOpScratch) error {
	if dst == nil {
		return ErrInvalidBatch
	}
	if v == nil || tplIdx < 0 || tplIdx >= v.NumTemplates {
		return ErrBoundsExceeded
	}
	td := &v.raw.tpls[tplIdx]
	if slotIdx < 0 || slotIdx >= td.numSlots {
		return ErrBoundsExceeded
	}
	slot := td.slots[slotIdx]
	if slot.colType != TypeBytes {
		return ErrInvalidColumn
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	dst.Reset()
	dst.Type = TypeBytes
	dst.Rows = td.rows
	return sc.wideBatch.decodeColumn(dst, slot.enc, colFlagAllValid, td.rows, slot.data)
}

// DecodeResidualInto decodes all residual rows of v into dst.
func (v *TemplateView) DecodeResidualInto(dst *Column, sc *CompressedOpScratch) error {
	if dst == nil {
		return ErrInvalidBatch
	}
	if v == nil {
		return ErrInvalidBatch
	}
	dst.Reset()
	dst.Type = TypeBytes
	if v.ResidualRows == 0 {
		dst.Rows = 0
		return nil
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	dst.Rows = v.ResidualRows
	return sc.wideBatch.decodeColumn(dst, v.raw.resEnc, colFlagAllValid, v.ResidualRows, v.raw.resData)
}

// DecodeResidualRowInto appends a single decoded residual row (0..ResidualRows-1)
// onto dst using sc as transient scratch.
func (v *TemplateView) DecodeResidualRowInto(dst []byte, resIdx int, sc *CompressedOpScratch) ([]byte, error) {
	if v == nil || resIdx < 0 || resIdx >= v.ResidualRows {
		return dst, ErrBoundsExceeded
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	sc.wideCol.Reset()
	sc.wideCol.Type = TypeBytes
	if err := sc.wideBatch.decodeColumnRow(&sc.wideCol, v.raw.resEnc, colFlagAllValid, v.ResidualRows, resIdx, v.raw.resData); err != nil {
		return dst, err
	}
	return appendTemplateBytes(dst, sc.wideCol.Bytes(0))
}

// OpenTemplateView parses an already-verified EncTemplate column into dst
// without decoding slot payloads or rebuilding row strings. Reusing dst achieves
// 0 allocs/op warm. Returns (false, nil) when colIdx is not TypeBytes EncTemplate.
// Fails closed with ErrColUnverified / ErrBoundsExceeded / ErrInvalidBatch if
// colIdx is not CRC-verified on vs, or ErrCorruptStream on malformed metadata.
func (vs *VerifiedStripe) OpenTemplateView(colIdx int, dst *TemplateView, sc *CompressedOpScratch) (bool, error) {
	if dst == nil {
		return false, ErrInvalidBatch
	}
	dst.resetReuse()
	if err := vs.checkColVerified(colIdx); err != nil {
		dst.Clear()
		return false, err
	}
	_ = sc
	ci := vs.column(colIdx)
	if ci.colType != TypeBytes || ci.enc != EncTemplate {
		return false, nil
	}
	if ci.rows == 0 || ci.allNull {
		dst.Rows = ci.rows
		dst.HasNulls = ci.hasNulls
		dst.AllNull = ci.allNull
		dst.NullData = ci.nullData
		return true, nil
	}
	nonNull := ci.nonNullInRange(0, ci.rows)
	if nonNull == 0 {
		dst.Clear()
		return false, ErrCorruptStream
	}
	pv, err := parseTemplateMeta(ci.data, ci.rows, nonNull)
	if err != nil {
		dst.Clear()
		return false, err
	}
	ids := growScratch(dst.idsBuf, ci.rows)
	unpackUint32(ids, pv.idsPacked, pv.idBW)
	var counts [tplMaxTemplates + 1]int
	for r := 0; r < ci.rows; r++ {
		if ci.isNull(r) {
			ids[r] = 0
			continue
		}
		id := ids[r]
		if id > uint32(pv.numTemplates) || (id == uint32(pv.numTemplates) && pv.residualRows == 0) {
			dst.Clear()
			return false, ErrCorruptStream
		}
		counts[id]++
	}
	for t := 0; t < pv.numTemplates; t++ {
		if counts[t] != pv.tpls[t].rows {
			dst.Clear()
			return false, ErrCorruptStream
		}
	}
	if counts[pv.numTemplates] != pv.residualRows {
		dst.Clear()
		return false, ErrCorruptStream
	}

	allSingle := pv.numTemplates > 0
	for t := 0; t < pv.numTemplates; t++ {
		td := &pv.tpls[t]
		for p := 0; p <= td.numSlots; p++ {
			b := td.parts[p]
			dst.partsBuf[t][p] = b[:len(b):len(b)]
		}
		for s := 0; s < td.numSlots; s++ {
			dst.slotsBuf[t][s] = TemplateSlotDesc{
				Type: td.slots[s].colType,
				Enc:  td.slots[s].enc,
			}
		}
		dst.defsBuf[t] = TemplateDefView{
			Rows:     td.rows,
			NumSlots: td.numSlots,
			Parts:    dst.partsBuf[t][: td.numSlots+1 : td.numSlots+1],
			Slots:    dst.slotsBuf[t][:td.numSlots:td.numSlots],
		}
		if td.numSlots != 1 || td.slots[0].colType != TypeInt64 {
			allSingle = false
		}
	}

	dst.Rows = ci.rows
	dst.NonNull = int(nonNull)
	dst.NumTemplates = pv.numTemplates
	dst.ResidualRows = pv.residualRows
	dst.HasNulls = ci.hasNulls
	dst.AllNull = false
	dst.NullData = ci.nullData
	dst.IsSingleInt64 = allSingle
	dst.idsBuf = ids
	dst.IDs = ids[:ci.rows:ci.rows]
	dst.Defs = dst.defsBuf[:pv.numTemplates:pv.numTemplates]
	dst.raw = pv
	return true, nil
}

// OpenTemplateInt64View opens an already-verified EncTemplate column whose
// templates all have exactly one TypeInt64 slot and decodes every template's
// slot 0 int64 array into dst.Slot0I64[t] (backed by dst's reusable buffer for
// 0 allocs/op warm). Residual rows, if any, remain accessible via
// DecodeResidualInto / DecodeResidualRowInto.
// Returns (false, nil) if colIdx is not EncTemplate or any template is not a
// single-int64-slot template. Respects VerifiedStripe checkColVerified guard.
func (vs *VerifiedStripe) OpenTemplateInt64View(colIdx int, dst *TemplateView, sc *CompressedOpScratch) (bool, error) {
	ok, err := vs.OpenTemplateView(colIdx, dst, sc)
	if err != nil || !ok {
		return ok, err
	}
	if dst.NumTemplates == 0 {
		return true, nil
	}
	if !dst.IsSingleInt64 {
		dst.resetReuse()
		return false, nil
	}
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	total := 0
	for t := 0; t < dst.NumTemplates; t++ {
		total += dst.Defs[t].Rows
	}
	buf := growScratch(dst.i64Buf, total)
	off := 0
	for t := 0; t < dst.NumTemplates; t++ {
		tRows := dst.Defs[t].Rows
		vals, err := sc.decodeTplInt64Slot(dst.raw.tpls[t].slots[0], tRows)
		if err != nil {
			dst.Clear()
			return false, err
		}
		for _, x := range vals {
			if x < 0 {
				dst.Clear()
				return false, ErrCorruptStream
			}
		}
		slotSlice := buf[off : off+tRows : off+tRows]
		copy(slotSlice, vals)
		dst.Slot0I64[t] = slotSlice
		off += tRows
	}
	dst.i64Buf = buf
	return true, nil
}
