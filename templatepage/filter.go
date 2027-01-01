package templatepage

import (
	"bytes"
	"encoding/binary"
	"math"
	"math/bits"
	"sort"

	"github.com/thesyncim/vibecodec/bp128"
)

// PredOp identifies a part-level predicate operator.
type PredOp uint8

const (
	// PredEq matches rows equal to Value.
	PredEq PredOp = iota + 1
	// PredIn matches rows equal to any element in Values.
	PredIn
	// PredLike matches rows matching SQL LIKE Pattern ('%', '_', and '\' escapes; case-sensitive).
	PredLike
	// PredLT matches rows lexicographically less than Value.
	PredLT
	// PredLE matches rows lexicographically less than or equal to Value.
	PredLE
	// PredGT matches rows lexicographically greater than Value.
	PredGT
	// PredGE matches rows lexicographically greater than or equal to Value.
	PredGE
	// PredAnd matches rows matching all Children.
	PredAnd
	// PredOr matches rows matching any child in Children.
	PredOr
)

// Predicate describes a composable predicate evaluated directly over encoded
// VTP1 template parts without reconstructing full row strings.
type Predicate struct {
	Op       PredOp
	Value    []byte
	Values   [][]byte
	Pattern  string
	Children []Predicate
}

// Eq returns an equality predicate for v.
func Eq(v []byte) Predicate { return Predicate{Op: PredEq, Value: v} }

// EqString returns an equality predicate for string v.
func EqString(v string) Predicate { return Predicate{Op: PredEq, Value: []byte(v)} }

// In returns a set-membership predicate for vals.
func In(vals ...[]byte) Predicate { return Predicate{Op: PredIn, Values: vals} }

// Like returns a case-sensitive SQL LIKE predicate ('%', '_', '\' escapes).
func Like(pattern string) Predicate { return Predicate{Op: PredLike, Pattern: pattern} }

// LT returns a lexicographical less-than predicate for v.
func LT(v []byte) Predicate { return Predicate{Op: PredLT, Value: v} }

// LE returns a lexicographical less-than-or-equal predicate for v.
func LE(v []byte) Predicate { return Predicate{Op: PredLE, Value: v} }

// GT returns a lexicographical greater-than predicate for v.
func GT(v []byte) Predicate { return Predicate{Op: PredGT, Value: v} }

// GE returns a lexicographical greater-than-or-equal predicate for v.
func GE(v []byte) Predicate { return Predicate{Op: PredGE, Value: v} }

// And returns the logical conjunction of preds.
func And(preds ...Predicate) Predicate { return Predicate{Op: PredAnd, Children: preds} }

// Or returns the logical disjunction of preds.
func Or(preds ...Predicate) Predicate { return Predicate{Op: PredOr, Children: preds} }

// FilterScratch holds reusable buffers for zero-allocation warm filter evaluation.
type FilterScratch struct {
	// Per-template match bitsets stored flat (tplOff[t]..tplOff[t]+words).
	tplBits   []uint64
	tmpBits   []uint64
	childBits [][]uint64
	dictOffs  []uint32
	codes     []uint32
	splitBuf  [MaxParts][]byte
	hexBuf    []byte
}

func (sc *FilterScratch) ensureBits(buf []uint64, words int) []uint64 {
	if cap(buf) < words {
		return make([]uint64, words)
	}
	return buf[:words]
}

func (sc *FilterScratch) ensureCodes(n int) []uint32 {
	if cap(sc.codes) < n {
		sc.codes = make([]uint32, n)
	}
	return sc.codes[:n]
}

func (sc *FilterScratch) ensureChildBits(depth, words int) []uint64 {
	for len(sc.childBits) <= depth {
		sc.childBits = append(sc.childBits, nil)
	}
	if cap(sc.childBits[depth]) < words {
		sc.childBits[depth] = make([]uint64, words)
	} else {
		sc.childBits[depth] = sc.childBits[depth][:words]
	}
	return sc.childBits[depth]
}

// EvalPredicate evaluates pred directly over encoded template literals and part
// streams without reconstructing full strings, writing matching row bits into
// dst[:BitsetWords(p.RowCount())]. NULL rows are never matched (bit = 0).
//
// Soundness contract:
//   - When exact == true, dst matches ground-truth string evaluation bit-for-bit.
//   - When exact == false, dst is a conservative superset (0 false negatives).
func (p *Page) EvalPredicate(pred Predicate, dst []uint64, sc *FilterScratch) (exact bool, err error) {
	words := BitsetWords(p.rowCount)
	if len(dst) < words {
		return false, ErrBounds
	}
	if sc == nil {
		sc = &FilterScratch{}
	}
	dst = dst[:words]
	clear(dst)
	if p.rowCount == 0 || p.nonNullCount == 0 {
		return true, nil
	}
	return p.evalPred(pred, dst, sc, 0)
}

// EvalPredicateRows evaluates pred and appends matching row indices to dst[:0].
func (p *Page) EvalPredicateRows(pred Predicate, dst []uint32, sc *FilterScratch) ([]uint32, bool, error) {
	dst = dst[:0]
	if p.rowCount == 0 || p.nonNullCount == 0 {
		return dst, true, nil
	}
	if sc == nil {
		sc = &FilterScratch{}
	}
	words := BitsetWords(p.rowCount)
	var stackBits [64]uint64
	var bitsBuf []uint64
	if words <= len(stackBits) {
		bitsBuf = stackBits[:words]
	} else {
		bitsBuf = make([]uint64, words)
	}
	exact, err := p.EvalPredicate(pred, bitsBuf, sc)
	if err != nil {
		return dst, false, err
	}
	for wi, w := range bitsBuf {
		base := wi << 6
		for w != 0 {
			tz := bits.TrailingZeros64(w)
			dst = append(dst, uint32(base+tz))
			w &= w - 1
		}
	}
	return dst, exact, nil
}

func (p *Page) fillAllNonNull(dst []uint64) {
	words := len(dst)
	if words == 0 {
		return
	}
	for i := range words {
		dst[i] = math.MaxUint64
	}
	rem := p.rowCount & 63
	if rem != 0 {
		dst[words-1] = (uint64(1) << uint(rem)) - 1
	}
	if len(p.nullBitmap) > 0 {
		for r := range p.rowCount {
			if p.IsNull(r) {
				dst[r>>6] &^= uint64(1) << (uint(r) & 63)
			}
		}
	}
}

func (p *Page) evalPred(pred Predicate, dst []uint64, sc *FilterScratch, depth int) (bool, error) {
	switch pred.Op {
	case PredEq:
		return p.evalEq(pred.Value, dst, sc), nil

	case PredIn:
		if len(pred.Values) == 0 {
			clear(dst)
			return true, nil
		}
		if len(pred.Values) == 1 {
			return p.evalEq(pred.Values[0], dst, sc), nil
		}
		return p.evalIn(pred.Values, dst, sc), nil

	case PredLike:
		return p.evalLike(pred.Pattern, dst, sc), nil

	case PredLT, PredLE, PredGT, PredGE:
		return p.evalCmp(pred.Op, pred.Value, dst, sc), nil

	case PredAnd:
		if len(pred.Children) == 0 {
			p.fillAllNonNull(dst)
			return true, nil
		}
		allExact := true
		ex, err := p.evalPred(pred.Children[0], dst, sc, depth+1)
		if err != nil {
			return false, err
		}
		allExact = allExact && ex
		tmp := sc.ensureChildBits(depth, len(dst))
		for _, ch := range pred.Children[1:] {
			clear(tmp)
			ex, err := p.evalPred(ch, tmp, sc, depth+1)
			if err != nil {
				return false, err
			}
			allExact = allExact && ex
			for i := range dst {
				dst[i] &= tmp[i]
			}
		}
		return allExact, nil

	case PredOr:
		if len(pred.Children) == 0 {
			clear(dst)
			return true, nil
		}
		allExact := true
		ex, err := p.evalPred(pred.Children[0], dst, sc, depth+1)
		if err != nil {
			return false, err
		}
		allExact = allExact && ex
		tmp := sc.ensureChildBits(depth, len(dst))
		for _, ch := range pred.Children[1:] {
			clear(tmp)
			ex, err := p.evalPred(ch, tmp, sc, depth+1)
			if err != nil {
				return false, err
			}
			allExact = allExact && ex
			for i := range dst {
				dst[i] |= tmp[i]
			}
		}
		return allExact, nil

	default:
		return false, ErrInvalidPredicate
	}
}

// scatterTemplateResults maps per-template match bitsets (indexed by template
// sub-row index 0..tpl.RowCount-1) back to page row bits in dst.
func (p *Page) scatterTemplateResults(
	tplAll [MaxTemplates]bool,
	tplNone [MaxTemplates]bool,
	tplOffsets [MaxTemplates]int,
	tplBits []uint64,
	dst []uint64,
) {
	// Fast path: 1 template.
	if p.numTemplates == 1 {
		if tplNone[0] {
			clear(dst)
			return
		}
		if tplAll[0] {
			p.fillAllNonNull(dst)
			return
		}
		if len(p.nullBitmap) == 0 {
			copy(dst, tplBits[:len(dst)])
			return
		}
		subIdx := 0
		for r := range p.rowCount {
			if p.IsNull(r) {
				continue
			}
			if (tplBits[subIdx>>6]>>(uint(subIdx)&63))&1 != 0 {
				dst[r>>6] |= uint64(1) << (uint(r) & 63)
			}
			subIdx++
		}
		return
	}

	// Check global all-none / all-true fast paths.
	allNone, allTrue := true, true
	for t := range int(p.numTemplates) {
		if !tplNone[t] {
			allNone = false
		}
		if !tplAll[t] {
			allTrue = false
		}
	}
	if allNone {
		clear(dst)
		return
	}
	if allTrue {
		p.fillAllNonNull(dst)
		return
	}

	var tplCursor [MaxTemplates]int
	var chunk [128]uint32
	chunkOff, chunkLen, chunkPos := 0, 0, 0
	for r := range p.rowCount {
		if p.IsNull(r) {
			continue
		}
		if chunkPos >= chunkLen {
			chunkLen = min(len(chunk), p.nonNullCount-chunkOff)
			bp128.UnpackSlice(p.idStream, chunk[:chunkLen], chunkOff, chunkLen, p.idBitWidth)
			chunkOff += chunkLen
			chunkPos = 0
		}
		tid := int(chunk[chunkPos])
		chunkPos++
		sub := tplCursor[tid]
		tplCursor[tid]++
		if tplNone[tid] {
			continue
		}
		if tplAll[tid] {
			dst[r>>6] |= uint64(1) << (uint(r) & 63)
			continue
		}
		bi := tplOffsets[tid] + (sub >> 6)
		if (tplBits[bi]>>(uint(sub)&63))&1 != 0 {
			dst[r>>6] |= uint64(1) << (uint(r) & 63)
		}
	}
}

// allocTplBits reserves contiguous per-template bitsets inside sc.tplBits.
func (p *Page) allocTplBits(sc *FilterScratch, need [MaxTemplates]bool) (offsets [MaxTemplates]int, buf []uint64) {
	total := 0
	for t := range int(p.numTemplates) {
		if need[t] {
			offsets[t] = total
			total += BitsetWords(int(p.tplMeta[t].rowCount))
		}
	}
	sc.tplBits = sc.ensureBits(sc.tplBits, total)
	return offsets, sc.tplBits
}

func fillAllBits(dst []uint64, n int) {
	words := BitsetWords(n)
	for i := range words {
		dst[i] = math.MaxUint64
	}
	rem := n & 63
	if rem != 0 && words > 0 {
		dst[words-1] = (uint64(1) << uint(rem)) - 1
	}
}

func anyBitSet(bits []uint64) bool {
	for _, w := range bits {
		if w != 0 {
			return true
		}
	}
	return false
}

// evalEq is always 100% exact and evaluates directly on encoded part streams.
func (p *Page) evalEq(target []byte, dst []uint64, sc *FilterScratch) bool {
	var tplAll, tplNone, needBits [MaxTemplates]bool
	var splitVals [MaxTemplates][MaxParts][]byte

	var litBuf [MaxParts + 1][]byte
	var partBuf [MaxParts]PartDesc
	for t := range int(p.numTemplates) {
		tpl := p.readTemplate(t, &litBuf, &partBuf)
		if !tpl.Split(target, splitVals[t][:tpl.NumParts]) {
			tplNone[t] = true
			continue
		}
		if tpl.NumParts == 0 {
			tplAll[t] = true
			continue
		}
		needBits[t] = true
	}

	offsets, buf := p.allocTplBits(sc, needBits)
	for t := range int(p.numTemplates) {
		if !needBits[t] {
			continue
		}
		tpl := p.readTemplate(t, &litBuf, &partBuf)
		w := BitsetWords(tpl.RowCount)
		tBits := buf[offsets[t] : offsets[t]+w]
		fillAllBits(tBits, tpl.RowCount)
		for i := range tpl.NumParts {
			p.intersectPartEq(&tpl.Parts[i], tpl.RowCount, splitVals[t][i], tBits, sc)
			if !anyBitSet(tBits) {
				tplNone[t] = true
				break
			}
		}
	}
	p.scatterTemplateResults(tplAll, tplNone, offsets, buf, dst)
	return true
}

func (p *Page) evalIn(vals [][]byte, dst []uint64, sc *FilterScratch) bool {
	var tplAll, tplNone, needBits [MaxTemplates]bool
	var litBuf [MaxParts + 1][]byte
	var partBuf [MaxParts]PartDesc
	for t := range int(p.numTemplates) {
		tpl := p.readTemplate(t, &litBuf, &partBuf)
		matchedAny := false
		for _, v := range vals {
			if tpl.Split(v, sc.splitBuf[:tpl.NumParts]) {
				matchedAny = true
				if tpl.NumParts == 0 {
					tplAll[t] = true
				}
				break
			}
		}
		if !matchedAny {
			tplNone[t] = true
		} else if !tplAll[t] {
			needBits[t] = true
		}
	}

	offsets, buf := p.allocTplBits(sc, needBits)
	for t := range int(p.numTemplates) {
		if !needBits[t] {
			continue
		}
		tpl := p.readTemplate(t, &litBuf, &partBuf)
		w := BitsetWords(tpl.RowCount)
		tBits := buf[offsets[t] : offsets[t]+w]
		clear(tBits)
		sc.tmpBits = sc.ensureBits(sc.tmpBits, w)
		oneBits := sc.tmpBits

		for _, v := range vals {
			if !tpl.Split(v, sc.splitBuf[:tpl.NumParts]) {
				continue
			}
			fillAllBits(oneBits, tpl.RowCount)
			for i := range tpl.NumParts {
				p.intersectPartEq(&tpl.Parts[i], tpl.RowCount, sc.splitBuf[i], oneBits, sc)
				if !anyBitSet(oneBits) {
					break
				}
			}
			for j := range w {
				tBits[j] |= oneBits[j]
			}
		}
		if !anyBitSet(tBits) {
			tplNone[t] = true
		}
	}
	p.scatterTemplateResults(tplAll, tplNone, offsets, buf, dst)
	return true
}

// intersectPartEq clears bits in matches where part row != want.
func (p *Page) intersectPartEq(pd *PartDesc, rows int, want []byte, matches []uint64, sc *FilterScratch) {
	stream := p.raw[pd.StreamOff : pd.StreamOff+pd.StreamLen]
	switch pd.Kind {
	case PartUint:
		var wantU uint64
		var ok bool
		if pd.Param > 0 {
			wantU, ok = parseUintFixed(want, int(pd.Param))
		} else {
			wantU, ok = parseUintCanonical(want)
		}
		if !ok || wantU < pd.base {
			clear(matches)
			return
		}
		wantDelta := wantU - pd.base
		if pd.BitWidth == 0 {
			if wantDelta != 0 {
				clear(matches)
			}
			return
		}
		if pd.BitWidth < 64 && wantDelta >= (uint64(1)<<uint(pd.BitWidth)) {
			clear(matches)
			return
		}
		packed := stream[8:]
		for r := range rows {
			wi := r >> 6
			bit := uint64(1) << (uint(r) & 63)
			if matches[wi]&bit == 0 {
				continue
			}
			if unpackUint64At(packed, r, pd.BitWidth) != wantDelta {
				matches[wi] &^= bit
			}
		}

	case PartInt:
		wantI, ok := parseIntCanonical(want)
		if !ok {
			clear(matches)
			return
		}
		wantDelta := uint64(wantI) - pd.base
		if pd.BitWidth == 0 {
			if wantDelta != 0 {
				clear(matches)
			}
			return
		}
		if pd.BitWidth < 64 && wantDelta >= (uint64(1)<<uint(pd.BitWidth)) {
			clear(matches)
			return
		}
		packed := stream[8:]
		for r := range rows {
			wi := r >> 6
			bit := uint64(1) << (uint(r) & 63)
			if matches[wi]&bit == 0 {
				continue
			}
			if unpackUint64At(packed, r, pd.BitWidth) != wantDelta {
				matches[wi] &^= bit
			}
		}

	case PartDict:
		sc.dictOffs = p.fillDictOffsets(pd, sc.dictOffs)
		dc := int(pd.dictCount)
		idx := sort.Search(dc, func(i int) bool {
			return bytes.Compare(p.dictEntryFromOffs(pd, sc.dictOffs, i), want) >= 0
		})
		if idx >= dc || !bytes.Equal(p.dictEntryFromOffs(pd, sc.dictOffs, idx), want) {
			clear(matches)
			return
		}
		target := uint32(idx)
		if pd.BitWidth == 0 {
			// Single entry dictionary already matched.
			return
		}
		codes := sc.ensureCodes(rows)
		bp128.UnpackSlice(stream[pd.dictCodeOff:], codes, 0, rows, pd.BitWidth)
		for r := range rows {
			wi := r >> 6
			bit := uint64(1) << (uint(r) & 63)
			if matches[wi]&bit == 0 {
				continue
			}
			if codes[r] != target {
				matches[wi] &^= bit
			}
		}

	case PartHex:
		w := int(pd.Param)
		if len(want) != w {
			clear(matches)
			return
		}
		upper := pd.UpperHex()
		if cap(sc.hexBuf) < w {
			sc.hexBuf = make([]byte, w)
		} else {
			sc.hexBuf = sc.hexBuf[:w]
		}
		for i, c := range want {
			nib, ok := hexNibble(c, upper)
			if !ok {
				clear(matches)
				return
			}
			sc.hexBuf[i] = nib
		}
		for r := range rows {
			wi := r >> 6
			bit := uint64(1) << (uint(r) & 63)
			if matches[wi]&bit == 0 {
				continue
			}
			nibOff := uint64(r) * uint64(w)
			eq := true
			for i := range w {
				byteIdx := nibOff >> 1
				var nib byte
				if nibOff&1 == 0 {
					nib = stream[byteIdx] >> 4
				} else {
					nib = stream[byteIdx] & 0x0F
				}
				if nib != sc.hexBuf[i] {
					eq = false
					break
				}
				nibOff++
			}
			if !eq {
				matches[wi] &^= bit
			}
		}

	case PartRaw:
		if pd.Param > 0 {
			w := int(pd.Param)
			if len(want) != w {
				clear(matches)
				return
			}
			for r := range rows {
				wi := r >> 6
				bit := uint64(1) << (uint(r) & 63)
				if matches[wi]&bit == 0 {
					continue
				}
				off := r * w
				if !bytes.Equal(stream[off:off+w], want) {
					matches[wi] &^= bit
				}
			}
			return
		}
		dataBase := int(pd.rawDataOff)
		for r := range rows {
			wi := r >> 6
			bit := uint64(1) << (uint(r) & 63)
			if matches[wi]&bit == 0 {
				continue
			}
			a := binary.LittleEndian.Uint32(stream[r*4 : r*4+4])
			b := binary.LittleEndian.Uint32(stream[(r+1)*4 : (r+1)*4+4])
			if !bytes.Equal(stream[dataBase+int(a):dataBase+int(b)], want) {
				matches[wi] &^= bit
			}
		}
	}
}

// cmpSatisfies reports whether ordering relation cmp (-1, 0, +1) satisfies op.
func cmpSatisfies(cmp int, op PredOp) bool {
	switch op {
	case PredLT:
		return cmp < 0
	case PredLE:
		return cmp <= 0
	case PredGT:
		return cmp > 0
	case PredGE:
		return cmp >= 0
	default:
		return false
	}
}

// evalCmp evaluates <, <=, >, >= directly on template literals and part streams.
func (p *Page) evalCmp(op PredOp, target []byte, dst []uint64, sc *FilterScratch) bool {
	var tplAll, tplNone, needBits [MaxTemplates]bool
	var tplRem [MaxTemplates][]byte
	exact := true

	var litBuf [MaxParts + 1][]byte
	var partBuf [MaxParts]PartDesc
	for t := range int(p.numTemplates) {
		tpl := p.readTemplate(t, &litBuf, &partBuf)
		l0 := tpl.Literals[0]
		minL := min(len(l0), len(target))
		if c := bytes.Compare(l0[:minL], target[:minL]); c != 0 {
			if cmpSatisfies(c, op) {
				tplAll[t] = true
			} else {
				tplNone[t] = true
			}
			continue
		}
		if len(target) < len(l0) {
			// Every row in t starts with l0, which is strictly > target.
			if cmpSatisfies(1, op) {
				tplAll[t] = true
			} else {
				tplNone[t] = true
			}
			continue
		}
		rem := target[len(l0):]
		if tpl.NumParts == 0 {
			c := 0
			if len(rem) > 0 {
				c = -1
			}
			if cmpSatisfies(c, op) {
				tplAll[t] = true
			} else {
				tplNone[t] = true
			}
			continue
		}
		tplRem[t] = rem
		needBits[t] = true
	}

	offsets, buf := p.allocTplBits(sc, needBits)
	for t := range int(p.numTemplates) {
		if !needBits[t] {
			continue
		}
		tpl := p.readTemplate(t, &litBuf, &partBuf)
		w := BitsetWords(tpl.RowCount)
		tBits := buf[offsets[t] : offsets[t]+w]
		clear(tBits)
		ex := p.evalCmpPart0(&tpl, op, tplRem[t], tBits, sc)
		exact = exact && ex
		if !anyBitSet(tBits) {
			tplNone[t] = true
		}
	}
	p.scatterTemplateResults(tplAll, tplNone, offsets, buf, dst)
	return exact
}

// evalCmpPart0 compares template rows against rem starting at Part 0.
// Returns true if exact, false if conservative superset.
func (p *Page) evalCmpPart0(tpl *Template, op PredOp, rem []byte, dst []uint64, sc *FilterScratch) bool {
	pd := &tpl.Parts[0]
	stream := p.raw[pd.StreamOff : pd.StreamOff+pd.StreamLen]
	rows := tpl.RowCount

	switch pd.Kind {
	case PartUint:
		if pd.Param > 0 {
			return p.evalCmpFixedUint(tpl, pd, stream, rows, op, rem, dst, sc)
		}
		return p.evalCmpVarUint(tpl, pd, stream, rows, op, rem, dst)

	case PartInt:
		// Check empty rem first: any canonical int has >= 1 byte so > "".
		if len(rem) == 0 {
			if cmpSatisfies(1, op) {
				fillAllBits(dst, rows)
			}
			return true
		}
		// Conservative superset for signed int lexicographical comparison.
		fillAllBits(dst, rows)
		return false

	case PartDict:
		sc.dictOffs = p.fillDictOffsets(pd, sc.dictOffs)
		dc := int(pd.dictCount)
		exact := true
		const (
			stNo  uint8 = 0
			stYes uint8 = 1
			stEq  uint8 = 2
		)
		var stateStack [256]uint8
		var states []uint8
		if dc <= len(stateStack) {
			states = stateStack[:dc]
		} else {
			states = make([]uint8, dc)
		}
		tail := tpl.Literals[1]
		hasTailParts := tpl.NumParts > 1
		anyYes, anyEq, anyNo := false, false, false
		for d := range dc {
			e := p.dictEntryFromOffs(pd, sc.dictOffs, d)
			ml := min(len(e), len(rem))
			if c := bytes.Compare(e[:ml], rem[:ml]); c != 0 {
				if cmpSatisfies(c, op) {
					states[d] = stYes
					anyYes = true
				} else {
					states[d] = stNo
					anyNo = true
				}
				continue
			}
			if len(rem) < len(e) {
				if cmpSatisfies(1, op) {
					states[d] = stYes
					anyYes = true
				} else {
					states[d] = stNo
					anyNo = true
				}
				continue
			}
			after := rem[len(e):]
			// Check literal L_1 immediately.
			ml2 := min(len(tail), len(after))
			if c := bytes.Compare(tail[:ml2], after[:ml2]); c != 0 {
				if cmpSatisfies(c, op) {
					states[d] = stYes
					anyYes = true
				} else {
					states[d] = stNo
					anyNo = true
				}
				continue
			}
			if len(after) < len(tail) {
				if cmpSatisfies(1, op) {
					states[d] = stYes
					anyYes = true
				} else {
					states[d] = stNo
					anyNo = true
				}
				continue
			}
			if !hasTailParts {
				c := 0
				if len(after) > len(tail) {
					c = -1
				}
				if cmpSatisfies(c, op) {
					states[d] = stYes
					anyYes = true
				} else {
					states[d] = stNo
					anyNo = true
				}
				continue
			}
			// Reached part 1: conservatively mark as possible match.
			states[d] = stEq
			anyEq = true
			exact = false
		}
		if !anyYes && !anyEq {
			return true
		}
		if !anyNo && !anyEq {
			fillAllBits(dst, rows)
			return true
		}
		if pd.BitWidth == 0 {
			if states[0] != stNo {
				fillAllBits(dst, rows)
			}
			return exact
		}
		codes := sc.ensureCodes(rows)
		bp128.UnpackSlice(stream[pd.dictCodeOff:], codes, 0, rows, pd.BitWidth)
		for r := range rows {
			if states[codes[r]] != stNo {
				dst[r>>6] |= uint64(1) << (uint(r) & 63)
			}
		}
		return exact

	case PartHex:
		return p.evalCmpHex(tpl, pd, stream, rows, op, rem, dst, sc)

	case PartRaw:
		return p.evalCmpRaw(tpl, pd, stream, rows, op, rem, dst)
	}
	fillAllBits(dst, rows)
	return false
}

func (p *Page) evalCmpFixedUint(
	tpl *Template, pd *PartDesc, stream []byte, rows int,
	op PredOp, rem []byte, dst []uint64, _ *FilterScratch,
) bool {
	w := int(pd.Param)
	// Compare rem digit-by-digit against fixed width w.
	// Build [lo, hi] numeric bounds where a w-digit zero-padded number equals rem's prefix.
	prefixLen := min(len(rem), w)
	var lo, hi uint64
	for i := range prefixLen {
		c := rem[i]
		if c < '0' {
			// Rows with prefix < lo are < rem; rows with prefix >= lo have digit >= '0' > c so > rem.
			if i == 0 {
				if cmpSatisfies(1, op) {
					fillAllBits(dst, rows)
				}
				return true
			}
			if w-i >= len(pow10) {
				fillAllBits(dst, rows)
				return false
			}
			thresh := lo * pow10[w-i]
			wantLT, wantGT := cmpSatisfies(-1, op), cmpSatisfies(1, op)
			packed := stream[8:]
			for r := range rows {
				if pd.base+unpackUint64At(packed, r, pd.BitWidth) < thresh {
					if wantLT {
						dst[r>>6] |= uint64(1) << (uint(r) & 63)
					}
				} else if wantGT {
					dst[r>>6] |= uint64(1) << (uint(r) & 63)
				}
			}
			return true
		}
		if c > '9' {
			// Rows with prefix <= lo have digit <= '9' < c so < rem; rows with prefix > lo are > rem.
			if i == 0 {
				if cmpSatisfies(-1, op) {
					fillAllBits(dst, rows)
				}
				return true
			}
			if w-i >= len(pow10) {
				fillAllBits(dst, rows)
				return false
			}
			thresh := (lo + 1) * pow10[w-i]
			wantLT, wantGT := cmpSatisfies(-1, op), cmpSatisfies(1, op)
			packed := stream[8:]
			for r := range rows {
				if pd.base+unpackUint64At(packed, r, pd.BitWidth) < thresh {
					if wantLT {
						dst[r>>6] |= uint64(1) << (uint(r) & 63)
					}
				} else if wantGT {
					dst[r>>6] |= uint64(1) << (uint(r) & 63)
				}
			}
			return true
		}
		lo = lo*10 + uint64(c-'0')
	}
	if prefixLen < w {
		// rem is shorter than w digits. Compare each row against the exact
		// scaled threshold pfxVal * 10^(w - prefixLen):
		//   - val <  lo  => prefix is strictly < rem  => row < target
		//   - val >= lo  => prefix is >= rem and len(w) > len(rem) => row > target
		if w-prefixLen >= len(pow10) {
			fillAllBits(dst, rows)
			return false
		}
		lo := lo * pow10[w-prefixLen]
		wantLT := cmpSatisfies(-1, op)
		wantGT := cmpSatisfies(1, op)
		packed := stream[8:]
		for r := range rows {
			val := pd.base + unpackUint64At(packed, r, pd.BitWidth)
			var hit bool
			if val < lo {
				hit = wantLT
			} else {
				hit = wantGT
			}
			if hit {
				dst[r>>6] |= uint64(1) << (uint(r) & 63)
			}
		}
		return true
	}
	hi = lo
	_ = hi
	// All w digits matched target number `lo`. Compare remaining tail after w digits!
	tail := tpl.Literals[1]
	after := rem[w:]
	ml := min(len(tail), len(after))
	eqMatches := false
	exact := true
	if c := bytes.Compare(tail[:ml], after[:ml]); c != 0 {
		eqMatches = cmpSatisfies(c, op)
	} else if len(after) < len(tail) {
		eqMatches = cmpSatisfies(1, op)
	} else if tpl.NumParts == 1 {
		c := 0
		if len(after) > len(tail) {
			c = -1
		}
		eqMatches = cmpSatisfies(c, op)
	} else {
		// Exact tie on part 0 and literal 1; mark tied rows conservatively.
		eqMatches = true
		exact = false
	}

	// Evaluate per-row in uint64 space!
	// Wait: if lo is outside the page's [base, base+maxDelta], ALL rows resolve in O(1)!
	packed := stream[8:]
	var maxVal uint64
	if pd.BitWidth == 0 {
		maxVal = pd.base
	} else if pd.BitWidth < 64 {
		maxVal = pd.base + ((uint64(1) << uint(pd.BitWidth)) - 1)
	} else {
		maxVal = math.MaxUint64
	}
	if lo < pd.base {
		if cmpSatisfies(1, op) {
			fillAllBits(dst, rows)
		}
		return true
	}
	if lo > maxVal {
		if cmpSatisfies(-1, op) {
			fillAllBits(dst, rows)
		}
		return true
	}
	wantLT := cmpSatisfies(-1, op)
	wantGT := cmpSatisfies(1, op)
	// Fast check: if no row actually equals `lo` we don't even lose exactness on tie!
	sawEq := false
	for r := range rows {
		val := pd.base + unpackUint64At(packed, r, pd.BitWidth)
		var hit bool
		if val < lo {
			hit = wantLT
		} else if val > lo {
			hit = wantGT
		} else {
			sawEq = true
			hit = eqMatches
		}
		if hit {
			dst[r>>6] |= uint64(1) << (uint(r) & 63)
		}
	}
	if !sawEq {
		exact = true
	}
	return exact
}

func (p *Page) evalCmpVarUint(
	tpl *Template, pd *PartDesc, stream []byte, rows int,
	op PredOp, rem []byte, dst []uint64,
) bool {
	if len(rem) == 0 {
		if cmpSatisfies(1, op) {
			fillAllBits(dst, rows)
		}
		return true
	}
	// If rem[0] < '0', every row starts with a digit > rem[0].
	if rem[0] < '0' {
		if cmpSatisfies(1, op) {
			fillAllBits(dst, rows)
		}
		return true
	}
	if rem[0] > '9' {
		if cmpSatisfies(-1, op) {
			fillAllBits(dst, rows)
		}
		return true
	}
	// If all values in this slot share the exact same decimal width,
	// lexicographical order == numeric order (100% exact in uint64 space!).
	var maxVal uint64
	if pd.BitWidth == 0 {
		maxVal = pd.base
	} else if pd.BitWidth < 64 {
		sum := pd.base + ((uint64(1) << uint(pd.BitWidth)) - 1)
		if sum >= pd.base {
			maxVal = sum
		} else {
			maxVal = math.MaxUint64
		}
	} else {
		maxVal = math.MaxUint64
	}
	minLen := uintDecimalLen(pd.base)
	maxLen := uintDecimalLen(maxVal)
	if minLen == maxLen {
		// Delegate using exact fixed-width semantics on minLen!
		fake := *pd
		fake.Param = uint16(minLen)
		return p.evalCmpFixedUint(tpl, &fake, stream, rows, op, rem, dst, nil)
	}
	// Multi-width canonical decimal: conservative superset (0 false negatives, zero string rebuild).
	fillAllBits(dst, rows)
	return false
}

func (p *Page) evalCmpHex(
	tpl *Template, pd *PartDesc, stream []byte, rows int,
	op PredOp, rem []byte, dst []uint64, sc *FilterScratch,
) bool {
	w := int(pd.Param)
	upper := pd.UpperHex()
	digits := hexDigitsLower
	if upper {
		digits = hexDigitsUpper
	}
	cmpLen := min(len(rem), w)
	if cap(sc.hexBuf) < cmpLen {
		sc.hexBuf = make([]byte, cmpLen)
	} else {
		sc.hexBuf = sc.hexBuf[:cmpLen]
	}
	targetIsExactHex := true
	for i := range cmpLen {
		nib, ok := hexNibble(rem[i], upper)
		if !ok {
			targetIsExactHex = false
			break
		}
		sc.hexBuf[i] = nib
	}

	tail := tpl.Literals[1]
	exact := true
	for r := range rows {
		nibOff := uint64(r) * uint64(w)
		decided := false
		hit := false
		if targetIsExactHex {
			for i := range cmpLen {
				var nib byte
				if nibOff&1 == 0 {
					nib = stream[nibOff>>1] >> 4
				} else {
					nib = stream[nibOff>>1] & 0x0F
				}
				if nib != sc.hexBuf[i] {
					if nib < sc.hexBuf[i] {
						hit = cmpSatisfies(-1, op)
					} else {
						hit = cmpSatisfies(1, op)
					}
					decided = true
					break
				}
				nibOff++
			}
		} else {
			// Compare decoded hex ASCII byte directly against rem[i].
			for i := range cmpLen {
				var nib byte
				if nibOff&1 == 0 {
					nib = stream[nibOff>>1] >> 4
				} else {
					nib = stream[nibOff>>1] & 0x0F
				}
				b := digits[nib]
				if b != rem[i] {
					if b < rem[i] {
						hit = cmpSatisfies(-1, op)
					} else {
						hit = cmpSatisfies(1, op)
					}
					decided = true
					break
				}
				nibOff++
			}
		}
		if !decided {
			if len(rem) < w {
				hit = cmpSatisfies(1, op)
			} else {
				after := rem[w:]
				ml := min(len(tail), len(after))
				if c := bytes.Compare(tail[:ml], after[:ml]); c != 0 {
					hit = cmpSatisfies(c, op)
				} else if len(after) < len(tail) {
					hit = cmpSatisfies(1, op)
				} else if tpl.NumParts == 1 {
					c := 0
					if len(after) > len(tail) {
						c = -1
					}
					hit = cmpSatisfies(c, op)
				} else {
					hit = true
					exact = false
				}
			}
		}
		if hit {
			dst[r>>6] |= uint64(1) << (uint(r) & 63)
		}
	}
	return exact
}

func (p *Page) evalCmpRaw(
	tpl *Template, pd *PartDesc, stream []byte, rows int,
	op PredOp, rem []byte, dst []uint64,
) bool {
	tail := tpl.Literals[1]
	dataBase := int(pd.rawDataOff)
	exact := true
	for r := range rows {
		var val []byte
		if pd.Param > 0 {
			w := int(pd.Param)
			val = stream[r*w : r*w+w]
		} else {
			a := binary.LittleEndian.Uint32(stream[r*4 : r*4+4])
			b := binary.LittleEndian.Uint32(stream[(r+1)*4 : (r+1)*4+4])
			val = stream[dataBase+int(a) : dataBase+int(b)]
		}
		ml := min(len(val), len(rem))
		var hit bool
		if c := bytes.Compare(val[:ml], rem[:ml]); c != 0 {
			hit = cmpSatisfies(c, op)
		} else if len(rem) < len(val) {
			hit = cmpSatisfies(1, op)
		} else {
			after := rem[len(val):]
			ml2 := min(len(tail), len(after))
			if c := bytes.Compare(tail[:ml2], after[:ml2]); c != 0 {
				hit = cmpSatisfies(c, op)
			} else if len(after) < len(tail) {
				hit = cmpSatisfies(1, op)
			} else if tpl.NumParts == 1 {
				c := 0
				if len(after) > len(tail) {
					c = -1
				}
				hit = cmpSatisfies(c, op)
			} else {
				hit = true
				exact = false
			}
		}
		if hit {
			dst[r>>6] |= uint64(1) << (uint(r) & 63)
		}
	}
	return exact
}

// --- LIKE pattern helpers ---

func parseUnescapedExact(pat string) ([]byte, bool) {
	if len(pat) == 0 {
		return nil, true
	}
	hasEscape := false
	for i := 0; i < len(pat); i++ {
		c := pat[i]
		if c == '%' || c == '_' {
			return nil, false
		}
		if c == '\\' {
			hasEscape = true
			if i+1 < len(pat) {
				i++
			}
		}
	}
	if !hasEscape {
		return []byte(pat), true
	}
	out := make([]byte, 0, len(pat))
	for i := 0; i < len(pat); i++ {
		if pat[i] == '\\' && i+1 < len(pat) {
			i++
		}
		out = append(out, pat[i])
	}
	return out, true
}

func asPurePrefixSuffix(pat string) (pfx, sfx string, hasPfx, hasSfx, pure bool) {
	// Detect patterns of shape `pfx%`, `%sfx`, `%sub%`, or `pfx%sfx` with no `_` and no `\`.
	// For patterns containing `\`, fall back to general necessary-condition pruning.
	pctIdx := -1
	pctCount := 0
	for i := 0; i < len(pat); i++ {
		c := pat[i]
		if c == '_' || c == '\\' {
			return "", "", false, false, false
		}
		if c == '%' {
			if pctIdx < 0 {
				pctIdx = i
			}
			pctCount++
		}
	}
	if pctCount == 1 {
		pfx = pat[:pctIdx]
		sfx = pat[pctIdx+1:]
		return pfx, sfx, len(pfx) > 0, len(sfx) > 0, true
	}
	return "", "", false, false, false
}

func asPureContains(pat string) (string, bool) {
	if len(pat) < 2 || pat[0] != '%' || pat[len(pat)-1] != '%' {
		return "", false
	}
	for i := 1; i < len(pat)-1; i++ {
		c := pat[i]
		if c == '%' || c == '_' || c == '\\' {
			return "", false
		}
	}
	return pat[1 : len(pat)-1], true
}

func anchoredPrefixSuffix(pat string) (pfx, sfx []byte) {
	// Extract literal bytes before the first unescaped '%' or '_'.
	for i := 0; i < len(pat); i++ {
		c := pat[i]
		if c == '%' || c == '_' {
			break
		}
		if c == '\\' && i+1 < len(pat) {
			i++
			c = pat[i]
		}
		pfx = append(pfx, c)
	}
	// Extract literal bytes after the last unescaped '%' or '_'.
	lastWild := -1
	for i := 0; i < len(pat); i++ {
		c := pat[i]
		if c == '%' || c == '_' {
			lastWild = i
		} else if c == '\\' && i+1 < len(pat) {
			i++
		}
	}
	for i := lastWild + 1; i < len(pat); i++ {
		c := pat[i]
		if c == '\\' && i+1 < len(pat) {
			i++
			c = pat[i]
		}
		sfx = append(sfx, c)
	}
	return pfx, sfx
}

func longestLitRun(pat string) []byte {
	bestA, bestB := 0, 0
	curA := 0
	hasEsc := false
	for i := 0; i < len(pat); i++ {
		c := pat[i]
		if c == '%' || c == '_' {
			if i-curA > bestB-bestA {
				bestA, bestB = curA, i
			}
			curA = i + 1
		} else if c == '\\' && i+1 < len(pat) {
			hasEsc = true
			i++
		}
	}
	if len(pat)-curA > bestB-bestA {
		bestA, bestB = curA, len(pat)
	}
	if bestB == bestA {
		return nil
	}
	if !hasEsc {
		return []byte(pat[bestA:bestB])
	}
	out := make([]byte, 0, bestB-bestA)
	for i := bestA; i < bestB; i++ {
		if pat[i] == '\\' && i+1 < bestB {
			i++
		}
		out = append(out, pat[i])
	}
	return out
}

func litContainedInSinglePart(tpl *Template, lit []byte) bool {
	if len(lit) == 0 {
		return false
	}
	for _, part := range tpl.Literals {
		if len(part) == 0 {
			continue
		}
		if bytes.Contains(lit, part) {
			return false
		}
	}
	for i, part := range tpl.Literals {
		if len(part) == 0 {
			continue
		}
		maxOvl := min(len(part), len(lit)-1)
		if i < tpl.NumParts {
			for k := 1; k <= maxOvl; k++ {
				if bytes.HasPrefix(lit, part[len(part)-k:]) {
					return false
				}
			}
		}
		if i > 0 {
			for k := 1; k <= maxOvl; k++ {
				if bytes.HasPrefix(lit[len(lit)-k:], part[:k]) {
					return false
				}
			}
		}
	}
	return true
}

func isAllDigits(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	for _, c := range b {
		if !isASCIIDigit(c) {
			return false
		}
	}
	return true
}

func (p *Page) evalLike(pat string, dst []uint64, sc *FilterScratch) bool {
	// 1. Exact literal (no wildcards).
	if exactLit, ok := parseUnescapedExact(pat); ok {
		return p.evalEq(exactLit, dst, sc)
	}
	// 2. Pure contains (%sub%).
	if sub, ok := asPureContains(pat); ok {
		if len(sub) == 0 {
			p.fillAllNonNull(dst)
			return true
		}
		return p.evalLikeContains([]byte(sub), dst, sc)
	}
	// 3. Pure prefix%, %suffix, or prefix%suffix (no _ or \).
	if pfx, sfx, hasPfx, hasSfx, pure := asPurePrefixSuffix(pat); pure {
		return p.evalLikePrefixSuffix([]byte(pfx), []byte(sfx), hasPfx, hasSfx, dst, sc)
	}
	// 4. General LIKE with '_' or multiple '%' or '\' escapes:
	//    apply anchored prefix + anchored suffix + longest literal necessary conditions.
	pfx, sfx := anchoredPrefixSuffix(pat)
	lit := longestLitRun(pat)
	var tplAll, tplNone, needBits [MaxTemplates]bool
	_ = tplAll
	exact := true
	var litBuf [MaxParts + 1][]byte
	var partBuf [MaxParts]PartDesc
	for t := range int(p.numTemplates) {
		tpl := p.readTemplate(t, &litBuf, &partBuf)
		// Necessary condition 1: prefix vs L_0.
		if len(pfx) > 0 {
			l0 := tpl.Literals[0]
			ml := min(len(l0), len(pfx))
			if !bytes.Equal(l0[:ml], pfx[:ml]) {
				tplNone[t] = true
				continue
			}
		}
		// Necessary condition 2: suffix vs L_k.
		if len(sfx) > 0 {
			lk := tpl.Literals[tpl.NumParts]
			ml := min(len(lk), len(sfx))
			if !bytes.Equal(lk[len(lk)-ml:], sfx[len(sfx)-ml:]) {
				tplNone[t] = true
				continue
			}
		}
		// Necessary condition 3: longest literal must appear in some static literal or part.
		if len(lit) > 0 && !p.templateCanContain(&tpl, lit, sc) {
			tplNone[t] = true
			continue
		}
		// Could still filter by part-level prefix/suffix, or conservatively keep template.
		tplAll[t] = true
		exact = false
	}
	offsets, buf := p.allocTplBits(sc, needBits)
	p.scatterTemplateResults(tplAll, tplNone, offsets, buf, dst)
	return exact
}

func (p *Page) templateCanContain(tpl *Template, lit []byte, sc *FilterScratch) bool {
	for _, l := range tpl.Literals {
		if bytes.Contains(l, lit) {
			return true
		}
	}
	if !litContainedInSinglePart(tpl, lit) {
		return true
	}
	for i := range tpl.NumParts {
		if p.partCanContain(&tpl.Parts[i], tpl.RowCount, lit, sc) {
			return true
		}
	}
	return false
}

func (p *Page) partCanContain(pd *PartDesc, rows int, lit []byte, sc *FilterScratch) bool {
	stream := p.raw[pd.StreamOff : pd.StreamOff+pd.StreamLen]
	switch pd.Kind {
	case PartUint:
		return isAllDigits(lit)
	case PartInt:
		if len(lit) == 0 {
			return true
		}
		if lit[0] == '-' {
			return len(lit) == 1 || isAllDigits(lit[1:])
		}
		return isAllDigits(lit)
	case PartHex:
		upper := pd.UpperHex()
		for _, c := range lit {
			if _, ok := hexNibble(c, upper); !ok {
				return false
			}
		}
		return true
	case PartDict:
		sc.dictOffs = p.fillDictOffsets(pd, sc.dictOffs)
		for d := range int(pd.dictCount) {
			if bytes.Contains(p.dictEntryFromOffs(pd, sc.dictOffs, d), lit) {
				return true
			}
		}
		return false
	case PartRaw:
		if pd.Param > 0 {
			w := int(pd.Param)
			for r := range rows {
				if bytes.Contains(stream[r*w:r*w+w], lit) {
					return true
				}
			}
			return false
		}
		dataBase := int(pd.rawDataOff)
		for r := range rows {
			a := binary.LittleEndian.Uint32(stream[r*4 : r*4+4])
			b := binary.LittleEndian.Uint32(stream[(r+1)*4 : (r+1)*4+4])
			if bytes.Contains(stream[dataBase+int(a):dataBase+int(b)], lit) {
				return true
			}
		}
		return false
	}
	return true
}

func (p *Page) evalLikeContains(sub []byte, dst []uint64, sc *FilterScratch) bool {
	var tplAll, tplNone, needBits [MaxTemplates]bool
	var singlePart [MaxTemplates]int
	exact := true

	var litBuf [MaxParts + 1][]byte
	var partBuf [MaxParts]PartDesc
	for t := range int(p.numTemplates) {
		tpl := p.readTemplate(t, &litBuf, &partBuf)
		// Static literal hit -> ALL rows match (exact)!
		hitStatic := false
		for _, l := range tpl.Literals {
			if bytes.Contains(l, sub) {
				hitStatic = true
				break
			}
		}
		if hitStatic {
			tplAll[t] = true
			continue
		}
		if !litContainedInSinglePart(&tpl, sub) {
			// Could cross a literal boundary: conservative superset.
			tplAll[t] = true
			exact = false
			continue
		}
		// Check which parts can possibly contain sub.
		singlePart[t] = -1
		matchParts := 0
		for i := range tpl.NumParts {
			pd := &tpl.Parts[i]
			if !p.partCanContain(pd, tpl.RowCount, sub, sc) {
				continue
			}
			matchParts++
			singlePart[t] = i
		}
		if matchParts == 0 {
			tplNone[t] = true
			continue
		}
		// Can evaluate Dict and Raw parts exactly!
		canExact := true
		for i := range tpl.NumParts {
			pd := &tpl.Parts[i]
			if !p.partCanContain(pd, tpl.RowCount, sub, sc) {
				continue
			}
			if pd.Kind != PartDict && pd.Kind != PartRaw {
				canExact = false
				break
			}
		}
		if !canExact {
			tplAll[t] = true
			exact = false
			continue
		}
		needBits[t] = true
	}

	offsets, buf := p.allocTplBits(sc, needBits)
	for t := range int(p.numTemplates) {
		if !needBits[t] {
			continue
		}
		tpl := p.readTemplate(t, &litBuf, &partBuf)
		w := BitsetWords(tpl.RowCount)
		tBits := buf[offsets[t] : offsets[t]+w]
		clear(tBits)
		for i := range tpl.NumParts {
			pd := &tpl.Parts[i]
			if pd.Kind != PartDict && pd.Kind != PartRaw {
				continue
			}
			p.orPartContains(pd, tpl.RowCount, sub, tBits, sc)
		}
		if !anyBitSet(tBits) {
			tplNone[t] = true
		}
	}
	p.scatterTemplateResults(tplAll, tplNone, offsets, buf, dst)
	return exact
}

func (p *Page) orPartContains(pd *PartDesc, rows int, sub []byte, dst []uint64, sc *FilterScratch) {
	stream := p.raw[pd.StreamOff : pd.StreamOff+pd.StreamLen]
	switch pd.Kind {
	case PartDict:
		sc.dictOffs = p.fillDictOffsets(pd, sc.dictOffs)
		dc := int(pd.dictCount)
		var hitStack [256]bool
		var hits []bool
		if dc <= len(hitStack) {
			hits = hitStack[:dc]
		} else {
			hits = make([]bool, dc)
		}
		anyHit := false
		for d := range dc {
			if bytes.Contains(p.dictEntryFromOffs(pd, sc.dictOffs, d), sub) {
				hits[d] = true
				anyHit = true
			}
		}
		if !anyHit {
			return
		}
		if pd.BitWidth == 0 {
			fillAllBits(dst, rows)
			return
		}
		codes := sc.ensureCodes(rows)
		bp128.UnpackSlice(stream[pd.dictCodeOff:], codes, 0, rows, pd.BitWidth)
		for r := range rows {
			if hits[codes[r]] {
				dst[r>>6] |= uint64(1) << (uint(r) & 63)
			}
		}
	case PartRaw:
		if pd.Param > 0 {
			w := int(pd.Param)
			for r := range rows {
				if bytes.Contains(stream[r*w:r*w+w], sub) {
					dst[r>>6] |= uint64(1) << (uint(r) & 63)
				}
			}
			return
		}
		dataBase := int(pd.rawDataOff)
		for r := range rows {
			a := binary.LittleEndian.Uint32(stream[r*4 : r*4+4])
			b := binary.LittleEndian.Uint32(stream[(r+1)*4 : (r+1)*4+4])
			if bytes.Contains(stream[dataBase+int(a):dataBase+int(b)], sub) {
				dst[r>>6] |= uint64(1) << (uint(r) & 63)
			}
		}
	}
}

func (p *Page) evalLikePrefixSuffix(pfx, sfx []byte, hasPfx, hasSfx bool, dst []uint64, sc *FilterScratch) bool {
	var tplAll, tplNone, needBits [MaxTemplates]bool
	var pfxState, sfxState [MaxTemplates]uint8 // 0=skip, 1=hitAll, 2=check
	exact := true

	var litBuf [MaxParts + 1][]byte
	var partBuf [MaxParts]PartDesc
	for t := range int(p.numTemplates) {
		tpl := p.readTemplate(t, &litBuf, &partBuf)
		// Prefix check vs L_0.
		ps := uint8(1)
		if hasPfx {
			l0 := tpl.Literals[0]
			if len(pfx) <= len(l0) {
				if bytes.HasPrefix(l0, pfx) {
					ps = 1
				} else {
					ps = 0
				}
			} else if !bytes.HasPrefix(pfx, l0) {
				ps = 0
			} else if tpl.NumParts == 0 {
				ps = 0
			} else {
				ps = 2
			}
		}
		if ps == 0 {
			tplNone[t] = true
			continue
		}

		// Suffix check vs L_k.
		ss := uint8(1)
		if hasSfx {
			lk := tpl.Literals[tpl.NumParts]
			if len(sfx) <= len(lk) {
				if bytes.HasSuffix(lk, sfx) {
					ss = 1
				} else {
					ss = 0
				}
			} else if !bytes.HasSuffix(sfx, lk) {
				ss = 0
			} else if tpl.NumParts == 0 {
				ss = 0
			} else {
				ss = 2
			}
		}
		if ss == 0 {
			tplNone[t] = true
			continue
		}
		pfxState[t] = ps
		sfxState[t] = ss
		if ps == 1 && ss == 1 {
			tplAll[t] = true
		} else {
			needBits[t] = true
		}
	}

	offsets, buf := p.allocTplBits(sc, needBits)
	for t := range int(p.numTemplates) {
		if !needBits[t] {
			continue
		}
		tpl := p.readTemplate(t, &litBuf, &partBuf)
		w := BitsetWords(tpl.RowCount)
		tBits := buf[offsets[t] : offsets[t]+w]
		fillAllBits(tBits, tpl.RowCount)
		if pfxState[t] == 2 {
			rem := pfx[len(tpl.Literals[0]):]
			ex := p.intersectPartPrefix(&tpl, rem, tBits, sc)
			exact = exact && ex
		}
		if sfxState[t] == 2 && anyBitSet(tBits) {
			rem := sfx[:len(sfx)-len(tpl.Literals[tpl.NumParts])]
			ex := p.intersectPartSuffix(&tpl, rem, tBits, sc)
			exact = exact && ex
		}
		if !anyBitSet(tBits) {
			tplNone[t] = true
		}
	}
	p.scatterTemplateResults(tplAll, tplNone, offsets, buf, dst)
	return exact
}

func (p *Page) intersectPartPrefix(tpl *Template, rem []byte, matches []uint64, sc *FilterScratch) bool {
	pd := &tpl.Parts[0]
	stream := p.raw[pd.StreamOff : pd.StreamOff+pd.StreamLen]
	rows := tpl.RowCount

	switch pd.Kind {
	case PartUint:
		if pd.Param == 0 {
			// Var-width uint: rule out immediately if rem[0] is non-digit and differs from L_1[0].
			if len(rem) > 0 && !isASCIIDigit(rem[0]) {
				clear(matches)
				return true
			}
			return false
		}
		w := int(pd.Param)
		m := min(len(rem), w)
		var pfxVal uint64
		for i := range m {
			if !isASCIIDigit(rem[i]) {
				clear(matches)
				return true
			}
			pfxVal = pfxVal*10 + uint64(rem[i]-'0')
		}
		if m < w {
			// Exact integer range [pfxVal*10^(w-m), (pfxVal+1)*10^(w-m)-1]!
			if w-m >= len(pow10) {
				return false
			}
			scale := pow10[w-m]
			lo := pfxVal * scale
			hi := lo + scale - 1
			packed := stream[8:]
			for r := range rows {
				wi := r >> 6
				bit := uint64(1) << (uint(r) & 63)
				if matches[wi]&bit == 0 {
					continue
				}
				val := pd.base + unpackUint64At(packed, r, pd.BitWidth)
				if val < lo || val > hi {
					matches[wi] &^= bit
				}
			}
			return true
		}
		// Full w digits matched: check remaining literal L_1.
		tail := tpl.Literals[1]
		after := rem[w:]
		exact := true
		if len(after) <= len(tail) {
			if !bytes.HasPrefix(tail, after) {
				clear(matches)
				return true
			}
		} else if !bytes.HasPrefix(after, tail) {
			clear(matches)
			return true
		} else if tpl.NumParts == 1 {
			clear(matches)
			return true
		} else {
			exact = false
		}
		// Filter to rows with val == pfxVal.
		if pfxVal < pd.base {
			clear(matches)
			return true
		}
		delta := pfxVal - pd.base
		packed := stream[8:]
		for r := range rows {
			wi := r >> 6
			bit := uint64(1) << (uint(r) & 63)
			if matches[wi]&bit == 0 {
				continue
			}
			if unpackUint64At(packed, r, pd.BitWidth) != delta {
				matches[wi] &^= bit
			}
		}
		return exact

	case PartDict:
		sc.dictOffs = p.fillDictOffsets(pd, sc.dictOffs)
		dc := int(pd.dictCount)
		var hitStack [256]bool
		var hits []bool
		if dc <= len(hitStack) {
			hits = hitStack[:dc]
		} else {
			hits = make([]bool, dc)
		}
		tail := tpl.Literals[1]
		exact := true
		for d := range dc {
			e := p.dictEntryFromOffs(pd, sc.dictOffs, d)
			if len(rem) <= len(e) {
				hits[d] = bytes.HasPrefix(e, rem)
				continue
			}
			if !bytes.HasPrefix(rem, e) {
				continue
			}
			after := rem[len(e):]
			if len(after) <= len(tail) {
				hits[d] = bytes.HasPrefix(tail, after)
			} else if bytes.HasPrefix(after, tail) && tpl.NumParts > 1 {
				hits[d] = true
				exact = false
			}
		}
		if pd.BitWidth == 0 {
			if !hits[0] {
				clear(matches)
			}
			return exact
		}
		codes := sc.ensureCodes(rows)
		bp128.UnpackSlice(stream[pd.dictCodeOff:], codes, 0, rows, pd.BitWidth)
		for r := range rows {
			wi := r >> 6
			bit := uint64(1) << (uint(r) & 63)
			if matches[wi]&bit == 0 {
				continue
			}
			if !hits[codes[r]] {
				matches[wi] &^= bit
			}
		}
		return exact

	case PartHex:
		w := int(pd.Param)
		m := min(len(rem), w)
		upper := pd.UpperHex()
		if cap(sc.hexBuf) < m {
			sc.hexBuf = make([]byte, m)
		} else {
			sc.hexBuf = sc.hexBuf[:m]
		}
		for i := range m {
			nib, ok := hexNibble(rem[i], upper)
			if !ok {
				clear(matches)
				return true
			}
			sc.hexBuf[i] = nib
		}
		exact := true
		if len(rem) > w {
			tail := tpl.Literals[1]
			after := rem[w:]
			if len(after) <= len(tail) {
				if !bytes.HasPrefix(tail, after) {
					clear(matches)
					return true
				}
			} else if !bytes.HasPrefix(after, tail) || tpl.NumParts == 1 {
				clear(matches)
				return true
			} else {
				exact = false
			}
		}
		for r := range rows {
			wi := r >> 6
			bit := uint64(1) << (uint(r) & 63)
			if matches[wi]&bit == 0 {
				continue
			}
			nibOff := uint64(r) * uint64(w)
			ok := true
			for i := range m {
				var nib byte
				if nibOff&1 == 0 {
					nib = stream[nibOff>>1] >> 4
				} else {
					nib = stream[nibOff>>1] & 0x0F
				}
				if nib != sc.hexBuf[i] {
					ok = false
					break
				}
				nibOff++
			}
			if !ok {
				matches[wi] &^= bit
			}
		}
		return exact

	case PartRaw:
		tail := tpl.Literals[1]
		dataBase := int(pd.rawDataOff)
		exact := true
		for r := range rows {
			wi := r >> 6
			bit := uint64(1) << (uint(r) & 63)
			if matches[wi]&bit == 0 {
				continue
			}
			var val []byte
			if pd.Param > 0 {
				w := int(pd.Param)
				val = stream[r*w : r*w+w]
			} else {
				a := binary.LittleEndian.Uint32(stream[r*4 : r*4+4])
				b := binary.LittleEndian.Uint32(stream[(r+1)*4 : (r+1)*4+4])
				val = stream[dataBase+int(a) : dataBase+int(b)]
			}
			hit := false
			if len(rem) <= len(val) {
				hit = bytes.HasPrefix(val, rem)
			} else if bytes.HasPrefix(rem, val) {
				after := rem[len(val):]
				if len(after) <= len(tail) {
					hit = bytes.HasPrefix(tail, after)
				} else if bytes.HasPrefix(after, tail) && tpl.NumParts > 1 {
					hit = true
					exact = false
				}
			}
			if !hit {
				matches[wi] &^= bit
			}
		}
		return exact
	}
	return false
}

func (p *Page) intersectPartSuffix(tpl *Template, rem []byte, matches []uint64, sc *FilterScratch) bool {
	last := tpl.NumParts - 1
	pd := &tpl.Parts[last]
	stream := p.raw[pd.StreamOff : pd.StreamOff+pd.StreamLen]
	rows := tpl.RowCount

	switch pd.Kind {
	case PartUint:
		if pd.Param == 0 {
			if len(rem) > 0 && !isASCIIDigit(rem[len(rem)-1]) {
				clear(matches)
				return true
			}
			return false
		}
		w := int(pd.Param)
		m := min(len(rem), w)
		sfxSlice := rem[len(rem)-m:]
		var sfxVal uint64
		for _, c := range sfxSlice {
			if !isASCIIDigit(c) {
				clear(matches)
				return true
			}
			sfxVal = sfxVal*10 + uint64(c-'0')
		}
		exact := true
		if len(rem) > w {
			prevLit := tpl.Literals[last]
			before := rem[:len(rem)-w]
			if len(before) <= len(prevLit) {
				if !bytes.HasSuffix(prevLit, before) {
					clear(matches)
					return true
				}
			} else if !bytes.HasSuffix(before, prevLit) || tpl.NumParts == 1 {
				clear(matches)
				return true
			} else {
				exact = false
			}
		}
		if m >= len(pow10) {
			return false
		}
		mod := pow10[m]
		packed := stream[8:]
		for r := range rows {
			wi := r >> 6
			bit := uint64(1) << (uint(r) & 63)
			if matches[wi]&bit == 0 {
				continue
			}
			val := pd.base + unpackUint64At(packed, r, pd.BitWidth)
			if m == w {
				if val != sfxVal {
					matches[wi] &^= bit
				}
			} else if val%mod != sfxVal {
				matches[wi] &^= bit
			}
		}
		return exact

	case PartDict:
		sc.dictOffs = p.fillDictOffsets(pd, sc.dictOffs)
		dc := int(pd.dictCount)
		var hitStack [256]bool
		var hits []bool
		if dc <= len(hitStack) {
			hits = hitStack[:dc]
		} else {
			hits = make([]bool, dc)
		}
		prevLit := tpl.Literals[last]
		exact := true
		for d := range dc {
			e := p.dictEntryFromOffs(pd, sc.dictOffs, d)
			if len(rem) <= len(e) {
				hits[d] = bytes.HasSuffix(e, rem)
				continue
			}
			if !bytes.HasSuffix(rem, e) {
				continue
			}
			before := rem[:len(rem)-len(e)]
			if len(before) <= len(prevLit) {
				hits[d] = bytes.HasSuffix(prevLit, before)
			} else if bytes.HasSuffix(before, prevLit) && tpl.NumParts > 1 {
				hits[d] = true
				exact = false
			}
		}
		if pd.BitWidth == 0 {
			if !hits[0] {
				clear(matches)
			}
			return exact
		}
		codes := sc.ensureCodes(rows)
		bp128.UnpackSlice(stream[pd.dictCodeOff:], codes, 0, rows, pd.BitWidth)
		for r := range rows {
			wi := r >> 6
			bit := uint64(1) << (uint(r) & 63)
			if matches[wi]&bit == 0 {
				continue
			}
			if !hits[codes[r]] {
				matches[wi] &^= bit
			}
		}
		return exact

	case PartHex:
		w := int(pd.Param)
		m := min(len(rem), w)
		sfxSlice := rem[len(rem)-m:]
		upper := pd.UpperHex()
		if cap(sc.hexBuf) < m {
			sc.hexBuf = make([]byte, m)
		} else {
			sc.hexBuf = sc.hexBuf[:m]
		}
		for i := range m {
			nib, ok := hexNibble(sfxSlice[i], upper)
			if !ok {
				clear(matches)
				return true
			}
			sc.hexBuf[i] = nib
		}
		exact := true
		if len(rem) > w {
			prevLit := tpl.Literals[last]
			before := rem[:len(rem)-w]
			if len(before) <= len(prevLit) {
				if !bytes.HasSuffix(prevLit, before) {
					clear(matches)
					return true
				}
			} else if !bytes.HasSuffix(before, prevLit) || tpl.NumParts == 1 {
				clear(matches)
				return true
			} else {
				exact = false
			}
		}
		for r := range rows {
			wi := r >> 6
			bit := uint64(1) << (uint(r) & 63)
			if matches[wi]&bit == 0 {
				continue
			}
			nibOff := uint64(r)*uint64(w) + uint64(w-m)
			ok := true
			for i := range m {
				var nib byte
				if nibOff&1 == 0 {
					nib = stream[nibOff>>1] >> 4
				} else {
					nib = stream[nibOff>>1] & 0x0F
				}
				if nib != sc.hexBuf[i] {
					ok = false
					break
				}
				nibOff++
			}
			if !ok {
				matches[wi] &^= bit
			}
		}
		return exact

	case PartRaw:
		prevLit := tpl.Literals[last]
		dataBase := int(pd.rawDataOff)
		exact := true
		for r := range rows {
			wi := r >> 6
			bit := uint64(1) << (uint(r) & 63)
			if matches[wi]&bit == 0 {
				continue
			}
			var val []byte
			if pd.Param > 0 {
				w := int(pd.Param)
				val = stream[r*w : r*w+w]
			} else {
				a := binary.LittleEndian.Uint32(stream[r*4 : r*4+4])
				b := binary.LittleEndian.Uint32(stream[(r+1)*4 : (r+1)*4+4])
				val = stream[dataBase+int(a) : dataBase+int(b)]
			}
			hit := false
			if len(rem) <= len(val) {
				hit = bytes.HasSuffix(val, rem)
			} else if bytes.HasSuffix(rem, val) {
				before := rem[:len(rem)-len(val)]
				if len(before) <= len(prevLit) {
					hit = bytes.HasSuffix(prevLit, before)
				} else if bytes.HasSuffix(before, prevLit) && tpl.NumParts > 1 {
					hit = true
					exact = false
				}
			}
			if !hit {
				matches[wi] &^= bit
			}
		}
		return exact
	}
	return false
}
