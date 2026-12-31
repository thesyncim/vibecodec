package compactstream

import (
	"encoding/binary"
	"math/bits"
	"slices"

	"github.com/thesyncim/vibemem/memlife"
)

// Only independent holes can serve as bases. Offsets survive growth of
// the two flat buffers without keeping retired backing arrays alive.
// The wire limits the directory to 16 holes of at most 4,096 rows each.
type vccBase struct {
	start     uint32
	rows      uint16
	dictCount uint16
	date      bool
}

type vccShapeScratch struct {
	bases   [vccMaxRefHoles]vccBase
	numbers []int64
	codes   []uint32

	fdCounts     []uint32
	fdWinner     []uint32
	fdBestWinner []uint32
	fdBuf        []byte
	deltaBuf     []byte
}

const maxShapeValues = vccMaxRefHoles * MaxStripeRows

// Grow only the committed prefix. A generic append can overshoot the
// retention bound on the last hole and force a new allocation every shape.
func reserveShapeTail[T int64 | uint32](prefix []T, rows int) []T {
	need := len(prefix) + rows
	if need <= cap(prefix) {
		return prefix
	}
	dst := make([]T, len(prefix), min(maxShapeValues, max(need, 2*cap(prefix))))
	copy(dst, prefix)
	return dst
}

func (s *vccShapeScratch) reset() {
	clear(s.bases[:])
	s.numbers = memlife.ReuseCap(s.numbers, maxShapeValues)
	s.codes = memlife.ReuseCap(s.codes, maxShapeValues)
}

func (b vccBase) numbers(s *vccShapeScratch) []int64 {
	end := int(b.start) + int(b.rows)
	return s.numbers[b.start:end:end]
}

func (b vccBase) codes(s *vccShapeScratch) []uint32 {
	end := int(b.start) + int(b.rows)
	return s.codes[b.start:end:end]
}

// isVCCIntBaseKind reports stream kinds eligible as a base/target for cross-column int delta.
func isVCCIntBaseKind(kind uint8) bool {
	return kind == compactStreamFOR || kind == compactStreamDelta || kind == compactStreamDeltaPack
}

// decodeStreamIntValuesInto extracts all row integer values from a FOR/Delta/DeltaPack
// encoding directly into dst[:count]. Returns false for any non-matching kind.
func decodeStreamIntValuesInto(dst []int64, e compactStreamEncoding) bool {
	n := e.count
	if len(dst) < n || n < 0 {
		return false
	}
	switch e.kind {
	case compactStreamFOR:
		if e.width > 64 || len(e.data) < 8+vccPackedBytes(n, e.width) {
			return false
		}
		base := int64(binary.LittleEndian.Uint64(e.data))
		packed := e.data[8:]
		w := int(e.width)
		if w == 0 {
			for i := range n {
				dst[i] = base
			}
			return true
		}
		for i := range n {
			dst[i] = base + int64(compactReadBits(packed, i*w, w))
		}
		return true
	case compactStreamDelta:
		var val int64
		cursor := 0
		for i := range n {
			if i%compactStreamRestart == 0 {
				block := i / compactStreamRestart
				at := block * 4
				if len(e.data)-at < 4 {
					return false
				}
				cursor = int(binary.LittleEndian.Uint32(e.data[at:]))
				if cursor < 0 || len(e.data)-cursor < 8 {
					return false
				}
				val = int64(binary.LittleEndian.Uint64(e.data[cursor:]))
				cursor += 8
			} else {
				u, sz, ok := readCompactUvarint(e.data[cursor:])
				if !ok {
					return false
				}
				cursor += sz
				val += int64(u>>1) ^ -int64(u&1)
			}
			dst[i] = val
		}
		return true
	case compactStreamDeltaPack:
		var val int64
		cursor := 0
		w := 0
		for i := range n {
			if i%compactStreamRestart == 0 {
				block := i / compactStreamRestart
				at := block * 4
				if len(e.data)-at < 4 {
					return false
				}
				cursor = int(binary.LittleEndian.Uint32(e.data[at:]))
				if cursor < 0 || len(e.data)-cursor < 9 {
					return false
				}
				val = int64(binary.LittleEndian.Uint64(e.data[cursor:]))
				w = int(e.data[cursor+8])
				cursor += 9
				if w > 64 || len(e.data)-cursor < vccPackedBytes(min(compactStreamRestart, n-i)-1, uint8(w)) {
					return false
				}
			} else {
				within := i%compactStreamRestart - 1
				u := compactReadBits(e.data[cursor:], within*w, w)
				val += int64(u>>1) ^ -int64(u&1)
			}
			dst[i] = val
		}
		return true
	}
	return false
}

// decodeStreamDateValuesInto extracts day ordinals from a compactStreamDate encoding.
func decodeStreamDateValuesInto(dst []int64, e compactStreamEncoding) bool {
	if e.kind != compactStreamDate || e.width > 32 || len(e.data) < 4+vccPackedBytes(e.count, e.width) || len(dst) < e.count {
		return false
	}
	base := int64(int32(binary.LittleEndian.Uint32(e.data)))
	packed := e.data[4:]
	w := int(e.width)
	for i := range e.count {
		if w == 0 {
			dst[i] = base
		} else {
			dst[i] = base + int64(compactReadBits(packed, i*w, w))
		}
	}
	return true
}

// decodeStreamDictIDsInto extracts dictionary code IDs from a compactStreamDictionary encoding.
func decodeStreamDictIDsInto(dst []uint32, e compactStreamEncoding) bool {
	if e.kind != compactStreamDictionary || len(e.dict) == 0 || e.width > 16 || len(e.data) < vccPackedBytes(e.count, e.width) || len(dst) < e.count {
		return false
	}
	w := int(e.width)
	for i := range e.count {
		if w == 0 {
			dst[i] = 0
		} else {
			dst[i] = uint32(compactReadBits(e.data, i*w, w))
			if int(dst[i]) >= len(e.dict) {
				return false
			}
		}
	}
	return true
}

// vccCrossDeltaPackedBytes delegates to vccPackedBytes (kept for callers outside this file).
func vccCrossDeltaPackedBytes(rows int, bw uint8) int {
	return vccPackedBytes(rows, bw)
}

// tryEncodeCompactCrossDelta searches prior candidate base holes and returns the
// strictly smallest compactStreamCrossDelta encoding when it beats indepBytes.
func (s *vccShapeScratch) tryEncodeCompactCrossDelta(
	colVals []int64,
	hole int,
	isDate bool,
	indepBytes int,
) (compactStreamEncoding, bool) {
	n := len(colVals)
	if n < vccMinShapeRows || n > MaxStripeRows || hole == 0 {
		return compactStreamEncoding{}, false
	}
	maxPayload := indepBytes - compactStreamHeader - 1 // strictly smaller total encoded bytes
	if maxPayload < vccCrossDeltaHdrBytes {
		return compactStreamEncoding{}, false
	}
	maxExc := n / 4
	maxBWCap := uint8(64)
	if isDate {
		maxBWCap = 32
	}

	bestRef := -1
	bestBytes := maxPayload + 1
	bestBW := uint8(0)
	bestMinD := int64(0)
	bestExcCount := 0

	evalCandidate := func(rIdx int, colA []int64, baseD int64) {
		var hist [65]int
		for i := range n {
			u := uint64((colVals[i] - colA[i]) - baseD)
			hist[bits.Len64(u)]++
		}
		above := n
		for bw := uint8(0); bw <= maxBWCap; bw++ {
			above -= hist[bw]
			if above > maxExc {
				continue
			}
			total := vccCrossDeltaHdrBytes + vccCrossDeltaPackedBytes(n, bw) + above*vccCrossDeltaExcBytes
			if total < bestBytes {
				bestBytes = total
				bestRef = rIdx
				bestBW = bw
				bestMinD = baseD
				bestExcCount = above
			}
		}
	}

	for rIdx, ref := range s.bases[:hole] {
		if int(ref.rows) != n || ref.dictCount != 0 || ref.date != isDate {
			continue
		}
		colA := ref.numbers(s)
		minD := colVals[0] - colA[0]
		for i := 1; i < n; i++ {
			if d := colVals[i] - colA[i]; d < minD {
				minD = d
			}
		}
		evalCandidate(rIdx, colA, minD)
		// Guard against a rare huge negative outlier poisoning minD (e.g.
		// MinInt64 wraparound): also test a robust anchor from the middle
		// sample when exceptions are allowed and minD isn't already optimal.
		if maxExc > 0 && n >= 8 && !(bestRef == rIdx && bestExcCount == 0 && bestBW == 0) {
			var samp [5]int64
			samp[0] = colVals[1] - colA[1]
			samp[1] = colVals[n/4] - colA[n/4]
			samp[2] = colVals[n/2] - colA[n/2]
			samp[3] = colVals[(3*n)/4] - colA[(3*n)/4]
			samp[4] = colVals[n-2] - colA[n-2]
			// Sort 5 elements (tiny insertion sort) and anchor at second-smallest - 128.
			for a := 1; a < 5; a++ {
				v := samp[a]
				b := a - 1
				for b >= 0 && samp[b] > v {
					samp[b+1] = samp[b]
					b--
				}
				samp[b+1] = v
			}
			for _, alt := range [2]int64{samp[1], samp[1] - 128} {
				if alt != minD {
					evalCandidate(rIdx, colA, alt)
				}
			}
		}
	}
	if bestRef < 0 {
		return compactStreamEncoding{}, false
	}

	// Materialize winning cross-delta payload into reusable s.deltaBuf.
	colA := s.bases[bestRef].numbers(s)
	refHole := uint16(bestRef)
	packedLen := vccCrossDeltaPackedBytes(n, bestBW)
	s.deltaBuf = slices.Grow(s.deltaBuf[:0], bestBytes)[:bestBytes]
	clear(s.deltaBuf[:bestBytes])

	binary.LittleEndian.PutUint16(s.deltaBuf[0:], refHole)
	s.deltaBuf[2] = bestBW
	var flags uint8
	if isDate {
		flags = vccStreamFlagDate
	}
	s.deltaBuf[3] = flags
	binary.LittleEndian.PutUint64(s.deltaBuf[4:], uint64(bestMinD))
	binary.LittleEndian.PutUint32(s.deltaBuf[12:], uint32(bestExcCount))

	packed := s.deltaBuf[vccCrossDeltaHdrBytes : vccCrossDeltaHdrBytes+packedLen]
	excDst := s.deltaBuf[vccCrossDeltaHdrBytes+packedLen:]
	var bwMask uint64
	if bestBW == 64 {
		bwMask = ^uint64(0)
	} else if bestBW != 0 {
		bwMask = uint64(1)<<uint(bestBW) - 1
	}
	excAt := 0
	for i := range n {
		u := uint64((colVals[i] - colA[i]) - bestMinD)
		if u > bwMask {
			off := excAt * vccCrossDeltaExcBytes
			binary.LittleEndian.PutUint16(excDst[off:], uint16(i))
			binary.LittleEndian.PutUint64(excDst[off+2:], uint64(colVals[i]))
			excAt++
			u = 0
		}
		if bestBW != 0 && u != 0 {
			compactPutBits(packed, i*int(bestBW), int(bestBW), u)
		}
	}
	if excAt != bestExcCount {
		return compactStreamEncoding{}, false
	}
	return compactStreamEncoding{
		kind:  compactStreamCrossDelta,
		count: n,
		data:  s.deltaBuf[:bestBytes],
	}, true
}

// tryEncodeCompactCrossFD checks prior dictionary holes in the same shape and
// returns a compactStreamCrossFD encoding reusing indep's dictionary slice ONLY
// when total serialized bytes are strictly smaller than indepBytes.
func (s *vccShapeScratch) tryEncodeCompactCrossFD(
	hole int,
	indep compactStreamEncoding,
	colIDs []uint32,
	indepBytes int,
) (compactStreamEncoding, bool) {
	n := len(colIDs)
	colDictCount := len(indep.dict)
	if n < vccMinShapeRows || n > MaxStripeRows ||
		colDictCount == 0 || colDictCount > 65535 || hole == 0 {
		return compactStreamEncoding{}, false
	}
	dictHeaderBytes := compactStreamHeader + colDictCount*2
	for _, entry := range indep.dict {
		dictHeaderBytes += len(entry)
	}
	maxPayload := indepBytes - dictHeaderBytes - 1 // strictly smaller total encoded bytes
	if maxPayload < vccCrossFDHdrBytes {
		return compactStreamEncoding{}, false
	}
	mapWidth := 1
	if colDictCount > 256 {
		mapWidth = 2
	}
	maxExc := (n * DefaultVFDMaxExcPct) / 100
	if maxExc >= n {
		maxExc = n - 1
	}

	bestRef := -1
	bestBytes := maxPayload + 1
	bestExcCount := 0

	for rIdx, ref := range s.bases[:hole] {
		if ref.dictCount == 0 || int(ref.rows) != n {
			continue
		}
		refDictCount := int(ref.dictCount)
		// Reject if map table alone can't beat independent encoding.
		if vccCrossFDHdrBytes+refDictCount*mapWidth >= bestBytes {
			continue
		}
		refIDs := ref.codes(s)
		// For each refCode, find its modal (most frequent) colB dict code.
		excCount, ok := s.computeFDModalMap(refIDs, colIDs, refDictCount, colDictCount, maxExc)
		if !ok {
			continue
		}
		total := vccCrossFDHdrBytes + refDictCount*mapWidth + excCount*(2+mapWidth)
		if total < bestBytes {
			bestBytes = total
			bestRef = rIdx
			bestExcCount = excCount
			// Preserve the winning map via slice swap to avoid recomputing it.
			s.fdWinner, s.fdBestWinner = s.fdBestWinner, s.fdWinner
		}
	}
	if bestRef < 0 {
		return compactStreamEncoding{}, false
	}

	refHole := uint16(bestRef)
	refDictCount := int(s.bases[bestRef].dictCount)
	refIDs := s.bases[bestRef].codes(s)
	bestWinner := s.fdBestWinner[:refDictCount]

	s.fdBuf = slices.Grow(s.fdBuf[:0], bestBytes)[:bestBytes]
	clear(s.fdBuf[:bestBytes])
	binary.LittleEndian.PutUint16(s.fdBuf[0:], refHole)
	binary.LittleEndian.PutUint16(s.fdBuf[2:], uint16(refDictCount))
	binary.LittleEndian.PutUint16(s.fdBuf[4:], uint16(bestExcCount))
	s.fdBuf[6] = byte(mapWidth)
	s.fdBuf[7] = 0

	mapDst := s.fdBuf[vccCrossFDHdrBytes : vccCrossFDHdrBytes+refDictCount*mapWidth]
	for a := range refDictCount {
		if mapWidth == 1 {
			mapDst[a] = byte(bestWinner[a])
		} else {
			binary.LittleEndian.PutUint16(mapDst[a*2:], uint16(bestWinner[a]))
		}
	}
	excDst := s.fdBuf[vccCrossFDHdrBytes+refDictCount*mapWidth:]
	stride := 2 + mapWidth
	excAt := 0
	for i := range n {
		want := bestWinner[refIDs[i]]
		if colIDs[i] != want {
			off := excAt * stride
			binary.LittleEndian.PutUint16(excDst[off:], uint16(i))
			if mapWidth == 1 {
				excDst[off+2] = byte(colIDs[i])
			} else {
				binary.LittleEndian.PutUint16(excDst[off+2:], uint16(colIDs[i]))
			}
			excAt++
		}
	}
	if excAt != bestExcCount {
		return compactStreamEncoding{}, false
	}
	return compactStreamEncoding{
		kind:  compactStreamCrossFD,
		count: n,
		dict:  indep.dict,
		data:  s.fdBuf[:bestBytes],
	}, true
}

// computeFDModalMap finds the majority colB code for each refCode in a single
// pass over refIDs/colIDs (O(N + R*C), 0 allocs warm). Transitions lazily from
// the pure-FD fast path into the flat count table on the first conflict so
// pure FDs never touch fdCounts and non-pure FDs never re-scan rows 0..i-1.
func (s *vccShapeScratch) computeFDModalMap(refIDs, colIDs []uint32, refC, colC, maxExc int) (int, bool) {
	if cap(s.fdWinner) < refC {
		s.fdWinner = make([]uint32, refC)
	}
	winner := s.fdWinner[:refC]
	const sentinel = ^uint32(0)
	for a := range refC {
		winner[a] = sentinel
	}
	var counts []uint32
	tableLen := uint64(refC) * uint64(colC)
	for i, a := range refIDs {
		b := colIDs[i]
		if int(a) >= refC || int(b) >= colC {
			return 0, false
		}
		if counts != nil {
			counts[int(a)*colC+int(b)]++
			continue
		}
		if winner[a] == sentinel {
			winner[a] = b
			continue
		}
		if winner[a] == b {
			continue
		}
		// First conflict: bail if table exceeds bound or maxExc == 0.
		if maxExc == 0 || tableLen > 65536 {
			return 0, false
		}
		if uint64(cap(s.fdCounts)) < tableLen {
			s.fdCounts = make([]uint32, tableLen)
		}
		counts = s.fdCounts[:tableLen]
		clear(counts)
		// Every earlier row j < i agreed with winner[refIDs[j]].
		for _, prevA := range refIDs[:i] {
			counts[int(prevA)*colC+int(winner[prevA])]++
		}
		counts[int(a)*colC+int(b)]++
	}
	if counts == nil {
		for a := range refC {
			if winner[a] == sentinel {
				winner[a] = 0
			}
		}
		return 0, true
	}
	excCount := 0
	for a := range refC {
		row := counts[a*colC : (a+1)*colC]
		bestB := uint32(0)
		bestFreq := uint32(0)
		total := uint32(0)
		for b, freq := range row {
			total += freq
			if freq > bestFreq {
				bestFreq = freq
				bestB = uint32(b)
			}
		}
		winner[a] = bestB
		excCount += int(total - bestFreq)
		if excCount > maxExc {
			return 0, false
		}
	}
	return excCount, true
}

// maybeEncodeShapeVCC1 checks whether an already-encoded hole stream can be
// replaced by a strictly smaller compactStreamCrossDelta or compactStreamCrossFD.
// Leaves indep untouched and records eligible base holes into s.
func (s *vccShapeScratch) maybeEncodeShapeVCC1(hole int, indep compactStreamEncoding) (compactStreamEncoding, bool) {
	n := indep.count
	if hole < 0 || hole >= len(s.bases) || n < vccMinShapeRows || n > MaxStripeRows || s.bases[hole].rows != 0 {
		return indep, false
	}
	// The trial owns only the tail. A rejected decode or a successful
	// cross-reference leaves that space available for the next column.
	switch {
	case isVCCIntBaseKind(indep.kind), indep.kind == compactStreamDate:
		start := len(s.numbers)
		s.numbers = reserveShapeTail(s.numbers, n)
		values := s.numbers[start : start+n : start+n]
		date := indep.kind == compactStreamDate
		if date {
			if !decodeStreamDateValuesInto(values, indep) {
				return indep, false
			}
		} else if !decodeStreamIntValuesInto(values, indep) {
			return indep, false
		}
		if enc, used := s.tryEncodeCompactCrossDelta(values, hole, date, indep.encodedBytes()); used {
			return enc, true
		}
		s.numbers = s.numbers[:start+n]
		s.bases[hole] = vccBase{start: uint32(start), rows: uint16(n), date: date}
	case indep.kind == compactStreamDictionary && len(indep.dict) > 0 && len(indep.dict) <= 65535:
		start := len(s.codes)
		s.codes = reserveShapeTail(s.codes, n)
		ids := s.codes[start : start+n : start+n]
		if !decodeStreamDictIDsInto(ids, indep) {
			return indep, false
		}
		if enc, used := s.tryEncodeCompactCrossFD(hole, indep, ids, indep.encodedBytes()); used {
			return enc, true
		}
		s.codes = s.codes[:start+n]
		s.bases[hole] = vccBase{start: uint32(start), rows: uint16(n), dictCount: uint16(len(indep.dict))}
	}
	return indep, false
}
