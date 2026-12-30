package primaryexact

import (
	"bytes"
	"testing"

	"github.com/thesyncim/vibecodec/storeframe"
)

func iterTestBounds(storeID [16]byte) Bounds {
	return Bounds{
		StoreID:           storeID,
		Generation:        100,
		FileEnd:           4 << 20,
		NextLogicalID:     10000,
		AllocationQuantum: storeframe.PhysicalPageQuantum,
		MaxPageSize:       64 << 10,
		IndexCount:        4,
	}
}

func makeCatalogEntry(offset uint64, length uint32, logical uint64, kind storeframe.PageKind, firstTile uint32, member uint16, prefix string) CatalogEntry {
	return CatalogEntry{
		Leaf: storeframe.PageRef{
			Offset:     offset,
			Length:     length,
			LogicalID:  logical,
			Generation: 1,
			Kind:       kind,
		},
		FirstTile: firstTile,
		Member:    member,
		Prefix:    []byte(prefix),
	}
}

func TestCatalogIterParityAndZeroAllocs(t *testing.T) {
	storeID := [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	bounds := iterTestBounds(storeID)
	entries := []CatalogEntry{
		makeCatalogEntry(1<<20, 64<<10, 2000, storeframe.PagePrimaryExactPack, 0, 0, "aaa"),
		makeCatalogEntry(1<<20, 64<<10, 2000, storeframe.PagePrimaryExactPack, 2, 1, "bbb"),
		makeCatalogEntry(1<<20, 64<<10, 2000, storeframe.PagePrimaryExactPack, 4, 2, "ccc"),
		makeCatalogEntry(2<<20, 64<<10, 2001, storeframe.PagePrimaryExactPack, 6, 0, "ddd"),
		makeCatalogEntry(3<<20, 4096, 2002, storeframe.PagePrimaryExactLeaf, 8, 0, "eee"),
	}
	catRef := storeframe.PageRef{
		Offset:     4096 * 10,
		Length:     4096,
		LogicalID:  2010,
		Generation: 1,
		Kind:       storeframe.PagePrimaryExactCatalog,
	}
	var page [4096]byte
	encoded, err := EncodeCatalogLeafPage(page[:], storeID, 1, 2010, entries)
	if err != nil {
		t.Fatalf("EncodeCatalogLeafPage: %v", err)
	}
	view, err := OpenCatalogPage(encoded, catRef, bounds)
	if err != nil {
		t.Fatalf("OpenCatalogPage: %v", err)
	}
	var want []CatalogEntry
	if err := view.ForEachEntry(func(e CatalogEntry) error {
		cp := e
		cp.Prefix = append([]byte(nil), e.Prefix...)
		want = append(want, cp)
		return nil
	}); err != nil {
		t.Fatalf("ForEachEntry: %v", err)
	}
	if len(want) != len(entries) {
		t.Fatalf("ForEachEntry got %d entries, want %d", len(want), len(entries))
	}

	it, err := view.Iter()
	if err != nil {
		t.Fatalf("Iter: %v", err)
	}
	var got []CatalogEntry
	for {
		e, ok, err := it.Next()
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if !ok {
			break
		}
		cp := e
		cp.Prefix = append([]byte(nil), e.Prefix...)
		got = append(got, cp)
	}
	if len(got) != len(want) {
		t.Fatalf("Iter got %d entries, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].Leaf != want[i].Leaf ||
			got[i].FirstTile != want[i].FirstTile ||
			got[i].Member != want[i].Member ||
			got[i].Flags != want[i].Flags ||
			!bytes.Equal(got[i].Prefix, want[i].Prefix) {
			t.Fatalf("entry %d mismatch: got %+v want %+v", i, got[i], want[i])
		}
	}

	// Verify level-1 catalog rejects Iter.
	l1Ref := storeframe.PageRef{
		Offset:     4096 * 12,
		Length:     4096,
		LogicalID:  2011,
		Generation: 1,
		Kind:       storeframe.PagePrimaryExactCatalog,
	}
	catRef2 := storeframe.PageRef{
		Offset:     4096 * 13,
		Length:     4096,
		LogicalID:  2012,
		Generation: 1,
		Kind:       storeframe.PagePrimaryExactCatalog,
	}
	var l1Page [4096]byte
	l1Encoded, err := EncodeCatalogIndexPage(l1Page[:], storeID, 1, 2011, []storeframe.PageRef{catRef, catRef2})
	if err != nil {
		t.Fatalf("EncodeCatalogIndexPage level 1: %v", err)
	}
	l1View, err := OpenCatalogPage(l1Encoded, l1Ref, bounds)
	if err != nil {
		t.Fatalf("OpenCatalogPage level 1: %v", err)
	}
	if _, err := l1View.Iter(); err == nil {
		t.Fatal("expected error calling Iter on level-1 catalog")
	}

	var totalBytes int
	allocs := testing.AllocsPerRun(100, func() {
		iter, err := view.Iter()
		if err != nil {
			t.Fatal(err)
		}
		for {
			e, ok, err := iter.Next()
			if err != nil {
				t.Fatal(err)
			}
			if !ok {
				break
			}
			totalBytes += len(e.Prefix)
		}
	})
	if allocs != 0 {
		t.Fatalf("CatalogView.Iter allocated %.2f allocs/op, want 0", allocs)
	}
	if totalBytes == 0 {
		t.Fatal("expected non-zero prefix bytes")
	}
}

func TestSelectedSlotIterModesAndZeroAllocs(t *testing.T) {
	type pair struct {
		rank int
		slot uint8
	}
	collect := func(it SelectedSlotIter) []pair {
		var out []pair
		for {
			r, s, ok := it.Next()
			if !ok {
				return out
			}
			out = append(out, pair{rank: r, slot: s})
		}
	}

	// Dense fast path: bits 0, 3, 65, and 130 (past stripeLen=100).
	var sel [4]uint64
	sel[0] = (1 << 0) | (1 << 3)
	sel[1] = 1 << (65 - 64)
	sel[2] = 1 << (130 - 128)
	got := collect(NewSelectedSlotIter(sel, nil, 100))
	want := []pair{{0, 0}, {3, 3}, {65, 65}}
	if len(got) != len(want) {
		t.Fatalf("dense got %v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("dense[%d] = %v, want %v", i, got[i], want[i])
		}
	}

	// Empty selection.
	if res := collect(NewSelectedSlotIter([4]uint64{}, nil, 10)); len(res) != 0 {
		t.Fatalf("empty dense got %v", res)
	}
	if res := collect(NewSelectedSlotIter(sel, nil, 0)); len(res) != 0 {
		t.Fatalf("zero len got %v", res)
	}

	// Explicit slots: singleton hit and miss.
	explicit := []byte{17, 42, 5, 99, 200}
	var singleHit, singleMiss [4]uint64
	singleHit[0] = 1 << 5
	singleMiss[0] = 1 << 12
	if res := collect(NewSelectedSlotIter(singleHit, explicit, len(explicit))); len(res) != 1 || res[0] != (pair{2, 5}) {
		t.Fatalf("singleton hit got %v want [{2 5}]", res)
	}
	if res := collect(NewSelectedSlotIter(singleMiss, explicit, len(explicit))); len(res) != 0 {
		t.Fatalf("singleton miss got %v want empty", res)
	}

	// Explicit slots: multiple bits emitted in lexical rank order.
	var multi [4]uint64
	multi[0] = (1 << 17) | (1 << 5)
	multi[3] = 1 << (200 - 192)
	gotMulti := collect(NewSelectedSlotIter(multi, explicit, len(explicit)))
	wantMulti := []pair{{0, 17}, {2, 5}, {4, 200}}
	if len(gotMulti) != len(wantMulti) {
		t.Fatalf("explicit multi got %v want %v", gotMulti, wantMulti)
	}
	for i := range wantMulti {
		if gotMulti[i] != wantMulti[i] {
			t.Fatalf("explicit multi[%d] = %v, want %v", i, gotMulti[i], wantMulti[i])
		}
	}

	// Verify zero allocations for dense, singleton, and multi explicit modes.
	var sink int
	if allocs := testing.AllocsPerRun(100, func() {
		it := NewSelectedSlotIter(sel, nil, 100)
		for {
			r, s, ok := it.Next()
			if !ok {
				break
			}
			sink += r + int(s)
		}
	}); allocs != 0 {
		t.Fatalf("dense SelectedSlotIter allocated %.2f allocs/op, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(100, func() {
		it := NewSelectedSlotIter(singleHit, explicit, len(explicit))
		for {
			r, s, ok := it.Next()
			if !ok {
				break
			}
			sink += r + int(s)
		}
	}); allocs != 0 {
		t.Fatalf("singleton SelectedSlotIter allocated %.2f allocs/op, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(100, func() {
		it := NewSelectedSlotIter(multi, explicit, len(explicit))
		for {
			r, s, ok := it.Next()
			if !ok {
				break
			}
			sink += r + int(s)
		}
	}); allocs != 0 {
		t.Fatalf("explicit multi SelectedSlotIter allocated %.2f allocs/op, want 0", allocs)
	}
	if sink == 0 {
		t.Fatal("expected non-zero sink")
	}
}
