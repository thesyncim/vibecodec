package compactprimary

import (
	"unsafe"

	"github.com/thesyncim/vibecodec/compactstream"
)

// IntegerGroupShapeWorkspace is caller-owned per-shape scratch for one compact
// grouped scan. Callers should clear the slice before returning so it does not
// retain page-backed slices referenced by compactstream.View.
type IntegerGroupShapeWorkspace struct {
	rows  int
	group compactstream.View
	sum   compactstream.View
}

// Rows returns the shape's validated row count.
func (w IntegerGroupShapeWorkspace) Rows() int { return w.rows }

// IntegerGroupScratchBytes reports the retained caller-owned bytes needed for
// shape-local ordinals and compact stream views. It intentionally excludes the
// page-backed byte slices those views point into.
func IntegerGroupScratchBytes(shapeCount int) int64 {
	if shapeCount <= 0 {
		return 0
	}
	per := uint64(unsafe.Sizeof(int(0)) + unsafe.Sizeof(IntegerGroupShapeWorkspace{}))
	if uint64(shapeCount) > uint64(^uint64(0)>>1)/per {
		return int64(^uint64(0) >> 1)
	}
	return int64(uint64(shapeCount) * per)
}

// IntegerGroupBatch holds caller-owned 32-row decode buffers for batch integer
// group visitors so slice arguments passed to callbacks never force per-leaf
// heap allocations.
type IntegerGroupBatch struct {
	Groups [32]int64
	Sums   [32]int64
}

// IntegerStreamRawAt admits the stream at hole in entry and verifies its row
// count matches entry.Rows and leafRows without requiring strict integer
// exactness proof.
func IntegerStreamRawAt(entry ShapeView, hole, leafRows int) (compactstream.View, bool) {
	stream, ok := StreamAtHole(entry.StreamRaw, entry.Dict, hole)
	if !ok || !stream.MatchesShapeRows(entry.Rows, leafRows) {
		return compactstream.View{}, false
	}
	return stream, true
}

// IntegerStreamAt admits the stream at hole in entry and verifies it passes
// strict exact-integer admission.
func IntegerStreamAt(entry ShapeView, hole, leafRows int) (compactstream.View, bool) {
	stream, ok := IntegerStreamRawAt(entry, hole, leafRows)
	if !ok || !Exact(stream) {
		return compactstream.View{}, false
	}
	return stream, true
}

// PrepareSingleShapeIntegerGroups prepares fast 32-row batch decoders for a
// uniform single-shape stripe. Pass sumHole < 0 when no SUM column is needed.
func PrepareSingleShapeIntegerGroups(
	entry ShapeView,
	leafRows int,
	groupHole, sumHole int,
	needSum bool,
	groupDec, sumDec *IntegerStreamFastDecoder,
) (sameCol, ok bool) {
	if entry.Rows != leafRows || groupDec == nil {
		return false, false
	}
	if groupHole < 0 || groupHole >= entry.Template.Holes {
		return false, false
	}
	groupStream, ok := IntegerStreamRawAt(entry, groupHole, leafRows)
	if !ok || !groupDec.Prepare(groupStream) {
		return false, false
	}
	if needSum {
		if sumHole < 0 || sumHole >= entry.Template.Holes {
			return false, false
		}
		if sumHole == groupHole {
			return true, true
		}
		if sumDec == nil {
			return false, false
		}
		sumStream, ok := IntegerStreamRawAt(entry, sumHole, leafRows)
		if !ok || !sumDec.Prepare(sumStream) {
			return false, false
		}
	}
	return false, true
}

// ResolveMultiShapeIntegerStreams validates and resolves the group and optional
// sum integer streams for one shape in a multi-shape stripe.
func ResolveMultiShapeIntegerStreams(
	entry ShapeView,
	leafRows int,
	groupHole, sumHole int,
	needSum bool,
) (IntegerGroupShapeWorkspace, bool) {
	if entry.Rows < 0 {
		return IntegerGroupShapeWorkspace{}, false
	}
	if groupHole < 0 || groupHole >= entry.Template.Holes {
		return IntegerGroupShapeWorkspace{}, false
	}
	groupStream, ok := IntegerStreamAt(entry, groupHole, leafRows)
	if !ok {
		return IntegerGroupShapeWorkspace{}, false
	}
	var sumStream compactstream.View
	if needSum {
		if sumHole < 0 || sumHole >= entry.Template.Holes {
			return IntegerGroupShapeWorkspace{}, false
		}
		if sumHole == groupHole {
			sumStream = groupStream
		} else if sumStream, ok = IntegerStreamAt(entry, sumHole, leafRows); !ok {
			return IntegerGroupShapeWorkspace{}, false
		}
	}
	return IntegerGroupShapeWorkspace{rows: entry.Rows, group: groupStream, sum: sumStream}, true
}

// SupportsSingleShapeIntegerGroups checks strict single-shape integer group
// admission without needing shape workspace tables.
func SupportsSingleShapeIntegerGroups(
	entry ShapeView,
	leafRows int,
	groupHole, sumHole int,
	needSum bool,
) bool {
	var groupDec, sumDec IntegerStreamFastDecoder
	_, ok := PrepareSingleShapeIntegerGroups(entry, leafRows, groupHole, sumHole, needSum, &groupDec, &sumDec)
	return ok
}

// VisitSingleShapeIntegerGroups visits every row of a uniform single-shape
// stripe in 32-row SIMD/table-accelerated batches.
func VisitSingleShapeIntegerGroups(
	entry ShapeView,
	leafRows int,
	groupHole, sumHole int,
	needSum bool,
	shapeSeen []int,
	visit func(row int, group, sum int64) error,
) (supported bool, err error) {
	if visit == nil || (shapeSeen != nil && len(shapeSeen) < 1) {
		return false, nil
	}
	var groupDec, sumDec IntegerStreamFastDecoder
	sameCol, ok := PrepareSingleShapeIntegerGroups(entry, leafRows, groupHole, sumHole, needSum, &groupDec, &sumDec)
	if !ok {
		return false, nil
	}
	if shapeSeen != nil {
		shapeSeen[0] = 0
	}
	var groupBuf, sumBuf [32]int64
	for row := 0; row < leafRows; row += 32 {
		n := min(32, leafRows-row)
		if !groupDec.DecodeBatch(row, n, &groupBuf) {
			return false, nil
		}
		if needSum && !sameCol && !sumDec.DecodeBatch(row, n, &sumBuf) {
			return false, nil
		}
		for i := range n {
			var sv int64
			if needSum {
				if sameCol {
					sv = groupBuf[i]
				} else {
					sv = sumBuf[i]
				}
			}
			if err := visit(row+i, groupBuf[i], sv); err != nil {
				return false, err
			}
		}
	}
	if shapeSeen != nil {
		shapeSeen[0] = leafRows
	}
	return true, nil
}

// VisitSingleShapeIntegerGroupsBatch visits every row of a uniform single-shape
// stripe in 32-row slices backed by caller-owned batch.
func VisitSingleShapeIntegerGroupsBatch(
	entry ShapeView,
	leafRows int,
	groupHole, sumHole int,
	needSum bool,
	shapeSeen []int,
	batch *IntegerGroupBatch,
	visitBatch func(startRow int, groups, sums []int64) error,
) (supported bool, err error) {
	if visitBatch == nil || (shapeSeen != nil && len(shapeSeen) < 1) {
		return false, nil
	}
	if batch == nil {
		batch = new(IntegerGroupBatch)
	}
	var groupDec, sumDec IntegerStreamFastDecoder
	sameCol, ok := PrepareSingleShapeIntegerGroups(entry, leafRows, groupHole, sumHole, needSum, &groupDec, &sumDec)
	if !ok {
		return false, nil
	}
	if shapeSeen != nil {
		shapeSeen[0] = 0
	}
	for row := 0; row < leafRows; row += 32 {
		n := min(32, leafRows-row)
		if !groupDec.DecodeBatch(row, n, &batch.Groups) {
			return false, nil
		}
		var sums []int64
		if needSum {
			if sameCol {
				sums = batch.Groups[:n]
			} else if !sumDec.DecodeBatch(row, n, &batch.Sums) {
				return false, nil
			} else {
				sums = batch.Sums[:n]
			}
		}
		if err := visitBatch(row, batch.Groups[:n], sums); err != nil {
			return false, err
		}
	}
	if shapeSeen != nil {
		shapeSeen[0] = leafRows
	}
	return true, nil
}

// NextMultiShapeIntegerRow decodes the next physical row's integer group and
// optional sum value using geom and pre-resolved shapeWork, advancing
// shapeSeen for that row's shape.
func NextMultiShapeIntegerRow(
	geom *StripeShapeGeometry,
	row int,
	shapeSeen []int,
	shapeWork []IntegerGroupShapeWorkspace,
	needSum bool,
) (group, sum int64, ok bool) {
	shape := geom.RowShape(row)
	if shape < 0 || shape >= geom.ShapeCount || shape >= len(shapeSeen) || shape >= len(shapeWork) {
		return 0, 0, false
	}
	ordinal := shapeSeen[shape]
	shapeSeen[shape]++
	entry := &shapeWork[shape]
	if ordinal >= entry.rows {
		return 0, 0, false
	}
	if group, ok = IntegerStreamValue(entry.group, entry.group.ShapeCoordinate(row, ordinal)); !ok {
		return 0, 0, false
	}
	if needSum {
		if sum, ok = IntegerStreamValue(entry.sum, entry.sum.ShapeCoordinate(row, ordinal)); !ok {
			return 0, 0, false
		}
	}
	return group, sum, true
}

// VisitMultiShapeIntegerGroups visits a multi-shape stripe in physical row
// order using pre-resolved shapeWork and caller-owned shapeSeen storage.
func VisitMultiShapeIntegerGroups(
	geom *StripeShapeGeometry,
	needSum bool,
	shapeSeen []int,
	shapeWork []IntegerGroupShapeWorkspace,
	visit func(row int, group, sum int64) error,
) (supported bool, err error) {
	if geom == nil || geom.HasOverflowRows() || visit == nil ||
		len(shapeSeen) < geom.ShapeCount || len(shapeWork) < geom.ShapeCount {
		return false, nil
	}
	used := shapeSeen[:geom.ShapeCount]
	clear(used)
	defer func() {
		if !supported {
			clear(used)
		}
	}()
	for row := range geom.Rows {
		group, sum, ok := NextMultiShapeIntegerRow(geom, row, shapeSeen, shapeWork, needSum)
		if !ok {
			return false, nil
		}
		if err := visit(row, group, sum); err != nil {
			return false, err
		}
	}
	for shape := 0; shape < geom.ShapeCount; shape++ {
		if shapeSeen[shape] != shapeWork[shape].rows {
			return false, nil
		}
	}
	return true, nil
}

// VisitMultiShapeIntegerGroupsBatch visits a multi-shape stripe in physical row
// order delivering up to 32 rows per callback backed by caller-owned batch.
func VisitMultiShapeIntegerGroupsBatch(
	geom *StripeShapeGeometry,
	needSum bool,
	shapeSeen []int,
	shapeWork []IntegerGroupShapeWorkspace,
	batch *IntegerGroupBatch,
	visitBatch func(startRow int, groups, sums []int64) error,
) (supported bool, err error) {
	if geom == nil || geom.HasOverflowRows() || visitBatch == nil ||
		len(shapeSeen) < geom.ShapeCount || len(shapeWork) < geom.ShapeCount {
		return false, nil
	}
	if batch == nil {
		batch = new(IntegerGroupBatch)
	}
	used := shapeSeen[:geom.ShapeCount]
	clear(used)
	defer func() {
		if !supported {
			clear(used)
		}
	}()
	for base := 0; base < geom.Rows; base += 32 {
		n := min(32, geom.Rows-base)
		for i := range n {
			group, sum, ok := NextMultiShapeIntegerRow(geom, base+i, shapeSeen, shapeWork, needSum)
			if !ok {
				return false, nil
			}
			batch.Groups[i], batch.Sums[i] = group, sum
		}
		var sums []int64
		if needSum {
			sums = batch.Sums[:n]
		}
		if err := visitBatch(base, batch.Groups[:n], sums); err != nil {
			return false, err
		}
	}
	for shape := 0; shape < geom.ShapeCount; shape++ {
		if shapeSeen[shape] != shapeWork[shape].rows {
			return false, nil
		}
	}
	return true, nil
}
