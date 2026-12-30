package primaryleaf

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/thesyncim/vibecodec/storeframe"
	"github.com/thesyncim/vibejson/x/byteview"
)

// PlanPrefix derives the deterministic template/dictionary/token plan for the
// first count extracted rows: template census first, then dictionary
// selection, then token sizing. The amortization predicate is evaluated with
// dictionary-free typed token costs so it remains a pure function of the
// prefix's rows.
func (b *UnifiedLeafPlanner) PlanPrefix(count int) (*UnifiedPrefixPlan, error) {
	if count < 0 || count > len(b.Rows) {
		return nil, fmt.Errorf("%w: unified prefix count", ErrInvalidWrite)
	}
	plan := &b.Plan
	plan.Count = count
	plan.Templated = slices.Grow(plan.Templated[:0], len(b.Shapes))[:len(b.Shapes)]
	plan.TemplateShapes = plan.TemplateShapes[:0]
	plan.TemplateBytes = 0
	plan.DictionaryBytes = 0
	plan.HeapBytes = 0
	plan.TrivialRows = 0
	plan.LiveRows = 0
	b.ShapeRows = slices.Grow(b.ShapeRows[:0], len(b.Shapes))[:len(b.Shapes)]
	b.ShapeSavings = slices.Grow(b.ShapeSavings[:0], len(b.Shapes))[:len(b.Shapes)]
	for s := range b.Shapes {
		plan.Templated[s] = -1
		b.ShapeRows[s] = 0
		b.ShapeSavings[s] = 0
	}
	for i := 0; i < count; i++ {
		row := &b.Rows[i]
		if row.Shape < 0 {
			continue
		}
		b.ShapeRows[row.Shape]++
		// Each templated row saves canonicalLen - tokenStreamLen - 1,
		// the -1 charging the row its templateID byte.
		b.ShapeSavings[row.Shape] += int64(row.Length) - int64(row.TokensNoDict) - 1
	}
	for s := range b.Shapes {
		if b.ShapeRows[s] == 0 || len(plan.TemplateShapes) >= unifiedMaxTemplates {
			continue
		}
		if int64(b.Shapes[s].EntryBytes)+4 <= b.ShapeSavings[s] {
			plan.Templated[s] = int32(len(plan.TemplateShapes))
			plan.TemplateShapes = append(plan.TemplateShapes, s)
			plan.TemplateBytes += 4 + b.Shapes[s].EntryBytes
		}
	}

	b.Counts.Reset()
	if b.Counts.SlotCount() == 0 {
		b.Counts.Reserve(128)
	}
	for i := 0; i < count; i++ {
		row := &b.Rows[i]
		if row.Shape < 0 || plan.Templated[row.Shape] < 0 {
			continue
		}
		canon := b.CanonicalOf(i)
		for _, span := range b.Spans[row.SpanStart:row.SpanEnd] {
			value := canon[span.Start:span.End]
			if _, scalar := ScalarPatchValueClass(value); scalar {
				continue
			}
			if p, ok := b.Counts.GetPtr(value); ok {
				*p++
			} else {
				b.Counts.Put(value, 1)
			}
		}
	}
	plan.DictionaryBytes = b.SelectDictionary()

	for i := 0; i < count; i++ {
		keyBytes := len(b.KeyAt(i))
		if keyBytes >= commonPrimaryLeafEscapeLength {
			keyBytes++
		}
		plan.HeapBytes += keyBytes + b.RowBodyBytes(i, plan)
		plan.LiveRows++
	}
	plan.ContentBytes = commonPrimaryUnifiedHeaderBytes +
		plan.TemplateBytes + plan.DictionaryBytes + plan.HeapBytes
	return plan, nil
}

// SelectDictionary derives the deterministic dictionary from b.Counts and
// returns its encoded section bytes.
func (b *UnifiedLeafPlanner) SelectDictionary() int {
	b.DictionaryID.Reset()
	b.Dictionary = b.Dictionary[:0]
	if b.Counts.Len() == 0 {
		return 0
	}
	if b.DictionaryID.SlotCount() == 0 {
		b.DictionaryID.Reserve(unifiedTokenDictLimit)
	}
	b.Counts.Iterate(func(value []byte, n int) bool {
		cost, _ := ScalarPatchValueClass(value)
		saving := n*cost - (n + 4 + len(value))
		if saving > 0 {
			b.Dictionary = append(b.Dictionary, DictionaryCandidate{
				Value: byteview.String(value), Count: n, Saving: saving,
			})
		}
		return true
	})
	slices.SortFunc(b.Dictionary, func(x, y DictionaryCandidate) int {
		if x.Saving != y.Saving {
			return y.Saving - x.Saving
		}
		return strings.Compare(x.Value, y.Value)
	})
	if len(b.Dictionary) > unifiedTokenDictLimit {
		b.Dictionary = b.Dictionary[:unifiedTokenDictLimit]
	}
	dictionaryBytes := 0
	for id, candidate := range b.Dictionary {
		b.DictionaryID.PutString(candidate.Value, uint8(id))
		dictionaryBytes += 4 + len(candidate.Value)
	}
	return dictionaryBytes
}

// RowBodyBytes is the encoded row-body cost of row i under plan, counting
// trivial rows for the census as a side effect of the shared classification.
func (b *UnifiedLeafPlanner) RowBodyBytes(i int, plan *UnifiedPrefixPlan) int {
	row := &b.Rows[i]
	if row.Shape < 0 {
		return CommonPrimaryLeafOverflowBytes
	}
	if plan.Templated[row.Shape] < 0 {
		plan.TrivialRows++
		return 1 + int(row.Length)
	}
	canon := b.CanonicalOf(i)
	body := 1
	for _, span := range b.Spans[row.SpanStart:row.SpanEnd] {
		value := canon[span.Start:span.End]
		if b.DictionaryID.Has(value) {
			body++
			continue
		}
		cost, _ := ScalarPatchValueClass(value)
		body += cost
	}
	return body
}

// RawRenderCapacity returns the largest row prefix whose canonical renders
// fit one raw wide envelope of extentBytes.
func (b *UnifiedLeafPlanner) RawRenderCapacity(extentBytes int) int {
	capacity := extentBytes - storeframe.PageHeaderSize - storeframe.PageTrailerSize
	contentBytes := commonPrimaryUnifiedHeaderBytes
	count := 0
	for count < CommonPrimaryLeafWideSlots && count < len(b.Rows) {
		keyLen := len(b.KeyAt(count))
		grown := contentBytes + keyLen + b.trivialValueBytes(count)
		if keyLen >= commonPrimaryLeafEscapeLength {
			grown++
		}
		layout := LayoutFor(CommonPrimaryLeafWide, count+1, extentBytes)
		if layout.HeapStart+grown > capacity {
			break
		}
		contentBytes = grown
		count++
	}
	return count
}

func (b *UnifiedLeafPlanner) trivialValueBytes(row int) int {
	if b.Rows[row].Shape < 0 {
		return CommonPrimaryLeafOverflowBytes
	}
	return 1 + int(b.Rows[row].Length)
}

// CommonPrimaryUnifiedInsertedTrivialBytes reports the exact increase to a
// leaf's no-compression content total for one new inline row.
func CommonPrimaryUnifiedInsertedTrivialBytes(key []byte, valueBytes int) int {
	if len(key) == 0 || len(key) > CommonPrimaryLeafMaxKeyBytes ||
		valueBytes <= 0 {
		return 0
	}
	total := len(key) + 1 + valueBytes
	if len(key) >= commonPrimaryLeafEscapeLength {
		total++
	}
	return total
}

// unifiedLeafExtents are the physical extents the packing search tries,
// smallest first so an equal bytes-per-row tie keeps the smaller extent.
var unifiedLeafExtents = [...]int{
	CommonPrimaryLeafNarrowBytes, CommonPrimaryLeafWideBytes,
	16 << 10, 32 << 10, 64 << 10,
}

// PlanLeaf runs the single packing planner over the front of window: for each
// extent in {4..64 KiB}, binary-search the largest lexical row prefix that
// encodes within the extent, places within the 256-slot wide class, and holds
// <= 256 rows; choose the extent minimizing bytes per row.
func (b *UnifiedLeafPlanner) PlanLeaf(
	seed [16]byte, window []CommonPrimaryLeafRecord,
) (int, int, error) {
	if err := b.Extract(window); err != nil {
		return 0, 0, err
	}
	hi := b.RawRenderCapacity(CommonPrimaryLeafMaxExtentBytes)
	if hi < 1 {
		return 0, 0, fmt.Errorf(
			"%w: unified record does not fit the mutation render envelope",
			ErrInvalidWrite,
		)
	}
	maxPlace, err := PlaceCommonPrimaryPrefix(CommonPrimaryLeafWide, seed, window[:hi], true)
	if err != nil {
		return 0, 0, err
	}
	if maxPlace < 1 {
		return 0, 0, fmt.Errorf("%w: unified record does not place", ErrInvalidWrite)
	}
	var memo [CommonPrimaryLeafWideSlots + 1]int
	content := func(n int) (int, error) {
		if cached := memo[n]; cached != 0 {
			return cached, nil
		}
		plan, err := b.PlanPrefix(n)
		if err != nil {
			return 0, err
		}
		memo[n] = plan.ContentBytes
		return plan.ContentBytes, nil
	}
	bestCount, bestExtent := 0, 0
	bestRatio := math.MaxFloat64
	for _, extent := range unifiedLeafExtents {
		if bestCount != 0 && extent*bestCount >= bestExtent*maxPlace {
			break
		}
		hiExtent := maxPlace
		if extent == CommonPrimaryLeafNarrowBytes && hiExtent > unifiedNarrowExtentMaxRows {
			hiExtent = unifiedNarrowExtentMaxRows
		}
		capacity := extent - storeframe.PageHeaderSize - storeframe.PageTrailerSize
		fits := func(n int) (bool, error) {
			bytesNeeded, err := content(n)
			if err != nil {
				return false, err
			}
			layout := LayoutFor(CommonPrimaryLeafWide, n, extent)
			return layout.HeapStart+bytesNeeded <= capacity, nil
		}
		count := 0
		for lo, high := 1, hiExtent; lo <= high; {
			mid := (lo + high) / 2
			ok, err := fits(mid)
			if err != nil {
				return 0, 0, err
			}
			if ok {
				count = mid
				lo = mid + 1
			} else {
				high = mid - 1
			}
		}
		if count < 1 {
			continue
		}
		ratio := float64(extent) / float64(count)
		if ratio < bestRatio {
			bestCount, bestExtent, bestRatio = count, extent, ratio
		}
	}
	if bestCount == 0 {
		return 0, 0, fmt.Errorf(
			"%w: unified record does not fit any extent", ErrInvalidWrite,
		)
	}
	return bestCount, bestExtent, nil
}
