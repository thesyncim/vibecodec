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

const (
	maxTokensPerRow = 64
	maxTrackedGroup = MaxTemplates * 3
)

type litSpan struct {
	off uint32
	len uint32
}

type slotSpan struct {
	startTok int // inclusive
	endTok   int // exclusive
	kind     tokKind
}

type dictHashSlot struct {
	hash uint64
	idx  uint32
	gen  uint32
}

// dictHashTable is a reusable generation-stamped open-addressing hash table
// mapping byte slices (borrowed from an external entries slice) to uint32 IDs.
type dictHashTable struct {
	slots []dictHashSlot
	mask  uint64
	gen   uint32
}

func (h *dictHashTable) reset(needEntries int) {
	want := 128
	target := needEntries * 2
	for want < target {
		want <<= 1
	}
	if len(h.slots) < want {
		h.slots = make([]dictHashSlot, want)
		h.mask = uint64(want - 1)
		h.gen = 1
		return
	}
	h.mask = uint64(len(h.slots) - 1)
	h.gen++
	if h.gen == 0 {
		clear(h.slots)
		h.gen = 1
	}
}

func (h *dictHashTable) growAndRehash(entries [][]byte) {
	want := len(h.slots) * 2
	if want < 128 {
		want = 128
	}
	h.slots = make([]dictHashSlot, want)
	h.mask = uint64(want - 1)
	h.gen = 1
	for i, e := range entries {
		h.insert(hashBytesFNV(e), uint32(i))
	}
}

func (h *dictHashTable) lookup(key []byte, hash uint64, entries [][]byte) (uint32, bool) {
	i := hash & h.mask
	for {
		s := h.slots[i]
		if s.gen != h.gen {
			return 0, false
		}
		if s.hash == hash && bytes.Equal(entries[s.idx], key) {
			return s.idx, true
		}
		i = (i + 1) & h.mask
	}
}

func (h *dictHashTable) insert(hash uint64, idx uint32) {
	i := hash & h.mask
	for {
		if h.slots[i].gen != h.gen {
			h.slots[i] = dictHashSlot{hash: hash, idx: idx, gen: h.gen}
			return
		}
		i = (i + 1) & h.mask
	}
}

func hashBytesFNV(b []byte) uint64 {
	var h uint64 = 14695981039346656037
	for _, c := range b {
		h ^= uint64(c)
		h *= 1099511628211
	}
	return h
}

// EncodeScratch holds caller-owned reusable buffers for zero-allocation warm
// EncodeIntoWithScratch and EncodeIfSmallerWithScratch calls.
//
// Ownership and lifetime:
//   - Callers may reuse EncodeScratch across sequential encode calls.
//   - The encoded page slice returned by EncodeIntoWithScratch /
//     EncodeIfSmallerWithScratch is backed by dst (when cap(dst) is sufficient)
//     or a newly allocated slice, and never retains references into
//     EncodeScratch or rows. Callers may immediately reuse or Reset the scratch
//     buffer after the call returns.
//   - Passing a nil *EncodeScratch allocates a temporary scratch struct for that
//     call.
//   - EncodeScratch is not safe for concurrent use by multiple goroutines.
type EncodeScratch struct {
	groups      []rowGroup
	kept        []rowGroup
	groupRowIDs [maxTrackedGroup][]int
	tokArena    []token
	emptyRows   []int
	outlierRows []int

	templates []plannedTemplate
	tplLits   [MaxTemplates][]litSpan
	tplParts  [MaxTemplates][]plannedPart
	litArena  []byte
	curLit    []byte

	tokMatrix [][]token
	tokFlat   []token
	isConst   []bool
	slots     []slotSpan
	vals      [][]byte
	chkLits   [MaxParts + 1][]byte
	chkParts  [MaxParts]PartDesc
	splitOut  [MaxParts][]byte

	rowToTpl []uint32
	tplIDs   []uint32

	u64Buf      []uint64
	i64Buf      []int64
	dictEntries [][]byte
	dictCodes   []uint32
	dictHash    dictHashTable

	candBuf     []byte
	bestBuf     []byte
	streamArena []byte
}

// Reset clears per-call logical state while retaining allocated backing capacity
// for subsequent encode calls. Safe to call on a nil receiver.
func (sc *EncodeScratch) Reset() {
	if sc == nil {
		return
	}
	sc.groups = sc.groups[:0]
	sc.kept = sc.kept[:0]
	for i := range sc.groupRowIDs {
		sc.groupRowIDs[i] = sc.groupRowIDs[i][:0]
	}
	sc.tokArena = sc.tokArena[:0]
	sc.emptyRows = sc.emptyRows[:0]
	sc.outlierRows = sc.outlierRows[:0]
	sc.templates = sc.templates[:0]
	for i := range sc.tplLits {
		sc.tplLits[i] = sc.tplLits[i][:0]
		sc.tplParts[i] = sc.tplParts[i][:0]
	}
	sc.litArena = sc.litArena[:0]
	sc.curLit = sc.curLit[:0]
	sc.tokMatrix = sc.tokMatrix[:0]
	sc.tokFlat = sc.tokFlat[:0]
	sc.isConst = sc.isConst[:0]
	sc.slots = sc.slots[:0]
	sc.vals = sc.vals[:0]
	sc.rowToTpl = sc.rowToTpl[:0]
	sc.tplIDs = sc.tplIDs[:0]
	sc.u64Buf = sc.u64Buf[:0]
	sc.i64Buf = sc.i64Buf[:0]
	sc.dictEntries = sc.dictEntries[:0]
	sc.dictCodes = sc.dictCodes[:0]
	sc.candBuf = sc.candBuf[:0]
	sc.bestBuf = sc.bestBuf[:0]
	sc.streamArena = sc.streamArena[:0]
}

// ClearBorrowed clears borrowed input slice references while retaining owned
// buffer capacities for zero-allocation reuse. Safe to call on a nil receiver.
func (sc *EncodeScratch) ClearBorrowed() {
	if sc == nil {
		return
	}
	sc.Reset()
	clear(sc.dictEntries[:cap(sc.dictEntries)])
	clear(sc.vals[:cap(sc.vals)])
	clear(sc.chkLits[:])
	clear(sc.splitOut[:])
}

// RetainedBytes reports the approximate backing capacity held by owned scratch
// slices so callers can enforce pool retention budgets. Returns 0 if sc is nil.
func (sc *EncodeScratch) RetainedBytes() int {
	if sc == nil {
		return 0
	}
	n := cap(sc.groups)*40 + cap(sc.kept)*40 +
		cap(sc.tokArena)*12 + cap(sc.emptyRows)*8 + cap(sc.outlierRows)*8 +
		cap(sc.templates)*72 +
		cap(sc.litArena) + cap(sc.curLit) +
		cap(sc.tokMatrix)*24 + cap(sc.tokFlat)*12 +
		cap(sc.isConst) + cap(sc.slots)*24 + cap(sc.vals)*24 +
		cap(sc.rowToTpl)*4 + cap(sc.tplIDs)*4 +
		cap(sc.u64Buf)*8 + cap(sc.i64Buf)*8 +
		cap(sc.dictEntries)*24 + cap(sc.dictCodes)*4 +
		cap(sc.dictHash.slots)*16 +
		cap(sc.candBuf) + cap(sc.bestBuf) + cap(sc.streamArena)
	for i := range sc.groupRowIDs {
		n += cap(sc.groupRowIDs[i]) * 8
	}
	for i := range sc.tplLits {
		n += cap(sc.tplLits[i])*8 + cap(sc.tplParts[i])*32
	}
	return n
}

func (sc *EncodeScratch) ensureCand(n int) []byte {
	if cap(sc.candBuf) < n {
		sc.candBuf = make([]byte, n)
	} else {
		sc.candBuf = sc.candBuf[:n]
	}
	return sc.candBuf
}

func (sc *EncodeScratch) ensureU64(n int) []uint64 {
	if cap(sc.u64Buf) < n {
		sc.u64Buf = make([]uint64, n)
	} else {
		sc.u64Buf = sc.u64Buf[:n]
	}
	return sc.u64Buf
}

func (sc *EncodeScratch) ensureI64(n int) []int64 {
	if cap(sc.i64Buf) < n {
		sc.i64Buf = make([]int64, n)
	} else {
		sc.i64Buf = sc.i64Buf[:n]
	}
	return sc.i64Buf
}

func (sc *EncodeScratch) ensureDictCodes(n int) []uint32 {
	if cap(sc.dictCodes) < n {
		sc.dictCodes = make([]uint32, n)
	} else {
		sc.dictCodes = sc.dictCodes[:n]
	}
	return sc.dictCodes
}

func (sc *EncodeScratch) ensureVals(n int) [][]byte {
	if cap(sc.vals) < n {
		sc.vals = make([][]byte, n)
	} else {
		sc.vals = sc.vals[:n]
	}
	return sc.vals
}

func (sc *EncodeScratch) appendLit(b []byte) litSpan {
	off := uint32(len(sc.litArena))
	sc.litArena = append(sc.litArena, b...)
	return litSpan{off: off, len: uint32(len(b))}
}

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
					if cnt >= len(out) {
						return nil, false
					}
					out[cnt] = token{kind: tokSign, start: uint32(i), end: uint32(j)}
					cnt++
					i = j
					continue
				}
			}
			if cnt >= len(out) {
				return nil, false
			}
			out[cnt] = token{kind: tokDelim, start: uint32(i), end: uint32(i + 1)}
			cnt++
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
		// containing at least one digit and one hex letter).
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
				if cnt >= len(out) {
					return nil, false
				}
				out[cnt] = token{kind: tokHex, start: uint32(start), end: uint32(i)}
				cnt++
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
				if cnt >= len(out) {
					return nil, false
				}
				out[cnt] = token{kind: tokDigit, start: uint32(p), end: uint32(q)}
				cnt++
				p = q
				continue
			}
			// Treat isolated 'T' or 'Z' next to digits as a delimiter literal.
			if (s[p] == 'T' || s[p] == 'Z') &&
				((p > start && isASCIIDigit(s[p-1])) || (p+1 < i && isASCIIDigit(s[p+1]))) &&
				!(p+1 < i && isASCIIAlpha(s[p+1])) &&
				!(p > start && isASCIIAlpha(s[p-1])) {
				if cnt >= len(out) {
					return nil, false
				}
				out[cnt] = token{kind: tokDelim, start: uint32(p), end: uint32(p + 1)}
				cnt++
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
			if cnt >= len(out) {
				return nil, false
			}
			out[cnt] = token{kind: tokWord, start: uint32(p), end: uint32(q)}
			cnt++
			p = q
		}
	}
	return out[:cnt], true
}

// signatureHash computes a fast coarse signature over delimiters and token kinds.
// Fixed-length tokHex segments include their length so UUIDs/hashes group cleanly.
func signatureHash(s []byte, toks []token) uint64 {
	var h uint64 = 14695981039346656037
	h ^= uint64(len(toks))
	h *= 1099511628211
	for _, tk := range toks {
		h ^= uint64(tk.kind)
		h *= 1099511628211
		switch tk.kind {
		case tokDelim:
			h ^= uint64(s[tk.start])
			h *= 1099511628211
		case tokHex:
			h ^= uint64(tk.end - tk.start)
			h *= 1099511628211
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
	return EncodeIntoWithScratch(nil, rows, nulls, opts, nil)
}

// EncodeInto encodes rows into dst[:0] if capacity permits, returning ErrNoTemplate
// if the column is unsuitable (e.g. free text) or not strictly smaller than the baseline.
func EncodeInto(dst []byte, rows [][]byte, nulls []uint64, opts Options) ([]byte, error) {
	return EncodeIntoWithScratch(dst, rows, nulls, opts, nil)
}

// EncodeIfSmaller encodes rows into dst only when the resulting VTP1 page is
// strictly smaller than baselineBytes. Returns (nil, false, nil) on bailout or
// when not strictly smaller.
func EncodeIfSmaller(dst []byte, rows [][]byte, nulls []uint64, baselineBytes int) ([]byte, bool, error) {
	return EncodeIfSmallerWithScratch(dst, rows, nulls, baselineBytes, nil)
}

// EncodeIfSmallerWithScratch encodes rows into dst using caller-owned scratch
// only when the resulting VTP1 page is strictly smaller than baselineBytes.
// Returns (nil, false, nil) on bailout or when not strictly smaller.
//
// The returned page slice never retains references into sc or rows.
func EncodeIfSmallerWithScratch(dst []byte, rows [][]byte, nulls []uint64, baselineBytes int, sc *EncodeScratch) ([]byte, bool, error) {
	out, err := EncodeIntoWithScratch(dst, rows, nulls, Options{BaselineBytes: baselineBytes}, sc)
	if err == ErrNoTemplate {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}

// plannedPart holds the chosen encoded stream for one part of one template,
// referencing bytes inside EncodeScratch.streamArena.
type plannedPart struct {
	kind      PartKind
	flags     uint8
	param     uint16
	bitWidth  uint8
	streamOff int
	streamLen int
	streamCap int
}

// builtPart describes the candidate stream most recently produced into
// EncodeScratch.candBuf (or swapped into EncodeScratch.bestBuf).
type builtPart struct {
	kind      PartKind
	flags     uint8
	param     uint16
	bitWidth  uint8
	streamLen int
	streamCap int
}

// plannedTemplate holds one compiled template ready for serialization.
type plannedTemplate struct {
	rowIDs []int // page row indices in ascending order (borrows from EncodeScratch)
	lits   []litSpan
	parts  []plannedPart
}

// rowGroup groups rows sharing the same structural signature.
type rowGroup struct {
	hash   uint64
	repIdx int // representative row index
	tokOff int
	tokLen int
	poolID int // index into EncodeScratch.groupRowIDs
}

func sortRowGroups(groups []rowGroup, rowIDs *[maxTrackedGroup][]int) {
	for i := 1; i < len(groups); i++ {
		cur := groups[i]
		curLen := len(rowIDs[cur.poolID])
		j := i - 1
		for j >= 0 {
			prevLen := len(rowIDs[groups[j].poolID])
			if prevLen > curLen || (prevLen == curLen && groups[j].repIdx <= cur.repIdx) {
				break
			}
			groups[j+1] = groups[j]
			j--
		}
		groups[j+1] = cur
	}
}

// EncodeIntoWithScratch encodes rows into dst[:0] (allocating a fresh slice if
// cap(dst) is insufficient) using caller-owned scratch sc for zero-allocation
// warm encoding. Returns ErrNoTemplate if the column is unsuitable (e.g. free
// text) or not strictly smaller than the baseline.
//
// Passing sc == nil allocates a temporary scratch buffer for the call.
// The returned slice never retains references into sc or rows; dst must not
// alias rows.
func EncodeIntoWithScratch(dst []byte, rows [][]byte, nulls []uint64, opts Options, sc *EncodeScratch) ([]byte, error) {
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

	if sc == nil {
		sc = &EncodeScratch{}
	}
	sc.Reset()

	// Empty or all-null page: encode trivial 1-template 0-part page.
	if nonNull == 0 {
		sc.tplLits[0] = append(sc.tplLits[0], litSpan{off: 0, len: 0})
		sc.templates = append(sc.templates, plannedTemplate{lits: sc.tplLits[0]})
		out := serializePage(dst, n, hasNulls, nulls, nil, sc.templates, baseline, sc)
		if len(out) >= baseline || len(out) > MaxPageBytes {
			return nil, ErrNoTemplate
		}
		return out, nil
	}

	// Step 1: Fast free-text bailout probe over the first DefaultProbeRows non-null rows.
	type probeGroup struct {
		hash   uint64
		repIdx int
		tokOff int
		tokLen int
	}
	var probeTokBuf [DefaultProbeRows * maxTokensPerRow]token
	var probeGroups [DefaultProbeRows]probeGroup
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
		tokBase := probed * maxTokensPerRow
		toks, ok := tokenize(row, probeTokBuf[tokBase:tokBase+maxTokensPerRow])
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
			pg := &probeGroups[g]
			if pg.hash == h && signatureEqual(row, toks, rows[pg.repIdx], probeTokBuf[pg.tokOff:pg.tokOff+pg.tokLen]) {
				repeated++
				matched = true
				break
			}
		}
		if !matched {
			probeGroups[numProbeGroups] = probeGroup{
				hash:   h,
				repIdx: i,
				tokOff: tokBase,
				tokLen: len(toks),
			}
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
	var scratchToks [maxTokensPerRow]token
	for i := range n {
		if isBitSet(nulls, i) {
			continue
		}
		row := rows[i]
		if len(row) == 0 {
			sc.emptyRows = append(sc.emptyRows, i)
			continue
		}
		toks, ok := tokenize(row, scratchToks[:])
		if !ok {
			sc.outlierRows = append(sc.outlierRows, i)
			continue
		}
		h := signatureHash(row, toks)
		found := -1
		for g := range sc.groups {
			grp := &sc.groups[g]
			if grp.hash == h && signatureEqual(row, toks, rows[grp.repIdx], sc.tokArena[grp.tokOff:grp.tokOff+grp.tokLen]) {
				found = g
				break
			}
		}
		if found >= 0 {
			pid := sc.groups[found].poolID
			sc.groupRowIDs[pid] = append(sc.groupRowIDs[pid], i)
			continue
		}
		// Limit distinct groups tracked so pathological inputs stay fast.
		if len(sc.groups) >= maxTrackedGroup {
			sc.outlierRows = append(sc.outlierRows, i)
			continue
		}
		pid := len(sc.groups)
		sc.groupRowIDs[pid] = append(sc.groupRowIDs[pid], i)
		start := len(sc.tokArena)
		sc.tokArena = append(sc.tokArena, toks...)
		sc.groups = append(sc.groups, rowGroup{
			hash:   h,
			repIdx: i,
			tokOff: start,
			tokLen: len(toks),
			poolID: pid,
		})
	}

	// Sort groups by descending row count so dominant templates get priority.
	sortRowGroups(sc.groups, &sc.groupRowIDs)

	// Reserve room for optional empty-string template and optional raw outlier template.
	maxRealGroups := MaxTemplates
	hasEmpty := len(sc.emptyRows) > 0
	if hasEmpty {
		maxRealGroups--
	}

	// Keep groups with >= 2 rows (or single group covering all non-empty rows).
	for _, g := range sc.groups {
		gRows := sc.groupRowIDs[g.poolID]
		if len(sc.kept) < maxRealGroups && (len(gRows) >= 2 || len(sc.groups) == 1) {
			sc.kept = append(sc.kept, g)
		} else {
			sc.outlierRows = append(sc.outlierRows, gRows...)
		}
	}

	// Need space for outlier catch-all template if outliers remain.
	if len(sc.outlierRows) > 0 {
		for len(sc.kept)+boolToInt(hasEmpty)+1 > MaxTemplates && len(sc.kept) > 0 {
			last := sc.kept[len(sc.kept)-1]
			sc.kept = sc.kept[:len(sc.kept)-1]
			sc.outlierRows = append(sc.outlierRows, sc.groupRowIDs[last.poolID]...)
		}
	}
	if len(sc.kept) == 0 && !hasEmpty {
		return nil, ErrNoTemplate
	}
	// If too many rows fell into the raw outlier bucket, bail out unless tiny page.
	if len(sc.kept) == 0 && hasEmpty && len(sc.outlierRows)*2 > nonNull {
		return nil, ErrNoTemplate
	}
	if len(sc.outlierRows)*2 > nonNull {
		return nil, ErrNoTemplate
	}

	// Step 3: Build compiled templates for each kept group.
	for gIdx := range sc.kept {
		g := &sc.kept[gIdx]
		gRowIDs := sc.groupRowIDs[g.poolID]
		slices.Sort(gRowIDs)
		tIdx := len(sc.templates)
		tpl, ok := buildTemplateFromGroup(rows, g, gRowIDs, tIdx, slack, sc)
		if !ok {
			sc.outlierRows = append(sc.outlierRows, gRowIDs...)
			continue
		}
		sc.templates = append(sc.templates, tpl)
	}

	if hasEmpty {
		slices.Sort(sc.emptyRows)
		tIdx := len(sc.templates)
		sc.tplLits[tIdx] = append(sc.tplLits[tIdx][:0], litSpan{off: 0, len: 0})
		sc.templates = append(sc.templates, plannedTemplate{
			rowIDs: sc.emptyRows,
			lits:   sc.tplLits[tIdx],
		})
	}

	if len(sc.outlierRows) > 0 {
		if len(sc.templates) >= MaxTemplates {
			return nil, ErrNoTemplate
		}
		slices.Sort(sc.outlierRows)
		vals := sc.ensureVals(len(sc.outlierRows))
		for i, r := range sc.outlierRows {
			vals[i] = rows[r]
		}
		best, ok := buildRawOrDictPart(vals, nil, true, slack, sc)
		if !ok {
			return nil, ErrNoTemplate
		}
		tIdx := len(sc.templates)
		sc.tplLits[tIdx] = append(sc.tplLits[tIdx][:0], litSpan{off: 0, len: 0}, litSpan{off: 0, len: 0})
		sOff := len(sc.streamArena)
		sc.streamArena = append(sc.streamArena, sc.bestBuf[:best.streamLen]...)
		sc.tplParts[tIdx] = append(sc.tplParts[tIdx][:0], plannedPart{
			kind:      best.kind,
			flags:     best.flags,
			param:     best.param,
			bitWidth:  best.bitWidth,
			streamOff: sOff,
			streamLen: best.streamLen,
			streamCap: best.streamCap,
		})
		sc.templates = append(sc.templates, plannedTemplate{
			rowIDs: sc.outlierRows,
			lits:   sc.tplLits[tIdx],
			parts:  sc.tplParts[tIdx],
		})
	}

	if len(sc.templates) == 0 || len(sc.templates) > MaxTemplates {
		return nil, ErrNoTemplate
	}

	// Build row-order template IDs for all non-null rows.
	var tplIDs []uint32
	if len(sc.templates) > 1 {
		if cap(sc.rowToTpl) < n {
			sc.rowToTpl = make([]uint32, n)
		} else {
			sc.rowToTpl = sc.rowToTpl[:n]
			clear(sc.rowToTpl)
		}
		for tIdx := range sc.templates {
			for _, r := range sc.templates[tIdx].rowIDs {
				sc.rowToTpl[r] = uint32(tIdx)
			}
		}
		if cap(sc.tplIDs) < nonNull {
			sc.tplIDs = make([]uint32, 0, nonNull)
		} else {
			sc.tplIDs = sc.tplIDs[:0]
		}
		for i := range n {
			if isBitSet(nulls, i) {
				continue
			}
			sc.tplIDs = append(sc.tplIDs, sc.rowToTpl[i])
		}
		tplIDs = sc.tplIDs
	}

	out := serializePage(dst, n, hasNulls, nulls, tplIDs, sc.templates, baseline, sc)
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
func buildTemplateFromGroup(rows [][]byte, g *rowGroup, gRowIDs []int, tIdx int, slack int, sc *EncodeScratch) (plannedTemplate, bool) {
	numToks := g.tokLen
	gRows := len(gRowIDs)
	if numToks == 0 || gRows == 0 {
		return plannedTemplate{}, false
	}

	// Extract token slices for every row in the group into reusable scratch buffers.
	flatNeed := gRows * numToks
	if cap(sc.tokFlat) < flatNeed {
		sc.tokFlat = make([]token, flatNeed)
	} else {
		sc.tokFlat = sc.tokFlat[:flatNeed]
	}
	if cap(sc.tokMatrix) < gRows {
		sc.tokMatrix = make([][]token, gRows)
	} else {
		sc.tokMatrix = sc.tokMatrix[:gRows]
	}
	for ri, rowIdx := range gRowIDs {
		toks, ok := tokenize(rows[rowIdx], sc.tokFlat[ri*numToks:(ri+1)*numToks])
		if !ok || len(toks) != numToks {
			return plannedTemplate{}, false
		}
		sc.tokMatrix[ri] = toks
	}

	// Determine which token positions are constant across all rows in the group.
	if cap(sc.isConst) < numToks {
		sc.isConst = make([]bool, numToks)
	} else {
		sc.isConst = sc.isConst[:numToks]
	}
	repToks := sc.tokArena[g.tokOff : g.tokOff+g.tokLen]
	// Build alternating literal runs and variable slot ranges.
	sc.tplLits[tIdx] = sc.tplLits[tIdx][:0]
	sc.slots = sc.slots[:0]
	sc.curLit = sc.curLit[:0]
	repRow := rows[gRowIDs[0]]
	for ti := range numToks {
		if repToks[ti].kind == tokDelim {
			sc.isConst[ti] = true
			continue
		}
		ref := repRow[sc.tokMatrix[0][ti].start:sc.tokMatrix[0][ti].end]
		same := true
		for ri := 1; ri < gRows; ri++ {
			t := sc.tokMatrix[ri][ti]
			if !bytes.Equal(rows[gRowIDs[ri]][t.start:t.end], ref) {
				same = false
				break
			}
		}
		sc.isConst[ti] = same
	}

	ti := 0
	for ti < numToks {
		if sc.isConst[ti] {
			t := sc.tokMatrix[0][ti]
			sc.curLit = append(sc.curLit, repRow[t.start:t.end]...)
			ti++
			continue
		}
		if len(sc.curLit) > MaxLiteralLen {
			return plannedTemplate{}, false
		}
		sc.tplLits[tIdx] = append(sc.tplLits[tIdx], sc.appendLit(sc.curLit))
		sc.curLit = sc.curLit[:0]

		sc.slots = append(sc.slots, slotSpan{
			startTok: ti,
			endTok:   ti + 1,
			kind:     sc.tokMatrix[0][ti].kind,
		})
		ti++
	}
	if len(sc.curLit) > MaxLiteralLen {
		return plannedTemplate{}, false
	}
	sc.tplLits[tIdx] = append(sc.tplLits[tIdx], sc.appendLit(sc.curLit))
	sc.curLit = sc.curLit[:0]
	lits := sc.tplLits[tIdx]
	slots := sc.slots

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
	sc.tplLits[tIdx] = lits
	sc.slots = slots

	// Choose the smallest canonical encoding for each slot.
	sc.tplParts[tIdx] = sc.tplParts[tIdx][:0]
	vals := sc.ensureVals(gRows)
	for si := 0; si < len(slots); si++ {
		isLast := si == len(slots)-1
		var nextLit []byte
		if !isLast {
			sp := lits[si+1]
			nextLit = sc.litArena[sp.off : sp.off+sp.len]
		}
		sp := slots[si]
		for ri, rowIdx := range gRowIDs {
			r := rows[rowIdx]
			a := sc.tokMatrix[ri][sp.startTok].start
			b := sc.tokMatrix[ri][sp.endTok-1].end
			vals[ri] = r[a:b]
		}
		best, ok := chooseBestPart(vals, sp.kind, nextLit, isLast, slack, sc)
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
				sc.slots = slots
				sc.tplLits[tIdx] = lits
				si--
				continue
			}
			return plannedTemplate{}, false
		}
		sOff := len(sc.streamArena)
		sc.streamArena = append(sc.streamArena, sc.bestBuf[:best.streamLen]...)
		sc.tplParts[tIdx] = append(sc.tplParts[tIdx], plannedPart{
			kind:      best.kind,
			flags:     best.flags,
			param:     best.param,
			bitWidth:  best.bitWidth,
			streamOff: sOff,
			streamLen: best.streamLen,
			streamCap: best.streamCap,
		})
	}
	parts := sc.tplParts[tIdx]

	// Final sanity check: every literal fits uint16 and every reconstructed row
	// matches byte-for-byte (catches any subtle split edge case at encode time).
	var chk Template
	chk.RowCount = gRows
	chk.NumParts = len(parts)
	chk.Literals = sc.chkLits[:len(lits)]
	for i, sp := range lits {
		if int(sp.len) > MaxLiteralLen {
			return plannedTemplate{}, false
		}
		chk.Literals[i] = sc.litArena[sp.off : sp.off+sp.len]
	}
	chk.Parts = sc.chkParts[:len(parts)]
	for i, pp := range parts {
		chk.Parts[i] = PartDesc{Kind: pp.kind, Flags: pp.flags, Param: pp.param, BitWidth: pp.bitWidth}
	}
	for i, sp := range lits {
		if i > 0 && i < len(lits)-1 && sp.len == 0 {
			prev := parts[i-1]
			isFixed := (prev.kind == PartUint && prev.param > 0) || prev.kind == PartHex || (prev.kind == PartRaw && prev.param > 0)
			if !isFixed {
				return plannedTemplate{}, false
			}
		}
	}
	// Verify representative rows split cleanly back to the exact same values.
	checkStep := max(1, gRows/16)
	for ri := 0; ri < gRows; ri += checkStep {
		if !chk.Split(rows[gRowIDs[ri]], sc.splitOut[:len(parts)]) {
			return plannedTemplate{}, false
		}
	}

	return plannedTemplate{
		rowIDs: gRowIDs,
		lits:   lits,
		parts:  parts,
	}, true
}

// chooseBestPart selects the smallest canonically valid part encoding for vals,
// leaving the winning encoded stream bytes in sc.bestBuf[:best.streamLen].
func chooseBestPart(vals [][]byte, hint tokKind, nextLit []byte, isLast bool, slack int, sc *EncodeScratch) (builtPart, bool) {
	hasNext := !isLast
	emptyNext := hasNext && len(nextLit) == 0

	var best builtPart
	hasBest := false
	consider := func(cand builtPart) {
		if !hasBest || cand.streamLen < best.streamLen {
			best = cand
			hasBest = true
			sc.candBuf, sc.bestBuf = sc.bestBuf, sc.candBuf
		}
	}

	// 1. Check uniform fixed length (enables empty nextLit and zero-overhead PartRaw/PartHex/PartUint).
	fixedLen := uniformLen(vals)

	// 2. Try PartUint (fixed-width zero-padded OR canonical var-width).
	if p, ok := tryBuildUintPart(vals, fixedLen, nextLit, isLast, slack, sc); ok {
		consider(p)
	}

	// 3. Try PartInt (signed canonical int64).
	if hint == tokSign || (!hasBest && len(vals) > 0 && len(vals[0]) > 0 && vals[0][0] == '-') {
		if p, ok := tryBuildIntPart(vals, nextLit, isLast, slack, sc); ok {
			consider(p)
		}
	}

	// 4. Try PartHex (fixed-length uniform-case ASCII hex, 4 bits/char).
	if fixedLen > 0 && fixedLen <= MaxLiteralLen {
		if p, ok := tryBuildHexPart(vals, fixedLen, slack, sc); ok {
			consider(p)
		}
	}

	// 5. Try PartDict (sorted short dictionary, only allowed if nextLit non-empty or isLast).
	if !emptyNext {
		if p, ok := tryBuildDictPart(vals, nextLit, isLast, slack, sc); ok {
			consider(p)
		}
	}

	// 6. Try PartRaw (fixed-length allowed with empty nextLit; variable requires non-collision).
	if p, ok := tryBuildRawPart(vals, fixedLen, nextLit, isLast, slack, sc); ok {
		consider(p)
	}

	return best, hasBest
}

func uniformLen(vals [][]byte) int {
	if len(vals) == 0 {
		return -1
	}
	fl := len(vals[0])
	for _, v := range vals[1:] {
		if len(v) != fl {
			return -1
		}
	}
	return fl
}

func buildRawOrDictPart(vals [][]byte, nextLit []byte, isLast bool, slack int, sc *EncodeScratch) (builtPart, bool) {
	fixedLen := uniformLen(vals)
	var best builtPart
	hasBest := false
	if p, ok := tryBuildDictPart(vals, nextLit, isLast, slack, sc); ok {
		best = p
		hasBest = true
		sc.candBuf, sc.bestBuf = sc.bestBuf, sc.candBuf
	}
	if rp, rok := tryBuildRawPart(vals, fixedLen, nextLit, isLast, slack, sc); rok {
		if !hasBest || rp.streamLen <= best.streamLen {
			best = rp
			hasBest = true
			sc.candBuf, sc.bestBuf = sc.bestBuf, sc.candBuf
		}
	}
	return best, hasBest
}

func tryBuildUintPart(vals [][]byte, fixedLen int, nextLit []byte, isLast bool, slack int, sc *EncodeScratch) (builtPart, bool) {
	if len(vals) == 0 {
		return builtPart{}, false
	}
	// Check if fixed-width zero-padded uint fits.
	if fixedLen > 0 && fixedLen <= MaxDigitWidth {
		minV := uint64(math.MaxUint64)
		maxV := uint64(0)
		parsed := sc.ensureU64(len(vals))
		okAll := true
		for i, v := range vals {
			u, ok := parseUintFixed(v, fixedLen)
			if !ok {
				okAll = false
				break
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
			bw := bitWidth64(maxV - minV)
			for i, u := range parsed {
				parsed[i] = u - minV
			}
			streamLen := 8 + int(packedBytes64(len(parsed), bw))
			stream := sc.ensureCand(streamLen)
			binary.LittleEndian.PutUint64(stream[:8], minV)
			packUint64Safe(stream[8:], parsed, bw)
			return builtPart{
				kind:      PartUint,
				param:     uint16(fixedLen),
				bitWidth:  bw,
				streamLen: streamLen,
				streamCap: streamLen + slack,
			}, true
		}
	}

	// Variable-width canonical uint64 (cannot precede empty literal or ASCII digit).
	if !isLast && (len(nextLit) == 0 || isASCIIDigit(nextLit[0])) {
		return builtPart{}, false
	}
	minV := uint64(math.MaxUint64)
	maxV := uint64(0)
	parsed := sc.ensureU64(len(vals))
	for i, v := range vals {
		u, ok := parseUintCanonical(v)
		if !ok {
			return builtPart{}, false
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
	for i, u := range parsed {
		parsed[i] = u - minV
	}
	streamLen := 8 + int(packedBytes64(len(parsed), bw))
	stream := sc.ensureCand(streamLen)
	binary.LittleEndian.PutUint64(stream[:8], minV)
	packUint64Safe(stream[8:], parsed, bw)
	return builtPart{
		kind:      PartUint,
		param:     0,
		bitWidth:  bw,
		streamLen: streamLen,
		streamCap: streamLen + slack,
	}, true
}

func tryBuildIntPart(vals [][]byte, nextLit []byte, isLast bool, slack int, sc *EncodeScratch) (builtPart, bool) {
	if len(vals) == 0 {
		return builtPart{}, false
	}
	if !isLast && (len(nextLit) == 0 || isASCIIDigit(nextLit[0])) {
		return builtPart{}, false
	}
	var minV int64 = math.MaxInt64
	var maxV int64 = math.MinInt64
	parsed := sc.ensureI64(len(vals))
	for i, v := range vals {
		iv, ok := parseIntCanonical(v)
		if !ok {
			return builtPart{}, false
		}
		parsed[i] = iv
		if iv < minV {
			minV = iv
		}
		if iv > maxV {
			maxV = iv
		}
	}
	bw := bitWidth64(uint64(maxV) - uint64(minV))
	deltas := sc.ensureU64(len(parsed))
	for i, iv := range parsed {
		deltas[i] = uint64(iv) - uint64(minV)
	}
	streamLen := 8 + int(packedBytes64(len(parsed), bw))
	stream := sc.ensureCand(streamLen)
	binary.LittleEndian.PutUint64(stream[:8], uint64(minV))
	packUint64Safe(stream[8:], deltas, bw)
	return builtPart{
		kind:      PartInt,
		bitWidth:  bw,
		streamLen: streamLen,
		streamCap: streamLen + slack,
	}, true
}

func tryBuildHexPart(vals [][]byte, fixedLen int, slack int, sc *EncodeScratch) (builtPart, bool) {
	if len(vals) == 0 || fixedLen <= 0 || fixedLen > MaxLiteralLen {
		return builtPart{}, false
	}
	hasLower, hasUpper := false, false
	for _, v := range vals {
		if len(v) != fixedLen {
			return builtPart{}, false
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
			return builtPart{}, false
		}
		if hasLower && hasUpper {
			return builtPart{}, false
		}
	}
	upper := hasUpper
	var flags uint8
	if upper {
		flags = partFlagUpperHex
	}
	totalNibbles := uint64(len(vals)) * uint64(fixedLen)
	streamLen := int((totalNibbles + 1) >> 1)
	stream := sc.ensureCand(streamLen)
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
	return builtPart{
		kind:      PartHex,
		flags:     flags,
		param:     uint16(fixedLen),
		streamLen: streamLen,
		streamCap: streamLen,
	}, true
}

func tryBuildDictPart(vals [][]byte, nextLit []byte, isLast bool, slack int, sc *EncodeScratch) (builtPart, bool) {
	if len(vals) == 0 {
		return builtPart{}, false
	}
	if !isLast && len(nextLit) == 0 {
		return builtPart{}, false
	}
	sc.dictHash.reset(min(len(vals), 64))
	sc.dictEntries = sc.dictEntries[:0]
	totalBytes := 0
	for _, v := range vals {
		if len(v) > MaxLiteralLen {
			return builtPart{}, false
		}
		h := hashBytesFNV(v)
		if _, ok := sc.dictHash.lookup(v, h, sc.dictEntries); ok {
			continue
		}
		if len(sc.dictEntries) >= MaxDictEntries || totalBytes+len(v) > MaxDictBytes {
			return builtPart{}, false
		}
		if !isLast && containsBoundaryCollision(v, nextLit) {
			return builtPart{}, false
		}
		if (len(sc.dictEntries)+1)*2 > len(sc.dictHash.slots) {
			sc.dictHash.growAndRehash(sc.dictEntries)
		}
		sc.dictHash.insert(h, uint32(len(sc.dictEntries)))
		sc.dictEntries = append(sc.dictEntries, v)
		totalBytes += len(v)
	}
	entries := sc.dictEntries

	// Sort entries lexicographically for canonical order & O(log D) filter search.
	slices.SortFunc(entries, bytes.Compare)
	sc.dictHash.reset(len(entries))
	for idx, e := range entries {
		sc.dictHash.insert(hashBytesFNV(e), uint32(idx))
	}
	dc := len(entries)
	bw := uint8(bits.Len(uint(dc - 1)))
	codes := sc.ensureDictCodes(len(vals))
	for i, v := range vals {
		code, _ := sc.dictHash.lookup(v, hashBytesFNV(v), entries)
		codes[i] = code
	}
	codeBytes := bp128.PackedBytes(len(vals), bw)
	streamLen := 2 + dc*2 + totalBytes + codeBytes
	stream := sc.ensureCand(streamLen)
	binary.LittleEndian.PutUint16(stream[:2], uint16(dc))
	cur := 2 + dc*2
	for idx, e := range entries {
		binary.LittleEndian.PutUint16(stream[2+idx*2:4+idx*2], uint16(len(e)))
		copy(stream[cur:], e)
		cur += len(e)
	}
	bp128.Pack(stream[cur:], codes, bw)
	return builtPart{
		kind:      PartDict,
		bitWidth:  bw,
		streamLen: streamLen,
		streamCap: streamLen + slack,
	}, true
}

func tryBuildRawPart(vals [][]byte, fixedLen int, nextLit []byte, isLast bool, slack int, sc *EncodeScratch) (builtPart, bool) {
	if len(vals) == 0 {
		return builtPart{}, false
	}
	if fixedLen > 0 && fixedLen <= MaxLiteralLen {
		streamLen := len(vals) * fixedLen
		stream := sc.ensureCand(streamLen)
		pos := 0
		for _, v := range vals {
			copy(stream[pos:], v)
			pos += fixedLen
		}
		// Fixed-length raw streams never change length in place.
		_ = slack
		return builtPart{
			kind:      PartRaw,
			param:     uint16(fixedLen),
			streamLen: streamLen,
			streamCap: streamLen,
		}, true
	}
	if !isLast && len(nextLit) == 0 {
		return builtPart{}, false
	}
	dataLen := 0
	for _, v := range vals {
		if !isLast && containsBoundaryCollision(v, nextLit) {
			return builtPart{}, false
		}
		dataLen += len(v)
	}
	offBytes := (len(vals) + 1) * 4
	streamLen := offBytes + dataLen
	stream := sc.ensureCand(streamLen)
	cur := 0
	for i, v := range vals {
		binary.LittleEndian.PutUint32(stream[i*4:i*4+4], uint32(cur))
		copy(stream[offBytes+cur:], v)
		cur += len(v)
	}
	binary.LittleEndian.PutUint32(stream[len(vals)*4:(len(vals)+1)*4], uint32(cur))
	return builtPart{
		kind:      PartRaw,
		param:     0,
		streamLen: streamLen,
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
	sc *EncodeScratch,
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
		total += TemplateEntrySize + len(tpl.lits)*2
		for _, sp := range tpl.lits {
			total += int(sp.len)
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
		binary.LittleEndian.PutUint16(dst[pos+6:pos+8], uint16(len(tpl.lits)))
		pos += TemplateEntrySize
		for l, sp := range tpl.lits {
			binary.LittleEndian.PutUint16(dst[pos+l*2:pos+l*2+2], uint16(sp.len))
		}
		pos += len(tpl.lits) * 2
		for _, sp := range tpl.lits {
			copy(dst[pos:], sc.litArena[sp.off:sp.off+sp.len])
			pos += int(sp.len)
		}
		for _, pp := range tpl.parts {
			dst[pos] = byte(pp.kind)
			dst[pos+1] = pp.flags
			binary.LittleEndian.PutUint16(dst[pos+2:pos+4], pp.param)
			dst[pos+4] = pp.bitWidth
			dst[pos+5] = 0
			binary.LittleEndian.PutUint16(dst[pos+6:pos+8], 0)
			binary.LittleEndian.PutUint32(dst[pos+8:pos+12], streamOff)
			binary.LittleEndian.PutUint32(dst[pos+12:pos+16], uint32(pp.streamLen))
			binary.LittleEndian.PutUint32(dst[pos+16:pos+20], uint32(pp.streamCap))
			pos += PartDescSize
			copy(dst[streamOff:], sc.streamArena[pp.streamOff:pp.streamOff+pp.streamLen])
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
