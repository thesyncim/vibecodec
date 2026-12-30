package primaryleaf

import (
	"encoding/binary"

	"github.com/thesyncim/vibecodec/compactprimary"
	"github.com/thesyncim/vibecodec/compactstream"
)

const (
	// CompactPrimaryScanShapes is the maximum number of shapes retained by the
	// fixed-size sequential scan decoder.
	CompactPrimaryScanShapes = compactstream.RestartRows
	// CompactPrimaryScanStreams is the maximum total hole-stream count retained
	// across shapes in one prepared leaf.
	CompactPrimaryScanStreams = 128
	// CompactPrimaryScanHoles is the maximum hole count per prepared shape.
	CompactPrimaryScanHoles = 16
	// CompactPrimaryScanDictionaryBounds bounds the shared dictionary offset pool.
	CompactPrimaryScanDictionaryBounds = 512
	// CompactPrimaryScanDictionaryFragmentBytes bounds the shared fused
	// static-prefix + dictionary-entry fragment pool.
	CompactPrimaryScanDictionaryFragmentBytes = 8 << 10
	compactPrimaryScanExtras                  = 16
)

const (
	scanHoleGeneric uint8 = iota
	scanHoleDictFrag
	scanHoleDictFrag16
	scanHoleDictFrag32
	scanHoleRankAffine
	scanHoleFOR
	scanHoleDate
)

var canonicalDecimalPairU16 = func() (out [100]uint16) {
	for i := range 100 {
		out[i] = uint16('0'+i/10) | uint16('0'+i%10)<<8
	}
	return
}()

var canonicalDigits1000 = func() (out [1000]uint32) {
	for v := range 1000 {
		switch {
		case v < 10:
			out[v] = uint32('0'+v) | 1<<24
		case v < 100:
			out[v] = uint32('0'+v/10) | uint32('0'+v%10)<<8 | 2<<24
		default:
			out[v] = uint32('0'+v/100) | uint32('0'+(v/10)%10)<<8 | uint32('0'+v%10)<<16 | 3<<24
		}
	}
	return
}()

var canonicalDigits1000Pad3 = func() (out [1000]uint32) {
	for v := range 1000 {
		out[v] = uint32('0'+v/100) | uint32('0'+(v/10)%10)<<8 | uint32('0'+v%10)<<16
	}
	return
}()

type compactPrimaryScanShape struct {
	first  uint16
	holes  uint16
	ends   [CompactPrimaryScanHoles + 1]uint32
	static []byte
}

type compactPrimaryScanStream struct {
	dictionaryFirst uint16
	dictionaryCount uint16
}

type compactScanHoleOp struct {
	data   []byte
	prefix []byte
	suffix []byte
	mask   uint64
	base   int64
	step   int64
	kind   uint8
	pad    uint8
	width  uint8
	dCount uint16
	dFirst uint16
}

type compactPrimaryScanFast struct {
	kind        uint8
	pad         uint8
	width       uint8
	extraIdx    uint8
	staticStart uint16
	staticEnd   uint16
}

type compactPrimaryScanExtra struct {
	base   int64
	step   int64
	prefix []byte
	suffix []byte
}

// CompactPrimaryScanDecoder retains bounded sequential scalar state for one
// ordered compact leaf. It is caller-owned and allocates no heap storage; its
// prepared slice views borrow the immutable leaf lease and must not outlive it.
type CompactPrimaryScanDecoder struct {
	generation    uint64
	lastRow       int
	bucket        BucketID
	leafRows      int32
	prepared      bool
	supported     bool
	hasRankAffine bool
	keyArith      bool
	keyPad        bool
	keyWidth      uint8
	shapesUsed    uint8
	streamsUsed   uint8
	extrasUsed    uint8
	keyBase       int64
	keyStep       int64
	keyPrefix     []byte
	keySuffix     []byte
	key           compactstream.View
	keyState      compactstream.SeqState
	shapes        [CompactPrimaryScanShapes]compactPrimaryScanShape
	shapeMaxRow   [CompactPrimaryScanShapes]uint32
	shapeRows     [CompactPrimaryScanShapes]int32
	streamView    [CompactPrimaryScanStreams]compactstream.View
	holeOps       [CompactPrimaryScanStreams]compactScanHoleOp
	extras        [compactPrimaryScanExtras]compactPrimaryScanExtra
	streamPlan    [CompactPrimaryScanStreams]compactPrimaryScanStream
	streamFast    [CompactPrimaryScanStreams]compactPrimaryScanFast
	streams       [CompactPrimaryScanStreams]compactstream.SeqState
	dictionary    [CompactPrimaryScanDictionaryBounds]uint16
	fragments     [CompactPrimaryScanDictionaryFragmentBytes]byte
	keyPrior      [CommonPrimaryLeafMaxKeyBytes]byte
}

func (d *CompactPrimaryScanDecoder) resetKeyArith() {
	d.keyArith = false
	d.keyPad = false
	d.keyWidth = 0
	d.keyBase = 0
	d.keyStep = 0
	d.keyPrefix = nil
	d.keySuffix = nil
}

// ClearBorrowed drops every borrowed slice view into a leaf page lease and
// resets preparation state without zeroing the fixed-size scratch arrays.
func (d *CompactPrimaryScanDecoder) ClearBorrowed() {
	if d == nil {
		return
	}
	d.prepared = false
	d.supported = false
	d.hasRankAffine = false
	d.lastRow = -1
	d.key = compactstream.View{}
	d.resetKeyArith()
	if d.shapesUsed != 0 {
		clear(d.shapes[:d.shapesUsed])
		d.shapesUsed = 0
	}
	if d.streamsUsed != 0 {
		clear(d.streamView[:d.streamsUsed])
		clear(d.holeOps[:d.streamsUsed])
		d.streamsUsed = 0
	}
	if d.extrasUsed != 0 {
		clear(d.extras[:d.extrasUsed])
		d.extrasUsed = 0
	}
}

// Prepared reports whether d is currently prepared for (bucket, generation).
func (d *CompactPrimaryScanDecoder) Prepared(bucket BucketID, generation uint64) bool {
	return d != nil && d.prepared && d.bucket == bucket && d.generation == generation
}

// Supported reports whether d prepared fast sequential metadata for the leaf.
func (d *CompactPrimaryScanDecoder) Supported() bool { return d != nil && d.supported }

// ShapeMaxRow returns the upper-bound rendered byte size for shape (0 if not on
// the fixed fast path).
func (d *CompactPrimaryScanDecoder) ShapeMaxRow(shape int) uint32 {
	if d == nil || shape < 0 || shape >= len(d.shapeMaxRow) {
		return 0
	}
	return d.shapeMaxRow[shape]
}

// Invalidate marks d unprepared without zeroing its scratch arrays.
func (d *CompactPrimaryScanDecoder) Invalidate() {
	if d != nil {
		d.prepared = false
	}
}

// ResetIfRewound marks d unprepared when d is prepared for (bucket, generation)
// and row does not move past d.LastRow(). It reports whether d was reset.
func (d *CompactPrimaryScanDecoder) ResetIfRewound(bucket BucketID, generation uint64, row int) bool {
	if d != nil && d.prepared && d.bucket == bucket && d.generation == generation && row <= d.lastRow {
		d.prepared = false
		return true
	}
	return false
}

// LastRow returns the most recent row advanced by d.
func (d *CompactPrimaryScanDecoder) LastRow() int {
	if d == nil {
		return -1
	}
	return d.lastRow
}

// SetLastRow records the most recent row advanced by an external fast drain or skip.
func (d *CompactPrimaryScanDecoder) SetLastRow(row int) {
	if d != nil {
		d.lastRow = row
	}
}

// KeyKind returns the prepared key stream's compactstream kind.
func (d *CompactPrimaryScanDecoder) KeyKind() uint8 {
	if d == nil {
		return 0
	}
	return d.key.Kind()
}

// KeyPad reports whether d's arithmetic key stream is zero-padded.
func (d *CompactPrimaryScanDecoder) KeyPad() bool {
	return d != nil && d.keyPad
}

// KeyArith returns d's cached arithmetic key metadata.
func (d *CompactPrimaryScanDecoder) KeyArith() (base, step int64, prefix, suffix []byte, width uint8, ok bool) {
	if d == nil || !d.keyArith {
		return 0, 0, nil, nil, 0, false
	}
	return d.keyBase, d.keyStep, d.keyPrefix, d.keySuffix, d.keyWidth, true
}

// KeyStateNext returns the next sequential key row expected by d.
func (d *CompactPrimaryScanDecoder) KeyStateNext() int {
	if d == nil {
		return 0
	}
	return d.keyState.Next()
}

// KeyStateValue returns the most recent sequential key integer decoded by d.
func (d *CompactPrimaryScanDecoder) KeyStateValue() int64 {
	if d == nil {
		return 0
	}
	return d.keyState.Value()
}

// SetKeyState updates d's sequential key cursor after an external drain or skip.
func (d *CompactPrimaryScanDecoder) SetKeyState(value int64, next int) {
	if d != nil {
		d.keyState.SetValue(value)
		d.keyState.SetNext(next)
	}
}

// KeyCount returns the row count of d's prepared key stream.
func (d *CompactPrimaryScanDecoder) KeyCount() int {
	if d == nil {
		return 0
	}
	return d.key.Count()
}

// LeafRows returns the total row count of the prepared leaf.
func (d *CompactPrimaryScanDecoder) LeafRows() int {
	if d == nil {
		return 0
	}
	return int(d.leafRows)
}

// ShapeRows returns the prepared row count for shape, or 0 if out of range.
func (d *CompactPrimaryScanDecoder) ShapeRows(shape int) int {
	if d == nil || shape < 0 || shape >= len(d.shapeRows) {
		return 0
	}
	return int(d.shapeRows[shape])
}

// AdvanceFixedHoleStates advances sequential hole cursors for one fixed-width
// shape row without rendering its value.
func (d *CompactPrimaryScanDecoder) AdvanceFixedHoleStates(shape, row, ordinal int) bool {
	if d == nil || !d.supported || shape < 0 || shape >= len(d.shapes) {
		return false
	}
	return d.advanceFixedHoleStates(shape, row, ordinal)
}

// AppendFastRow renders row/ordinal of a fixed-fast-path shape into dst.
func (d *CompactPrimaryScanDecoder) AppendFastRow(dst []byte, shape, row, ordinal int) ([]byte, bool) {
	if d == nil || !d.supported || shape < 0 || shape >= len(d.shapes) {
		return dst, false
	}
	need := d.shapeMaxRow[shape]
	if need == 0 {
		return dst, false
	}
	return d.appendFastRow(dst, &d.shapes[shape], need, shape, row, ordinal)
}

// InitDrainBuffer ensures dst can hold one arithmetic key plus maxRow value
// bytes (with at least 512 bytes for compiled emitters' fixed-width writes),
// writes the constant key prefix and suffix, and returns (out, keyEnd).
func (d *CompactPrimaryScanDecoder) InitDrainBuffer(dst []byte, maxRow int) ([]byte, int) {
	if d == nil {
		return dst, 0
	}
	kp, ks := d.keyPrefix, d.keySuffix
	keyEnd := len(kp) + int(d.keyWidth) + len(ks)
	need := keyEnd + max(maxRow+128, 512)
	if cap(dst) < need {
		dst = make([]byte, need)
	}
	out := dst[:need]
	switch len(kp) {
	case 0:
	case 4:
		binary.LittleEndian.PutUint32(out, binary.LittleEndian.Uint32(kp))
	case 12:
		binary.LittleEndian.PutUint64(out, binary.LittleEndian.Uint64(kp))
		binary.LittleEndian.PutUint32(out[8:], binary.LittleEndian.Uint32(kp[8:]))
	default:
		compactprimary.ScanBlitBytes(out, kp)
	}
	if len(ks) != 0 {
		compactprimary.ScanBlitBytes(out[keyEnd-len(ks):], ks)
	}
	return out, keyEnd
}

// Prepare initializes sequential scan metadata for v under bucket.
func (d *CompactPrimaryScanDecoder) Prepare(
	v *CompactPrimaryStripeView,
	bucket BucketID,
) {
	if d == nil || v == nil {
		return
	}
	if d.prepared && d.bucket == bucket && d.generation == v.header.Generation {
		return
	}
	d.bucket = bucket
	d.generation = v.header.Generation
	d.lastRow = -1
	d.prepared = true
	d.supported = false
	d.hasRankAffine = false
	d.leafRows = int32(v.rows)
	d.key = v.key
	d.keyState = compactstream.SeqState{}
	d.resetKeyArith()
	if d.key.Kind() == compactstream.KindPrefixInt && len(d.key.Data()) == 18 && d.key.Data()[0]&2 != 0 {
		if kp, ok1 := d.key.DictionaryEntry(0); ok1 {
			if ks, ok2 := d.key.DictionaryEntry(1); ok2 {
				d.keyArith = true
				d.keyPad = d.key.Data()[0]&1 != 0
				d.keyWidth = d.key.Data()[1]
				d.keyBase = int64(binary.LittleEndian.Uint64(d.key.Data()[2:]))
				d.keyStep = int64(binary.LittleEndian.Uint64(d.key.Data()[10:]))
				d.keyPrefix = kp
				d.keySuffix = ks
			}
		}
	}
	if v.shapeCount > len(d.shapes) {
		return
	}
	streamCount := 0
	dictionaryCount := 0
	fragmentCount := 0
	extraCount := 0
	defer func() {
		if v.shapeCount <= len(d.shapes) {
			d.shapesUsed = max(d.shapesUsed, uint8(v.shapeCount))
		}
		d.streamsUsed = max(d.streamsUsed, uint8(min(streamCount+CompactPrimaryScanHoles, len(d.streamView))))
		if extraCount <= len(d.extras) {
			d.extrasUsed = max(d.extrasUsed, uint8(extraCount))
		}
	}()
	for shape := 0; shape < v.shapeCount; shape++ {
		entry, ok := v.ShapeEntry(shape)
		if !ok || entry.Template.Holes > CompactPrimaryScanHoles ||
			entry.Template.Holes > len(d.streams)-streamCount {
			return
		}
		meta := compactPrimaryScanShape{
			first: uint16(streamCount), holes: uint16(entry.Template.Holes),
			static: entry.Template.Static,
		}
		for segment := 0; segment <= entry.Template.Holes; segment++ {
			meta.ends[segment] = binary.LittleEndian.Uint32(entry.Template.Ends[segment*4:])
		}
		allFast := entry.Template.Holes <= CompactPrimaryScanHoles
		var maxRow uint64
		streamRaw := entry.StreamRaw
		for hole := 0; hole < entry.Template.Holes; hole++ {
			stream, admitted := compactstream.AdmittedWithDict(streamRaw, v.dict)
			if !admitted || !stream.MatchesShapeRows(entry.Rows, v.rows) {
				return
			}
			plan := &d.streamPlan[streamCount+hole]
			*plan = compactPrimaryScanStream{}
			fast := &d.streamFast[streamCount+hole]
			*fast = compactPrimaryScanFast{}
			d.streamView[streamCount+hole] = stream
			prefixStart := uint32(0)
			if hole != 0 {
				prefixStart = meta.ends[hole-1]
			}
			prefixEnd := meta.ends[hole]
			prefixBytes := int(prefixEnd - prefixStart)
			fragmentBytes := prefixBytes*stream.DictCount() + len(stream.DictData())
			if prefixStart <= 65535 && prefixEnd <= 65535 {
				fast.staticStart = uint16(prefixStart)
				fast.staticEnd = uint16(prefixEnd)
			}
			switch {
			case stream.Kind() == compactstream.KindDictionary &&
				stream.DictCount() > 0 &&
				stream.DictCount()+1 <= len(d.dictionary)-dictionaryCount &&
				fragmentBytes <= len(d.fragments)-fragmentCount:
				plan.dictionaryFirst = uint16(dictionaryCount)
				plan.dictionaryCount = uint16(stream.DictCount())
				d.dictionary[dictionaryCount] = uint16(fragmentCount)
				dictionaryStart := 0
				maxFrag := 0
				dictDir := stream.DictDir()
				dictData := stream.DictData()
				for id := 0; id < stream.DictCount(); id++ {
					dictionaryEnd := int(binary.LittleEndian.Uint16(dictDir[id*2:]))
					fragStart := fragmentCount
					fragmentCount += copy(d.fragments[fragmentCount:], meta.static[prefixStart:prefixEnd])
					fragmentCount += copy(d.fragments[fragmentCount:], dictData[dictionaryStart:dictionaryEnd])
					if fl := fragmentCount - fragStart; fl > maxFrag {
						maxFrag = fl
					}
					d.dictionary[dictionaryCount+id+1] = uint16(fragmentCount)
					dictionaryStart = dictionaryEnd
				}
				dictionaryCount += stream.DictCount() + 1
				if stream.Width() <= 16 {
					switch {
					case maxFrag <= 16:
						fast.kind = scanHoleDictFrag16
					case maxFrag <= 32:
						fast.kind = scanHoleDictFrag32
					default:
						fast.kind = scanHoleDictFrag
					}
					fast.width = stream.Width()
					maxRow += uint64(maxFrag)
				} else {
					allFast = false
				}
			case stream.Kind() == compactstream.KindRankAffine && len(stream.Data()) == 18:
				d.hasRankAffine = true
				prefixValue, ok1 := stream.DictionaryEntry(0)
				suffixValue, ok2 := stream.DictionaryEntry(1)
				if ok1 && ok2 && extraCount < len(d.extras) && prefixEnd <= 65535 {
					data := stream.Data()
					fast.kind = scanHoleRankAffine
					fast.pad = data[0] & 1
					fast.width = data[1]
					fast.extraIdx = uint8(extraCount)
					ex := &d.extras[extraCount]
					ex.base = int64(binary.LittleEndian.Uint64(data[2:]))
					ex.step = int64(binary.LittleEndian.Uint64(data[10:]))
					ex.suffix = suffixValue
					fusedLen := prefixBytes + len(prefixValue)
					if fusedLen <= len(d.fragments)-fragmentCount {
						fragStart := fragmentCount
						fragmentCount += copy(d.fragments[fragmentCount:], meta.static[prefixStart:prefixEnd])
						fragmentCount += copy(d.fragments[fragmentCount:], prefixValue)
						ex.prefix = d.fragments[fragStart:fragmentCount]
						fast.staticStart = 0
						fast.staticEnd = 0
					} else {
						ex.prefix = prefixValue
					}
					extraCount++
					maxRow += uint64(fusedLen) + digitsMaxForPad(fast.pad, fast.width) + uint64(len(suffixValue))
				} else {
					allFast = false
				}
			case stream.Kind() == compactstream.KindFOR && len(stream.Data()) >= 8 && stream.Width() <= 56 && extraCount < len(d.extras) && prefixEnd <= 65535:
				fast.kind = scanHoleFOR
				fast.width = stream.Width()
				fast.extraIdx = uint8(extraCount)
				d.extras[extraCount].base = int64(binary.LittleEndian.Uint64(stream.Data()))
				extraCount++
				maxRow += uint64(prefixBytes) + 21
			case stream.Kind() == compactstream.KindDate && len(stream.Data()) >= 4 && stream.Width() <= 56 && extraCount < len(d.extras) && prefixEnd <= 65535:
				fast.kind = scanHoleDate
				fast.width = stream.Width()
				fast.extraIdx = uint8(extraCount)
				d.extras[extraCount].base = int64(int32(binary.LittleEndian.Uint32(stream.Data())))
				extraCount++
				maxRow += uint64(prefixBytes) + 12
			default:
				allFast = false
			}
			streamRaw = streamRaw[stream.Encoded():]
		}
		if len(streamRaw) != 0 {
			return
		}
		d.shapeMaxRow[shape] = 0
		d.shapeRows[shape] = int32(entry.Rows)
		if allFast {
			tailStart := uint32(0)
			if entry.Template.Holes != 0 {
				tailStart = meta.ends[entry.Template.Holes-1]
			}
			maxRow += uint64(meta.ends[entry.Template.Holes] - tailStart)
			if maxRow <= 65536 {
				d.shapeMaxRow[shape] = uint32(maxRow)
				for hole := 0; hole < entry.Template.Holes; hole++ {
					streamAt := streamCount + hole
					fast := &d.streamFast[streamAt]
					sv := &d.streamView[streamAt]
					plan := d.streamPlan[streamAt]
					op := compactScanHoleOp{
						kind:   fast.kind,
						pad:    fast.pad,
						width:  fast.width,
						dFirst: plan.dictionaryFirst,
						dCount: plan.dictionaryCount,
						mask:   compactprimary.CompactBitMask(fast.width),
					}
					switch fast.kind {
					case scanHoleDictFrag16, scanHoleDictFrag32, scanHoleDictFrag:
						op.data = sv.Data()
					case scanHoleRankAffine:
						ex := &d.extras[fast.extraIdx]
						op.data = meta.static[fast.staticStart:fast.staticEnd]
						op.prefix = ex.prefix
						op.suffix = ex.suffix
						op.base = ex.base
						op.step = ex.step
					case scanHoleFOR:
						op.data = sv.Data()[8:]
						op.prefix = meta.static[fast.staticStart:fast.staticEnd]
						op.base = d.extras[fast.extraIdx].base
					case scanHoleDate:
						op.data = sv.Data()[4:]
						op.prefix = meta.static[fast.staticStart:fast.staticEnd]
						op.base = d.extras[fast.extraIdx].base
					}
					d.holeOps[streamAt] = op
				}
			}
		}
		d.shapes[shape] = meta
		streamCount += entry.Template.Holes
	}
	clear(d.streams[:streamCount])
	d.supported = true
}

// AppendKeyAndValue appends row's key and canonical value into dst, returning
// the end offset of the key inside the returned slice.
func (d *CompactPrimaryScanDecoder) AppendKeyAndValue(
	dst []byte,
	v *CompactPrimaryStripeView,
	bucket BucketID,
	row, shape, ordinal int,
) ([]byte, int, bool) {
	if d.prepared && d.bucket == bucket &&
		d.generation == v.header.Generation && row > d.lastRow &&
		d.keyArith && row >= 0 && row < d.key.Count() && row == d.keyState.Next() &&
		d.supported && shape >= 0 && shape < v.shapeCount {
		if need := d.shapeMaxRow[shape]; need != 0 {
			value := d.keyBase + int64(row)*d.keyStep
			if out, keyEnd, ok := d.tryAppendFastKey8(dst, value, int(need)); ok {
				d.lastRow = row
				res, rok := d.appendFastRow(out, &d.shapes[shape], need, shape, row, ordinal)
				return res, keyEnd, rok
			}
		}
	}
	var ok bool
	dst, ok = d.AppendKey(dst, v, bucket, row)
	if !ok {
		return dst, 0, false
	}
	keyEnd := len(dst)
	dst, ok = d.AppendValue(dst, v, bucket, row, shape, ordinal)
	return dst, keyEnd, ok
}

func (d *CompactPrimaryScanDecoder) tryAppendFastKey8(dst []byte, value int64, extraNeed int) ([]byte, int, bool) {
	if value < 0 || !d.keyPad || d.keyWidth != 8 || value >= 100_000_000 {
		return nil, 0, false
	}
	start := len(dst)
	keyNeed := len(d.keyPrefix) + 8 + len(d.keySuffix)
	if extraNeed > 0 || cap(dst)-start >= keyNeed {
		if cap(dst)-start < keyNeed+extraNeed {
			grown := make([]byte, start, max(cap(dst)*2, start+keyNeed+extraNeed))
			copy(grown, dst[:start])
			dst = grown
		}
		out := dst[:start+keyNeed]
		pos := start + copy(out[start:], d.keyPrefix)
		compactprimary.WriteFixedUint8Fast(out[pos:], uint32(value))
		pos += 8
		pos += copy(out[pos:], d.keySuffix)
		d.keyState.SetValue(value)
		d.keyState.SetNext(d.keyState.Next() + 1)
		return out[:pos], pos, true
	}
	return nil, 0, false
}

// AppendKey reconstructs the ordered key stream sequentially without restarting
// front-coded blocks on every row.
func (d *CompactPrimaryScanDecoder) AppendKey(
	dst []byte,
	v *CompactPrimaryStripeView,
	bucket BucketID,
	row int,
) ([]byte, bool) {
	if d == nil || v == nil {
		return v.AppendKey(dst, row)
	}
	if d.prepared && d.bucket == bucket &&
		d.generation == v.header.Generation && row <= d.lastRow {
		d.prepared = false
	}
	d.Prepare(v, bucket)
	var out []byte
	var ok bool
	if d.keyArith && row >= 0 && row < d.key.Count() && row == d.keyState.Next() {
		value := d.keyBase + int64(row)*d.keyStep
		if value < 0 {
			return dst, false
		}
		if out, _, ok := d.tryAppendFastKey8(dst, value, 0); ok {
			return out, true
		}
		d.keyState.SetValue(value)
		d.keyState.SetNext(d.keyState.Next() + 1)
		return d.appendCachedArithmeticKey(dst, value)
	}
	if d.key.Kind() == compactstream.KindFront {
		if row >= 0 && row < d.key.Count() && row != d.keyState.Next() {
			d.keyState = compactstream.SeqState{}
			d.keyState.SetNext(row / compactstream.RestartRows * compactstream.RestartRows)
			for d.keyState.Next() < row {
				prior, valid := d.keyState.AppendFrontKey(d.keyPrior[:0], &d.key,
					d.keyState.Next(), d.keyPrior[:d.keyState.PreviousLen()])
				if !valid || len(prior) > len(d.keyPrior) {
					return dst, false
				}
			}
		}
		out, ok = d.keyState.AppendFrontKey(dst, &d.key, row, d.keyPrior[:d.keyState.PreviousLen()])
	} else if d.key.Kind() == compactstream.KindPrefixInt &&
		len(d.key.Data()) == 18 && d.key.Data()[0]&2 != 0 {
		out, ok = d.keyState.AppendArithmeticPrefixKey(dst, &d.key, row)
	} else {
		if row != d.keyState.Next() {
			d.keyState.Seek(&d.key, row)
		}
		out, ok = d.keyState.AppendValue(dst, &d.key, row)
	}
	if !ok || len(out)-len(dst) > len(d.keyPrior) {
		return dst, false
	}
	copy(d.keyPrior[:], out[len(dst):])
	return out, true
}

// AppendValue appends row's canonical value using prepared sequential state.
func (d *CompactPrimaryScanDecoder) AppendValue(
	dst []byte,
	v *CompactPrimaryStripeView,
	bucket BucketID,
	row, shape, ordinal int,
) ([]byte, bool) {
	if d == nil || v == nil {
		return v.AppendValueOrdinal(dst, row, shape, ordinal)
	}
	if d.prepared && d.bucket == bucket &&
		d.generation == v.header.Generation && row <= d.lastRow {
		d.prepared = false
	}
	d.Prepare(v, bucket)
	d.lastRow = row
	if !d.supported || shape < 0 || shape >= v.shapeCount {
		return v.AppendValueOrdinal(dst, row, shape, ordinal)
	}
	meta := &d.shapes[shape]
	if need := d.shapeMaxRow[shape]; need != 0 {
		return d.appendFastRow(dst, meta, need, shape, row, ordinal)
	}
	holes := int(meta.holes)
	if holes > CompactPrimaryScanHoles {
		return dst, false
	}
	if v.HasVCC1() {
		return v.AppendValueOrdinal(dst, row, shape, ordinal)
	}
	start := len(dst)
	previous := uint32(0)
	rankAware := d.hasRankAffine
	for hole := 0; hole < holes; hole++ {
		end := meta.ends[hole]
		streamAt := int(meta.first) + hole
		stream := &d.streamView[streamAt]
		var ok bool
		if d.streamPlan[streamAt].dictionaryCount != 0 {
			dst, ok = d.appendDictionaryFragment(dst, streamAt, ordinal)
		} else {
			dst = append(dst, meta.static[previous:end]...)
			state := &d.streams[streamAt]
			if rankAware && stream.Kind() == compactstream.KindRankAffine {
				dst, ok = state.AppendRankAffine(dst, stream, row)
			} else {
				if ordinal != state.Next() {
					state.Seek(stream, ordinal)
				}
				dst, ok = state.AppendValue(dst, stream, ordinal)
			}
		}
		previous = end
		if !ok {
			return dst[:start], false
		}
	}
	return append(dst, meta.static[previous:meta.ends[holes]]...), true
}

func (d *CompactPrimaryScanDecoder) appendFastRow(
	dst []byte,
	meta *compactPrimaryScanShape,
	need uint32,
	shape, row, ordinal int,
) ([]byte, bool) {
	holes := int(meta.holes)
	start := len(dst)
	if cap(dst)-start < int(need) {
		grown := make([]byte, start, max(cap(dst)*2, start+int(need)))
		copy(grown, dst[:start])
		dst = grown
	}
	out := dst[:start+int(need)]
	pos := start
	firstStream := int(meta.first)
	for hole := range holes {
		op := &d.holeOps[firstStream+hole]
		switch op.kind {
		case scanHoleDictFrag16, scanHoleDictFrag32, scanHoleDictFrag:
			id := 0
			if op.width != 0 {
				val, ok := compactprimary.ScanReadBitsWord(op.data, ordinal, int(op.width), op.mask)
				if !ok {
					return out[:start], false
				}
				id = int(val)
			}
			if id >= int(op.dCount) {
				return out[:start], false
			}
			fs := int(d.dictionary[int(op.dFirst)+id])
			fe := int(d.dictionary[int(op.dFirst)+id+1])
			pos += compactprimary.ScanBlitBytes(out[pos:], d.fragments[fs:fe])
		case scanHoleRankAffine:
			if len(op.data) != 0 {
				pos += compactprimary.ScanBlitBytes(out[pos:], op.data)
			}
			pos += compactprimary.ScanBlitBytes(out[pos:], op.prefix)
			var ok bool
			pos, ok = compactprimary.ScanAppendPaddedUint(out, pos, op.base+op.step*int64(row), op.pad, op.width)
			if !ok {
				return out[:start], false
			}
			pos += compactprimary.ScanBlitBytes(out[pos:], op.suffix)
		case scanHoleFOR:
			off, ok := compactprimary.ScanReadBitsWord(op.data, ordinal, int(op.width), op.mask)
			if !ok {
				return out[:start], false
			}
			pos += compactprimary.ScanBlitBytes(out[pos:], op.prefix)
			pos += compactprimary.WriteCanonicalIntFast(out[pos:], op.base+int64(off))
		case scanHoleDate:
			off, ok := compactprimary.ScanReadBitsWord(op.data, ordinal, int(op.width), op.mask)
			if !ok {
				return out[:start], false
			}
			pos += compactprimary.ScanBlitBytes(out[pos:], op.prefix)
			compactprimary.WriteCompactDate12Fast(out[pos:], int32(op.base)+int32(off))
			pos += 12
		default:
			return out[:start], false
		}
		d.streams[firstStream+hole].SetNext(ordinal + 1)
	}
	if holes != 0 {
		tailStart := meta.ends[holes-1]
		pos += compactprimary.ScanBlitBytes(out[pos:], meta.static[tailStart:meta.ends[holes]])
	} else {
		pos += compactprimary.ScanBlitBytes(out[pos:], meta.static[:meta.ends[0]])
	}
	return out[:pos], true
}

func digitsMaxForPad(pad, width uint8) uint64 {
	if pad != 0 && uint64(width) > 20 {
		return uint64(width)
	}
	return 20
}

func (d *CompactPrimaryScanDecoder) appendCachedArithmeticKey(dst []byte, value int64) ([]byte, bool) {
	need := len(d.keyPrefix) + int(digitsMaxForPad(boolByte(d.keyPad), d.keyWidth)) + len(d.keySuffix)
	start := len(dst)
	if cap(dst)-start < need {
		grown := make([]byte, start, max(cap(dst)*2, start+need))
		copy(grown, dst[:start])
		dst = grown
	}
	out := dst[:start+need]
	pos := start
	pos += compactprimary.ScanBlitBytes(out[pos:], d.keyPrefix)
	var ok bool
	if pos, ok = compactprimary.ScanAppendPaddedUint(out, pos, value, boolByte(d.keyPad), d.keyWidth); !ok {
		return out[:start], false
	}
	pos += compactprimary.ScanBlitBytes(out[pos:], d.keySuffix)
	return out[:pos], true
}

func boolByte(b bool) uint8 {
	if b {
		return 1
	}
	return 0
}

func (d *CompactPrimaryScanDecoder) advanceFixedHoleStates(shape, row, ordinal int) bool {
	meta := &d.shapes[shape]
	firstStream := int(meta.first)
	for hole := range int(meta.holes) {
		streamAt := firstStream + hole
		sv := &d.streamView[streamAt]
		coord := ordinal
		if d.streamFast[streamAt].kind == scanHoleRankAffine {
			coord = row
		}
		if coord < 0 || coord >= sv.Count() {
			return false
		}
		d.streams[streamAt].SetNext(coord + 1)
	}
	return true
}

// SkipValue advances sequential stream state for row without rendering JSON.
func (d *CompactPrimaryScanDecoder) SkipValue(
	v *CompactPrimaryStripeView,
	bucket BucketID,
	row, shape, ordinal int,
) bool {
	if d == nil || v == nil {
		return true
	}
	if d.prepared && d.bucket == bucket &&
		d.generation == v.header.Generation && row <= d.lastRow {
		d.prepared = false
	}
	d.Prepare(v, bucket)
	if !d.supported || shape < 0 || shape >= v.shapeCount {
		var discard [256]byte
		_, ok := d.AppendValue(discard[:0], v, bucket, row, shape, ordinal)
		return ok
	}
	if d.shapeMaxRow[shape] != 0 {
		d.lastRow = row
		return d.advanceFixedHoleStates(shape, row, ordinal)
	}
	if v.HasVCC1() {
		d.lastRow = row
		return true
	}
	var discard [256]byte
	_, ok := d.AppendValue(discard[:0], v, bucket, row, shape, ordinal)
	return ok
}

func (d *CompactPrimaryScanDecoder) appendDictionaryFragment(
	dst []byte,
	streamAt int,
	row int,
) ([]byte, bool) {
	v := &d.streamView[streamAt]
	s := &d.streams[streamAt]
	if row != s.Next() {
		s.Seek(v, row)
		if row != s.Next() {
			return dst, false
		}
	}
	plan := d.streamPlan[streamAt]
	first := int(plan.dictionaryFirst)
	width := int(v.Width())
	reservoir := uint64(s.Value())
	available := s.Bit()
	cursor := s.Cursor()
	data := v.Data()
	for available < width {
		reservoir |= uint64(data[cursor]) << uint(available)
		cursor++
		available += 8
	}
	id := 0
	if width != 0 {
		id = int(reservoir & (uint64(1)<<uint(width) - 1))
	}
	start, end := int(d.dictionary[first+id]), int(d.dictionary[first+id+1])
	reservoir >>= uint(width)
	available -= width
	s.SetValue(int64(reservoir))
	s.SetBit(available)
	s.SetCursor(cursor)
	s.SetNext(s.Next() + 1)
	fragmentLen := end - start
	if fragmentLen <= 16 && cap(dst)-len(dst) >= 16 {
		at := len(dst)
		dst = dst[:at+16]
		*(*[16]byte)(dst[at:]) = *(*[16]byte)(d.fragments[start:])
		return dst[:at+fragmentLen], true
	}
	return append(dst, d.fragments[start:end]...), true
}
