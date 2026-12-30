package primaryleaf

import (
	"encoding/binary"

	"github.com/thesyncim/vibecodec/compactprimary"
	"github.com/thesyncim/vibecodec/compactstream"
)

type scanSkeletonHole struct {
	off    uint16
	width  uint8
	kind   uint8
	dFirst uint16
	dCount uint16
	mask   uint64
	base   int64
	step   int64
	data   []byte
}

const (
	scanExtDictFrag uint8 = iota + 1
	scanExtRankAffine
	scanExtFOR
	scanExtDate
	scanExtDelta
	scanExtDeltaPack
	scanExtPrefixIntLinear
	scanExtPrefixIntPacked
	scanExtPrefixIntRestart
	scanExtAlphabet
	scanExtCrossDelta
	scanExtCrossFD
)

type scanExtHole struct {
	kind      uint8
	pad       uint8
	width     uint8
	dFirst    uint16
	dCount    uint16
	alphaBase uint16
	mask      uint64
	base      int64
	step      int64
	static    []byte
	data      []byte
	prefix    []byte
	suffix    []byte
	alpha     []byte
}

type scanExtStreamState struct {
	next      int
	cursor    int
	bit       int
	lengthBit int
	value     int64
	mask      uint64
	width     int
}

const (
	scanSkeletonBytes     = 32 << 10
	scanBitsBytes         = 32 << 10
	scanBitsMask          = scanBitsBytes - 1
	scanSkeletonMaxShapes = CompactPrimaryScanShapes
	scanSkeletonMaxHoles  = CompactPrimaryScanHoles
	scanCompiledMaxShapes = 16
)

const (
	cmpOpDict16Exact uint8 = iota + 1
	cmpOpDict32Exact
	cmpOpDict64Exact
	cmpOpDict128Exact
	cmpOpDict16
	cmpOpDict32
	cmpOpDict64
	cmpOpDict128
	cmpOpDictVar
	cmpOpDictRef
	cmpOpFusedDict16Exact
	cmpOpFusedDict32Exact
	cmpOpFusedDict64Exact
	cmpOpFusedDict128Exact
	cmpOpFusedDict16
	cmpOpFusedDict32
	cmpOpFusedDict64
	cmpOpFusedDict128
	cmpOpFOR
	cmpOpFOR1000
	cmpOpFORUint6
	cmpOpDate
	cmpOpDate1900
	cmpOpRankAffine
	cmpOpRankAffinePad8
	cmpOpPrefixIntLinear
	cmpOpPrefixIntLinearPad8
	cmpOpCrossFD16
	cmpOpCrossFD32
	cmpOpCrossFD64
)

type scanCompiledOp struct {
	kind      uint8
	width     uint8
	staticLen uint8
	staticOff uint16
	dFirst    uint16
	dCount    uint16
	extra     uint16
	extraOff  uint16
	mask      uint64
	base      int64
	step      int64
	data      []byte
	aux       []byte
}

type scanFast10 struct {
	w0, w1, w4, w5 uint8
	w6, w7, w8, w9 uint8
	l2, l3, l5, l8 uint8
	sfx3           byte
	flags          uint8
	dCount1        uint16
	dCount6        uint16
	tailOff        uint16
	b0, b1, b4, b5 uint16
	b6, b7, b8, b9 uint16
	s0, s1, s2, s3 uint16
	s4, s5, s6, s7 uint16
	s8, s9         uint16
	m0, m1, m4, m6 uint16
	m7, m9         uint16
	m5, m8         uint32
	base5, base8   int32
	base2, step2   int64
}

type scanCompiledPlan struct {
	safeOrd   int32
	shapeRows int32
	tailOff   uint16
	tailLen   uint16
	tailByte  byte
	fastID    uint8
	opCount   uint8
	f10       scanFast10
	ops       [scanSkeletonMaxHoles]scanCompiledOp
}

// CompactPrimaryScanFast holds pre-rendered fixed-offset template skeletons,
// packed dictionary offset+length tables, compiled shape emitters, and
// extended hole descriptors outside CompactPrimaryScanDecoder.
type CompactPrimaryScanFast struct {
	generation      uint64
	maxRowBytes     int
	fixedMask       uint64
	extMask         uint64
	extDynMask      uint64
	bucket          BucketID
	extCompiledMask uint16
	prepared        bool
	keyArith        bool
	shapesUsed      uint8
	compiledUsed    uint8
	opsUsed         uint8
	extOpsUsed      uint8
	extSeqUsed      uint8
	skelLen         [scanSkeletonMaxShapes]uint16
	skelOff         [scanSkeletonMaxShapes]uint16
	extRefNeed      [scanSkeletonMaxShapes]uint16
	fixedOps        [CompactPrimaryScanStreams]scanSkeletonHole
	extOps          [CompactPrimaryScanStreams]scanExtHole
	extCompiled     [scanCompiledMaxShapes]scanCompiledPlan
	extState        [CompactPrimaryScanStreams]scanExtStreamState
	dictOL          [CompactPrimaryScanDictionaryBounds]uint32
	refInt          [compactstream.VCCMaxRefHoles]int64
	refDict         [compactstream.VCCMaxRefHoles]uint32
	bitsUsed        int
	skelBuf         [scanSkeletonBytes + 128]byte
	bitsBuf         [scanBitsBytes + 8]byte
}

// ClearBorrowed drops all borrowed slice views into a leaf page lease and
// resets preparation state without zeroing fixed-size scratch arrays.
func (f *CompactPrimaryScanFast) ClearBorrowed() {
	if f == nil {
		return
	}
	f.prepared = false
	f.keyArith = false
	f.fixedMask = 0
	f.extMask = 0
	f.extDynMask = 0
	f.extCompiledMask = 0
	f.bitsUsed = 8
	f.maxRowBytes = 0
	if f.compiledUsed != 0 {
		clear(f.extCompiled[:f.compiledUsed])
		f.compiledUsed = 0
	}
	if f.opsUsed != 0 {
		clear(f.fixedOps[:f.opsUsed])
		f.opsUsed = 0
	}
	if f.extOpsUsed != 0 {
		clear(f.extOps[:f.extOpsUsed])
		f.extOpsUsed = 0
	}
	if f.extSeqUsed != 0 {
		clear(f.extState[:f.extSeqUsed])
		f.extSeqUsed = 0
	}
	if f.shapesUsed != 0 {
		clear(f.skelLen[:f.shapesUsed])
		clear(f.skelOff[:f.shapesUsed])
		clear(f.extRefNeed[:f.shapesUsed])
		f.shapesUsed = 0
	}
}

// MaxRowBytes returns the prepared upper-bound rendered row byte count.
func (f *CompactPrimaryScanFast) MaxRowBytes() int {
	if f == nil {
		return 0
	}
	return f.maxRowBytes
}

// Invalidate marks f unprepared without zeroing its scratch arrays.
func (f *CompactPrimaryScanFast) Invalidate() {
	if f != nil {
		f.prepared = false
	}
}

// Prepared reports whether f is currently prepared for (bucket, generation).
func (f *CompactPrimaryScanFast) Prepared(bucket BucketID, generation uint64) bool {
	return f != nil && f.prepared && f.bucket == bucket && f.generation == generation
}

// HasKeyArith reports whether f prepared a padded 8- or 9-digit arithmetic key.
func (f *CompactPrimaryScanFast) HasKeyArith() bool {
	return f != nil && f.keyArith
}

// HasExtSeq reports whether any prepared extended shape retains sequential state.
func (f *CompactPrimaryScanFast) HasExtSeq() bool {
	return f != nil && f.extSeqUsed != 0
}

// FixedMask returns the bitmask of shapes with pre-rendered fixed skeletons.
func (f *CompactPrimaryScanFast) FixedMask() uint64 {
	if f == nil {
		return 0
	}
	return f.fixedMask
}

// ExtMask returns the bitmask of shapes handled by the extended fast path.
func (f *CompactPrimaryScanFast) ExtMask() uint64 {
	if f == nil {
		return 0
	}
	return f.extMask
}

// ExtDynMask returns the bitmask of extended shapes that may grow output buffers.
func (f *CompactPrimaryScanFast) ExtDynMask() uint64 {
	if f == nil {
		return 0
	}
	return f.extDynMask
}

// ExtCompiledMask returns the bitmask of extended shapes with compiled emitters.
func (f *CompactPrimaryScanFast) ExtCompiledMask() uint16 {
	if f == nil {
		return 0
	}
	return f.extCompiledMask
}

// HasFixedShape reports whether shape has a pre-rendered fixed skeleton.
func (f *CompactPrimaryScanFast) HasFixedShape(shape int) bool {
	return f != nil && shape >= 0 && shape < 64 && f.fixedMask&(1<<uint(shape)) != 0
}

// HasExtShape reports whether shape is handled by the extended fast path.
func (f *CompactPrimaryScanFast) HasExtShape(shape int) bool {
	return f != nil && shape >= 0 && shape < 64 && f.extMask&(1<<uint(shape)) != 0
}

// CanDrainShape10 reports whether v and f satisfy the multi-shape 2-bit
// shape10 batch drain preconditions for the given arithmetic key width.
func (f *CompactPrimaryScanFast) CanDrainShape10(v *CompactPrimaryStripeView, width uint8) bool {
	if f == nil || v == nil || v.shapeCount <= 1 || v.shapeCount > 4 || v.shapeWidth != 2 || width != 8 || f.fixedMask != 0 {
		return false
	}
	for s := range v.shapeCount {
		id := f.extCompiled[s].fastID
		if f.extCompiledMask&(1<<uint(s)) == 0 || (id != 1 && id != 2) {
			return false
		}
	}
	return true
}

// EmitShape10Buf renders row/ordinal of a shape10 compiled shape into valBuf.
func (f *CompactPrimaryScanFast) EmitShape10Buf(valBuf *[512]byte, shape, row, ordinal int) (int, bool) {
	if valBuf == nil || !f.HasCompiledShape(shape) {
		return 0, false
	}
	plan := &f.extCompiled[shape]
	if (plan.fastID != 1 && plan.fastID != 2) || ordinal < 0 || int32(ordinal) >= plan.safeOrd {
		return 0, false
	}
	return emitCompiledShape10Buf(valBuf, plan, row, ordinal, &f.skelBuf, &f.bitsBuf, plan.fastID != 1)
}

// HasCompiledShape reports whether shape has a compiled zero-branch emitter.
func (f *CompactPrimaryScanFast) HasCompiledShape(shape int) bool {
	return f != nil && shape >= 0 && shape < scanCompiledMaxShapes && f.extCompiledMask&(1<<uint(shape)) != 0
}

// CompiledSafeOrd returns the maximum safe ordinal for a compiled shape emitter.
func (f *CompactPrimaryScanFast) CompiledSafeOrd(shape int) int32 {
	if !f.HasCompiledShape(shape) {
		return 0
	}
	return f.extCompiled[shape].safeOrd
}

// EmitCompiledRow writes row/ordinal of compiled shape into out[pos:].
func (f *CompactPrimaryScanFast) EmitCompiledRow(
	out []byte, pos, shape, row, ordinal int, d *CompactPrimaryScanDecoder,
) (int, bool) {
	if !f.HasCompiledShape(shape) {
		return pos, false
	}
	plan := &f.extCompiled[shape]
	if ordinal < 0 || int32(ordinal) >= plan.safeOrd {
		return pos, false
	}
	switch plan.fastID {
	case 1:
		return emitCompiledShape10(out, pos, plan, row, ordinal, &f.skelBuf, &f.bitsBuf, false)
	case 2:
		return emitCompiledShape10(out, pos, plan, row, ordinal, &f.skelBuf, &f.bitsBuf, true)
	default:
		return f.emitCompiledRowFast(out, pos, plan, row, ordinal, f.dictOL[:], d.fragments[:], f.skelBuf[:])
	}
}

func (f *CompactPrimaryScanFast) finalizeFixedSkeleton(
	s, opsBase, holes, baseOff, pos, maxRow int,
	meta *compactPrimaryScanShape, tail []byte, hOps []scanSkeletonHole,
) (newSkelUsed, newMaxRow int, ok bool) {
	if pos+len(tail) > len(f.skelBuf) {
		return baseOff, maxRow, false
	}
	pos += copy(f.skelBuf[pos:], tail)
	f.skelOff[s] = uint16(baseOff)
	f.skelLen[s] = uint16(pos - baseOff)
	copy(f.fixedOps[opsBase:opsBase+holes], hOps[:holes])
	if n := opsBase + holes; n > int(f.opsUsed) {
		f.opsUsed = uint8(n)
	}
	f.fixedMask |= 1 << uint(s)
	if sl := int(f.skelLen[s]); sl > maxRow {
		maxRow = sl
	}
	return pos, maxRow, true
}

func (f *CompactPrimaryScanFast) packFixedHole(
	baseOff, pos int,
	kind, pad, width uint8,
	dFirst, dCount uint16,
	mask uint64,
	base, step int64,
	static, prefix, suffix, data []byte,
	dictOL []uint32,
	frags []byte,
) (hole scanSkeletonHole, newPos int, ok bool) {
	switch kind {
	case scanHoleDictFrag16, scanHoleDictFrag32, scanHoleDictFrag:
		if dCount == 0 {
			return hole, pos, false
		}
		first := int(dFirst)
		w := int(dictOL[first] >> 16)
		for id := 1; id < int(dCount); id++ {
			if int(dictOL[first+id]>>16) != w {
				return hole, pos, false
			}
		}
		if pos+w > len(f.skelBuf) {
			return hole, pos, false
		}
		fs0 := int(dictOL[first] & 0xffff)
		copy(f.skelBuf[pos:pos+w], frags[fs0:fs0+w])
		return scanSkeletonHole{
			off: uint16(pos - baseOff), width: width, kind: kind,
			dFirst: dFirst, dCount: dCount, mask: mask, data: data,
		}, pos + w, true
	case scanHoleDate:
		if pos+len(static)+12 > len(f.skelBuf) {
			return hole, pos, false
		}
		pos += copy(f.skelBuf[pos:], static)
		return scanSkeletonHole{
			off: uint16(pos - baseOff), width: width, kind: scanHoleDate,
			mask: mask, base: base, data: data,
		}, pos + 12, true
	case scanHoleRankAffine, scanExtPrefixIntLinear:
		if pad == 0 || width != 8 || pos+len(static)+len(prefix)+8+len(suffix) > len(f.skelBuf) {
			return hole, pos, false
		}
		pos += copy(f.skelBuf[pos:], static)
		pos += copy(f.skelBuf[pos:], prefix)
		hole = scanSkeletonHole{
			off: uint16(pos - baseOff), width: width, kind: kind,
			base: base, step: step,
		}
		pos += 8
		pos += copy(f.skelBuf[pos:], suffix)
		return hole, pos, true
	default:
		return hole, pos, false
	}
}

func (f *CompactPrimaryScanFast) prepareAffineExtHole(
	sv *compactstream.View, static []byte, isRankAffine bool, baseOff, pos, skelUsed int, okFixed bool,
) (hole scanExtHole, fHole scanSkeletonHole, est, newPos, newSkelUsed int, newOKFixed, ok bool) {
	pfx, ok1 := sv.DictionaryEntry(0)
	sfx, ok2 := sv.DictionaryEntry(1)
	if !ok1 || !ok2 {
		return hole, fHole, 0, pos, skelUsed, okFixed, false
	}
	data := sv.Data()
	pad, width := data[0]&1, data[1]
	est = len(static) + len(pfx) + int(digitsMaxForPad(pad, width)) + len(sfx)
	js, jp := static, pfx
	if isRankAffine && !okFixed {
		if jLen := len(static) + len(pfx); jLen > 0 && jLen <= 32 && skelUsed+32 <= len(f.skelBuf) {
			copy(f.skelBuf[skelUsed:], static)
			copy(f.skelBuf[skelUsed+len(static):], pfx)
			js, jp, skelUsed = f.skelBuf[skelUsed:skelUsed+jLen:skelUsed+32], nil, skelUsed+32
		}
	}
	kind, fk := scanExtRankAffine, scanHoleRankAffine
	if !isRankAffine {
		kind, fk = scanExtPrefixIntLinear, scanExtPrefixIntLinear
	}
	hole = scanExtHole{
		kind: kind, pad: pad, width: width,
		base:   int64(binary.LittleEndian.Uint64(data[2:])),
		step:   int64(binary.LittleEndian.Uint64(data[10:])),
		static: js, prefix: jp, suffix: sfx,
	}
	if okFixed {
		fHole, pos, okFixed = f.packFixedHole(baseOff, pos, fk, pad, width, 0, 0, 0, hole.base, hole.step, static, pfx, sfx, nil, nil, nil)
	}
	return hole, fHole, est, pos, skelUsed, okFixed, true
}

func (f *CompactPrimaryScanFast) prepareExtShape(
	d *CompactPrimaryScanDecoder, s, opsBase, holes, skelUsed, maxRow int, meta *compactPrimaryScanShape,
) (newSkelUsed, newMaxRow int) {
	var eOps [scanSkeletonMaxHoles]scanExtHole
	var hOps [scanSkeletonMaxHoles]scanSkeletonHole
	okExt, okFixed := true, true
	baseOff, pos, prevEnd := skelUsed, skelUsed, uint32(0)
	estMax, seqEnd := 0, 0
	var refNeed uint16
	hasDyn := false
	for h := range holes {
		sa := opsBase + h
		sv := &d.streamView[sa]
		plan := d.streamPlan[sa]
		end := meta.ends[h]
		if end < prevEnd || int(end) > len(meta.static) {
			okExt = false
			break
		}
		static := meta.static[prevEnd:end]
		prevEnd = end
		data := sv.Data()
		width := sv.Width()
		switch {
		case sv.Kind() == compactstream.KindDictionary && plan.dictionaryCount != 0 && width <= 16:
			first, cnt := int(plan.dictionaryFirst), int(plan.dictionaryCount)
			if first+cnt > len(f.dictOL) {
				okExt = false
				break
			}
			w := int(f.dictOL[first] >> 16)
			maxFrag, sameW := w, true
			for id := 1; id < cnt; id++ {
				fw := int(f.dictOL[first+id] >> 16)
				sameW = sameW && fw == w
				maxFrag = max(maxFrag, fw)
			}
			padFlag := uint8(0)
			if maxFrag <= 16 {
				padFlag = 1
			} else if maxFrag <= 32 {
				padFlag = 2
			}
			if width <= 16 && cnt == (1<<uint(width)) {
				padFlag |= 4
			}
			estMax += maxFrag
			eOps[h] = scanExtHole{
				kind: scanExtDictFrag, pad: padFlag, width: width,
				dFirst: plan.dictionaryFirst, dCount: plan.dictionaryCount,
				mask: compactprimary.CompactBitMask(width), data: data,
			}
			if okFixed && sameW {
				hOps[h], pos, okFixed = f.packFixedHole(
					baseOff, pos, scanHoleDictFrag, 0, width,
					plan.dictionaryFirst, plan.dictionaryCount, compactprimary.CompactBitMask(width),
					0, 0, nil, nil, nil, data, f.dictOL[:], d.fragments[:],
				)
			} else {
				okFixed = false
			}
		case sv.Kind() == compactstream.KindRankAffine && len(data) == 18:
			var est int
			var ok bool
			eOps[h], hOps[h], est, pos, skelUsed, okFixed, ok = f.prepareAffineExtHole(sv, static, true, baseOff, pos, skelUsed, okFixed)
			if !ok {
				okExt = false
				break
			}
			estMax += est
		case sv.Kind() == compactstream.KindFOR && len(data) >= 8 && width <= 56:
			estMax += len(static) + 21
			eOps[h] = scanExtHole{
				kind: scanExtFOR, width: width, mask: compactprimary.CompactBitMask(width),
				base: int64(binary.LittleEndian.Uint64(data)), static: static, data: data[8:],
			}
			okFixed = false
		case sv.Kind() == compactstream.KindDelta && len(data) >= 12,
			sv.Kind() == compactstream.KindDeltaPack && len(data) >= 13:
			estMax += len(static) + 21
			k := scanExtDelta
			if sv.Kind() == compactstream.KindDeltaPack {
				k = scanExtDeltaPack
			}
			eOps[h] = scanExtHole{kind: k, static: static, data: data}
			seqEnd = max(seqEnd, sa+1)
			okFixed = false
		case sv.Kind() == compactstream.KindDate && len(data) >= 4 && width <= 56:
			estMax += len(static) + 12
			eOps[h] = scanExtHole{
				kind: scanExtDate, width: width, mask: compactprimary.CompactBitMask(width),
				base: int64(int32(binary.LittleEndian.Uint32(data))), static: static, data: data[4:],
			}
			if okFixed {
				hOps[h], pos, okFixed = f.packFixedHole(
					baseOff, pos, scanHoleDate, 0, width, 0, 0, eOps[h].mask,
					eOps[h].base, 0, static, nil, nil, data[4:], nil, nil,
				)
			}
		case sv.Kind() == compactstream.KindPrefixInt && sv.DictCount() == 2 && len(data) >= 2:
			if data[0]&2 != 0 {
				if len(data) != 18 {
					okExt = false
					break
				}
				var est int
				var ok bool
				eOps[h], hOps[h], est, pos, skelUsed, okFixed, ok = f.prepareAffineExtHole(sv, static, false, baseOff, pos, skelUsed, okFixed)
				if !ok {
					okExt = false
					break
				}
				estMax += est
			} else {
				pfx, ok1 := sv.DictionaryEntry(0)
				sfx, ok2 := sv.DictionaryEntry(1)
				if !ok1 || !ok2 {
					okExt = false
					break
				}
				pad, w := data[0]&1, data[1]
				estMax += len(static) + len(pfx) + int(digitsMaxForPad(pad, w)) + len(sfx)
				k := scanExtPrefixIntRestart
				if data[0]&4 != 0 {
					k = scanExtPrefixIntPacked
				}
				eOps[h] = scanExtHole{kind: k, pad: pad, width: w, static: static, prefix: pfx, suffix: sfx, data: data}
				seqEnd = max(seqEnd, sa+1)
				okFixed = false
			}
		case sv.Kind() == compactstream.KindAlphabet && (sv.DictCount() == 1 || sv.DictCount() == 3) && width <= 16:
			alpha, pfx, sfx, ok := sv.AlphabetParts()
			if !ok || len(alpha) == 0 {
				okExt = false
				break
			}
			estMax += len(static) + len(pfx) + 64 + len(sfx)
			hasDyn = true
			eOps[h] = scanExtHole{
				kind: scanExtAlphabet, width: width, alphaBase: compactprimary.ContiguousAlphabetBase(alpha),
				mask: compactprimary.CompactBitMask(width), static: static, data: data, prefix: pfx, suffix: sfx, alpha: alpha,
			}
			seqEnd = max(seqEnd, sa+1)
			okFixed = false
		case sv.Kind() == compactstream.KindCrossDelta && len(data) >= compactstream.VCCCrossDeltaHeaderBytes:
			refHole := int(binary.LittleEndian.Uint16(data[0:]))
			bw := data[2]
			excCount := int(binary.LittleEndian.Uint32(data[12:]))
			packedLen := compactstream.VCCPackedBytes(int(d.shapeRows[s]), bw)
			if refHole >= h || refHole >= compactstream.VCCMaxRefHoles || compactstream.VCCCrossDeltaHeaderBytes+packedLen+excCount*compactstream.VCCCrossDeltaExcBytes > len(data) {
				okExt = false
				break
			}
			dMask := compactprimary.CompactBitMask(bw)
			refNeed |= 1 << uint(refHole)
			if data[3]&compactstream.VCCStreamFlagDate != 0 {
				estMax += len(static) + 12
			} else {
				estMax += len(static) + 21
			}
			eOps[h] = scanExtHole{
				kind: scanExtCrossDelta, pad: data[3], width: bw,
				dFirst: uint16(refHole), dCount: uint16(excCount), mask: dMask,
				base: int64(binary.LittleEndian.Uint64(data[4:])), step: int64(packedLen),
				static: static, data: data,
				prefix: data[compactstream.VCCCrossDeltaHeaderBytes : compactstream.VCCCrossDeltaHeaderBytes+packedLen],
				suffix: data[compactstream.VCCCrossDeltaHeaderBytes+packedLen:],
			}
			okFixed = false
		case sv.Kind() == compactstream.KindCrossFD && len(data) >= compactstream.VCCCrossFDHeaderBytes && sv.DictCount() > 0:
			refHole := int(binary.LittleEndian.Uint16(data[0:]))
			refDictCount := int(binary.LittleEndian.Uint16(data[2:]))
			excCount := int(binary.LittleEndian.Uint16(data[4:]))
			mapWidth := int(data[6])
			mapLen := refDictCount * mapWidth
			if refHole >= h || refHole >= compactstream.VCCMaxRefHoles || compactstream.VCCCrossFDHeaderBytes+mapLen > len(data) {
				okExt = false
				break
			}
			refNeed |= 1 << uint(refHole)
			maxFrag, prevEndD := 0, 0
			dictDir := sv.DictDir()
			dictData := sv.DictData()
			for id := range sv.DictCount() {
				curEnd := int(binary.LittleEndian.Uint16(dictDir[id*2:]))
				maxFrag = max(maxFrag, curEnd-prevEndD)
				prevEndD = curEnd
			}
			estMax += len(static) + maxFrag
			var fdPackPad uint8
			var fdPackOff uint16
			fdPackPad, fdPackOff, skelUsed = compactprimary.PackCrossFDTable(
				f.skelBuf[:], skelUsed, pos, static, dictDir, dictData,
				sv.DictCount(), len(static)+maxFrag,
			)
			eOps[h] = scanExtHole{
				kind: scanExtCrossFD, pad: fdPackPad, width: uint8(mapWidth),
				dFirst: uint16(refHole), dCount: uint16(sv.DictCount()),
				alphaBase: fdPackOff, mask: uint64(refDictCount), step: int64(excCount),
				static: static, data: data[compactstream.VCCCrossFDHeaderBytes+mapLen:],
				suffix: data[compactstream.VCCCrossFDHeaderBytes : compactstream.VCCCrossFDHeaderBytes+mapLen],
				alpha:  dictDir, prefix: dictData,
			}
			okFixed = false
		default:
			okExt = false
		}
		if !okExt {
			break
		}
	}
	if !okExt {
		return skelUsed, maxRow
	}
	tail := meta.static[prevEnd:meta.ends[holes]]
	maxRow = max(maxRow, estMax+len(tail))
	copy(f.extOps[opsBase:opsBase+holes], eOps[:holes])
	f.extRefNeed[s] = refNeed
	if hasDyn {
		f.extDynMask |= 1 << uint(s)
	}
	f.extOpsUsed = max(f.extOpsUsed, uint8(opsBase+holes))
	f.extSeqUsed = max(f.extSeqUsed, uint8(seqEnd))
	f.extMask |= 1 << uint(s)
	if okFixed {
		if sl, newPos, ok := f.finalizeFixedSkeleton(s, opsBase, holes, baseOff, pos, maxRow, meta, tail, hOps[:]); ok {
			return sl, newPos
		}
	} else if !hasDyn && seqEnd == 0 && s < scanCompiledMaxShapes {
		skelUsed = f.compileExtShape(d, s, eOps[:holes], tail, refNeed, skelUsed)
	}
	return skelUsed, maxRow
}

// Prepare builds fixed skeletons, packed dictionary tables, and compiled shape
// emitters for v using d's already-prepared metadata.
func (f *CompactPrimaryScanFast) Prepare(d *CompactPrimaryScanDecoder, v *CompactPrimaryStripeView, bucket BucketID) {
	if f == nil || d == nil || v == nil {
		return
	}
	if f.prepared && f.bucket == bucket && f.generation == v.header.Generation {
		return
	}
	f.bucket, f.generation, f.prepared = bucket, v.header.Generation, true
	f.fixedMask, f.extMask, f.extDynMask, f.extCompiledMask = 0, 0, 0, 0
	f.bitsUsed, f.maxRowBytes = 8, 0
	if f.extSeqUsed != 0 {
		clear(f.extState[:f.extSeqUsed])
		f.extSeqUsed = 0
	}
	f.keyArith = d.keyArith && d.keyPad && (d.keyWidth == 8 || d.keyWidth == 9)
	if !d.supported || v.shapeCount > scanSkeletonMaxShapes {
		return
	}
	f.shapesUsed = max(f.shapesUsed, uint8(v.shapeCount))
	skelUsed, maxRow := 0, 0
	for s := range v.shapeCount {
		maxRow = max(maxRow, int(d.shapeMaxRow[s]))
		meta := &d.shapes[s]
		holes := int(meta.holes)
		for h := range holes {
			plan := d.streamPlan[int(meta.first)+h]
			if plan.dictionaryCount == 0 {
				continue
			}
			first, cnt := int(plan.dictionaryFirst), int(plan.dictionaryCount)
			if first+cnt > len(f.dictOL) {
				return
			}
			for id := range cnt {
				fs := int(d.dictionary[first+id])
				f.dictOL[first+id] = uint32(fs) | uint32(int(d.dictionary[first+id+1])-fs)<<16
			}
		}
		if holes > scanSkeletonMaxHoles || s >= 64 {
			continue
		}
		opsBase := int(meta.first)
		if opsBase+holes > len(f.fixedOps) {
			continue
		}
		if d.shapeMaxRow[s] == 0 {
			skelUsed, maxRow = f.prepareExtShape(d, s, opsBase, holes, skelUsed, maxRow, meta)
			continue
		}
		baseOff, pos, okFixed := skelUsed, skelUsed, true
		var hOps [scanSkeletonMaxHoles]scanSkeletonHole
		for h := range holes {
			op := &d.holeOps[opsBase+h]
			static := op.prefix
			if op.kind == scanHoleRankAffine {
				static = op.data
			}
			var hole scanSkeletonHole
			if hole, pos, okFixed = f.packFixedHole(
				baseOff, pos, op.kind, op.pad, op.width,
				op.dFirst, op.dCount, op.mask, op.base, op.step,
				static, op.prefix, op.suffix, op.data, f.dictOL[:], d.fragments[:],
			); !okFixed {
				break
			}
			hOps[h] = hole
		}
		if okFixed {
			tailStart := uint32(0)
			if holes != 0 {
				tailStart = meta.ends[holes-1]
			}
			if sl, newPos, ok := f.finalizeFixedSkeleton(s, opsBase, holes, baseOff, pos, maxRow, meta, meta.static[tailStart:meta.ends[holes]], hOps[:]); ok {
				skelUsed, maxRow = sl, newPos
			}
		}
	}
	f.maxRowBytes = maxRow
}
