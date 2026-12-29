package topk_test

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sort"
	"testing"

	"github.com/thesyncim/vibecodec/colview"
	"github.com/thesyncim/vibecodec/topk"
)

func setNull(nulls []uint64, row int) {
	nulls[row>>6] |= uint64(1) << (row & 63)
}

func bitmapWords(n int) []uint64 {
	return make([]uint64, (n+63)/64)
}

func naiveTopKInt64(col colview.ColView, k int, spec topk.OrderSpec) []uint32 {
	if k <= 0 || col.RowCount == 0 {
		return nil
	}
	ids := make([]uint32, col.RowCount)
	for i := range ids {
		ids[i] = uint32(i)
	}
	sort.SliceStable(ids, func(i, j int) bool {
		a, b := int(ids[i]), int(ids[j])
		av, aok := col.Int64(a)
		bv, bok := col.Int64(b)
		if !aok || !bok {
			if aok != bok {
				if spec.NullsLast {
					return aok
				}
				return !aok
			}
			if spec.TieBreakAsc {
				return a < b
			}
			return a > b
		}
		if av != bv {
			if spec.Desc {
				return av > bv
			}
			return av < bv
		}
		if spec.TieBreakAsc {
			return a < b
		}
		return a > b
	})
	if k < len(ids) {
		ids = ids[:k]
	}
	return ids
}

func TestTopKInt64OrdersAndBlockSkip(t *testing.T) {
	const n = 256
	vals := make([]int64, n)
	nulls := bitmapWords(n)
	for i := range n {
		// Create strongly separated blocks so dynamic pruning skips most blocks.
		vals[i] = int64(i) * 10
		if i%37 == 0 {
			setNull(nulls, i)
		}
	}
	vals[10] = 999999 // duplicate test below
	vals[200] = 999999

	col := colview.ColView{
		Name:     "v",
		Kind:     colview.ColInt64,
		RowCount: n,
		Ints:     vals,
		Nulls:    nulls,
	}
	zm, err := topk.BuildZoneMapIndex(col, 16)
	if err != nil {
		t.Fatalf("BuildZoneMapIndex: %v", err)
	}

	var scanner topk.DynamicTopKScanner
	for _, desc := range []bool{false, true} {
		for _, nullsLast := range []bool{false, true} {
			for _, tieAsc := range []bool{false, true} {
				spec := topk.OrderSpec{Desc: desc, NullsLast: nullsLast, TieBreakAsc: tieAsc}
				got, stats, err := scanner.ScanInt64(nil, col, &zm, 8, spec)
				if err != nil {
					t.Fatalf("ScanInt64(%+v): %v", spec, err)
				}
				want := naiveTopKInt64(col, 8, spec)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("spec %+v: got %v, want %v", spec, got, want)
				}
				if stats.TotalBlocks != 16 {
					t.Fatalf("TotalBlocks=%d, want 16", stats.TotalBlocks)
				}
			}
		}
	}

	// Strictly monotonic non-null column should skip the majority of blocks.
	mono := make([]int64, 4096)
	for i := range mono {
		mono[i] = int64(i)
	}
	monoCol := colview.ColView{Name: "m", Kind: colview.ColInt64, RowCount: len(mono), Ints: mono}
	monoZM, err := topk.BuildZoneMapIndex(monoCol, 64)
	if err != nil {
		t.Fatalf("BuildZoneMapIndex mono: %v", err)
	}
	got, stats, err := scanner.Scan(nil, monoCol, &monoZM, 5, topk.DefaultRecencyOrder())
	if err != nil {
		t.Fatalf("Scan mono: %v", err)
	}
	want := []uint32{4095, 4094, 4093, 4092, 4091}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("mono got %v, want %v", got, want)
	}
	if stats.BlocksSkipped == 0 || stats.SkipRate() < 0.8 {
		t.Fatalf("expected high skip rate, got stats=%+v skipRate=%.2f", stats, stats.SkipRate())
	}
}

func TestTopKFloat64PG16Order(t *testing.T) {
	negZero := math.Copysign(0, -1)
	vals := []float64{
		1.5,
		math.Inf(-1),
		negZero,
		0.0,
		math.NaN(),
		math.Inf(1),
		-2.5,
		math.NaN(),
		42.0, // null
		1.5,
	}
	nulls := bitmapWords(len(vals))
	setNull(nulls, 8)
	col := colview.ColView{
		Name:     "f",
		Kind:     colview.ColFloat64,
		RowCount: len(vals),
		Floats:   vals,
		Nulls:    nulls,
	}
	zm, err := topk.BuildZoneMapIndex(col, 3)
	if err != nil {
		t.Fatalf("BuildZoneMapIndex: %v", err)
	}
	var scanner topk.DynamicTopKScanner

	// DESC NULLS LAST, rowID ASC: NaN(4), NaN(7), +Inf(5), 1.5(0), 1.5(9), 0(2), 0(3), -2.5(6), -Inf(1), NULL(8)
	got, _, err := scanner.ScanFloat64(nil, col, &zm, 10, topk.OrderSpec{Desc: true, NullsLast: true, TieBreakAsc: true})
	if err != nil {
		t.Fatalf("ScanFloat64 DESC: %v", err)
	}
	wantDesc := []uint32{4, 7, 5, 0, 9, 2, 3, 6, 1, 8}
	if !reflect.DeepEqual(got, wantDesc) {
		t.Fatalf("DESC got %v, want %v", got, wantDesc)
	}

	// ASC NULLS FIRST, rowID ASC: NULL(8), -Inf(1), -2.5(6), 0(2), 0(3), 1.5(0), 1.5(9), +Inf(5), NaN(4), NaN(7)
	got, _, err = scanner.ScanFloat64(nil, col, &zm, 10, topk.OrderSpec{Desc: false, NullsLast: false, TieBreakAsc: true})
	if err != nil {
		t.Fatalf("ScanFloat64 ASC: %v", err)
	}
	wantAsc := []uint32{8, 1, 6, 2, 3, 0, 9, 5, 4, 7}
	if !reflect.DeepEqual(got, wantAsc) {
		t.Fatalf("ASC got %v, want %v", got, wantAsc)
	}
}

func TestTopKDictTextSortedAndUnsorted(t *testing.T) {
	cases := []struct {
		name string
		dict [][]byte
	}{
		{name: "sorted", dict: [][]byte{[]byte("alpha"), []byte("beta"), []byte("delta"), []byte("gamma")}},
		{name: "unsorted", dict: [][]byte{[]byte("gamma"), []byte("alpha"), []byte("delta"), []byte("beta")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			codes := make([]uint32, 32)
			for i := range codes {
				codes[i] = uint32((i*7 + 3) % len(tc.dict))
			}
			nulls := bitmapWords(len(codes))
			setNull(nulls, 5)
			col := colview.ColView{
				Name:      "s",
				Kind:      colview.ColDictText,
				RowCount:  len(codes),
				DictCodes: codes,
				Dict:      tc.dict,
				Nulls:     nulls,
			}
			zm, err := topk.BuildZoneMapIndex(col, 8)
			if err != nil {
				t.Fatalf("BuildZoneMapIndex: %v", err)
			}
			var scanner topk.DynamicTopKScanner
			spec := topk.OrderSpec{Desc: false, NullsLast: true, TieBreakAsc: true}
			got, _, err := scanner.ScanDictText(nil, col, &zm, 6, spec)
			if err != nil {
				t.Fatalf("ScanDictText: %v", err)
			}
			if len(got) != 6 {
				t.Fatalf("len=%d, want 6", len(got))
			}
			for i := 1; i < len(got); i++ {
				a, aok := col.DictBytes(int(got[i-1]))
				b, bok := col.DictBytes(int(got[i]))
				if !aok || !bok {
					t.Fatalf("unexpected null in top 6 non-null results")
				}
				c := bytes.Compare(a, b)
				if c > 0 || (c == 0 && got[i-1] >= got[i]) {
					t.Fatalf("out of order at %d: (%d,%q) before (%d,%q)", i, got[i-1], a, got[i], b)
				}
			}
		})
	}
}

func TestTopKScanAndMaterialize(t *testing.T) {
	n := 8
	ints := []int64{10, 50, 30, 20, 40, 60, 5, 15}
	flts := []float64{1.1, 5.5, 3.3, 2.2, 4.4, 6.6, 0.5, 1.5}
	bools := []bool{false, true, false, true, true, false, true, false}
	dict := [][]byte{[]byte("a"), []byte("b"), []byte("c")}
	codes := []uint32{0, 1, 2, 0, 1, 2, 0, 1}
	nulls := bitmapWords(n)
	setNull(nulls, 5) // payload row 5 is null in flts/bools/dict

	cols := []colview.ColView{
		{Name: "id", Kind: colview.ColInt64, RowCount: n, Ints: ints},
		{Name: "score", Kind: colview.ColFloat64, RowCount: n, Floats: flts, Nulls: nulls},
		{Name: "flag", Kind: colview.ColBool, RowCount: n, Bools: bools, Nulls: nulls},
		{Name: "tag", Kind: colview.ColDictText, RowCount: n, DictCodes: codes, Dict: dict, Nulls: nulls},
	}
	tbl := colview.NewTableView(cols, n)
	zm, err := topk.BuildZoneMapIndex(cols[0], 4)
	if err != nil {
		t.Fatalf("BuildZoneMapIndex: %v", err)
	}
	var scanner topk.DynamicTopKScanner
	rowIDs, payload, stats, err := scanner.ScanAndMaterialize(nil, tbl, 0, &zm, []int{1, 2, 3}, nil, 3, topk.DefaultRecencyOrder())
	if err != nil {
		t.Fatalf("ScanAndMaterialize: %v", err)
	}
	if !reflect.DeepEqual(rowIDs, []uint32{5, 1, 4}) {
		t.Fatalf("rowIDs=%v, want [5 1 4]", rowIDs)
	}
	if stats.TotalBlocks != 2 {
		t.Fatalf("stats=%+v", stats)
	}
	if payload[0][0].Valid || !payload[0][1].Valid || payload[0][1].FltVal != 5.5 {
		t.Fatalf("unexpected float payload: %+v", payload[0])
	}
	if payload[1][0].Valid || !payload[1][1].BoolVal || !payload[1][2].BoolVal {
		t.Fatalf("unexpected bool payload: %+v", payload[1])
	}
	if payload[2][0].Valid || string(payload[2][1].TextVal) != "b" || string(payload[2][2].TextVal) != "b" {
		t.Fatalf("unexpected text payload: %+v", payload[2])
	}
}

func TestTopKErrors(t *testing.T) {
	boolCol := colview.ColView{Name: "b", Kind: colview.ColBool, RowCount: 4, Bools: []bool{true, false, true, false}}
	if _, err := topk.BuildZoneMapIndex(boolCol, 2); !errors.Is(err, topk.ErrTopKUnsupportedKind) {
		t.Fatalf("expected ErrTopKUnsupportedKind, got %v", err)
	}
	intCol := colview.ColView{Name: "i", Kind: colview.ColInt64, RowCount: 4, Ints: []int64{1, 2, 3, 4}}
	zm, err := topk.BuildZoneMapIndex(intCol, 2)
	if err != nil {
		t.Fatalf("BuildZoneMapIndex: %v", err)
	}
	var scanner topk.DynamicTopKScanner
	badZM := zm
	badZM.RowCount = 99
	if _, _, err := scanner.ScanInt64(nil, intCol, &badZM, 2, topk.DefaultRecencyOrder()); !errors.Is(err, topk.ErrTopKInvalidZoneMap) {
		t.Fatalf("expected ErrTopKInvalidZoneMap, got %v", err)
	}
	tbl := colview.NewTableView([]colview.ColView{intCol}, 4)
	if _, _, _, err := scanner.ScanAndMaterialize(nil, tbl, 5, &zm, []int{0}, nil, 2, topk.DefaultRecencyOrder()); !errors.Is(err, topk.ErrTopKInvalidPayload) {
		t.Fatalf("expected ErrTopKInvalidPayload, got %v", err)
	}
	if got, _, err := scanner.Scan(nil, intCol, &zm, 0, topk.DefaultRecencyOrder()); err != nil || len(got) != 0 {
		t.Fatalf("k=0: got=%v err=%v", got, err)
	}
}

func TestTopKWarmZeroAllocs(t *testing.T) {
	const n = 2048
	ints := make([]int64, n)
	flts := make([]float64, n)
	codes := make([]uint32, n)
	dict := [][]byte{[]byte("a"), []byte("b"), []byte("c"), []byte("d")}
	for i := range n {
		ints[i] = int64(i)
		flts[i] = float64(i)
		codes[i] = uint32(i % len(dict))
	}
	intCol := colview.ColView{Name: "i", Kind: colview.ColInt64, RowCount: n, Ints: ints}
	fltCol := colview.ColView{Name: "f", Kind: colview.ColFloat64, RowCount: n, Floats: flts}
	txtCol := colview.ColView{Name: "t", Kind: colview.ColDictText, RowCount: n, DictCodes: codes, Dict: dict}

	intZM, err := topk.BuildZoneMapIndex(intCol, 64)
	if err != nil {
		t.Fatal(err)
	}
	fltZM, err := topk.BuildZoneMapIndex(fltCol, 64)
	if err != nil {
		t.Fatal(err)
	}
	txtZM, err := topk.BuildZoneMapIndex(txtCol, 64)
	if err != nil {
		t.Fatal(err)
	}

	var scanner topk.DynamicTopKScanner
	dst := make([]uint32, 0, 16)
	spec := topk.DefaultRecencyOrder()

	if allocs := testing.AllocsPerRun(50, func() {
		dst, _, err = scanner.ScanInt64(dst, intCol, &intZM, 10, spec)
		if err != nil {
			t.Fatal(err)
		}
	}); allocs != 0 {
		t.Fatalf("ScanInt64 warm allocs = %v, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(50, func() {
		dst, _, err = scanner.ScanFloat64(dst, fltCol, &fltZM, 10, spec)
		if err != nil {
			t.Fatal(err)
		}
	}); allocs != 0 {
		t.Fatalf("ScanFloat64 warm allocs = %v, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(50, func() {
		dst, _, err = scanner.ScanDictText(dst, txtCol, &txtZM, 10, spec)
		if err != nil {
			t.Fatal(err)
		}
	}); allocs != 0 {
		t.Fatalf("ScanDictText warm allocs = %v, want 0", allocs)
	}
}

func ExampleDynamicTopKScanner_ScanInt64() {
	col := colview.ColView{
		Name:     "score",
		Kind:     colview.ColInt64,
		RowCount: 6,
		Ints:     []int64{10, 42, 7, 99, 15, 42},
	}
	zm, err := topk.BuildZoneMapIndex(col, 2)
	if err != nil {
		panic(err)
	}
	var scanner topk.DynamicTopKScanner
	rowIDs, _, err := scanner.ScanInt64(nil, col, &zm, 3, topk.DefaultRecencyOrder())
	if err != nil {
		panic(err)
	}
	fmt.Println(rowIDs)
	// Output: [3 1 5]
}
