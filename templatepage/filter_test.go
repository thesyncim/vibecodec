package templatepage

import (
	"bytes"
	"fmt"
	"math/rand"
	"testing"
)

// matchLikeRef implements ground-truth SQL LIKE ('%', '_', '\' escapes, case-sensitive).
func matchLikeRef(s []byte, pat string) bool {
	si, pi := 0, 0
	starPI, starSI := -1, 0
	for si < len(s) {
		if pi < len(pat) {
			if pat[pi] == '%' {
				starPI = pi
				starSI = si
				pi++
				continue
			}
			if pat[pi] == '\\' && pi+1 < len(pat) {
				if s[si] == pat[pi+1] {
					si++
					pi += 2
					continue
				}
			} else if pat[pi] == '_' || s[si] == pat[pi] {
				si++
				pi++
				continue
			}
		}
		if starPI != -1 {
			pi = starPI + 1
			starSI++
			si = starSI
		} else {
			return false
		}
	}
	for pi < len(pat) && pat[pi] == '%' {
		pi++
	}
	return pi == len(pat)
}

func evalGroundTruth(rows [][]byte, nulls []uint64, pred Predicate) []bool {
	out := make([]bool, len(rows))
	for i, r := range rows {
		if isBitSet(nulls, i) {
			continue
		}
		out[i] = evalRowGT(r, pred)
	}
	return out
}

func evalRowGT(r []byte, pred Predicate) bool {
	switch pred.Op {
	case PredEq:
		return bytes.Equal(r, pred.Value)
	case PredIn:
		for _, v := range pred.Values {
			if bytes.Equal(r, v) {
				return true
			}
		}
		return false
	case PredLike:
		return matchLikeRef(r, pred.Pattern)
	case PredLT:
		return bytes.Compare(r, pred.Value) < 0
	case PredLE:
		return bytes.Compare(r, pred.Value) <= 0
	case PredGT:
		return bytes.Compare(r, pred.Value) > 0
	case PredGE:
		return bytes.Compare(r, pred.Value) >= 0
	case PredAnd:
		for _, ch := range pred.Children {
			if !evalRowGT(r, ch) {
				return false
			}
		}
		return true
	case PredOr:
		for _, ch := range pred.Children {
			if evalRowGT(r, ch) {
				return true
			}
		}
		return false
	default:
		panic("unknown op")
	}
}

func TestDifferentialFilters20000Plus(t *testing.T) {
	rng := rand.New(rand.NewSource(20270101))

	type dataset struct {
		name  string
		rows  [][]byte
		nulls []uint64
		page  *Page
	}

	build := func(name string, rows [][]byte, nulls []uint64) dataset {
		enc, err := Encode(rows, nulls, Options{})
		if err != nil {
			t.Fatalf("%s Encode: %v", name, err)
		}
		p, err := Open(enc)
		if err != nil {
			t.Fatalf("%s Open: %v", name, err)
		}
		return dataset{name: name, rows: rows, nulls: nulls, page: p}
	}

	// Build diverse datasets covering ALL 5 part kinds, NULLs, and multi-templates!
	refs := []string{"mail", "ads", "organic", "direct", "social"}
	urlRows := make([][]byte, 256)
	urlNulls := make([]uint64, BitsetWords(256))
	for i := range urlRows {
		if i%31 == 0 {
			urlNulls[i>>6] |= 1 << (uint(i) & 63)
			continue
		}
		urlRows[i] = fmt.Appendf(nil, "https://shop.example.com/product/%08d?ref=%s", 1000+rng.Intn(500), refs[rng.Intn(len(refs))])
	}

	uuidRows := make([][]byte, 128)
	var u [16]byte
	for i := range uuidRows {
		rng.Read(u[:])
		uuidRows[i] = fmt.Appendf(nil, "%08x-%04x-%04x-%04x-%012x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
	}

	multiRows := make([][]byte, 192)
	for i := range multiRows {
		switch i % 3 {
		case 0:
			multiRows[i] = fmt.Appendf(nil, "GET /api/v1/items/%d status=200", 1+rng.Intn(50))
		case 1:
			multiRows[i] = fmt.Appendf(nil, "POST /api/v2/orders/%06d region=%s", rng.Intn(1000), []string{"us", "eu", "ap"}[rng.Intn(3)])
		case 2:
			multiRows[i] = fmt.Appendf(nil, "delta=%d ok", rng.Intn(200)-100)
		}
	}

	tsRows := make([][]byte, 128)
	for i := range tsRows {
		tsRows[i] = fmt.Appendf(nil, "2026-03-%02dT%02d:%02d:%02d.%03dZ",
			1+rng.Intn(28), rng.Intn(24), rng.Intn(60), rng.Intn(60), rng.Intn(1000))
	}

	datasets := []dataset{
		build("urls_nulls", urlRows, urlNulls),
		build("uuids", uuidRows, nil),
		build("multi_tpl", multiRows, nil),
		build("timestamps", tsRows, nil),
	}

	const totalQueries = 24000
	var sc FilterScratch
	exactCount := 0
	supersetCount := 0
	checked := 0

	makeRandomPred := func(ds dataset) Predicate {
		pickRow := func() []byte {
			for range 10 {
				idx := rng.Intn(len(ds.rows))
				if !isBitSet(ds.nulls, idx) && len(ds.rows[idx]) > 0 {
					return ds.rows[idx]
				}
			}
			return []byte("nope")
		}
		switch rng.Intn(10) {
		case 0: // Eq (hit or miss)
			if rng.Intn(3) == 0 {
				return Eq([]byte("nonexistent-value"))
			}
			return Eq(pickRow())
		case 1: // In
			k := 1 + rng.Intn(4)
			vals := make([][]byte, k)
			for i := range k {
				if rng.Intn(4) == 0 {
					vals[i] = []byte("miss")
				} else {
					vals[i] = pickRow()
				}
			}
			return In(vals...)
		case 2: // LT
			r := pickRow()
			if rng.Intn(3) == 0 && len(r) > 4 {
				r = r[:len(r)-rng.Intn(len(r)/2+1)]
			}
			return LT(r)
		case 3: // LE
			return LE(pickRow())
		case 4: // GT
			r := pickRow()
			if rng.Intn(3) == 0 && len(r) > 4 {
				r = r[:len(r)-rng.Intn(len(r)/2+1)]
			}
			return GT(r)
		case 5: // GE
			return GE(pickRow())
		case 6: // LIKE prefix / suffix / contains / prefix%suffix / _
			r := pickRow()
			switch rng.Intn(5) {
			case 0:
				n := min(len(r), 1+rng.Intn(len(r)))
				return Like(string(r[:n]) + "%")
			case 1:
				n := min(len(r), 1+rng.Intn(len(r)))
				return Like("%" + string(r[len(r)-n:]))
			case 2:
				if len(r) >= 4 {
					a := rng.Intn(len(r) - 2)
					b := a + 1 + rng.Intn(min(10, len(r)-a-1))
					return Like("%" + string(r[a:b]) + "%")
				}
				return Like("%" + string(r) + "%")
			case 3:
				pa := min(len(r), 1+rng.Intn(max(1, len(r)/2)))
				sa := min(len(r), 1+rng.Intn(max(1, len(r)/2)))
				return Like(string(r[:pa]) + "%" + string(r[len(r)-sa:]))
			case 4:
				buf := append([]byte(nil), r...)
				if len(buf) > 3 {
					buf[rng.Intn(len(buf))] = '_'
					buf[rng.Intn(len(buf))] = '%'
				}
				return Like(string(buf))
			}
		case 7: // Exact LIKE (no wildcards)
			return Like(string(pickRow()))
		case 8: // AND of two preds
			a := Eq(pickRow())
			b := GT(pickRow())
			if rng.Intn(2) == 0 {
				a = GE(pickRow())
			}
			if rng.Intn(2) == 0 {
				b = LE(pickRow())
			}
			return And(a, b)
		case 9: // OR of two preds
			return Or(Eq(pickRow()), LT(pickRow()))
		}
		return Eq(pickRow())
	}

	for q := range totalQueries {
		ds := datasets[q%len(datasets)]
		pred := makeRandomPred(ds)
		bits := make([]uint64, BitsetWords(ds.page.RowCount()))
		exact, err := ds.page.EvalPredicate(pred, bits, &sc)
		if err != nil {
			t.Fatalf("q=%d (%s): EvalPredicate err=%v", q, ds.name, err)
		}
		gt := evalGroundTruth(ds.rows, ds.nulls, pred)
		if exact {
			exactCount++
		} else {
			supersetCount++
		}
		for r, want := range gt {
			got := (bits[r>>6]>>(uint(r)&63))&1 != 0
			if isBitSet(ds.nulls, r) && got {
				t.Fatalf("q=%d (%s) row %d: NULL row matched!", q, ds.name, r)
			}
			if exact && got != want {
				t.Fatalf("q=%d (%s) op=%d row %d: EXACT mismatch! got=%v want=%v val=%q predVal=%q pat=%q",
					q, ds.name, pred.Op, r, got, want, ds.rows[r], pred.Value, pred.Pattern)
			}
			if !exact && want && !got {
				t.Fatalf("q=%d (%s) op=%d row %d: FALSE NEGATIVE! want=true got=false val=%q predVal=%q pat=%q",
					q, ds.name, pred.Op, r, ds.rows[r], pred.Value, pred.Pattern)
			}
		}
		checked++
	}
	t.Logf("verified %d differential filter queries (exact=%d, conservative_superset=%d, false_negatives=0)",
		checked, exactCount, supersetCount)
}

func TestEvalPredicateWarmZeroAllocs(t *testing.T) {
	rows := make([][]byte, 1024)
	refs := []string{"mail", "ads", "organic", "direct"}
	for i := range rows {
		rows[i] = fmt.Appendf(nil, "https://shop.example.com/product/%08d?ref=%s", 1000+i, refs[i%4])
	}
	enc, err := Encode(rows, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	p, err := Open(enc)
	if err != nil {
		t.Fatal(err)
	}
	bits := make([]uint64, BitsetWords(p.RowCount()))
	rowIDs := make([]uint32, 0, p.RowCount())
	var sc FilterScratch
	preds := []Predicate{
		Eq(rows[500]),
		GT([]byte("https://shop.example.com/product/00001500")),
		Like("https://shop.example.com/product/000012%"),
	}
	for _, pred := range preds {
		// Warm up.
		if _, err := p.EvalPredicate(pred, bits, &sc); err != nil {
			t.Fatal(err)
		}
		allocs := testing.AllocsPerRun(20, func() {
			if _, err := p.EvalPredicate(pred, bits, &sc); err != nil {
				t.Fatal(err)
			}
		})
		if allocs != 0 {
			t.Fatalf("op=%d EvalPredicate warm allocs=%v, want 0", pred.Op, allocs)
		}

		// Warm up EvalPredicateRows.
		var err error
		if rowIDs, _, err = p.EvalPredicateRows(pred, rowIDs, &sc); err != nil {
			t.Fatal(err)
		}
		allocs = testing.AllocsPerRun(20, func() {
			var e error
			if rowIDs, _, e = p.EvalPredicateRows(pred, rowIDs, &sc); e != nil {
				t.Fatal(e)
			}
		})
		if allocs != 0 {
			t.Fatalf("op=%d EvalPredicateRows warm allocs=%v, want 0", pred.Op, allocs)
		}
	}
}
