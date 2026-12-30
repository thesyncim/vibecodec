package columnbatch

import (
	"encoding/binary"
	"math/bits"
)

// CompressedOpScratch owns reusable, pointer-free scratch buffers for
// zero-decompress operators so steady-state execution achieves 0 allocs/op.
// Not safe for concurrent use by multiple goroutines.
type CompressedOpScratch struct {
	i64       []int64
	f64       []float64
	u32       []uint32
	u32b      []uint32
	dictOffs  []uint32
	dictOffsB []uint32
	hashTab   []uint64
	// Time bucket aggregation state.
	bucketKeys []int64
	bucketCnts []uint64
	bucketTab  []uint64
	// Join state (CSR build-side row index).
	joinCounts  []uint32
	joinOffsets []uint32
	joinCursor  []uint32
	joinRows    []uint32
	codeMap     EncodedDictCodeMap
	// Group-by state indexed directly by integer dictionary code.
	grpCounts []uint64
	grpI64    []int64
	grpF64    []float64
	grpSeen   []uint32
	grpGen    uint32
	// Reusable template decode scratch (no per-call heap allocations).
	tmpBytes   []byte
	tplMatches []bool
	// Reusable small-dim join lookup buffers (0 allocs warm).
	joinDimOff []uint32
	joinDimCnt []uint32
	joinDimIdx []uint32
	// Scratch for FSST/LIKE literal parsing and compressed-domain symbol DFA.
	kmpLPS  []int
	fsstDFA []uint8
	// Reusable wide-stripe chunk decode scratch.
	wideBatch     Batch
	wideCol       Column
	matchBits     [MaxDictEntries / 64]uint64
	topKRows      []uint32
	topKI64       []int64
	topKF64       []float64
	topKNulls     []uint8
	topKRanks     []uint32
	topKHeapRanks []uint32
	topKOrder     []uint32
}

func growScratch[T any](buf []T, n int) []T {
	if cap(buf) < n {
		return make([]T, n)
	}
	return buf[:n]
}

func (sc *CompressedOpScratch) ensureI64(n int) []int64 {
	sc.i64 = growScratch(sc.i64, n)
	return sc.i64
}

func (sc *CompressedOpScratch) ensureF64(n int) []float64 {
	sc.f64 = growScratch(sc.f64, n)
	return sc.f64
}

func (sc *CompressedOpScratch) ensureU32(n int) []uint32 {
	sc.u32 = growScratch(sc.u32, n)
	return sc.u32
}

func (sc *CompressedOpScratch) ensureU32b(n int) []uint32 {
	sc.u32b = growScratch(sc.u32b, n)
	return sc.u32b
}

func (sc *CompressedOpScratch) ensureHashTab(minSlots int) []uint64 {
	size := 16
	for size < minSlots {
		size <<= 1
	}
	if cap(sc.hashTab) < size {
		sc.hashTab = make([]uint64, size)
	} else {
		sc.hashTab = sc.hashTab[:size]
		clear(sc.hashTab)
	}
	return sc.hashTab
}

// stripeColInfo locates a single column inside a validated standard or wide VCSB stripe.
type stripeColInfo struct {
	rows     int
	colType  ColType
	enc      Encoding
	colFlags uint8
	scale    int8
	hasNulls bool
	allNull  bool
	nullData []byte // raw LE uint64 words when hasNulls && !allNull
	data     []byte // encoding payload after optional null bitset
}

func (ci *stripeColInfo) isNull(row int) bool {
	if ci.allNull {
		return true
	}
	if !ci.hasNulls {
		return false
	}
	w := row >> 6
	word := binary.LittleEndian.Uint64(ci.nullData[w*8 : w*8+8])
	return (word>>(uint(row)&63))&1 != 0
}

func (ci *stripeColInfo) nullWord(blockIdx, blockRows int) uint64 {
	if ci.allNull {
		if blockRows >= 64 {
			return ^uint64(0)
		}
		return (uint64(1) << uint(blockRows)) - 1
	}
	if !ci.hasNulls {
		return 0
	}
	word := binary.LittleEndian.Uint64(ci.nullData[blockIdx*8 : blockIdx*8+8])
	if blockRows < 64 {
		word &= (uint64(1) << uint(blockRows)) - 1
	}
	return word
}

// colInfoFromSpan builds validated stripeColInfo from a parsed column span.
func colInfoFromSpan(src []byte, sp *stripeColSpan, rows int) (stripeColInfo, error) {
	payload := src[sp.payloadStart:sp.payloadEnd]
	ci := stripeColInfo{
		rows:     rows,
		colType:  sp.colType,
		enc:      sp.enc,
		colFlags: sp.colFlags,
		scale:    sp.scale,
		data:     payload,
	}
	if rows > 0 {
		switch sp.colFlags {
		case colFlagAllNull:
			ci.hasNulls = true
			ci.allNull = true
		case 0:
			nb := NullWords(rows) * 8
			if len(payload) < nb {
				return ci, ErrCorruptStream
			}
			ci.hasNulls = true
			ci.nullData = payload[:nb]
			ci.data = payload[nb:]
		}
	}
	return ci, nil
}

// parseStripeColEntry parses and validates one column frame starting at pos.
func parseStripeColEntry(src []byte, pos, rows int) (stripeColInfo, int, error) {
	sp, next, err := parseStripeColSpan(src, pos)
	if err != nil {
		return stripeColInfo{}, 0, err
	}
	ci, err := colInfoFromSpan(src, &sp, rows)
	if err != nil {
		return ci, 0, err
	}
	return ci, next, nil
}

// locateStripeCol validates the VCSB header, CRC32C, and column framing, returning
// the parsed metadata and payload slice for colIdx without heap allocations.
func locateStripeCol(src []byte, colIdx int) (stripeColInfo, error) {
	var out stripeColInfo
	if colIdx < 0 {
		return out, ErrBoundsExceeded
	}
	numCols, rows, err := parseStripeHeader(src, true, true)
	if err != nil {
		return out, err
	}
	if colIdx >= numCols {
		return out, ErrBoundsExceeded
	}
	pos := stripeHeaderSize
	for i := 0; i < numCols; i++ {
		ci, nextPos, err := parseStripeColEntry(src, pos, rows)
		if err != nil {
			return out, err
		}
		if i == colIdx {
			out = ci
		}
		pos = nextPos
	}
	if pos != len(src) {
		return out, ErrCorruptStream
	}
	return out, nil
}

func locateStripeColsMulti(src []byte, colIdxs []int, dst []stripeColInfo) error {
	numCols, rows, err := parseStripeHeader(src, true, true)
	if err != nil {
		return err
	}
	for _, ci := range colIdxs {
		if ci < 0 || ci >= numCols {
			return ErrBoundsExceeded
		}
	}
	pos := stripeHeaderSize
	for i := 0; i < numCols; i++ {
		ci, nextPos, err := parseStripeColEntry(src, pos, rows)
		if err != nil {
			return err
		}
		for k, target := range colIdxs {
			if target == i {
				dst[k] = ci
			}
		}
		pos = nextPos
	}
	if pos != len(src) {
		return ErrCorruptStream
	}
	return nil
}

// VerifiedStripe caches validated VCSB header, backing slice, and column
// metadata/spans after ONE CRC32C check so multi-predicate, decode, and join
// operators validate each immutable stripe exactly once.
type VerifiedStripe struct {
	src   []byte
	rows  int
	cols  []stripeColInfo
	spans []stripeColSpan
}

// OpenVerifiedStripe validates magic, version, flags, bounds, column framing,
// and CRC32C once, populating dst for zero-CRC reuse across predicates, decode,
// and joins.
func OpenVerifiedStripe(src []byte, dst *VerifiedStripe) error {
	if dst == nil {
		return ErrInvalidBatch
	}
	numCols, rows, err := parseStripeHeader(src, true, true)
	if err != nil {
		return err
	}
	dst.cols = growScratch(dst.cols, numCols)
	dst.spans = growScratch(dst.spans, numCols)
	pos := stripeHeaderSize
	for i := 0; i < numCols; i++ {
		sp, next, err := parseStripeColSpan(src, pos)
		if err != nil {
			return err
		}
		ci, err := colInfoFromSpan(src, &sp, rows)
		if err != nil {
			return err
		}
		dst.spans[i] = sp
		dst.cols[i] = ci
		pos = next
	}
	if pos != len(src) {
		return ErrCorruptStream
	}
	dst.src = src
	dst.rows = rows
	return nil
}

// SourceBytes returns the immutable backing slice bound to this VerifiedStripe.
func (vs *VerifiedStripe) SourceBytes() []byte { return vs.src }

// ColLayout returns the physical encoding, column type, null flags, and data
// payload slice for colIdx without re-validating CRC32C.
func (vs *VerifiedStripe) ColLayout(colIdx int) (enc Encoding, colType ColType, hasNulls, allNull bool, data []byte, ok bool) {
	if colIdx < 0 || colIdx >= len(vs.cols) {
		return 0, 0, false, false, nil, false
	}
	ci := &vs.cols[colIdx]
	return ci.enc, ci.colType, ci.hasNulls, ci.allNull, ci.data, true
}

// Rows returns the row count of the verified stripe.
func (vs *VerifiedStripe) Rows() int { return vs.rows }

// ColType returns the ColType of column colIdx (or 0 if out of range).
func (vs *VerifiedStripe) ColType(colIdx int) ColType {
	if colIdx < 0 || colIdx >= len(vs.cols) {
		return 0
	}
	return vs.cols[colIdx].colType
}

// RawFORView borrows the validated, zero-copy payload of a Frame-of-Reference
// (EncDeltaFOR sub-mode 0) TypeInt64 column inside a VerifiedStripe.
type RawFORView struct {
	Rows     int
	Base     int64
	BitWidth uint8
	Packed   []byte
	HasNulls bool
	AllNull  bool
	NullData []byte
}

// RawALPView borrows the validated, zero-copy payload of a Frame-of-Reference
// Adaptive Lossless Floating-Point (EncALP mode 0) TypeFloat64 column inside a
// VerifiedStripe.
type RawALPView struct {
	Rows     int
	Exp      uint8
	Fac      uint8
	Scale    float64
	Base     int64
	BitWidth uint8
	Packed   []byte
	ExcCount int
	HasNulls bool
	AllNull  bool
	NullData []byte
}

// RawFORCol returns a zero-copy RawFORView for column colIdx when it is a
// non-all-null TypeInt64 column encoded with EncDeltaFOR sub-mode 0 (pure FOR).
func (vs *VerifiedStripe) RawFORCol(colIdx int) (RawFORView, bool) {
	if colIdx < 0 || colIdx >= len(vs.cols) {
		return RawFORView{}, false
	}
	ci := &vs.cols[colIdx]
	if ci.colType != TypeInt64 || ci.enc != EncDeltaFOR || ci.allNull || len(ci.data) < 10 {
		return RawFORView{}, false
	}
	if ci.data[0] != 0 { // mode 0 = FOR (mode 1 = DeltaFOR)
		return RawFORView{}, false
	}
	bw := ci.data[1]
	if bw > 64 {
		return RawFORView{}, false
	}
	packed := ci.data[10:]
	if len(packed) != packedByteLen(ci.rows, int(bw)) {
		return RawFORView{}, false
	}
	return RawFORView{
		Rows:     ci.rows,
		Base:     int64(binary.LittleEndian.Uint64(ci.data[2:10])),
		BitWidth: bw,
		Packed:   packed,
		HasNulls: ci.hasNulls,
		AllNull:  ci.allNull,
		NullData: ci.nullData,
	}, true
}

// RawALPCol returns a zero-copy RawALPView for column colIdx when it is a
// non-all-null TypeFloat64 column encoded with EncALP mode 0 (FOR mantissas).
func (vs *VerifiedStripe) RawALPCol(colIdx int) (RawALPView, bool) {
	if colIdx < 0 || colIdx >= len(vs.cols) {
		return RawALPView{}, false
	}
	ci := &vs.cols[colIdx]
	if ci.colType != TypeFloat64 || ci.enc != EncALP || ci.allNull {
		return RawALPView{}, false
	}
	m, err := parseALPMeta(ci.data, ci.rows)
	if err != nil || m.mode != 0 || m.bw > 64 {
		return RawALPView{}, false
	}
	return RawALPView{
		Rows:     ci.rows,
		Exp:      m.exp,
		Fac:      m.fac,
		Scale:    alpPow10[m.fac] / alpPow10[m.exp],
		Base:     m.minM,
		BitWidth: uint8(m.bw),
		Packed:   m.packed,
		ExcCount: m.excCount,
		HasNulls: ci.hasNulls,
		AllNull:  ci.allNull,
		NullData: ci.nullData,
	}, true
}

// DecodeNullWordsInto decodes little-endian 64-bit NULL bitmap words from
// nullData into dst (reusing capacity for 0 allocs warm) and returns the slice.
func DecodeNullWordsInto(dst []uint64, nullData []byte, rows int) []uint64 {
	words := NullWords(rows)
	if words == 0 || len(nullData) < words*8 {
		return dst[:0]
	}
	dst = growScratch(dst, words)
	for i := range words {
		dst[i] = binary.LittleEndian.Uint64(nullData[i*8 : i*8+8])
	}
	return dst
}

// RawDoDView borrows the validated payload of an EncDoD TypeInt64 column inside
// a VerifiedStripe for O(1) mini-block min/max pruning and direct 64-row
// mini-block decoding without re-running CRC32C.
type RawDoDView struct {
	Rows        int
	NumBlocks   int
	HasNulls    bool
	blocksStart int
	data        []byte
	nullData    []byte
}

// RawDoDCol returns a zero-copy RawDoDView for column colIdx when it is a
// non-all-null TypeInt64 column encoded with EncDoD.
func (vs *VerifiedStripe) RawDoDCol(colIdx int) (RawDoDView, bool) {
	if colIdx < 0 || colIdx >= len(vs.cols) {
		return RawDoDView{}, false
	}
	ci := &vs.cols[colIdx]
	if ci.colType != TypeInt64 || ci.enc != EncDoD || ci.allNull {
		return RawDoDView{}, false
	}
	numBlocks, blocksStart, err := validateDoDHeader(ci.data, ci.rows)
	if err != nil {
		return RawDoDView{}, false
	}
	if ci.hasNulls && len(ci.nullData) < NullWords(ci.rows)*8 {
		return RawDoDView{}, false
	}
	return RawDoDView{
		Rows:        ci.rows,
		NumBlocks:   numBlocks,
		HasNulls:    ci.hasNulls,
		blocksStart: blocksStart,
		data:        ci.data,
		nullData:    ci.nullData,
	}, true
}

// BlockNullWord returns the 64-bit NULL mask for mini-block b (1 = NULL).
func (v *RawDoDView) BlockNullWord(b int) uint64 {
	if !v.HasNulls || b < 0 || b >= v.NumBlocks {
		return 0
	}
	nw := binary.LittleEndian.Uint64(v.nullData[b*8 : b*8+8])
	bRows := min(v.Rows-(b<<6), dodMiniBlockRows)
	if bRows < 64 {
		nw &= (uint64(1) << uint(bRows)) - 1
	}
	return nw
}

// BlockHeader reads mini-block b's row span, exact non-null min/max, and
// all-null status in O(1) without decoding its bitstream.
func (v *RawDoDView) BlockHeader(b int) (rowStart, blockRows int, minVal, maxVal int64, allNull bool, err error) {
	if b < 0 || b >= v.NumBlocks {
		return 0, 0, 0, 0, false, ErrBoundsExceeded
	}
	blockData, err := dodBlockSlice(v.data, v.NumBlocks, v.blocksStart, b)
	if err != nil {
		return 0, 0, 0, 0, false, err
	}
	rowStart = b << 6
	blockRows = min(v.Rows-rowStart, dodMiniBlockRows)
	validMask := ^uint64(0)
	if blockRows < 64 {
		validMask = (uint64(1) << uint(blockRows)) - 1
	}
	validMask &^= v.BlockNullWord(b)
	if validMask == 0 {
		return rowStart, blockRows, 0, 0, true, nil
	}
	minVal = int64(binary.LittleEndian.Uint64(blockData[16:24]))
	maxVal = int64(binary.LittleEndian.Uint64(blockData[24:32]))
	if minVal > maxVal {
		return 0, 0, 0, 0, false, ErrCorruptStream
	}
	return rowStart, blockRows, minVal, maxVal, false, nil
}

// DecodeBlockInto decodes mini-block b into dst[:blockRows].
func (v *RawDoDView) DecodeBlockInto(b int, dst []int64) error {
	if b < 0 || b >= v.NumBlocks {
		return ErrBoundsExceeded
	}
	blockData, err := dodBlockSlice(v.data, v.NumBlocks, v.blocksStart, b)
	if err != nil {
		return err
	}
	blockRows := min(v.Rows-(b<<6), dodMiniBlockRows)
	_, _, err = decodeDoDBlock(blockData, blockRows, v.BlockNullWord(b), dst)
	return err
}

// DecodeInt64RangeInto decodes rows [rowStart, rowStart+rowCount) of an
// already-verified TypeInt64 column without re-running CRC32C. Reuses dstI64,
// dstNulls, and (for non-range encodings) sc so warm calls allocate 0 B/op.
func (vs *VerifiedStripe) DecodeInt64RangeInto(
	colIdx, rowStart, rowCount int,
	dstI64 []int64,
	dstNulls []uint64,
	sc *CompressedOpScratch,
) (vals []int64, nulls []uint64, hasNulls bool, err error) {
	if colIdx < 0 || colIdx >= len(vs.cols) {
		return nil, nil, false, ErrBoundsExceeded
	}
	ci := &vs.cols[colIdx]
	if ci.colType != TypeInt64 {
		return nil, nil, false, ErrInvalidColumn
	}
	if rowStart < 0 || rowCount < 0 || rowStart > ci.rows || rowCount > ci.rows-rowStart {
		return nil, nil, false, ErrBoundsExceeded
	}
	if rowCount == 0 {
		return dstI64[:0], dstNulls[:0], false, nil
	}
	vals = growScratch(dstI64, rowCount)
	nw := NullWords(rowCount)
	nulls = growScratch(dstNulls, nw)
	clear(nulls)
	switch {
	case ci.allNull:
		fillRowBits(nulls, rowCount)
		hasNulls = true
	case ci.hasNulls:
		if len(ci.nullData) < NullWords(ci.rows)*8 {
			return nil, nil, false, ErrCorruptStream
		}
		hasNulls = extractNullRange(nulls, ci.nullData, rowStart, rowCount)
	}
	switch ci.enc {
	case EncAllNull:
		if len(ci.data) != 0 || !ci.allNull {
			return nil, nil, false, ErrCorruptStream
		}
		clear(vals)
		return vals, nulls, hasNulls, nil
	case EncConst:
		if len(ci.data) != 8 {
			return nil, nil, false, ErrCorruptStream
		}
		v := int64(binary.LittleEndian.Uint64(ci.data))
		for i := range rowCount {
			vals[i] = v
		}
		return vals, nulls, hasNulls, nil
	case EncRaw:
		if len(ci.data) != ci.rows*8 {
			return nil, nil, false, ErrCorruptStream
		}
		sub := ci.data[rowStart*8 : (rowStart+rowCount)*8]
		for i := range rowCount {
			vals[i] = int64(binary.LittleEndian.Uint64(sub[i*8 : i*8+8]))
		}
		return vals, nulls, hasNulls, nil
	case EncDoD:
		if ci.allNull {
			clear(vals)
			return vals, nulls, hasNulls, nil
		}
		if err := decodeDoDRange(ci.rows, rowStart, rowCount, ci.nullData, ci.hasNulls, ci.data, vals); err != nil {
			return nil, nil, false, err
		}
		return vals, nulls, hasNulls, nil
	case EncDeltaFOR:
		if len(ci.data) >= 10 && ci.data[0] == 0 && (rowStart&7) == 0 {
			bw := int(ci.data[1])
			if bw > 64 {
				return nil, nil, false, ErrCorruptStream
			}
			base := int64(binary.LittleEndian.Uint64(ci.data[2:10]))
			packed := ci.data[10:]
			if len(packed) != packedByteLen(ci.rows, bw) {
				return nil, nil, false, ErrCorruptStream
			}
			byteOff := (rowStart * bw) >> 3
			subLen := packedByteLen(rowCount, bw)
			unpackFORInt64(vals, packed[byteOff:byteOff+subLen], base, bw)
			return vals, nulls, hasNulls, nil
		}
	}
	// Fallback for EncDict, EncRLE, EncLZ4, DeltaFOR mode 1, or unaligned FOR start.
	if sc == nil {
		sc = &CompressedOpScratch{}
	}
	data := ci.data
	enc := ci.enc
	if enc == EncLZ4 {
		var derr error
		data, derr = sc.wideBatch.decompressColumn(data)
		if derr != nil {
			return nil, nil, false, derr
		}
		enc = EncRaw
	}
	full := &sc.wideCol
	full.Reset()
	full.Type, full.Rows = TypeInt64, ci.rows
	if err := sc.wideBatch.decodeInt64Column(full, enc, ci.rows, data); err != nil {
		return nil, nil, false, err
	}
	copy(vals, full.I64[rowStart:rowStart+rowCount])
	return vals, nulls, hasNulls, nil
}

// NumCols returns the number of columns in the verified stripe.
func (vs *VerifiedStripe) NumCols() int { return len(vs.cols) }

// ColEncoding returns the Encoding of column colIdx (or EncRaw if out of range).
func (vs *VerifiedStripe) ColEncoding(colIdx int) Encoding {
	if colIdx < 0 || colIdx >= len(vs.cols) {
		return EncRaw
	}
	return vs.cols[colIdx].enc
}

// FilterInt64Range evaluates lo <= col <= hi without re-computing CRC32C.
func (vs *VerifiedStripe) FilterInt64Range(colIdx int, lo, hi int64, hasLo, hasHi bool, dst []uint32, sc *CompressedOpScratch) ([]uint32, bool, error) {
	dst = dst[:0]
	if colIdx < 0 || colIdx >= len(vs.cols) {
		return dst, false, ErrBoundsExceeded
	}
	return vs.cols[colIdx].filterInt64Range(lo, hi, hasLo, hasHi, dst, sc)
}

// FilterFloat64Range evaluates lo <= col <= hi without re-computing CRC32C.
func (vs *VerifiedStripe) FilterFloat64Range(colIdx int, lo, hi float64, hasLo, hasHi bool, dst []uint32, sc *CompressedOpScratch) ([]uint32, bool, error) {
	dst = dst[:0]
	if colIdx < 0 || colIdx >= len(vs.cols) {
		return dst, false, ErrBoundsExceeded
	}
	return vs.cols[colIdx].filterFloat64Range(lo, hi, hasLo, hasHi, dst, sc)
}

// FilterDictEq evaluates col == needle without re-computing CRC32C.
func (vs *VerifiedStripe) FilterDictEq(colIdx int, needle []byte, dst []uint32, sc *CompressedOpScratch) ([]uint32, bool, error) {
	dst = dst[:0]
	if colIdx < 0 || colIdx >= len(vs.cols) {
		return dst, false, ErrBoundsExceeded
	}
	return vs.cols[colIdx].filterDictEq(needle, dst, sc)
}

// FilterDictRange evaluates lo <= col <= hi without re-computing CRC32C.
func (vs *VerifiedStripe) FilterDictRange(colIdx int, lo, hi []byte, hasLo, hasHi bool, dst []uint32, sc *CompressedOpScratch) ([]uint32, bool, error) {
	dst = dst[:0]
	if colIdx < 0 || colIdx >= len(vs.cols) {
		return dst, false, ErrBoundsExceeded
	}
	return vs.cols[colIdx].filterDictRange(lo, hi, hasLo, hasHi, dst, sc)
}

// MatchTextEq evaluates exact text equality without re-computing CRC32C.
func (vs *VerifiedStripe) MatchTextEq(colIdx int, needle []byte, dst []uint32, sc *CompressedOpScratch) ([]uint32, bool, error) {
	dst = dst[:0]
	if colIdx < 0 || colIdx >= len(vs.cols) {
		return dst, false, ErrBoundsExceeded
	}
	return vs.cols[colIdx].matchTextEq(needle, dst, sc)
}

// MatchTextLikeRange evaluates SQL LIKE / ILIKE over [rowLo, rowHi) without re-computing CRC32C.
func (vs *VerifiedStripe) MatchTextLikeRange(colIdx int, pattern string, caseInsensitive bool, rowLo, rowHi int, dst []uint32, sc *CompressedOpScratch) ([]uint32, bool, error) {
	dst = dst[:0]
	if caseInsensitive && !isASCIIString(pattern) {
		return dst, false, nil
	}
	if colIdx < 0 || colIdx >= len(vs.cols) {
		return dst, false, ErrBoundsExceeded
	}
	return vs.cols[colIdx].matchTextLikeRange(pattern, caseInsensitive, rowLo, rowHi, dst, sc)
}

// StripeColEncodings validates the VCSB stripe header and CRC32C once and fills
// dst[k] with the Encoding of column colIdxs[k] (zero heap allocations).
func StripeColEncodings(src []byte, colIdxs []int, dst []Encoding) error {
	if len(colIdxs) == 0 {
		return nil
	}
	if len(dst) < len(colIdxs) {
		return ErrBoundsExceeded
	}
	numCols, rows, err := parseStripeHeader(src, true, true)
	if err != nil {
		return err
	}
	for _, ci := range colIdxs {
		if ci < 0 || ci >= numCols {
			return ErrBoundsExceeded
		}
	}
	pos := stripeHeaderSize
	for i := 0; i < numCols; i++ {
		ci, nextPos, err := parseStripeColEntry(src, pos, rows)
		if err != nil {
			return err
		}
		for k, target := range colIdxs {
			if target == i {
				dst[k] = ci.enc
			}
		}
		pos = nextPos
	}
	if pos != len(src) {
		return ErrCorruptStream
	}
	return nil
}

func emitValidMaskBits(valid uint64, base uint32, dst []uint32) []uint32 {
	for valid != 0 {
		bit := bits.TrailingZeros64(valid)
		dst = append(dst, base+uint32(bit))
		valid &= valid - 1
	}
	return dst
}

func (ci *stripeColInfo) emitNonNullRange(start, end int, dst []uint32) []uint32 {
	if start >= end || (ci != nil && ci.allNull) {
		return dst
	}
	if ci == nil || !ci.hasNulls {
		n := end - start
		out, pos := prepareU32Dst(dst, n)
		d := out[pos : pos+n]
		i := 0
		base := uint32(start)
		for ; i+4 <= n; i += 4 {
			w := d[i : i+4 : i+4]
			b := base + uint32(i)
			w[0] = b
			w[1] = b + 1
			w[2] = b + 2
			w[3] = b + 3
		}
		for ; i < n; i++ {
			d[i] = base + uint32(i)
		}
		return out
	}
	pos := start
	for pos < end {
		w := pos >> 6
		lo := uint(pos & 63)
		rem := 64 - int(lo)
		take := end - pos
		if take > rem {
			take = rem
		}
		nullW := binary.LittleEndian.Uint64(ci.nullData[w*8:w*8+8]) >> lo
		valid := ^nullW
		if take < 64 {
			valid &= (uint64(1) << uint(take)) - 1
		}
		dst = emitValidMaskBits(valid, uint32(pos), dst)
		pos += take
	}
	return dst
}

func (ci *stripeColInfo) nonNullInRange(start, end int) uint64 {
	if start >= end || (ci != nil && ci.allNull) {
		return 0
	}
	if ci == nil || !ci.hasNulls {
		return uint64(end - start)
	}
	var nulls uint64
	pos := start
	for pos < end {
		w := pos >> 6
		lo := uint(pos & 63)
		rem := 64 - int(lo)
		take := end - pos
		if take > rem {
			take = rem
		}
		nullW := binary.LittleEndian.Uint64(ci.nullData[w*8:w*8+8]) >> lo
		if take < 64 {
			nullW &= (uint64(1) << uint(take)) - 1
		}
		nulls += uint64(bits.OnesCount64(nullW))
		pos += take
	}
	return uint64(end-start) - nulls
}

func (ci *stripeColInfo) emitAllNonNull(dst []uint32) []uint32 {
	if ci == nil || ci.allNull || ci.rows == 0 {
		return dst
	}
	return ci.emitNonNullRange(0, ci.rows, dst)
}

func parseConstBytes(data []byte, checkMax bool) ([]byte, error) {
	if len(data) < 4 {
		return nil, ErrCorruptStream
	}
	l := binary.LittleEndian.Uint32(data[:4])
	if (checkMax && l > MaxCellLen) || uint64(l) != uint64(len(data)-4) {
		return nil, ErrCorruptStream
	}
	return data[4:], nil
}
