package compactleaf

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"github.com/thesyncim/vibecodec/alp"
	"github.com/thesyncim/vibecodec/compactstream"
	"github.com/thesyncim/vibecodec/structural"
	"math"
	"math/bits"
)

func (v *StripeView) evalStreamPredicateOnChunk(
	st *compactstream.View,
	p *LeafPredicate,
	base, chunkRows int,
	mask *leafSelMask,
	sc *LateMatScratch,
) {
	// Fast path for non-negated compressed-domain full-column filters when mask is dense.
	if !p.Negate && base == 0 && chunkRows == st.Count() && mask.count() > 16 {
		if v.tryCompressedFullColumn(st, p, chunkRows, mask, sc) {
			return
		}
	}

	// Sparse / masked path: ONLY evaluate rows whose bit is STILL 1 in mask!
	if st.Kind() == compactstream.KindCrossFD {
		evalCrossFDPredicateOnChunk(st, p, base, chunkRows, mask, sc)
		return
	}
	if st.Kind() == compactstream.KindCrossDelta {
		evalCrossDeltaPredicateOnChunk(st, p, base, chunkRows, mask, sc)
		return
	}
	aw := mask.activeWords()
	// Precompute dictionary ID bitmap once per chunk for dictionary streams.
	if st.Kind() == compactstream.KindDictionary && st.DictCount() <= 256 {
		switch p.Op {
		case LeafPredEqInt, LeafPredRangeInt, LeafPredEqString, LeafPredPrefixString, LeafPredInStrings,
			LeafPredEqDecimal, LeafPredRangeDecimal, LeafPredIsNull, LeafPredIsNotNull, LeafPredIsMissing:
			fillDictMatch(st, &sc.dictMatch, p)
			for wi := range aw {
				w := mask.words[wi]
				for w != 0 {
					bit := bits.TrailingZeros64(w)
					w &= w - 1
					local := wi*64 + bit
					id := int(compactstream.ReadBits(st.Data(), (base+local)*int(st.Width()), int(st.Width())))
					if sc.dictMatch[id>>6]&(uint64(1)<<uint(id&63)) == 0 {
						mask.clearBit(local)
					}
				}
			}
			return
		}
	}

	// Fast integer FOR masked scan without per-row framing overhead.
	if (p.Op == LeafPredEqInt || p.Op == LeafPredRangeInt) && st.Kind() == compactstream.KindFOR && len(st.Data()) >= 8 {
		fBase := int64(binary.LittleEndian.Uint64(st.Data()))
		width := int(st.Width())
		packed := st.Data()[8:]
		for wi := range aw {
			w := mask.words[wi]
			for w != 0 {
				bit := bits.TrailingZeros64(w)
				w &= w - 1
				local := wi*64 + bit
				var iv int64
				if width == 0 {
					iv = fBase
				} else {
					iv = int64(uint64(fBase) + compactstream.ReadBits(packed, (base+local)*width, width))
				}
				if !p.matchesInt64(iv) {
					mask.clearBit(local)
				}
			}
		}
		return
	}

	// Pre-open structural column once per chunk instead of per surviving row.
	if st.Kind() == compactstream.KindStructural && structural.DecodeStructuralColumnAdmittedInto(&sc.colCache, st.Data()) == nil {
		col := &sc.colCache
		switch col.Kind() {
		case structural.StructuralTimestamp:
			if p.Op == LeafPredEqTimestamp || p.Op == LeafPredRangeTimestamp {
				lo, hi, loIncl, hiIncl := p.TSLo, p.TSHi, p.LoIncl, p.HiIncl
				if p.Op == LeafPredEqTimestamp {
					hi, loIncl, hiIncl = lo, true, true
				}
				loUnit, hiUnit, ok := col.ClampTimestampUnitBounds(lo, hi, loIncl, hiIncl)
				for wi := range aw {
					w := mask.words[wi]
					for w != 0 {
						bit := bits.TrailingZeros64(w)
						w &= w - 1
						local := wi*64 + bit
						var hit bool
						if ok {
							delta := structural.UnpackBitsAt(col.TimestampData(), base+local, col.TimestampWidth())
							hit = delta >= loUnit && delta <= hiUnit
						}
						if p.Negate {
							hit = !hit
						}
						if !hit {
							mask.clearBit(local)
						}
					}
				}
				return
			}
		case structural.StructuralUUID:
			if p.Op == LeafPredEqUUID {
				for wi := range aw {
					w := mask.words[wi]
					for w != 0 {
						bit := bits.TrailingZeros64(w)
						w &= w - 1
						local := wi*64 + bit
						off := (base + local) * 16
						hit := bytes.Equal(col.UUIDData()[off:off+16], p.UUID[:])
						if p.Negate {
							hit = !hit
						}
						if !hit {
							mask.clearBit(local)
						}
					}
				}
				return
			}
		case structural.StructuralIP:
			if p.Op == LeafPredEqIPv4 && col.IPSize() == 4 {
				for wi := range aw {
					w := mask.words[wi]
					for w != 0 {
						bit := bits.TrailingZeros64(w)
						w &= w - 1
						local := wi*64 + bit
						off := (base + local) * 4
						hit := col.IPData()[off] == p.IPv4[0] &&
							col.IPData()[off+1] == p.IPv4[1] &&
							col.IPData()[off+2] == p.IPv4[2] &&
							col.IPData()[off+3] == p.IPv4[3]
						if p.Negate {
							hit = !hit
						}
						if !hit {
							mask.clearBit(local)
						}
					}
				}
				return
			}
		}
	}

	for wi := range aw {
		w := mask.words[wi]
		for w != 0 {
			bit := bits.TrailingZeros64(w)
			w &= w - 1
			local := wi*64 + bit
			row := base + local
			if !evalPredicateAt(st, p, row, sc) {
				mask.clearBit(local)
			}
		}
	}
}

func (v *StripeView) tryCompressedFullColumn(
	st *compactstream.View,
	p *LeafPredicate,
	chunkRows int,
	mask *leafSelMask,
	sc *LateMatScratch,
) bool {
	var pm leafSelMask
	pm.clear(chunkRows)

	switch st.Kind() {
	case compactstream.KindPrefixInt:
		if p.Op != LeafPredEqInt && p.Op != LeafPredRangeInt {
			return false
		}
		first, step, ok := st.BarePrefixIntegerArithmetic()
		if !ok || chunkRows <= 0 {
			return false
		}
		last := first + step*int64(chunkRows-1)
		mn, mx := first, last
		if step < 0 {
			mn, mx = last, first
		}
		if p.Op == LeafPredEqInt {
			target := p.IntLo
			if target < mn || target > mx {
				mask.clear(chunkRows)
				return true
			}
			if step == 0 {
				return true
			}
			diff := target - first
			if diff%step != 0 {
				mask.clear(chunkRows)
				return true
			}
			row := int(diff / step)
			if row >= 0 && row < chunkRows {
				pm.setBit(row)
			}
			mask.andWith(&pm)
			return true
		}
		lo, hi := p.IntLo, p.IntHi
		if !p.LoIncl {
			if lo == math.MaxInt64 {
				mask.clear(chunkRows)
				return true
			}
			lo++
		}
		if !p.HiIncl {
			if hi == math.MinInt64 {
				mask.clear(chunkRows)
				return true
			}
			hi--
		}
		if lo > hi || hi < mn || lo > mx {
			mask.clear(chunkRows)
			return true
		}
		if lo <= mn && hi >= mx {
			return true
		}
		if step == 0 {
			return true
		}
		var rLo, rHi int
		if step > 0 {
			if lo <= first {
				rLo = 0
			} else {
				uDiff := uint64(lo - first)
				uStep := uint64(step)
				rLo = int((uDiff + uStep - 1) / uStep)
			}
			if hi >= last {
				rHi = chunkRows - 1
			} else {
				rHi = int(uint64(hi-first) / uint64(step))
			}
		} else {
			absStep := uint64(-step)
			if hi >= first {
				rLo = 0
			} else {
				uDiff := uint64(first - hi)
				rLo = int((uDiff + absStep - 1) / absStep)
			}
			if lo <= last {
				rHi = chunkRows - 1
			} else {
				rHi = int(uint64(first-lo) / absStep)
			}
		}
		if rLo < 0 {
			rLo = 0
		}
		if rHi >= chunkRows {
			rHi = chunkRows - 1
		}
		if rLo > rHi {
			mask.clear(chunkRows)
			return true
		}
		for r := rLo; r <= rHi; r++ {
			pm.setBit(r)
		}
		mask.andWith(&pm)
		return true

	case compactstream.KindDictFSST:
		if st.Dict() == nil || st.Dict().OpenFSSTColumnAdmitted(st.Data(), &sc.dictCol) != nil {
			return false
		}
		var err error
		switch p.Op {
		case LeafPredEqString:
			sc.rowIdx, err = sc.dictCol.FilterEqualInto(sc.rowIdx[:0], p.Str, st.Dict(), &sc.fsst)
		case LeafPredPrefixString:
			sc.rowIdx, err = sc.dictCol.FilterPrefixInto(sc.rowIdx[:0], p.Str, &sc.fsst)
		case LeafPredInStrings:
			sc.rowIdx, err = sc.dictCol.FilterInInto(sc.rowIdx[:0], p.Strs, st.Dict(), &sc.fsst)
		default:
			return false
		}
		if err != nil {
			return false
		}
		for _, r := range sc.rowIdx {
			if int(r) < chunkRows {
				pm.setBit(int(r))
			}
		}
		mask.andWith(&pm)
		return true

	case compactstream.KindStructural:
		if err := structural.DecodeStructuralColumnAdmittedInto(&sc.colCache, st.Data()); err != nil {
			return false
		}
		switch sc.colCache.Kind() {
		case structural.StructuralALP:
			if p.Op == LeafPredEqDecimal || p.Op == LeafPredRangeDecimal {
				lo, hi, loIncl, hiIncl := p.DecLo, p.DecHi, p.LoIncl, p.HiIncl
				if p.Op == LeafPredEqDecimal {
					hi, loIncl, hiIncl = lo, true, true
				}
				var err error
				sc.rowIdx, err = sc.colCache.ALP().FilterALPDecimalRangeInto(sc.rowIdx[:0], lo, hi, loIncl, hiIncl)
				if err != nil {
					return false
				}
				for _, r := range sc.rowIdx {
					if int(r) < chunkRows {
						pm.setBit(int(r))
					}
				}
				mask.andWith(&pm)
				return true
			}
		case structural.StructuralIP:
			if p.Op == LeafPredEqIPv4 && sc.colCache.IPSize() == 4 {
				for r := range chunkRows {
					off := r * 4
					if sc.colCache.IPData()[off] == p.IPv4[0] &&
						sc.colCache.IPData()[off+1] == p.IPv4[1] &&
						sc.colCache.IPData()[off+2] == p.IPv4[2] &&
						sc.colCache.IPData()[off+3] == p.IPv4[3] {
						pm.setBit(r)
					}
				}
				mask.andWith(&pm)
				return true
			}
		case structural.StructuralUUID:
			if p.Op == LeafPredEqUUID {
				for r := range chunkRows {
					off := r * 16
					if bytes.Equal(sc.colCache.UUIDData()[off:off+16], p.UUID[:]) {
						pm.setBit(r)
					}
				}
				mask.andWith(&pm)
				return true
			}
		case structural.StructuralTimestamp:
			if p.Op == LeafPredEqTimestamp || p.Op == LeafPredRangeTimestamp {
				lo, hi, loIncl, hiIncl := p.TSLo, p.TSHi, p.LoIncl, p.HiIncl
				if p.Op == LeafPredEqTimestamp {
					hi, loIncl, hiIncl = lo, true, true
				}
				loUnit, hiUnit, ok := sc.colCache.ClampTimestampUnitBounds(lo, hi, loIncl, hiIncl)
				if ok {
					for r := range chunkRows {
						delta := structural.UnpackBitsAt(sc.colCache.TimestampData(), r, sc.colCache.TimestampWidth())
						if delta >= loUnit && delta <= hiUnit {
							pm.setBit(r)
						}
					}
				}
				mask.andWith(&pm)
				return true
			}
		}
	}
	return false
}

func (v *StripeView) evalUnionStreamPredicateOnChunk(
	u *UnionView,
	st *compactstream.View,
	always bool,
	varIdx int,
	p *LeafPredicate,
	base, chunkRows int,
	mask *leafSelMask,
	sc *LateMatScratch,
) {
	if always {
		// Always-present union columns are dense over [0..u.rows), so they reuse
		// every full-column compressed-domain fast path (VFC1/ALP1/Dict/IP/UUID/TS).
		v.evalStreamPredicateOnChunk(st, p, base, chunkRows, mask, sc)
		return
	}
	aw := mask.activeWords()
	for wi := range aw {
		w := mask.words[wi]
		for w != 0 {
			bit := bits.TrailingZeros64(w)
			w &= w - 1
			local := wi*64 + bit
			row := base + local
			rm := u.rowMask(row)
			if !u.bitAt(rm, varIdx) {
				if !p.matchesValue(nil, false) {
					mask.clearBit(local)
				}
				continue
			}
			ord := u.denseOrdinal(row, varIdx)
			if !evalPredicateAt(st, p, ord, sc) {
				mask.clearBit(local)
			}
		}
	}
}

func integerValue(st *compactstream.View, row int) (int64, bool) {
	if row < 0 || row >= st.Count() {
		return 0, false
	}
	switch st.Kind() {
	case compactstream.KindFOR:
		if len(st.Data()) < 8 {
			return 0, false
		}
		base := int64(binary.LittleEndian.Uint64(st.Data()))
		if st.Width() == 0 {
			return base, true
		}
		delta := compactstream.ReadBits(st.Data()[8:], row*int(st.Width()), int(st.Width()))
		return int64(uint64(base) + delta), true
	case compactstream.KindDelta:
		return st.RestartInteger(row, 0)
	case compactstream.KindDeltaPack:
		return st.PackedDeltaInteger(row)
	case compactstream.KindPrefixInt, compactstream.KindRankAffine:
		// Bare, unpadded nonnegative integer spelling only.
		if len(st.Data()) < 2 || st.Data()[0]&1 != 0 ||
			st.DictCount() != 2 || len(st.DictDir()) != 4 ||
			binary.LittleEndian.Uint32(st.DictDir()) != 0 ||
			len(st.DictData()) != 0 {
			return 0, false
		}
		return st.PrefixInteger(row)
	default:
		return 0, false
	}
}

func fillDictMatch(st *compactstream.View, dst *[4]uint64, p *LeafPredicate) {
	clear(dst[:])
	for id := range st.DictCount() {
		entry, ok := st.DictionaryEntry(id)
		if ok && p.matchesValue(entry, true) {
			dst[id>>6] |= uint64(1) << uint(id&63)
		}
	}
}

func (p *LeafPredicate) matchesInt64(iv int64) bool {
	var hit bool
	if p.Op == LeafPredEqInt {
		hit = iv == p.IntLo
	} else {
		hit = (iv > p.IntLo || (p.LoIncl && iv == p.IntLo)) &&
			(iv < p.IntHi || (p.HiIncl && iv == p.IntHi))
	}
	return hit != p.Negate
}

func evalPredicateAt(st *compactstream.View, p *LeafPredicate, row int, sc *LateMatScratch) bool {
	// Fast integer paths (zero ASCII formatting!).
	if p.Op == LeafPredEqInt || p.Op == LeafPredRangeInt {
		if iv, ok := integerValue(st, row); ok {
			return p.matchesInt64(iv)
		}
	}

	// Fast structural binary comparisons without string formatting!
	if st.Kind() == compactstream.KindStructural {
		if err := structural.DecodeStructuralColumnAdmittedInto(&sc.colCache, st.Data()); err == nil {
			switch sc.colCache.Kind() {
			case structural.StructuralTimestamp:
				if p.Op == LeafPredEqTimestamp || p.Op == LeafPredRangeTimestamp {
					delta := structural.UnpackBitsAt(sc.colCache.TimestampData(), row, sc.colCache.TimestampWidth())
					nanos := sc.colCache.TimestampBase() + int64(delta)*sc.colCache.TimestampScale()
					var hit bool
					if p.Op == LeafPredEqTimestamp {
						hit = nanos == p.TSLo
					} else {
						hit = (nanos > p.TSLo || (p.LoIncl && nanos == p.TSLo)) &&
							(nanos < p.TSHi || (p.HiIncl && nanos == p.TSHi))
					}
					if p.Negate {
						return !hit
					}
					return hit
				}
			case structural.StructuralUUID:
				if p.Op == LeafPredEqUUID {
					off := row * 16
					hit := bytes.Equal(sc.colCache.UUIDData()[off:off+16], p.UUID[:])
					if p.Negate {
						return !hit
					}
					return hit
				}
			case structural.StructuralIP:
				if p.Op == LeafPredEqIPv4 && sc.colCache.IPSize() == 4 {
					off := row * 4
					hit := sc.colCache.IPData()[off] == p.IPv4[0] &&
						sc.colCache.IPData()[off+1] == p.IPv4[1] &&
						sc.colCache.IPData()[off+2] == p.IPv4[2] &&
						sc.colCache.IPData()[off+3] == p.IPv4[3]
					if p.Negate {
						return !hit
					}
					return hit
				}
			}
		}
	}

	raw, ok := appendStreamValueVCC1(sc.rawBuf[:0], st, row, sc)
	if !ok {
		return false
	}
	sc.rawBuf = raw
	return p.matchesValue(raw, true)
}

func isNumberSpelling(raw []byte) bool {
	return len(raw) != 0 && (raw[0] == '-' || raw[0] >= '0' && raw[0] <= '9')
}

// numberInIntRange is LeafPredRangeInt for a number that is not spelled as an
// int64. The ends of the int64 range stand for no bound.
func (p *LeafPredicate) numberInIntRange(raw []byte) bool {
	if p.IntLo != math.MinInt64 || !p.LoIncl {
		if c := compareNumberToInt(raw, p.IntLo); c < 0 || c == 0 && !p.LoIncl {
			return false
		}
	}
	if p.IntHi != math.MaxInt64 || !p.HiIncl {
		if c := compareNumberToInt(raw, p.IntHi); c > 0 || c == 0 && !p.HiIncl {
			return false
		}
	}
	return true
}

// compareNumberToInt compares a JSON number with v exactly.
func compareNumberToInt(raw []byte, v int64) int {
	digits, negative := raw, raw[0] == '-'
	if negative {
		digits = raw[1:]
	}
	// The exponent moves the point. One past a million is beyond any int64
	// however far the digits themselves reach.
	point := 0
	if at := bytes.IndexAny(digits, "eE"); at >= 0 {
		exponent := digits[at+1:]
		digits = digits[:at]
		if len(exponent) == 0 {
			return -1
		}
		down := exponent[0] == '-'
		if down || exponent[0] == '+' {
			exponent = exponent[1:]
		}
		for _, c := range exponent {
			point = min(point*10+int(c-'0'), 1<<20)
		}
		if down {
			point = -point
		}
	}
	if at := bytes.IndexByte(digits, '.'); at >= 0 {
		point += at
	} else {
		point += len(digits)
	}
	// whole takes the digits before the point; rest is whether any other is
	// not zero.
	var whole uint64
	rest, huge, at := false, false, 0
	for _, c := range digits {
		if c == '.' {
			continue
		}
		if at >= point {
			rest = rest || c != '0'
		} else if huge = huge || whole >= 1e18; !huge {
			whole = whole*10 + uint64(c-'0')
		}
		at++
	}
	for ; at < point && whole != 0 && !huge; at++ {
		if huge = whole >= 1e18; !huge {
			whole *= 10
		}
	}
	// whole is now under 1e19, which is over any int64.
	order := 0
	switch magnitude := uint64(v); {
	case !huge && !rest && whole == 0:
		return cmp.Compare(0, v)
	case negative != (v < 0):
		order = 1 // a number that is not zero, against zero or the other sign
	case huge:
		order = 1
	default:
		if negative {
			magnitude = -magnitude
		}
		if order = cmp.Compare(whole, magnitude); order == 0 && rest {
			order = 1
		}
	}
	if negative {
		return -order
	}
	return order
}

func (p *LeafPredicate) matchesValue(raw []byte, present bool) bool {
	if !present {
		return p.matchesMissing()
	}
	isNull := bytes.Equal(raw, []byte("null"))
	var hit bool
	switch p.Op {
	case LeafPredIsMissing:
		hit = false
	case LeafPredIsNull:
		hit = isNull
	case LeafPredIsNotNull:
		hit = !isNull
	case LeafPredEqInt:
		if v, ok := compactstream.CanonicalIntValue(raw); ok {
			hit = v == p.IntLo
		} else if isNumberSpelling(raw) {
			hit = compareNumberToInt(raw, p.IntLo) == 0
		}
	case LeafPredRangeInt:
		if v, ok := compactstream.CanonicalIntValue(raw); ok {
			hit = (v > p.IntLo || (p.LoIncl && v == p.IntLo)) &&
				(v < p.IntHi || (p.HiIncl && v == p.IntHi))
		} else if isNumberSpelling(raw) {
			hit = p.numberInIntRange(raw)
		}
	case LeafPredEqDecimal:
		if !isNull && len(raw) > 0 && raw[0] != '"' {
			hit = alp.DecimalSpellingInRange(raw, p.DecLo, p.DecLo, true, true)
		}
	case LeafPredRangeDecimal:
		if !isNull && len(raw) > 0 && raw[0] != '"' {
			hit = alp.DecimalSpellingInRange(raw, p.DecLo, p.DecHi, p.LoIncl, p.HiIncl)
		}
	case LeafPredEqString:
		if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
			hit = bytes.Equal(raw[1:len(raw)-1], p.Str)
		}
	case LeafPredPrefixString:
		if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
			hit = bytes.HasPrefix(raw[1:len(raw)-1], p.Str)
		}
	case LeafPredInStrings:
		if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
			inner := raw[1 : len(raw)-1]
			for _, nd := range p.Strs {
				if bytes.Equal(inner, nd) {
					hit = true
					break
				}
			}
		}
	case LeafPredEqTimestamp:
		if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
			if nanos, _, _, _, ok := structural.ParseTimestampStrict(raw[1 : len(raw)-1]); ok {
				hit = nanos == p.TSLo
			}
		}
	case LeafPredRangeTimestamp:
		if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
			if nanos, _, _, _, ok := structural.ParseTimestampStrict(raw[1 : len(raw)-1]); ok {
				hit = (nanos > p.TSLo || (p.LoIncl && nanos == p.TSLo)) &&
					(nanos < p.TSHi || (p.HiIncl && nanos == p.TSHi))
			}
		}
	case LeafPredEqUUID:
		if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
			var b [16]byte
			if _, ok := structural.ParseUUIDStrict(b[:], raw[1:len(raw)-1]); ok {
				hit = b == p.UUID
			}
		}
	case LeafPredEqIPv4:
		if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
			if b, ok := structural.ParseIPv4Strict(raw[1 : len(raw)-1]); ok {
				hit = b == p.IPv4
			}
		}
	}
	if p.Negate {
		return !hit
	}
	return hit
}
