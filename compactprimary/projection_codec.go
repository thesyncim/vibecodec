package compactprimary

import (
	"encoding/binary"
	"math"
	"strconv"

	"github.com/thesyncim/vibecodec/compactstream"
	"github.com/thesyncim/vibecodec/structural"
	"github.com/thesyncim/vibecodec/tabledict"
	"github.com/thesyncim/vibejson"
	"github.com/thesyncim/vibejson/document"
	"github.com/thesyncim/vibejson/x/canonical"
)

// ProjectionMaxShapes is the largest shape set admitted by the bounded
// projection lane.
const ProjectionMaxShapes = compactstream.RestartRows

// ProjectionFieldKind identifies the backing representation of a projected scalar.
type ProjectionFieldKind uint8

const (
	// ProjectionFieldJSON is a value rendered into caller-owned projection scratch.
	ProjectionFieldJSON ProjectionFieldKind = iota
	// ProjectionFieldBorrowedJSON borrows the exact bytes of a stored dictionary entry.
	ProjectionFieldBorrowedJSON
	// ProjectionFieldInteger carries a native compact integer without rendering JSON.
	ProjectionFieldInteger
	// ProjectionFieldMissing represents an absent path.
	ProjectionFieldMissing
)

// ProjectionField is one selected scalar borrowed for a single row callback.
type ProjectionField struct {
	JSON    []byte
	Integer int64
	Kind    ProjectionFieldKind
}

// AppendJSON appends the field's JSON representation to dst.
func (f ProjectionField) AppendJSON(dst []byte) []byte {
	switch f.Kind {
	case ProjectionFieldInteger:
		return strconv.AppendInt(dst, f.Integer, 10)
	case ProjectionFieldMissing:
		return dst
	default:
		return append(dst, f.JSON...)
	}
}

// ScratchBytes reports the bytes that live in the caller's projection value scratch.
func (f ProjectionField) ScratchBytes() int {
	if f.Kind != ProjectionFieldJSON {
		return 0
	}
	return len(f.JSON)
}

// ProjectionShapeWorkspace holds caller-owned metadata for one compact shape.
type ProjectionShapeWorkspace struct {
	Rows        int
	Start       int
	Prepared    bool
	Unsupported bool
	Union       bool
	Raw         bool
}

// ProjectionSequentialState holds bounded sequential decode state for one
// projected delta or prefix-int stream.
type ProjectionSequentialState struct {
	Next   int
	Cursor int
	Value  int64
	Width  int
}

// ProjectionStreamWorkspace is one caller-owned slot for a shape's selected
// scalar stream.
type ProjectionStreamWorkspace struct {
	Hole  int
	View  compactstream.View
	State ProjectionSequentialState
}

// ProjectionVCCState caches validated VCC1 reference streams for one shape.
type ProjectionVCCState struct {
	Shape int
	Count int
	Valid bool
	Refs  [compactstream.VCCMaxRefHoles]compactstream.View
}

// Ensure loads and caches the VCC1 reference streams for entry when shape changes.
func (s *ProjectionVCCState) Ensure(shape int, entry ShapeView, leafRows int, hasVCC1 bool) bool {
	if s.Shape == shape {
		return s.Valid
	}
	s.Shape = shape
	s.Valid = false
	s.Count = 0
	if !hasVCC1 {
		return false
	}
	s.Valid = LoadVCC1RefStreams(entry, leafRows, &s.Refs, &s.Count)
	return s.Valid
}

func projectionSafeAdd2(a, b int) (int, bool) {
	if a < 0 || b < 0 || a > math.MaxInt-b {
		return 0, false
	}
	return a + b, true
}

func projectionSafeAdd3(a, b, c int) (int, bool) {
	n, ok := projectionSafeAdd2(a, b)
	if !ok {
		return 0, false
	}
	return projectionSafeAdd2(n, c)
}

func canonicalIntRenderedLen(value int64) int {
	if value < 0 {
		return 1 + canonicalUintRenderedLen(uint64(-value))
	}
	return canonicalUintRenderedLen(uint64(value))
}

func canonicalUintRenderedLen(u uint64) int {
	switch {
	case u < 10:
		return 1
	case u < 100:
		return 2
	case u < 1_000:
		return 3
	case u < 10_000:
		return 4
	case u < 100_000:
		return 5
	case u < 1_000_000:
		return 6
	case u < 10_000_000:
		return 7
	case u < 100_000_000:
		return 8
	case u < 1_000_000_000:
		return 9
	case u < 10_000_000_000:
		return 10
	default:
		var buf [20]byte
		return len(strconv.AppendUint(buf[:0], u, 10))
	}
}

func checkedInt64Add(a, b int64) (int64, bool) {
	sum := a + b
	if (b > 0 && sum < a) || (b < 0 && sum > a) {
		return 0, false
	}
	return sum, true
}

func zigzagDecode(u uint64) int64 {
	return int64(u>>1) ^ -int64(u&1)
}

// ProjectionValueLen computes the final rendered length and peak scratch demand
// for row of v without growing caller-owned buffers.
func ProjectionValueLen(v *compactstream.View, row int) (length, peak int, ok bool) {
	if v == nil || row < 0 || row >= v.Count() {
		return 0, 0, false
	}
	data := v.Data()
	width := int(v.Width())
	switch v.Kind() {
	case compactstream.KindDictionary:
		id := int(compactstream.ReadBits(data, row*width, width))
		value, ok := v.DictionaryEntry(id)
		if !ok {
			return 0, 0, false
		}
		return len(value), len(value), true
	case compactstream.KindFront:
		block := row / compactstream.RestartRows
		if block < 0 || block*4+4 > len(data) {
			return 0, 0, false
		}
		cursor := int(binary.LittleEndian.Uint32(data[block*4:]))
		if cursor < 0 || cursor > len(data) {
			return 0, 0, false
		}
		l, n, ok := compactstream.ReadUvarint(data[cursor:])
		if !ok || n <= 0 || n > len(data)-cursor || l > uint64(len(data)-cursor-n) {
			return 0, 0, false
		}
		cursor += n + int(l)
		current := int(l)
		peak := current
		for at := block*compactstream.RestartRows + 1; at <= row; at++ {
			nextCur, prefix, suffix, stepOK := stepFrontEntry(data, cursor, current, math.MaxInt)
			if !stepOK {
				return 0, 0, false
			}
			current = prefix + suffix
			if current > peak {
				peak = current
			}
			cursor = nextCur + suffix
		}
		return current, peak, true
	case compactstream.KindFOR, compactstream.KindDelta, compactstream.KindDeltaPack:
		var value int64
		if v.Kind() == compactstream.KindFOR {
			if width == 64 {
				return 0, 0, false
			}
			value, ok = v.IntegerAt(row)
		} else if v.Kind() == compactstream.KindDeltaPack {
			value, ok = v.PackedDeltaInteger(row)
		} else {
			value, ok = v.RestartInteger(0, row)
		}
		if !ok {
			return 0, 0, false
		}
		nDigits := canonicalIntRenderedLen(value)
		return nDigits, nDigits, true
	case compactstream.KindDate:
		if width > 32 || len(data) < 4 {
			return 0, 0, false
		}
		return 12, 12, true
	case compactstream.KindPrefixInt, compactstream.KindRankAffine:
		if len(data) < 2 {
			return 0, 0, false
		}
		value, ok := v.PrefixInteger(row)
		if !ok || value < 0 {
			return 0, 0, false
		}
		prefix, okPrefix := v.DictionaryEntry(0)
		suffix, okSuffix := v.DictionaryEntry(1)
		if !okPrefix || !okSuffix {
			return 0, 0, false
		}
		w := canonicalIntRenderedLen(value)
		if data[0]&1 != 0 {
			if int(data[1]) < w {
				return 0, 0, false
			}
			w = int(data[1])
		}
		length, ok := projectionSafeAdd3(len(prefix), w, len(suffix))
		return length, length, ok
	case compactstream.KindAlphabet:
		_, prefix, suffix, ok := v.AlphabetParts()
		if !ok {
			return 0, 0, false
		}
		block := row / compactstream.RestartRows
		base, lengths, _, rows, lw := v.AlphabetBlock(block)
		if row%compactstream.RestartRows >= rows {
			return 0, 0, false
		}
		delta := compactstream.ReadBits(lengths, (row%compactstream.RestartRows)*lw, lw)
		if delta > math.MaxUint64-base {
			return 0, 0, false
		}
		l := base + delta
		if l > uint64(math.MaxInt) {
			return 0, 0, false
		}
		lengthInt, ok := projectionSafeAdd3(len(prefix), int(l), len(suffix))
		return lengthInt, lengthInt, ok
	case compactstream.KindStructural:
		var col structural.StructuralColumn
		if err := col.Open(data, false); err != nil {
			return 0, 0, false
		}
		n, ok := col.RowLen(row)
		if !ok {
			return 0, 0, false
		}
		if col.Kind() != structural.StructuralALP && col.Kind() != structural.StructuralVRT1 {
			n, ok = projectionSafeAdd2(n, 2)
		}
		return n, n, ok
	case compactstream.KindDictFSST:
		dict := v.Dict()
		if dict == nil {
			return 0, 0, false
		}
		var col tabledict.TableDictFSSTColumn
		if err := dict.OpenFSSTColumnAdmitted(data, &col); err != nil {
			return 0, 0, false
		}
		n, ok := col.DecodedLen(row)
		if !ok {
			return 0, 0, false
		}
		n, ok = projectionSafeAdd2(n, 2)
		return n, n, ok
	}
	return 0, 0, false
}

// ProjectionDictionaryEntry returns the exact page-backed JSON bytes stored in
// a dictionary stream row.
func ProjectionDictionaryEntry(v *compactstream.View, row int) ([]byte, bool) {
	if v == nil || v.Kind() != compactstream.KindDictionary || row < 0 || row >= v.Count() {
		return nil, false
	}
	id := int(compactstream.ReadBits(v.Data(), row*int(v.Width()), int(v.Width())))
	return v.DictionaryEntry(id)
}

// Seed initializes the projection cursor at the restart preceding row.
func (s *ProjectionSequentialState) Seed(v *compactstream.View, row int) bool {
	if s == nil || v == nil || row < 0 || row >= v.Count() {
		return false
	}
	data := v.Data()
	prefix := 0
	packed := false
	switch v.Kind() {
	case compactstream.KindDelta:
	case compactstream.KindDeltaPack:
		packed = true
	case compactstream.KindPrefixInt, compactstream.KindRankAffine:
		if len(data) < 2 || data[0]&2 != 0 {
			return false
		}
		prefix = 2
		packed = data[0]&4 != 0
	default:
		return false
	}
	blocks := (v.Count() + compactstream.RestartRows - 1) / compactstream.RestartRows
	block := row / compactstream.RestartRows
	if block < 0 || block >= blocks || blocks > (len(data)-prefix)/4 {
		return false
	}
	at := prefix + block*4
	if at < prefix || at+4 > len(data) {
		return false
	}
	cursor := int(binary.LittleEndian.Uint32(data[at:]))
	header := prefix + blocks*4
	if cursor < header || cursor > len(data)-8 {
		return false
	}
	value := int64(binary.LittleEndian.Uint64(data[cursor:]))
	cursor += 8
	width := 0
	if packed {
		if cursor >= len(data) {
			return false
		}
		width = int(data[cursor])
		if width > 64 {
			return false
		}
		cursor++
		rows := min(compactstream.RestartRows, v.Count()-block*compactstream.RestartRows)
		nBits := (rows - 1) * width
		packedBytes := (nBits + 7) / 8
		if packedBytes < 0 || packedBytes > len(data)-cursor {
			return false
		}
	}
	s.Next = block * compactstream.RestartRows
	s.Cursor = cursor
	s.Value = value
	s.Width = width
	return true
}

// Advance steps s forward by one row within its current restart block.
func (s *ProjectionSequentialState) Advance(v *compactstream.View) bool {
	if s == nil || v == nil || s.Next < 0 || s.Next+1 >= v.Count() {
		return false
	}
	block := s.Next / compactstream.RestartRows
	if (s.Next+1)/compactstream.RestartRows != block {
		return false
	}
	data := v.Data()
	kind := v.Kind()
	switch kind {
	case compactstream.KindDeltaPack, compactstream.KindPrefixInt:
		if kind == compactstream.KindPrefixInt && len(data) < 2 {
			return false
		}
		packed := kind == compactstream.KindDeltaPack || data[0]&4 != 0
		if packed {
			within := s.Next - block*compactstream.RestartRows
			if s.Width < 0 || s.Width > 64 || within < 0 ||
				(s.Width != 0 && within > math.MaxInt/s.Width) {
				return false
			}
			bit := within * s.Width
			available := len(data) - s.Cursor
			if available < 0 || bit > math.MaxInt-s.Width ||
				uint64(bit+s.Width) > uint64(available)*8 {
				return false
			}
			var u uint64
			if s.Width <= 56 {
				byteAt := bit >> 3
				if byteAt+8 <= available {
					u = (binary.LittleEndian.Uint64(data[s.Cursor+byteAt:]) >> uint(bit&7)) & ((uint64(1) << uint(s.Width)) - 1)
				} else {
					u = compactstream.ReadBits(data[s.Cursor:], bit, s.Width)
				}
			} else {
				u = compactstream.ReadBits(data[s.Cursor:], bit, s.Width)
			}
			value, ok := checkedInt64Add(s.Value, zigzagDecode(u))
			if !ok {
				return false
			}
			s.Value = value
			s.Next++
			return true
		}
	case compactstream.KindDelta:
	default:
		return false
	}
	if s.Cursor < 0 || s.Cursor >= len(data) {
		return false
	}
	var u uint64
	var n int
	if b := data[s.Cursor]; b < 0x80 {
		u = uint64(b)
		n = 1
	} else {
		var ok bool
		u, n, ok = compactstream.ReadUvarint(data[s.Cursor:])
		if !ok || n <= 0 || n > len(data)-s.Cursor {
			return false
		}
	}
	value, ok := checkedInt64Add(s.Value, zigzagDecode(u))
	if !ok {
		return false
	}
	s.Cursor += n
	s.Value = value
	s.Next++
	return true
}

// IntegerAt decodes row sequentially from s, re-seeding at the nearest restart
// boundary when necessary.
func (s *ProjectionSequentialState) IntegerAt(v *compactstream.View, row int) (int64, bool) {
	if s == nil || v == nil || row < 0 || row >= v.Count() {
		return 0, false
	}
	block := row / compactstream.RestartRows
	blockStart := block * compactstream.RestartRows
	if s.Next < blockStart || s.Next > row || s.Next < 0 {
		if !s.Seed(v, row) {
			return 0, false
		}
	}
	for s.Next < row {
		if !s.Advance(v) {
			return 0, false
		}
	}
	return s.Value, s.Next == row
}

// ProjectionIntegerValue decodes row as a native int64 when v supports direct
// integer projection (RankAffine numeric, non-width-64 FOR, Delta, DeltaPack).
func ProjectionIntegerValue(
	v *compactstream.View,
	row int,
	state *ProjectionSequentialState,
) (int64, bool) {
	if v == nil {
		return 0, false
	}
	switch v.Kind() {
	case compactstream.KindRankAffine:
		if v.RankAffineIsNumber() {
			return v.RankAffineInteger(row)
		}
		return 0, false
	case compactstream.KindFOR:
		if v.Width() == 64 {
			return 0, false
		}
		return v.IntegerAt(row)
	case compactstream.KindDelta, compactstream.KindDeltaPack:
		return state.IntegerAt(v, row)
	default:
		return 0, false
	}
}

// ProjectionPrefixFieldAt renders a PrefixInt or RankAffine row into bounded
// valueScratch or returns a native ProjectionFieldInteger for bare integers.
func ProjectionPrefixFieldAt(
	v *compactstream.View,
	row int,
	valueScratch []byte,
	field *ProjectionField,
	state *ProjectionSequentialState,
) ([]byte, bool) {
	data := v.Data()
	if len(data) < 2 {
		return valueScratch, false
	}
	var value int64
	var ok bool
	if data[0]&2 != 0 {
		value, ok = v.PrefixInteger(row)
	} else {
		value, ok = state.IntegerAt(v, row)
	}
	if !ok || value < 0 {
		return valueScratch, false
	}
	prefix, prefixOK := v.DictionaryEntry(0)
	suffix, suffixOK := v.DictionaryEntry(1)
	if !prefixOK || !suffixOK {
		return valueScratch, false
	}
	if len(prefix) == 0 && len(suffix) == 0 && (data[0]&1 == 0 || value == 0 && data[1] == 1) {
		*field = ProjectionField{
			Integer: value,
			Kind:    ProjectionFieldInteger,
		}
		return valueScratch, true
	}
	digits := canonicalIntRenderedLen(value)
	width := digits
	if data[0]&1 != 0 {
		width = int(data[1])
		if width < digits {
			return valueScratch, false
		}
	}
	if len(prefix) > math.MaxInt-width || len(prefix)+width > math.MaxInt-len(suffix) {
		return valueScratch, false
	}
	total := len(prefix) + width + len(suffix)
	start := len(valueScratch)
	if total > cap(valueScratch)-start {
		return valueScratch, false
	}
	valueScratch = append(valueScratch, prefix...)
	digitsStart := len(valueScratch)
	if width == 8 && data[0]&1 != 0 && value < 100_000_000 {
		valueScratch = compactstream.AppendFixedUint8(valueScratch, uint32(value))
	} else if value < 1_000_000 {
		valueScratch = compactstream.AppendCanonicalUint6(valueScratch, uint64(value))
	} else {
		valueScratch = strconv.AppendUint(valueScratch, uint64(value), 10)
	}
	n := len(valueScratch) - digitsStart
	if n > width {
		return valueScratch, false
	}
	if n < width {
		gap := width - n
		for range gap {
			valueScratch = append(valueScratch, 0)
		}
		copy(valueScratch[digitsStart+gap:], valueScratch[digitsStart:digitsStart+n])
		for at := digitsStart; at < digitsStart+gap; at++ {
			valueScratch[at] = '0'
		}
	}
	valueScratch = append(valueScratch, suffix...)
	if len(valueScratch)-start != total {
		return valueScratch, false
	}
	*field = ProjectionField{
		JSON: valueScratch[start:],
		Kind: ProjectionFieldJSON,
	}
	return valueScratch, true
}

// CanonicalIntOrBorrowedField wraps entry as a native ProjectionFieldInteger
// when it spells a canonical int64, or borrows its bytes otherwise.
func CanonicalIntOrBorrowedField(entry []byte) ProjectionField {
	if integer, ok := canonical.IntValue(entry); ok {
		return ProjectionField{
			Integer: integer,
			Kind:    ProjectionFieldInteger,
		}
	}
	return ProjectionField{
		JSON: entry,
		Kind: ProjectionFieldBorrowedJSON,
	}
}

// ProjectionVCCFieldAt decodes one CrossDelta or CrossFD projection field.
func ProjectionVCCFieldAt(
	v *compactstream.View,
	row int,
	vcc *ProjectionVCCState,
	valueScratch []byte,
	field *ProjectionField,
) ([]byte, bool) {
	if vcc == nil || !vcc.Valid {
		return valueScratch, false
	}
	switch v.Kind() {
	case compactstream.KindCrossDelta:
		val, isDate, ok := DecodeCrossDeltaValueAt(v, &vcc.Refs, vcc.Count, row)
		if !ok {
			return valueScratch, false
		}
		if !isDate {
			*field = ProjectionField{
				Integer: val,
				Kind:    ProjectionFieldInteger,
			}
			return valueScratch, true
		}
		if cap(valueScratch)-len(valueScratch) < 12 {
			return valueScratch, false
		}
		start := len(valueScratch)
		valueScratch = compactstream.AppendCompactDate(valueScratch, int32(val))
		*field = ProjectionField{
			JSON: valueScratch[start:],
			Kind: ProjectionFieldJSON,
		}
		return valueScratch, true
	case compactstream.KindCrossFD:
		bID, ok := DecodeCrossFDValueIDAt(v, &vcc.Refs, vcc.Count, row)
		if !ok {
			return valueScratch, false
		}
		entry, ok := v.DictionaryEntry(bID)
		if !ok {
			return valueScratch, false
		}
		*field = CanonicalIntOrBorrowedField(entry)
		return valueScratch, true
	default:
		return valueScratch, false
	}
}

// ProjectionFieldAt resolves one selected stream row into field without
// growing caller-owned valueScratch.
func ProjectionFieldAt(
	v *compactstream.View,
	row int,
	valueScratch []byte,
	field *ProjectionField,
	state *ProjectionSequentialState,
) (scratch []byte, ok bool) {
	if v == nil || field == nil || row < 0 || row >= v.Count() {
		return valueScratch, false
	}
	if value, native := ProjectionIntegerValue(v, row, state); native {
		*field = ProjectionField{
			Integer: value,
			Kind:    ProjectionFieldInteger,
		}
		return valueScratch, true
	}
	if value, dictionary := ProjectionDictionaryEntry(v, row); dictionary {
		*field = CanonicalIntOrBorrowedField(value)
		return valueScratch, true
	}
	if v.Kind() == compactstream.KindPrefixInt || v.Kind() == compactstream.KindRankAffine {
		return ProjectionPrefixFieldAt(v, row, valueScratch, field, state)
	}
	required, peak, bounded := ProjectionValueLen(v, row)
	if !bounded || peak > cap(valueScratch)-len(valueScratch) {
		return valueScratch, false
	}
	start := len(valueScratch)
	beforeCap := cap(valueScratch)
	valueScratch, bounded = v.AppendValue(valueScratch, row)
	if !bounded || cap(valueScratch) != beforeCap || len(valueScratch)-start != required {
		return valueScratch, false
	}
	*field = ProjectionField{
		JSON: valueScratch[start:],
		Kind: ProjectionFieldJSON,
	}
	return valueScratch, true
}

// ProjectionStreamAt resolves one scalar hole stream in a validated ShapeView.
func ProjectionStreamAt(entry ShapeView, hole, leafRows int) (compactstream.View, bool) {
	if hole < 0 || hole >= entry.Template.Holes {
		return compactstream.View{}, false
	}
	streamRaw := entry.StreamRaw
	for at := 0; at < hole; at++ {
		encLen, okLen := compactstream.EncodedLen(streamRaw)
		if !okLen {
			return compactstream.View{}, false
		}
		streamRaw = streamRaw[encLen:]
	}
	stream, admitted := compactstream.AdmittedWithDict(streamRaw, entry.Dict)
	if !admitted || !stream.MatchesShapeRows(entry.Rows, leafRows) {
		return compactstream.View{}, false
	}
	return stream, true
}

// CompactProjectionTemplateIndex fills entry's holes with null inside the
// caller-supplied skeleton buffer and builds a bounded tape.
func CompactProjectionTemplateIndex(
	entry TemplateView,
	skeleton []byte,
	tape []vibejson.IndexEntry,
) (filled []byte, index vibejson.Index, ok bool) {
	if entry.Holes < 0 || len(entry.Static) == 0 || len(entry.Static) > len(skeleton) ||
		entry.Holes > (len(skeleton)-len(entry.Static))/4 ||
		entry.Holes >= len(entry.Ends)/4 {
		return nil, vibejson.Index{}, false
	}
	filled = skeleton[:0]
	previous := 0
	for segment := 0; segment <= entry.Holes; segment++ {
		end := int(binary.LittleEndian.Uint32(entry.Ends[segment*4:]))
		if end < previous || end > len(entry.Static) {
			return nil, vibejson.Index{}, false
		}
		if segment > 0 {
			filled = append(filled, "null"...)
		}
		filled = append(filled, entry.Static[previous:end]...)
		previous = end
	}
	index, err := vibejson.BuildIndex(filled, tape)
	if err != nil {
		return nil, vibejson.Index{}, false
	}
	return filled, index, true
}

// CompactProjectionKeyBytes returns one borrowed decoded key spelling for the
// shared top-level walk. Escaped keys exceeding cap(scratch) fail closed.
func CompactProjectionKeyBytes(
	src []byte,
	key *vibejson.IndexEntry,
	scratch []byte,
) ([]byte, bool) {
	if key == nil || key.Start >= key.End || uint64(key.End) > uint64(len(src)) {
		return nil, false
	}
	raw := src[key.Start:key.End]
	if key.Flags()&document.TapeFlagEscaped == 0 {
		if len(raw) < 2 {
			return nil, false
		}
		return raw[1 : len(raw)-1], true
	}
	if len(raw) > cap(scratch) {
		return nil, false
	}
	scratch = scratch[:0]
	node := vibejson.Node{Src: &src[0], Entry: key}
	scratch, _ = node.AppendText(scratch)
	return scratch, true
}
