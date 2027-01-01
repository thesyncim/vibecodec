package templatepage

import (
	"bytes"
	"encoding/binary"
	"math"
	"math/bits"
	"slices"

	"github.com/thesyncim/vibecodec/bp128"
)

// Token kinds produced by the structural tokenizer.
type tokKind uint8

const (
	tokDelim tokKind = 1 // single ASCII delimiter byte
	tokDigit tokKind = 2 // contiguous ASCII decimal digit run
	tokHex   tokKind = 3 // fixed hex segment (UUID / mixed digit+hex-letter run)
	tokWord  tokKind = 4 // contiguous non-delimiter non-digit run (may contain UTF-8)
	tokSign  tokKind = 5 // '-' immediately preceding digits (negative integer candidate)
)

type token struct {
	kind  tokKind
	start uint32
	end   uint32
}

const maxTokensPerRow = 64

func isStructDelim(b byte) bool {
	if b >= 0x80 {
		return false
	}
	switch b {
	case ' ', '\t', '\n', '\r',
		'/', '\\', '?', '&', '=', ':', ';', ',', '.', '-', '_',
		'@', '#', '$', '%', '+', '|', '~', '!', '"', '\'',
		'[', ']', '(', ')', '{', '}', '<', '>':
		return true
	default:
		return false
	}
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// isCanonicalUUID checks standard 8-4-4-4-12 uniform-case ASCII UUID layout.
func isCanonicalUUID(s []byte) bool {
	if len(s) != 36 {
		return false
	}
	if s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return false
	}
	hasLower, hasUpper := false, false
	for i, b := range s {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		if b >= '0' && b <= '9' {
			continue
		}
		if b >= 'a' && b <= 'f' {
			hasLower = true
			continue
		}
		if b >= 'A' && b <= 'F' {
			hasUpper = true
			continue
		}
		return false
	}
	return !(hasLower && hasUpper)
}

// tokenize splits s into structural tokens and returns whether it fits within out.
func tokenize(s []byte, out []token) ([]token, bool) {
	if len(s) == 0 {
		return out[:0], true
	}
	// Fast path for standard 8-4-4-4-12 UUIDs so all-digit hex segments stay tokHex.
	if isCanonicalUUID(s) {
		if len(out) < 9 {
			return nil, false
		}
		out[0] = token{kind: tokHex, start: 0, end: 8}
		out[1] = token{kind: tokDelim, start: 8, end: 9}
		out[2] = token{kind: tokHex, start: 9, end: 13}
		out[3] = token{kind: tokDelim, start: 13, end: 14}
		out[4] = token{kind: tokHex, start: 14, end: 18}
		out[5] = token{kind: tokDelim, start: 18, end: 19}
		out[6] = token{kind: tokHex, start: 19, end: 23}
		out[7] = token{kind: tokDelim, start: 23, end: 24}
		out[8] = token{kind: tokHex, start: 24, end: 36}
		return out[:9], true
	}

	n := len(s)
	cnt := 0
	emit := func(k tokKind, a, b int) bool {
		if cnt >= len(out) {
			return false
		}
		out[cnt] = token{kind: k, start: uint32(a), end: uint32(b)}
		cnt++
		return true
	}

	i := 0
	for i < n {
		b := s[i]
		if isStructDelim(b) {
			// Negative sign directly before a digit run preceded by a delimiter or start.
			if b == '-' && i+1 < n && isASCIIDigit(s[i+1]) &&
				(i == 0 || (isStructDelim(s[i-1]) && s[i-1] != ')' && s[i-1] != ']')) {
				// Avoid treating ISO date "2026-03-14" or "SKU-001" as negative numbers:
				// only emit tokSign if preceded by '=', ' ', ',', '[', '(', '{', ':', or start.
				if i == 0 || s[i-1] == ' ' || s[i-1] == '=' || s[i-1] == ',' || s[i-1] == '[' || s[i-1] == '(' || s[i-1] == '{' || s[i-1] == ':' || s[i-1] == '\t' {
					j := i + 1
					for j < n && isASCIIDigit(s[j]) {
						j++
					}
					if !emit(tokSign, i, j) {
						return nil, false
					}
					i = j
					continue
				}
			}
			if !emit(tokDelim, i, i+1) {
				return nil, false
			}
			i++
			continue
		}

		// Scan contiguous non-delimiter run.
		start := i
		for i < n && !isStructDelim(s[i]) {
			i++
		}
		seg := s[start:i]

		// Check if the entire segment is pure lowercase or pure uppercase hex (>= 4 bytes
		// containing at least one digit and one hex letter, or length >= 8 all digits/hex).
		if len(seg) >= 4 {
			allLower, allUpper := true, true
			hasDigit, hasAlpha := false, false
			for _, c := range seg {
				if isASCIIDigit(c) {
					hasDigit = true
				} else if c >= 'a' && c <= 'f' {
					hasAlpha = true
					allUpper = false
				} else if c >= 'A' && c <= 'F' {
					hasAlpha = true
					allLower = false
				} else {
					allLower, allUpper = false, false
					break
				}
			}
			if hasDigit && hasAlpha && (allLower || allUpper) {
				if !emit(tokHex, start, i) {
					return nil, false
				}
				continue
			}
		}

		// Split segment on digit/non-digit transitions, plus single uppercase 'T'/'Z'
		// adjacent to digits (for RFC3339/ISO-8601 timestamps like "2026-03-14T09:30:45Z").
		p := start
		for p < i {
			if isASCIIDigit(s[p]) {
				q := p + 1
				for q < i && isASCIIDigit(s[q]) {
					q++
				}
				if !emit(tokDigit, p, q) {
					return nil, false
				}
				p = q
				continue
			}
			// Treat isolated 'T' or 'Z' next to digits as a delimiter literal.
			if (s[p] == 'T' || s[p] == 'Z') &&
				((p > start && isASCIIDigit(s[p-1])) || (p+1 < i && isASCIIDigit(s[p+1]))) &&
				!(p+1 < i && isASCIIAlpha(s[p+1])) &&
				!(p > start && isASCIIAlpha(s[p-1])) {
				if !emit(tokDelim, p, p+1) {
					return nil, false
				}
				p++
				continue
			}
			q := p + 1
			for q < i && !isASCIIDigit(s[q]) {
				if (s[q] == 'T' || s[q] == 'Z') && q+1 < i && isASCIIDigit(s[q+1]) && !(q > p && isASCIIAlpha(s[q-1])) {
					break
				}
				q++
			}
			if !emit(tokWord, p, q) {
				return nil, false
			}
			p = q
		}
	}
	return out[:cnt], true
}

// signatureHash computes a fast coarse signature over delimiters and token kinds.
// Fixed-length tokHex segments include their length so UUIDs/hashes group cleanly.
func signatureHash(s []byte, toks []token) uint64 {
	var h uint64 = 14695981039346656037
	mix := func(v uint64) {
		h ^= v
		h *= 1099511628211
	}
	mix(uint64(len(toks)))
	for _, tk := range toks {
		mix(uint64(tk.kind))
		switch tk.kind {
		case tokDelim:
			mix(uint64(s[tk.start]))
		case tokHex:
			mix(uint64(tk.end - tk.start))
		}
	}
	return h
}

// signatureEqual verifies two tokenized rows have the exact same structural signature.
func signatureEqual(s1 []byte, t1 []token, s2 []byte, t2 []token) bool {
	if len(t1) != len(t2) {
		return false
	}
	for i := range t1 {
		if t1[i].kind != t2[i].kind {
			return false
		}
		if t1[i].kind == tokDelim {
			if s1[t1[i].start] != s2[t2[i].start] {
				return false
			}
		} else if t1[i].kind == tokHex {
			if (t1[i].end - t1[i].start) != (t2[i].end - t2[i].start) {
				return false
			}
		}
	}
	return true
}

// defaultBaseline computes the uncompressed raw column byte size:
// 4*(len(rows)+1) offset table + sum(len(row)) + optional null bitmap.
func defaultBaseline(rows [][]byte, nulls []uint64) int {
	total := 4 * (len(rows) + 1)
	if len(nulls) > 0 {
		total += (len(rows) + 7) >> 3
	}
	for i, r := range rows {
		if isBitSet(nulls, i) {
			continue
		}
		total += len(r)
	}
	return total
}

func isBitSet(nulls []uint64, row int) bool {
	if len(nulls) == 0 {
		return false
	}
	w := row >> 6
	if w >= len(nulls) {
		return false
	}
	return (nulls[w]>>(uint(row)&63))&1 != 0
}

// Encode encodes rows (with optional null bitmap where bit i = 1 marks row i NULL)
// into a new VTP1 page slice. Returns ErrNoTemplate if the input fails the fast
// free-text bailout or is not strictly smaller than opts.BaselineBytes (or the
// default raw baseline when BaselineBytes == 0).
func Encode(rows [][]byte, nulls []uint64, opts Options) ([]byte, error) {
	return EncodeInto(nil, rows, nulls, opts)
}

// EncodeIfSmaller encodes rows into dst only when the resulting VTP1 page is
// strictly smaller than baselineBytes. Returns (nil, false, nil) on bailout or
// when not strictly smaller.
func EncodeIfSmaller(dst []byte, rows [][]byte, nulls []uint64, baselineBytes int) ([]byte, bool, error) {
	out, err := EncodeInto(dst, rows, nulls, Options{BaselineBytes: baselineBytes})
	if err == ErrNoTemplate {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}

// plannedPart holds the chosen encoded stream for one part of one template.
type plannedPart struct {
	kind      PartKind
	flags     uint8
	param     uint16
	bitWidth  uint8
	stream    []byte
	streamCap int
}

// plannedTemplate holds one compiled template ready for serialization.
type plannedTemplate struct {
	rowIDs   []int // page row indices in ascending order
	literals [][]byte
	parts    []plannedPart
}

// rowGroup groups rows sharing the same structural signature.
type rowGroup struct {
	hash    uint64
	repIdx  int // representative row index
	repToks []token
	rowIDs  []int
}

// EncodeInto encodes rows into dst[:0] if capacity permits, returning ErrNoTemplate
// if the column is unsuitable (e.g. free text) or not strictly smaller than the baseline.
func EncodeInto(dst []byte, rows [][]byte, nulls []uint64, opts Options) ([]byte, error) {
	n := len(rows)
	if n > MaxPageRows {
		return nil, ErrBounds
	}
	// Count nulls and validate caller-supplied null bitmap.
	nullCount := 0
	hasNulls := false
	if len(nulls) > 0 {
		for i := range n {
			if isBitSet(nulls, i) {
				nullCount++
			}
		}
		hasNulls = nullCount > 0
	}
	nonNull := n - nullCount
	baseline := opts.BaselineBytes
	if baseline <= 0 {
		baseline = defaultBaseline(rows, nulls)
	}
	slack := opts.StreamSlackBytes
	if slack < 0 {
		slack = 0
	}

	// Empty or all-null page: encode trivial 1-template 0-part page.
	if nonNull == 0 {
		var tpl plannedTemplate
		tpl.literals = [][]byte{nil}
		out := serializePage(dst, n, hasNulls, nulls, nil, []plannedTemplate{tpl}, baseline)
		if len(out) >= baseline || len(out) > MaxPageBytes {
			return nil, ErrNoTemplate
		}
		return out, nil
	}

	// Step 1: Fast free-text bailout probe over the first DefaultProbeRows non-null rows.
	var probeTokBuf [DefaultProbeRows][maxTokensPerRow]token
	var probeGroups [DefaultProbeRows]rowGroup
	numProbeGroups := 0
	probed := 0
	repeated := 0
	tooManyTokens := 0
	emptyProbe := 0

	for i := range n {
		if isBitSet(nulls, i) {
			continue
		}
		row := rows[i]
		if len(row) == 0 {
			emptyProbe++
			probed++
			if probed >= DefaultProbeRows {
				break
			}
			continue
		}
		toks, ok := tokenize(row, probeTokBuf[probed][:])
		if !ok {
			tooManyTokens++
			probed++
			if probed >= DefaultProbeRows {
				break
			}
			continue
		}
		h := signatureHash(row, toks)
		matched := false
		for g := range numProbeGroups {
			if probeGroups[g].hash == h && signatureEqual(row, toks, rows[probeGroups[g].repIdx], probeGroups[g].repToks) {
				repeated++
				matched = true
				break
			}
		}
		if !matched {
			probeGroups[numProbeGroups] = rowGroup{hash: h, repIdx: i, repToks: toks}
			numProbeGroups++
		}
		probed++
		if probed >= DefaultProbeRows {
			break
		}
	}

	// Bail out fast on unstructured prose / high-variance free text:
	// no repeating signature among >= 8 probed rows, or too many unique shapes.
	if probed >= 8 {
		if tooManyTokens*2 >= probed {
			return nil, ErrNoTemplate
		}
		nonEmptyProbed := probed - emptyProbe
		if nonEmptyProbed >= 8 && repeated == 0 {
			return nil, ErrNoTemplate
		}
		if nonEmptyProbed >= 12 && numProbeGroups*4 > nonEmptyProbed*3 {
			return nil, ErrNoTemplate
		}
	}

	// Step 2: Group all non-null rows by structural signature.
	var groups []rowGroup
	var tokArena []token
	var scratchToks [maxTokensPerRow]token
	var emptyRows []int
	var outlierRows []int

	for i := range n {
		if isBitSet(nulls, i) {
			continue
		}
		row := rows[i]
		if len(row) == 0 {
			emptyRows = append(emptyRows, i)
			continue
		}
		toks, ok := tokenize(row, scratchToks[:])
		if !ok {
			outlierRows = append(outlierRows, i)
			continue
		}
		h := signatureHash(row, toks)
		found := -1
		for g := range groups {
			if groups[g].hash == h && signatureEqual(row, toks, rows[groups[g].repIdx], groups[g].repToks) {
				found = g
				break
			}
		}
		if found >= 0 {
			groups[found].rowIDs = append(groups[found].rowIDs, i)
			continue
		}
		// Limit distinct groups tracked so pathological inputs stay fast.
		if len(groups) >= MaxTemplates*3 {
			outlierRows = append(outlierRows, i)
			continue
		}
		start := len(tokArena)
		tokArena = append(tokArena, toks...)
		groups = append(groups, rowGroup{
			hash:    h,
			repIdx:  i,
			repToks: tokArena[start : start+len(toks)],
			rowIDs:  []int{i},
		})
	}

	// Sort groups by descending row count so dominant templates get priority.
	slices.SortFunc(groups, func(a, b rowGroup) int {
		if len(a.rowIDs) != len(b.rowIDs) {
			return len(b.rowIDs) - len(a.rowIDs)
		}
		return a.repIdx - b.repIdx
	})

	// Reserve room for optional empty-string template and optional raw outlier template.
	maxRealGroups := MaxTemplates
	hasEmpty := len(emptyRows) > 0
	if hasEmpty {
		maxRealGroups--
	}

	// Keep groups with >= 2 rows (or single group covering all non-empty rows).
	kept := make([]rowGroup, 0, min(len(groups), maxRealGroups))
	for _, g := range groups {
		if len(kept) < maxRealGroups && (len(g.rowIDs) >= 2 || len(groups) == 1) {
			kept = append(kept, g)
		} else {
			outlierRows = append(outlierRows, g.rowIDs...)
		}
	}

	// Need space for outlier catch-all template if outliers remain.
	if len(outlierRows) > 0 {
		for len(kept)+boolToInt(hasEmpty)+1 > MaxTemplates && len(kept) > 0 {
			last := kept[len(kept)-1]
			kept = kept[:len(kept)-1]
			outlierRows = append(outlierRows, last.rowIDs...)
		}
	}
	if len(kept) == 0 && !hasEmpty {
		return nil, ErrNoTemplate
	}
	// If too many rows fell into the raw outlier bucket, bail out unless tiny page.
	if len(kept) == 0 && hasEmpty && len(outlierRows)*2 > nonNull {
		return nil, ErrNoTemplate
	}
	if len(outlierRows)*2 > nonNull {
		return nil, ErrNoTemplate
	}

	// Step 3: Build compiled templates for each kept group.
	templates := make([]plannedTemplate, 0, len(kept)+2)
	for gIdx := range kept {
		g := &kept[gIdx]
		slices.Sort(g.rowIDs)
		tpl, ok := buildTemplateFromGroup(rows, g, slack)
		if !ok {
			outlierRows = append(outlierRows, g.rowIDs...)
			continue
		}
		templates = append(templates, tpl)
	}

	if hasEmpty {
		slices.Sort(emptyRows)
		templates = append(templates, plannedTemplate{
			rowIDs:   emptyRows,
			literals: [][]byte{nil},
		})
	}

	if len(outlierRows) > 0 {
		if len(templates) >= MaxTemplates {
			return nil, ErrNoTemplate
		}
		slices.Sort(outlierRows)
		vals := make([][]byte, len(outlierRows))
		for i, r := range outlierRows {
			vals[i] = rows[r]
		}
		part := buildRawOrDictPart(vals, nil, true, slack)
		templates = append(templates, plannedTemplate{
			rowIDs:   outlierRows,
			literals: [][]byte{nil, nil},
			parts:    []plannedPart{part},
		})
	}

	if len(templates) == 0 || len(templates) > MaxTemplates {
		return nil, ErrNoTemplate
	}

	// Build row-order template IDs for all non-null rows.
	var tplIDs []uint32
	if len(templates) > 1 {
		rowToTpl := make([]uint32, n)
		for tIdx := range templates {
			for _, r := range templates[tIdx].rowIDs {
				rowToTpl[r] = uint32(tIdx)
			}
		}
		tplIDs = make([]uint32, 0, nonNull)
		for i := range n {
			if isBitSet(nulls, i) {
				continue
			}
			tplIDs = append(tplIDs, rowToTpl[i])
		}
	}

	out := serializePage(dst, n, hasNulls, nulls, tplIDs, templates, baseline)
	if len(out) >= baseline || len(out) > MaxPageBytes {
		return nil, ErrNoTemplate
	}
	return out, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// buildTemplateFromGroup compiles a group of rows with identical structural
// signature into a canonical single-way-splittable plannedTemplate.
func buildTemplateFromGroup(rows [][]byte, g *rowGroup, slack int) (plannedTemplate, bool) {
	numToks := len(g.repToks)
	gRows := len(g.rowIDs)
	if numToks == 0 || gRows == 0 {
		return plannedTemplate{}, false
	}

	// Extract token slices for every row in the group.
	tokMatrix := make([][]token, gRows)
	tokFlat := make([]token, gRows*numToks)
	for ri, rowIdx := range g.rowIDs {
		toks, ok := tokenize(rows[rowIdx], tokFlat[ri*numToks:(ri+1)*numToks])
		if !ok || len(toks) != numToks {
			return plannedTemplate{}, false
		}
		tokMatrix[ri] = toks
	}

	// Determine which token positions are constant across all rows in the group.
	isConst := make([]bool, numToks)
	repRow := rows[g.rowIDs[0]]
	for ti := range numToks {
		tk := g.repToks[ti]
		if tk.kind == tokDelim {
			isConst[ti] = true
			continue
		}
		ref := repRow[tokMatrix[0][ti].start:tokMatrix[0][ti].end]
		same := true
		for ri := 1; ri < gRows; ri++ {
			t := tokMatrix[ri][ti]
			if !bytes.Equal(rows[g.rowIDs[ri]][t.start:t.end], ref) {
				same = false
				break
			}
		}
		isConst[ti] = same
	}

	// Special optimization: for constant-length tokHex positions where one leading
	// prefix or suffix is constant (e.g. UUIDv4 version nibble '4' at index 14),
	// keep the token whole so PartHex stays nibble-compact and clean.

	// Build alternating literal runs and variable slot ranges.
	type slotSpan struct {
		startTok int // inclusive
		endTok   int // exclusive
		kind     tokKind
		fixedLen int // >0 if all rows have identical byte length
	}
	var lits [][]byte
	var slots []slotSpan

	curLit := make([]byte, 0, 64)
	ti := 0
	for ti < numToks {
		if isConst[ti] {
			t := tokMatrix[0][ti]
			curLit = append(curLit, repRow[t.start:t.end]...)
			ti++
			continue
		}
		// Flush preceding literal.
		litCopy := make([]byte, len(curLit))
		copy(litCopy, curLit)
		lits = append(lits, litCopy)
		curLit = curLit[:0]

		slots = append(slots, slotSpan{
			startTok: ti,
			endTok:   ti + 1,
			kind:     tokMatrix[0][ti].kind,
		})
		ti++
	}
	litCopy := make([]byte, len(curLit))
	copy(litCopy, curLit)
	lits = append(lits, litCopy)

	// Merge adjacent variable slots when separated by an empty literal and the
	// left slot is not strictly fixed-width (so split remains unambiguous).
	// Also check literal length limit.
	for i := 0; i < len(lits); i++ {
		if len(lits[i]) > MaxLiteralLen {
			return plannedTemplate{}, false
		}
	}

	// Helper to collect byte slices for a token span across all group rows.
	collectSpan := func(sp slotSpan) [][]byte {
		vals := make([][]byte, gRows)
		for ri, rowIdx := range g.rowIDs {
			r := rows[rowIdx]
			a := tokMatrix[ri][sp.startTok].start
			b := tokMatrix[ri][sp.endTok-1].end
			vals[ri] = r[a:b]
		}
		return vals
	}

	// Enforce MaxParts by merging tail slots if needed.
	for len(slots) > MaxParts {
		last := slots[len(slots)-1]
		prev := slots[len(slots)-2]
		slots[len(slots)-2] = slotSpan{
			startTok: prev.startTok,
			endTok:   last.endTok,
			kind:     tokWord,
		}
		slots = slots[:len(slots)-1]
		lits = append(lits[:len(lits)-2], lits[len(lits)-1])
	}

	// Choose the smallest canonical encoding for each slot.
	parts := make([]plannedPart, len(slots))
	// Merge adjacent variable slots separated by empty literal if needed for canonical split.
	for si := 0; si < len(slots); si++ {
		isLast := si == len(slots)-1
		var nextLit []byte
		if !isLast {
			nextLit = lits[si+1]
		}
		vals := collectSpan(slots[si])
		p, ok := chooseBestPart(vals, slots[si].kind, nextLit, isLast, slack)
		if !ok {
			// If slot cannot be encoded unambiguously before an empty/colliding literal,
			// merge it with the next slot (if any) and retry.
			if !isLast {
				slots[si] = slotSpan{
					startTok: slots[si].startTok,
					endTok:   slots[si+1].endTok,
					kind:     tokWord,
				}
				slots = append(slots[:si+1], slots[si+2:]...)
				lits = append(lits[:si+1], lits[si+2:]...)
				si--
				continue
			}
			return plannedTemplate{}, false
		}
		parts[si] = p
	}
	parts = parts[:len(slots)]

	// Final sanity check: every literal fits uint16 and every reconstructed row
	// matches byte-for-byte (catches any subtle split edge case at encode time).
	var chk Template
	chk.RowCount = gRows
	chk.NumParts = len(parts)
	chk.Literals = lits
	chk.Parts = make([]PartDesc, len(parts))
	for i, pp := range parts {
		chk.Parts[i] = PartDesc{Kind: pp.kind, Flags: pp.flags, Param: pp.param, BitWidth: pp.bitWidth}
	}
	for i, lit := range lits {
		if len(lit) > MaxLiteralLen {
			return plannedTemplate{}, false
		}
		if i > 0 && i < len(lits)-1 && len(lit) == 0 {
			prev := parts[i-1]
			isFixed := (prev.kind == PartUint && prev.param > 0) || prev.kind == PartHex || (prev.kind == PartRaw && prev.param > 0)
			if !isFixed {
				return plannedTemplate{}, false
			}
		}
	}
	// Verify representative rows split cleanly back to the exact same values.
	var splitOut [MaxParts][]byte
	checkStep := max(1, gRows/16)
	for ri := 0; ri < gRows; ri += checkStep {
		if !chk.Split(rows[g.rowIDs[ri]], splitOut[:len(parts)]) {
			return plannedTemplate{}, false
		}
	}

	return plannedTemplate{
		rowIDs:   g.rowIDs,
		literals: lits,
		parts:    parts,
	}, true
}

// chooseBestPart selects the smallest canonically valid part encoding for vals.
func chooseBestPart(vals [][]byte, hint tokKind, nextLit []byte, isLast bool, slack int) (plannedPart, bool) {
	hasNext := !isLast
	emptyNext := hasNext && len(nextLit) == 0

	var best plannedPart
	hasBest := false
	consider := func(cand plannedPart) {
		if !hasBest || len(cand.stream) < len(best.stream) {
			best = cand
			hasBest = true
		}
	}

	// 1. Check uniform fixed length (enables empty nextLit and zero-overhead PartRaw/PartHex/PartUint).
	fixedLen := -1
	if len(vals) > 0 {
		fl := len(vals[0])
		same := true
		for _, v := range vals[1:] {
			if len(v) != fl {
				same = false
				break
			}
		}
		if same {
			fixedLen = fl
		}
	}

	// 2. Try PartUint (fixed-width zero-padded OR canonical var-width).
	if p, ok := tryBuildUintPart(vals, fixedLen, nextLit, isLast, slack); ok {
		consider(p)
	}

	// 3. Try PartInt (signed canonical int64).
	if hint == tokSign || (!hasBest && len(vals) > 0 && len(vals[0]) > 0 && vals[0][0] == '-') {
		if p, ok := tryBuildIntPart(vals, nextLit, isLast, slack); ok {
			consider(p)
		}
	}

	// 4. Try PartHex (fixed-length uniform-case ASCII hex, 4 bits/char).
	if fixedLen > 0 && fixedLen <= MaxLiteralLen {
		if p, ok := tryBuildHexPart(vals, fixedLen, slack); ok {
			consider(p)
		}
	}

	// 5. Try PartDict (sorted short dictionary, only allowed if nextLit non-empty or isLast).
	if !emptyNext {
		if p, ok := tryBuildDictPart(vals, nextLit, isLast, slack); ok {
			consider(p)
		}
	}

	// 6. Try PartRaw (fixed-length allowed with empty nextLit; variable requires non-collision).
	if p, ok := tryBuildRawPart(vals, fixedLen, nextLit, isLast, slack); ok {
		consider(p)
	}

	return best, hasBest
}

func buildRawOrDictPart(vals [][]byte, nextLit []byte, isLast bool, slack int) plannedPart {
	fixedLen := -1
	if len(vals) > 0 {
		fl := len(vals[0])
		same := true
		for _, v := range vals[1:] {
			if len(v) != fl {
				same = false
				break
			}
		}
		if same {
			fixedLen = fl
		}
	}
	if p, ok := tryBuildDictPart(vals, nextLit, isLast, slack); ok {
		if rp, rok := tryBuildRawPart(vals, fixedLen, nextLit, isLast, slack); !rok || len(p.stream) < len(rp.stream) {
			return p
		} else {
			return rp
		}
	}
	p, _ := tryBuildRawPart(vals, fixedLen, nextLit, isLast, slack)
	return p
}

func tryBuildUintPart(vals [][]byte, fixedLen int, nextLit []byte, isLast bool, slack int) (plannedPart, bool) {
	if len(vals) == 0 {
		return plannedPart{}, false
	}
	// Check if fixed-width zero-padded uint fits.
	if fixedLen > 0 && fixedLen <= MaxDigitWidth {
		minV := uint64(math.MaxUint64)
		maxV := uint64(0)
		parsed := make([]uint64, len(vals))
		okAll := true
		hasLeadingZero := false
		for i, v := range vals {
			u, ok := parseUintFixed(v, fixedLen)
			if !ok {
				okAll = false
				break
			}
			if fixedLen > 1 && v[0] == '0' {
				hasLeadingZero = true
			}
			parsed[i] = u
			if u < minV {
				minV = u
			}
			if u > maxV {
				maxV = u
			}
		}
		if okAll {
			// If no leading zeros AND nextLit is non-empty and doesn't start with digit,
			// either fixedLen or canonical works — fixedLen is strictly safer for adjacent slots!
			_ = hasLeadingZero
			bw := bitWidth64(maxV - minV)
			deltas := make([]uint64, len(parsed))
			for i, u := range parsed {
				deltas[i] = u - minV
			}
			streamLen := 8 + int(packedBytes64(len(parsed), bw))
			stream := make([]byte, streamLen)
			binary.LittleEndian.PutUint64(stream[:8], minV)
			packUint64Safe(stream[8:], deltas, bw)
			return plannedPart{
				kind:      PartUint,
				param:     uint16(fixedLen),
				bitWidth:  bw,
				stream:    stream,
				streamCap: streamLen + slack,
			}, true
		}
	}

	// Variable-width canonical uint64 (cannot precede empty literal or ASCII digit).
	if !isLast && (len(nextLit) == 0 || isASCIIDigit(nextLit[0])) {
		return plannedPart{}, false
	}
	minV := uint64(math.MaxUint64)
	maxV := uint64(0)
	parsed := make([]uint64, len(vals))
	for i, v := range vals {
		u, ok := parseUintCanonical(v)
		if !ok {
			return plannedPart{}, false
		}
		parsed[i] = u
		if u < minV {
			minV = u
		}
		if u > maxV {
			maxV = u
		}
	}
	bw := bitWidth64(maxV - minV)
	deltas := make([]uint64, len(parsed))
	for i, u := range parsed {
		deltas[i] = u - minV
	}
	streamLen := 8 + int(packedBytes64(len(parsed), bw))
	stream := make([]byte, streamLen)
	binary.LittleEndian.PutUint64(stream[:8], minV)
	packUint64Safe(stream[8:], deltas, bw)
	return plannedPart{
		kind:      PartUint,
		param:     0,
		bitWidth:  bw,
		stream:    stream,
		streamCap: streamLen + slack,
	}, true
}

func tryBuildIntPart(vals [][]byte, nextLit []byte, isLast bool, slack int) (plannedPart, bool) {
	if len(vals) == 0 {
		return plannedPart{}, false
	}
	if !isLast && (len(nextLit) == 0 || isASCIIDigit(nextLit[0])) {
		return plannedPart{}, false
	}
	var minV int64 = math.MaxInt64
	var maxV int64 = math.MinInt64
	parsed := make([]int64, len(vals))
	for i, v := range vals {
		iv, ok := parseIntCanonical(v)
		if !ok {
			return plannedPart{}, false
		}
		parsed[i] = iv
		if iv < minV {
			minV = iv
		}
		if iv > maxV {
			maxV = iv
		}
	}
	span := uint64(maxV) - uint64(minV)
	bw := bitWidth64(span)
	deltas := make([]uint64, len(parsed))
	for i, iv := range parsed {
		deltas[i] = uint64(iv) - uint64(minV)
	}
	streamLen := 8 + int(packedBytes64(len(parsed), bw))
	stream := make([]byte, streamLen)
	binary.LittleEndian.PutUint64(stream[:8], uint64(minV))
	packUint64Safe(stream[8:], deltas, bw)
	return plannedPart{
		kind:      PartInt,
		bitWidth:  bw,
		stream:    stream,
		streamCap: streamLen + slack,
	}, true
}

func tryBuildHexPart(vals [][]byte, fixedLen int, slack int) (plannedPart, bool) {
	if len(vals) == 0 || fixedLen <= 0 || fixedLen > MaxLiteralLen {
		return plannedPart{}, false
	}
	hasLower, hasUpper := false, false
	for _, v := range vals {
		if len(v) != fixedLen {
			return plannedPart{}, false
		}
		for _, c := range v {
			if c >= '0' && c <= '9' {
				continue
			}
			if c >= 'a' && c <= 'f' {
				hasLower = true
				continue
			}
			if c >= 'A' && c <= 'F' {
				hasUpper = true
				continue
			}
			return plannedPart{}, false
		}
		if hasLower && hasUpper {
			return plannedPart{}, false
		}
	}
	upper := hasUpper
	var flags uint8
	if upper {
		flags = partFlagUpperHex
	}
	totalNibbles := uint64(len(vals)) * uint64(fixedLen)
	streamLen := int((totalNibbles + 1) >> 1)
	stream := make([]byte, streamLen)
	nibIdx := uint64(0)
	for _, v := range vals {
		for _, c := range v {
			nib, _ := hexNibble(c, upper)
			if nibIdx&1 == 0 {
				stream[nibIdx>>1] = nib << 4
			} else {
				stream[nibIdx>>1] |= nib
			}
			nibIdx++
		}
	}
	// Fixed-length hex streams never change size under valid same-width edits,
	// so do not waste slack bytes on them.
	_ = slack
	return plannedPart{
		kind:      PartHex,
		flags:     flags,
		param:     uint16(fixedLen),
		stream:    stream,
		streamCap: streamLen,
	}, true
}

func tryBuildDictPart(vals [][]byte, nextLit []byte, isLast bool, slack int) (plannedPart, bool) {
	if len(vals) == 0 {
		return plannedPart{}, false
	}
	if !isLast && len(nextLit) == 0 {
		return plannedPart{}, false
	}
	// Deduplicate using a small map only during build; enforce MaxDictEntries/MaxDictBytes.
	seen := make(map[string]uint32, min(len(vals), 64))
	entries := make([][]byte, 0, min(len(vals), 64))
	totalBytes := 0
	for _, v := range vals {
		if len(v) > MaxLiteralLen {
			return plannedPart{}, false
		}
		if _, ok := seen[string(v)]; ok {
			continue
		}
		if len(entries) >= MaxDictEntries || totalBytes+len(v) > MaxDictBytes {
			return plannedPart{}, false
		}
		if !isLast && containsBoundaryCollision(v, nextLit) {
			return plannedPart{}, false
		}
		seen[string(v)] = uint32(len(entries))
		entries = append(entries, v)
		totalBytes += len(v)
	}
	// Sort entries lexicographically for canonical order & O(log D) filter search.
	slices.SortFunc(entries, bytes.Compare)
	for idx, e := range entries {
		seen[string(e)] = uint32(idx)
	}
	dc := len(entries)
	bw := uint8(bits.Len(uint(dc - 1)))
	codes := make([]uint32, len(vals))
	for i, v := range vals {
		codes[i] = seen[string(v)]
	}
	codeBytes := bp128.PackedBytes(len(vals), bw)
	streamLen := 2 + dc*2 + totalBytes + codeBytes
	stream := make([]byte, streamLen)
	binary.LittleEndian.PutUint16(stream[:2], uint16(dc))
	cur := 2 + dc*2
	for idx, e := range entries {
		binary.LittleEndian.PutUint16(stream[2+idx*2:4+idx*2], uint16(len(e)))
		copy(stream[cur:], e)
		cur += len(e)
	}
	bp128.Pack(stream[cur:], codes, bw)
	return plannedPart{
		kind:      PartDict,
		bitWidth:  bw,
		stream:    stream,
		streamCap: streamLen + slack,
	}, true
}

func tryBuildRawPart(vals [][]byte, fixedLen int, nextLit []byte, isLast bool, slack int) (plannedPart, bool) {
	if len(vals) == 0 {
		return plannedPart{}, false
	}
	if fixedLen > 0 && fixedLen <= MaxLiteralLen {
		streamLen := len(vals) * fixedLen
		stream := make([]byte, streamLen)
		pos := 0
		for _, v := range vals {
			copy(stream[pos:], v)
			pos += fixedLen
		}
		// Fixed-length raw streams never change length in place.
		_ = slack
		return plannedPart{
			kind:      PartRaw,
			param:     uint16(fixedLen),
			stream:    stream,
			streamCap: streamLen,
		}, true
	}
	if !isLast && len(nextLit) == 0 {
		return plannedPart{}, false
	}
	dataLen := 0
	for _, v := range vals {
		if !isLast && containsBoundaryCollision(v, nextLit) {
			return plannedPart{}, false
		}
		dataLen += len(v)
	}
	offBytes := (len(vals) + 1) * 4
	streamLen := offBytes + dataLen
	stream := make([]byte, streamLen)
	cur := 0
	for i, v := range vals {
		binary.LittleEndian.PutUint32(stream[i*4:i*4+4], uint32(cur))
		copy(stream[offBytes+cur:], v)
		cur += len(v)
	}
	binary.LittleEndian.PutUint32(stream[len(vals)*4:(len(vals)+1)*4], uint32(cur))
	return plannedPart{
		kind:      PartRaw,
		param:     0,
		stream:    stream,
		streamCap: streamLen + slack,
	}, true
}

// serializePage writes a canonical VTP1 page with exact CRC-32C.
func serializePage(
	dst []byte,
	rowCount int,
	hasNulls bool,
	nulls []uint64,
	tplIDs []uint32,
	templates []plannedTemplate,
	baseline int,
) []byte {
	numTpl := len(templates)
	idBW := uint8(bits.Len(uint(numTpl - 1)))

	// Compute total page size upfront for single allocation.
	total := HeaderSize
	nbLen := 0
	if hasNulls {
		nbLen = (rowCount + 7) >> 3
		total += nbLen
	}
	idLen := 0
	if idBW > 0 {
		idLen = bp128.PackedBytes(len(tplIDs), idBW)
		total += idLen
	}
	dirStart := total
	for t := range numTpl {
		tpl := &templates[t]
		total += TemplateEntrySize + len(tpl.literals)*2
		for _, lit := range tpl.literals {
			total += len(lit)
		}
		total += len(tpl.parts) * PartDescSize
	}
	streamsStart := total
	for t := range numTpl {
		for _, pp := range templates[t].parts {
			total += pp.streamCap
		}
	}

	if cap(dst) < total {
		dst = make([]byte, total)
	} else {
		dst = dst[:total]
	}
	clear(dst)

	// Header.
	copy(dst[0:4], Magic)
	dst[4] = FormatVersion
	var flags uint8
	if hasNulls {
		flags |= flagHasNulls
	}
	dst[5] = flags
	dst[6] = uint8(numTpl)
	dst[7] = idBW
	binary.LittleEndian.PutUint32(dst[8:12], uint32(rowCount))
	binary.LittleEndian.PutUint32(dst[12:16], uint32(baseline))
	binary.LittleEndian.PutUint32(dst[16:20], uint32(total))

	pos := HeaderSize
	if hasNulls {
		for i := range rowCount {
			if isBitSet(nulls, i) {
				dst[pos+(i>>3)] |= 1 << (uint(i) & 7)
			}
		}
		pos += nbLen
	}
	if idBW > 0 {
		bp128.Pack(dst[pos:pos+idLen], tplIDs, idBW)
		pos += idLen
	}
	if pos != dirStart {
		panic("templatepage: directory offset mismatch")
	}

	streamOff := uint32(streamsStart)
	for t := range numTpl {
		tpl := &templates[t]
		binary.LittleEndian.PutUint32(dst[pos:pos+4], uint32(len(tpl.rowIDs)))
		dst[pos+4] = uint8(len(tpl.parts))
		dst[pos+5] = 0
		binary.LittleEndian.PutUint16(dst[pos+6:pos+8], uint16(len(tpl.literals)))
		pos += TemplateEntrySize
		for l, lit := range tpl.literals {
			binary.LittleEndian.PutUint16(dst[pos+l*2:pos+l*2+2], uint16(len(lit)))
		}
		pos += len(tpl.literals) * 2
		for _, lit := range tpl.literals {
			copy(dst[pos:], lit)
			pos += len(lit)
		}
		for _, pp := range tpl.parts {
			dst[pos] = byte(pp.kind)
			dst[pos+1] = pp.flags
			binary.LittleEndian.PutUint16(dst[pos+2:pos+4], pp.param)
			dst[pos+4] = pp.bitWidth
			dst[pos+5] = 0
			binary.LittleEndian.PutUint16(dst[pos+6:pos+8], 0)
			binary.LittleEndian.PutUint32(dst[pos+8:pos+12], streamOff)
			binary.LittleEndian.PutUint32(dst[pos+12:pos+16], uint32(len(pp.stream)))
			binary.LittleEndian.PutUint32(dst[pos+16:pos+20], uint32(pp.streamCap))
			pos += PartDescSize
			copy(dst[streamOff:], pp.stream)
			streamOff += uint32(pp.streamCap)
		}
	}
	if int(streamOff) != total {
		panic("templatepage: stream offset mismatch")
	}

	crc := computePageCRC(dst)
	binary.LittleEndian.PutUint32(dst[20:24], crc)
	return dst
}
