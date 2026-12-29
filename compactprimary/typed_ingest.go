package compactprimary

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"

	"github.com/thesyncim/vibecodec/compactstream"
	"github.com/thesyncim/vibecodec/structuralfsst"
	"github.com/thesyncim/vibejson"
	"github.com/thesyncim/vibekit/orderedkey"
)

// TypedIngestColKind identifies the physical representation of one column fed
// into TypedIngestEncoder without intermediate JSON document formatting.
type TypedIngestColKind uint8

const (
	TypedIngestInt64 TypedIngestColKind = iota
	TypedIngestFloat64
	TypedIngestBool
	TypedIngestBytes
)

// TypedIngestColumn carries one contiguous column-major slice of row values
// for a single bulk ingest window. Slice backing arrays are borrowed only for
// the duration of the EncodeLeaf / FitLeaf call.
type TypedIngestColumn struct {
	Kind    TypedIngestColKind
	Ints    []int64
	Floats  []float64
	Bools   []bool
	Data    []byte
	Offsets []uint32
	Nulls   []uint64
	// NullCount is the total number of null rows in this column slice (0 means
	// the encoder can skip null-bitmap checks entirely).
	NullCount int
	// PreformattedJSON reports that each non-null TypedIngestBytes entry
	// already contains a valid canonical JSON string token (including quotes
	// and escaping). When false, raw bytes are JSON-escaped on encode.
	PreformattedJSON bool
}

// IsNull reports whether row is null in c.
func (c *TypedIngestColumn) IsNull(row int) bool {
	return (c.Nulls[row>>6] & (uint64(1) << (uint(row) & 63))) != 0
}

func (c *TypedIngestColumn) hasNullInRange(start, count int) bool {
	if c.NullCount == 0 || len(c.Nulls) == 0 || count <= 0 {
		return false
	}
	firstWord := start >> 6
	if firstWord >= len(c.Nulls) {
		return false
	}
	end := start + count
	lastWord := min((end-1)>>6, len(c.Nulls)-1)
	firstMask := ^uint64(0) << (uint(start) & 63)
	lastMask := ^uint64(0)
	if rem := uint(end) & 63; rem != 0 {
		lastMask = (uint64(1) << rem) - 1
	}
	if firstWord == lastWord {
		return (c.Nulls[firstWord] & firstMask & lastMask) != 0
	}
	if (c.Nulls[firstWord] & firstMask) != 0 {
		return true
	}
	for w := firstWord + 1; w < lastWord; w++ {
		if c.Nulls[w] != 0 {
			return true
		}
	}
	return (c.Nulls[lastWord] & lastMask) != 0
}

var (
	typedNullBytes   = []byte("null")
	typedTrueBytes   = []byte("true")
	typedFalseBytes  = []byte("false")
	eighthFracSuffix = [8]string{"", ".125", ".25", ".375", ".5", ".625", ".75", ".875"}
)

// AppendFastShortFloat appends common exact integers and eighth-step decimals
// (|v| < 1e6, matching strconv 'g' formatting byte-for-byte) without invoking
// general Ryu/Grisu formatting.
func AppendFastShortFloat(dst []byte, v float64) ([]byte, bool) {
	if v == 0 {
		return append(dst, '0'), true
	}
	neg := v < 0
	abs := v
	if neg {
		abs = -v
	}
	if abs >= 1e6 {
		return dst, false
	}
	q := abs * 8
	qi := int64(q)
	if float64(qi) != q {
		return dst, false
	}
	if neg {
		dst = append(dst, '-')
	}
	dst = strconv.AppendInt(dst, qi>>3, 10)
	if rem := qi & 7; rem != 0 {
		dst = append(dst, eighthFracSuffix[rem]...)
	}
	return dst, true
}

// BuildTypedTemplate builds the canonical VCS1 single-shape inline template
// for a fixed list of pre-quoted JSON field prefixes (e.g. `"id":`, sorted
// strictly ascending by key name).
func BuildTypedTemplate(quotedKeys []string) ([]byte, int, error) {
	holes := len(quotedKeys)
	if holes <= 0 || holes > int(^uint16(0)) {
		return nil, 0, fmt.Errorf("%w: typed ingest template hole count", ErrInvalidWrite)
	}
	staticBytes := 1 // trailing '}'
	for _, qk := range quotedKeys {
		staticBytes += 1 + len(qk) // '{' or ',' + quotedKey
	}
	if uint64(staticBytes) > uint64(^uint32(0)) {
		return nil, 0, fmt.Errorf("%w: typed ingest template size", ErrInvalidWrite)
	}
	hdrLen := 8 + (holes+1)*4
	tpl := make([]byte, hdrLen, hdrLen+staticBytes)
	binary.LittleEndian.PutUint16(tpl[0:], uint16(holes))
	binary.LittleEndian.PutUint32(tpl[4:], uint32(staticBytes))
	written := 0
	for i, qk := range quotedKeys {
		if i == 0 {
			tpl = append(tpl, '{')
		} else {
			tpl = append(tpl, ',')
		}
		tpl = append(tpl, qk...)
		written += 1 + len(qk)
		binary.LittleEndian.PutUint32(tpl[8+i*4:], uint32(written))
	}
	tpl = append(tpl, '}')
	written++
	binary.LittleEndian.PutUint32(tpl[8+holes*4:], uint32(written))
	return tpl, staticBytes, nil
}

// AppendOrderedInt64Key appends the canonical ascending orderedkey encoding of
// v to dst without decimal formatting or heap allocations.
func AppendOrderedInt64Key(dst []byte, v int64) []byte {
	return orderedkey.AppendInt64Ascending(dst, v)
}

// TypedIngestEncoder encodes sorted, fixed-schema typed column windows
// directly into standard single-shape VCS1 compact primary leaf payloads
// without per-row JSON document assembly or re-parsing.
//
// It freezes per-column FSST symbol-table headers learned on the first leaf
// that chooses structural string compression and keeps an exponential moving
// average of rows per extent budget. Not safe for concurrent use.
type TypedIngestEncoder struct {
	stream      compactstream.Scratch
	template    []byte
	staticBytes int
	holes       int

	pageHeaderBytes  int
	pageTrailerBytes int
	maxExtentBytes   int
	floatFormatter   func(dst []byte, v float64) []byte

	payload         []byte
	keys            [][]byte
	keyArena        []byte
	colVals         [][]byte
	colArena        []byte
	boolData        []byte
	intBuf          []int64
	frozenFSST      [][]byte
	frozenReady     []bool
	frozenCodecKind []uint8
	codecLocked     []bool

	estRows       int
	leavesEncoded int
}

// SetEnvelope overrides the enclosing page header, trailer, and max extent
// byte budget used by EncodeLeaf and FitLeaf.
func (e *TypedIngestEncoder) SetEnvelope(headerBytes, trailerBytes, maxExtentBytes int) {
	e.pageHeaderBytes = headerBytes
	e.pageTrailerBytes = trailerBytes
	e.maxExtentBytes = maxExtentBytes
}

// SetFloatFormatter installs an optional float64 JSON formatter for values not
// handled by AppendFastShortFloat (for example pginput.AppendFloat8). When nil,
// strconv.AppendFloat(dst, v, 'g', -1, 64) is used.
func (e *TypedIngestEncoder) SetFloatFormatter(fn func(dst []byte, v float64) []byte) {
	e.floatFormatter = fn
}

func (e *TypedIngestEncoder) envelope() (hdr, trl, maxExt int) {
	hdr = e.pageHeaderBytes
	if hdr <= 0 {
		hdr = DefaultPageHeaderBytes
	}
	trl = e.pageTrailerBytes
	if trl <= 0 {
		trl = DefaultPageTrailerBytes
	}
	maxExt = e.maxExtentBytes
	if maxExt <= 0 {
		maxExt = DefaultMaxExtentBytes
	}
	return hdr, trl, maxExt
}

// Reset configures e for one fixed-schema bulk ingest stream whose JSON keys
// are supplied pre-quoted (`"name":`) in strictly ascending key order.
func (e *TypedIngestEncoder) Reset(quotedKeys []string) error {
	tpl, staticBytes, err := BuildTypedTemplate(quotedKeys)
	if err != nil {
		return err
	}
	e.template = tpl
	e.staticBytes = staticBytes
	e.holes = len(quotedKeys)
	e.payload = e.payload[:0]
	e.keys = e.keys[:0]
	e.keyArena = e.keyArena[:0]
	e.colVals = e.colVals[:0]
	e.colArena = e.colArena[:0]
	e.intBuf = e.intBuf[:0]
	e.stream.SetFSSTHintBody(nil)
	e.stream.SetTableDict(nil)
	e.stream.SetSkipHighCardDict(true)
	if len(e.frozenFSST) < e.holes {
		e.frozenFSST = make([][]byte, e.holes)
		e.frozenReady = make([]bool, e.holes)
		e.frozenCodecKind = make([]uint8, e.holes)
		e.codecLocked = make([]bool, e.holes)
	} else {
		for i := range e.holes {
			e.frozenFSST[i] = e.frozenFSST[i][:0]
			e.frozenReady[i] = false
			e.frozenCodecKind[i] = 0
			e.codecLocked[i] = false
		}
	}
	e.estRows = 0
	e.leavesEncoded = 0
	return nil
}

// EncodeLeaf encodes rows [rowStart, rowStart+rowCount) using keys (length
// rowCount) and typed columns directly into a standard single-shape VCS1 leaf
// payload. The returned payload aliases e's reusable buffer until the next call.
func (e *TypedIngestEncoder) EncodeLeaf(
	keys [][]byte,
	cols []TypedIngestColumn,
	rowStart, rowCount int,
) ([]byte, int, error) {
	if rowCount <= 0 || rowCount > StripeMaxRows || len(keys) != rowCount || len(cols) != e.holes {
		return nil, 0, fmt.Errorf("%w: typed ingest leaf bounds", ErrInvalidWrite)
	}
	pageHdr, pageTrl, maxExt := e.envelope()
	restarts := (rowCount + compactstream.RestartRows - 1) / compactstream.RestartRows
	rankBytes := restarts * 2

	headerBytes := StripeHeaderBytes + 4 // single shape directory entry
	e.payload = slices.Grow(e.payload[:0], headerBytes)[:headerBytes]
	clear(e.payload)
	payload := e.payload
	copy(payload, StripeMagic)
	binary.LittleEndian.PutUint32(payload[4:], uint32(rowCount))
	binary.LittleEndian.PutUint16(payload[8:], 1)

	keyStart := len(payload)
	keyEncoding := e.stream.EncodeKeysInto(keys)
	var err error
	payload, err = keyEncoding.AppendBinary(payload)
	if err != nil {
		e.payload = payload[:0]
		return nil, 0, err
	}
	binary.LittleEndian.PutUint32(payload[12:], uint32(len(payload)-keyStart))
	binary.LittleEndian.PutUint32(payload[20:], uint32(rankBytes))

	rankStart := len(payload)
	payload = slices.Grow(payload, rankBytes)[:rankStart+rankBytes]
	for block := range restarts {
		binary.LittleEndian.PutUint16(payload[rankStart+block*2:], uint16(block*compactstream.RestartRows))
	}

	shapeDataStart := len(payload)
	entryStart := len(payload)
	payload = slices.Grow(payload, ShapeHeaderBytes)[:entryStart+ShapeHeaderBytes]
	clear(payload[entryStart : entryStart+ShapeHeaderBytes])
	binary.LittleEndian.PutUint32(payload[entryStart:], uint32(rowCount))
	binary.LittleEndian.PutUint16(payload[entryStart+4:], uint16(e.holes))
	binary.LittleEndian.PutUint32(payload[entryStart+8:], uint32(len(e.template)))
	payload = append(payload, e.template...)

	streamsStart := len(payload)
	hasStructural := false
	hasTableDict := false

	for hole := range e.holes {
		col := &cols[hole]
		var stream compactstream.Encoding
		if col.Kind == TypedIngestInt64 && !col.hasNullInRange(rowStart, rowCount) {
			stream = e.encodePureInt64Stream(col.Ints[rowStart : rowStart+rowCount])
		} else if col.Kind == TypedIngestBool {
			stream = e.encodePureBoolStream(col, rowStart, rowCount)
		} else {
			vals, fErr := e.formatColumnWindow(col, rowStart, rowCount)
			if fErr != nil {
				e.payload = payload[:0]
				return nil, 0, fErr
			}
			encoded := false
			maxStream := maxExt - pageHdr - pageTrl - len(payload)
			if e.codecLocked[hole] && maxStream > compactstream.HeaderBytes {
				switch e.frozenCodecKind[hole] {
				case compactstream.KindStructural:
					if col.Kind == TypedIngestBytes && e.frozenReady[hole] {
						e.stream.SetFSSTHintBody(e.frozenFSST[hole])
						if s, ok := e.stream.TryEncodeStructural(vals, maxStream); ok {
							stream = s
							encoded = true
						}
						e.stream.SetFSSTHintBody(nil)
					}
				case compactstream.KindDictionary:
					if n := e.stream.MeasureDictionary(vals); n <= maxStream {
						cand := e.stream.FinishDictionary(vals)
						if len(cand.Dict()) <= int(^uint16(0)) {
							stream = cand
							encoded = true
						}
					}
				case compactstream.KindFront:
					cand := e.stream.EncodeFront(0, vals)
					if cand.EncodedBytes() <= maxStream {
						stream = cand
						encoded = true
					}
				}
			}
			if !encoded {
				e.stream.SetFSSTHintBody(nil)
				if col.Kind == TypedIngestBytes && e.frozenReady[hole] {
					e.stream.SetFSSTHintBody(e.frozenFSST[hole])
				}
				stream = e.stream.EncodeShapeInto(vals, nil, rowCount)
				e.stream.SetFSSTHintBody(nil)
				if col.Kind == TypedIngestBytes && !e.frozenReady[hole] && stream.Kind() == compactstream.KindStructural {
					if hdr, ok := structuralfsst.SerializedHeader(stream.Data()); ok {
						e.frozenFSST[hole] = append(e.frozenFSST[hole][:0], hdr...)
						e.frozenReady[hole] = true
					}
				}
				if !e.codecLocked[hole] {
					switch stream.Kind() {
					case compactstream.KindStructural, compactstream.KindDictionary, compactstream.KindFront:
						e.frozenCodecKind[hole] = stream.Kind()
						e.codecLocked[hole] = true
					}
				}
			}
		}
		hasStructural = hasStructural || stream.Kind() == compactstream.KindStructural
		hasTableDict = hasTableDict || stream.Kind() == compactstream.KindDictFSST
		payload, err = stream.AppendBinary(payload)
		if err != nil {
			e.payload = payload[:0]
			return nil, 0, err
		}
		if pageHdr+len(payload)+pageTrl > maxExt {
			e.payload = payload[:0]
			return nil, 0, ErrFull
		}
	}

	binary.LittleEndian.PutUint32(payload[entryStart+12:], uint32(len(payload)-streamsStart))
	binary.LittleEndian.PutUint32(payload[StripeHeaderBytes:], uint32(len(payload)-shapeDataStart))
	binary.LittleEndian.PutUint32(payload[24:], uint32(len(payload)-shapeDataStart))
	if hasStructural {
		payload[11] |= FlagHasStructural
	}
	if hasTableDict {
		payload[11] |= FlagHasTableDict
	}
	e.payload = payload
	need := pageHdr + len(payload) + pageTrl
	extent := stripeExtentClass(need)
	if extent > maxExt {
		return nil, 0, ErrFull
	}
	return payload, extent, nil
}

func (e *TypedIngestEncoder) encodePureInt64Stream(values []int64) compactstream.Encoding {
	if len(values) == 0 {
		return compactstream.NewEncoding(compactstream.KindDictionary, 0, 0, nil, nil)
	}
	lo, hi := values[0], values[0]
	for _, v := range values[1:] {
		if v < lo {
			lo = v
		} else if v > hi {
			hi = v
		}
	}
	if lo == hi {
		e.colArena = strconv.AppendInt(e.colArena[:0], lo, 10)
		e.colVals = slices.Grow(e.colVals[:0], 1)[:1]
		e.colVals[0] = e.colArena
		return compactstream.NewEncoding(compactstream.KindDictionary, 0, len(values), nil, e.colVals[:1:1])
	}
	best := e.stream.EncodeFOR(0, values)
	bestBytes := best.EncodedBytes()
	cand := e.stream.EncodeDelta(1, values)
	if cb := cand.EncodedBytes(); cb < bestBytes {
		best, bestBytes = cand, cb
	}
	cand = e.stream.EncodeDeltaPack(2, values)
	if cand.EncodedBytes() < bestBytes {
		best = cand
	}
	return best
}

func (e *TypedIngestEncoder) encodePureBoolStream(col *TypedIngestColumn, rowStart, rowCount int) compactstream.Encoding {
	bools := col.Bools[rowStart : rowStart+rowCount]
	hasNulls := col.hasNullInRange(rowStart, rowCount)
	var seen [3]bool // 0=false, 1=null, 2=true (exact ASCII sort order)
	if !hasNulls {
		for _, v := range bools {
			if v {
				seen[2] = true
			} else {
				seen[0] = true
			}
			if seen[0] && seen[2] {
				break
			}
		}
	} else {
		for i := range rowCount {
			r := rowStart + i
			if col.IsNull(r) {
				seen[1] = true
			} else if bools[i] {
				seen[2] = true
			} else {
				seen[0] = true
			}
			if seen[0] && seen[1] && seen[2] {
				break
			}
		}
	}
	var dictMap [3]uint8
	dict := e.colVals[:0]
	if cap(dict) < 3 {
		dict = make([][]byte, 0, 3)
	}
	if seen[0] {
		dictMap[0] = uint8(len(dict))
		dict = append(dict, typedFalseBytes)
	}
	if seen[1] {
		dictMap[1] = uint8(len(dict))
		dict = append(dict, typedNullBytes)
	}
	if seen[2] {
		dictMap[2] = uint8(len(dict))
		dict = append(dict, typedTrueBytes)
	}
	e.colVals = dict
	nDict := len(dict)
	if nDict <= 1 {
		return compactstream.NewEncoding(compactstream.KindDictionary, 0, rowCount, nil, dict)
	}
	width := uint8(1)
	if nDict == 3 {
		width = 2
	}
	dataBytes := (rowCount*int(width) + 7) / 8
	e.boolData = slices.Grow(e.boolData[:0], dataBytes)[:dataBytes]
	clear(e.boolData)
	data := e.boolData
	if width == 1 && !hasNulls {
		i := 0
		for ; i+8 <= rowCount; i += 8 {
			var b byte
			for k := range 8 {
				if bools[i+k] {
					b |= 1 << uint(k)
				}
			}
			data[i>>3] = b
		}
		for ; i < rowCount; i++ {
			if bools[i] {
				data[i>>3] |= byte(1) << (uint(i) & 7)
			}
		}
	} else {
		for i := range rowCount {
			r := rowStart + i
			var code byte
			if col.IsNull(r) {
				code = dictMap[1]
			} else if bools[i] {
				code = dictMap[2]
			} else {
				code = dictMap[0]
			}
			if code != 0 {
				bit := i * int(width)
				data[bit>>3] |= code << (uint(bit) & 7)
			}
		}
	}
	return compactstream.NewEncoding(compactstream.KindDictionary, width, rowCount, data, dict)
}

func (e *TypedIngestEncoder) formatColumnWindow(
	col *TypedIngestColumn,
	rowStart, rowCount int,
) ([][]byte, error) {
	e.colVals = slices.Grow(e.colVals[:0], rowCount)[:rowCount]
	vals := e.colVals
	hasNulls := col.hasNullInRange(rowStart, rowCount)

	if col.Kind == TypedIngestBytes && col.PreformattedJSON {
		data := col.Data
		offs := col.Offsets
		for i := range rowCount {
			r := rowStart + i
			if hasNulls && col.IsNull(r) {
				vals[i] = typedNullBytes
				continue
			}
			vals[i] = data[offs[r]:offs[r+1]]
		}
		return vals, nil
	}
	if col.Kind == TypedIngestBool {
		bools := col.Bools
		for i := range rowCount {
			r := rowStart + i
			if hasNulls && col.IsNull(r) {
				vals[i] = typedNullBytes
				continue
			}
			if bools[r] {
				vals[i] = typedTrueBytes
			} else {
				vals[i] = typedFalseBytes
			}
		}
		return vals, nil
	}

	if col.Kind == TypedIngestFloat64 || col.Kind == TypedIngestBytes || col.Kind == TypedIngestInt64 {
		arena := e.colArena[:0]
		e.intBuf = slices.Grow(e.intBuf[:0], rowCount)[:rowCount]
		spans := e.intBuf
		for i := range rowCount {
			r := rowStart + i
			if hasNulls && col.IsNull(r) {
				spans[i] = -1
				continue
			}
			s := len(arena)
			switch col.Kind {
			case TypedIngestInt64:
				arena = strconv.AppendInt(arena, col.Ints[r], 10)
			case TypedIngestFloat64:
				v := col.Floats[r]
				if math.IsNaN(v) || math.IsInf(v, 0) {
					return nil, fmt.Errorf("%w: non-finite float value", ErrInvalidWrite)
				}
				if v == 0 {
					v = 0
				}
				var ok bool
				if arena, ok = AppendFastShortFloat(arena, v); !ok {
					if e.floatFormatter != nil {
						arena = e.floatFormatter(arena, v)
					} else {
						arena = strconv.AppendFloat(arena, v, 'g', -1, 64)
					}
				}
			case TypedIngestBytes:
				arena = vibejson.AppendStringHTML(arena, string(col.Data[col.Offsets[r]:col.Offsets[r+1]]))
			}
			spans[i] = int64(uint64(uint32(s))<<32 | uint64(uint32(len(arena))))
		}
		e.colArena = arena
		for i := range rowCount {
			if packed := spans[i]; packed < 0 {
				vals[i] = typedNullBytes
			} else {
				vals[i] = arena[uint32(uint64(packed)>>32):uint32(packed)]
			}
		}
		return vals, nil
	}
	return nil, fmt.Errorf("%w: unknown typed ingest column kind", ErrInvalidWrite)
}

func (e *TypedIngestEncoder) prepareKeys(
	keyAt func(dst []byte, i int) []byte,
	rowStart, count int,
) [][]byte {
	e.keyArena = e.keyArena[:0]
	e.intBuf = slices.Grow(e.intBuf[:0], count*2)[:count*2]
	arena := e.keyArena
	spans := e.intBuf
	for i := range count {
		s := len(arena)
		arena = keyAt(arena, rowStart+i)
		spans[i*2] = int64(s)
		spans[i*2+1] = int64(len(arena))
	}
	e.keyArena = arena
	e.keys = slices.Grow(e.keys[:0], count)[:count]
	keys := e.keys
	for i := range count {
		keys[i] = arena[spans[i*2]:spans[i*2+1]]
	}
	return keys
}

// FitLeaf picks the largest prefix n <= min(remaining, maxRows) that fits
// within the configured max extent budget using an EMA predictive row-count
// cutter and returns its encoded VCS1 payload and extent size class.
func (e *TypedIngestEncoder) FitLeaf(
	keyAt func(dst []byte, i int) []byte,
	cols []TypedIngestColumn,
	rowStart, remaining, maxRows int,
) (int, []byte, int, error) {
	if remaining <= 0 || maxRows <= 0 {
		return 0, nil, 0, fmt.Errorf("%w: typed ingest fit bounds", ErrInvalidWrite)
	}
	pageHdr, pageTrl, maxExt := e.envelope()
	hi := min(remaining, maxRows, StripeMaxRows)
	limit := maxExt
	targetFill := limit - limit/12
	accept := limit - limit/8

	probe := e.estRows
	if probe <= 0 {
		sample := min(hi, 16)
		estRowBytes := 16
		for h := range cols {
			col := &cols[h]
			switch col.Kind {
			case TypedIngestInt64:
				estRowBytes += 4
			case TypedIngestFloat64:
				estRowBytes += 8
			case TypedIngestBool:
				estRowBytes += 1
			case TypedIngestBytes:
				if len(col.Offsets) > rowStart+sample {
					span := int(col.Offsets[rowStart+sample] - col.Offsets[rowStart])
					estRowBytes += span/max(sample, 1) + 2
				}
			}
		}
		probe = min(hi, max(64, (limit*2)/max(estRowBytes, 1)))
	} else {
		probe = min(hi, max(1, probe))
	}

	nextFitProbe := func(cur, lo, hiBound, denom int) (int, bool) {
		next := int(uint64(cur) * uint64(targetFill) / uint64(max(denom, 1)))
		if next <= lo || next >= hiBound {
			next = lo + (hiBound-lo)/2
		}
		next = min(next, hi)
		return next, next > lo && next < hiBound
	}
	count, failed := 0, hi+1
	lastCount, lastExtent := 0, 0
	for count+1 < failed {
		keys := e.prepareKeys(keyAt, rowStart, probe)
		payload, extent, err := e.EncodeLeaf(keys, cols, rowStart, probe)
		if errors.Is(err, ErrFull) {
			lastCount = 0
			failed = probe
			var ok bool
			if probe, ok = nextFitProbe(probe, count, failed, limit+limit/8); !ok {
				break
			}
			continue
		}
		if err != nil {
			return 0, nil, 0, err
		}
		need := pageHdr + len(payload) + pageTrl
		lastCount, lastExtent = probe, extent
		denom := limit + limit/8
		if need <= limit {
			count = probe
			if need >= accept || count == hi {
				target := int(uint64(probe) * uint64(targetFill) / uint64(max(need, 1)))
				if e.estRows == 0 {
					e.estRows = target
				} else {
					e.estRows = (e.estRows*3 + target) / 4
				}
				break
			}
			denom = need
		} else {
			failed = probe
		}
		var ok bool
		if probe, ok = nextFitProbe(probe, count, failed, denom); !ok {
			break
		}
	}
	if count == 0 {
		return 0, nil, 0, fmt.Errorf("%w: typed ingest record exceeds extent", ErrInvalidWrite)
	}
	if lastCount != count {
		keys := e.prepareKeys(keyAt, rowStart, count)
		_, extent, err := e.EncodeLeaf(keys, cols, rowStart, count)
		if err != nil {
			return 0, nil, 0, err
		}
		lastExtent = extent
	}
	e.leavesEncoded++
	return count, e.payload, lastExtent, nil
}
