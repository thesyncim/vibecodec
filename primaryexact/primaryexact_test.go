package primaryexact

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/thesyncim/vibecodec/storeframe"
	"github.com/thesyncim/vibecodec/vxp1"
)

var testStoreID = [16]byte{0x10, 0x20, 0x30, 0x40, 0x50, 0x60, 0x70, 0x80, 1, 2, 3, 4, 5, 6, 7, 8}

func testBounds(t *testing.T, pages uint64, indexCount uint32) (storeframe.MutableStoreFileLayout, Bounds) {
	t.Helper()
	layout, err := storeframe.MutableStoreLayout(4096)
	if err != nil {
		t.Fatal(err)
	}
	return layout, Bounds{
		StoreID:           testStoreID,
		Generation:        5,
		FileEnd:           layout.DataStart + pages*4096,
		NextLogicalID:     1000,
		AllocationQuantum: 4096,
		MaxPageSize:       64 << 10,
		IndexCount:        indexCount,
	}
}

func TestRootPageRoundTripAndValidation(t *testing.T) {
	const pageSize = uint32(4096)
	layout, bounds := testBounds(t, 8, 3)

	entries := []RootEntry{
		{
			Catalog: storeframe.PageRef{
				Offset: layout.DataStart, LogicalID: 2, Generation: 1,
				Length: pageSize, Kind: storeframe.PagePrimaryExactCatalog,
			},
			LeafCount: 7,
		},
		{}, // empty physical index
		{
			Catalog: storeframe.PageRef{
				Offset: layout.DataStart + uint64(pageSize), LogicalID: 3, Generation: 2,
				Length: pageSize, Kind: storeframe.PagePrimaryExactCatalog,
			},
			LeafCount: 1,
		},
	}
	first := make([]byte, pageSize)
	second := make([]byte, pageSize)
	if _, err := EncodeRootPage(first, testStoreID, 2, 4, entries); err != nil {
		t.Fatal(err)
	}
	if _, err := EncodeRootPage(second, testStoreID, 2, 4, entries); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("exact root is not deterministic")
	}

	rootRef := storeframe.PageRef{
		Offset: layout.DataStart + 3*uint64(pageSize), LogicalID: 4, Generation: 2,
		Length: pageSize, Kind: storeframe.PagePrimaryExactRoot,
	}
	view, err := OpenRootPage(first, rootRef, bounds)
	if err != nil {
		t.Fatal(err)
	}
	if view.Len() != 3 {
		t.Fatalf("len = %d, want 3", view.Len())
	}
	if empty, ok := view.Entry(1); !ok || empty != (RootEntry{}) {
		t.Fatalf("entry 1 = (%+v, %v)", empty, ok)
	}
	if _, ok := view.Entry(3); ok {
		t.Fatal("out-of-range Entry succeeded")
	}

	// ValidateRootPageLoaded agrees.
	hdr, payload, err := storeframe.OpenPage(first)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateRootPageLoaded(hdr, payload, rootRef, bounds); err != nil {
		t.Fatalf("ValidateRootPageLoaded: %v", err)
	}

	// View owns a detached copy.
	clear(first)
	if got, ok := view.Entry(0); !ok || got != entries[0] {
		t.Fatalf("detached entry 0 = (%+v, %v), want %+v", got, ok, entries[0])
	}

	// Reject grafted StoreID.
	otherStore := testStoreID
	otherStore[0] ^= 0xff
	graft := make([]byte, pageSize)
	if _, err := EncodeRootPage(graft, otherStore, 2, 4, entries); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenRootPage(graft, rootRef, bounds); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("graft = %v, want ErrCorrupt", err)
	}

	// Reject duplicate catalog refs.
	dup := []RootEntry{entries[0], entries[0], entries[2]}
	if _, err := EncodeRootPage(graft, testStoreID, 2, 4, dup); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenRootPage(graft, rootRef, bounds); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("duplicate catalog = %v, want ErrCorrupt", err)
	}

	// Reject invalid write cases.
	if _, err := EncodeRootPage(graft, testStoreID, 2, 4, nil); !errors.Is(err, ErrInvalidWrite) {
		t.Fatalf("empty root = %v", err)
	}
	if _, err := EncodeRootPage(graft, testStoreID, 2, 4, []RootEntry{{LeafCount: 1}}); !errors.Is(err, ErrInvalidWrite) {
		t.Fatalf("nonzero leaf count with zero ref = %v", err)
	}
	tooMany := make([]RootEntry, MaxExactIndexes+1)
	if _, err := EncodeRootPage(graft, testStoreID, 2, 4, tooMany); !errors.Is(err, ErrInvalidWrite) {
		t.Fatalf("too many indexes = %v", err)
	}

	// Reject reserved bytes non-zero.
	badRes := append([]byte(nil), second...)
	badRes[storeframe.PageHeaderSize+8] = 1
	if _, err := storeframe.SealPage(badRes); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenRootPage(badRes, rootRef, bounds); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("non-zero header reserved = %v", err)
	}

	// Reject invalid bounds IndexCount.
	badBounds := bounds
	badBounds.IndexCount = MaxExactIndexes + 1
	if _, err := OpenRootPage(second, rootRef, badBounds); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("oversized IndexCount = %v", err)
	}
}

func TestLeafPageRoundTripAndRejections(t *testing.T) {
	layout, bounds := testBounds(t, 2, 1)
	leafRef := storeframe.PageRef{
		Offset: layout.DataStart, LogicalID: 10, Generation: 1,
		Length: 4096, Kind: storeframe.PagePrimaryExactLeaf,
	}
	body := bytes.Repeat([]byte{0xab}, TermLeafHeaderBytes+17)
	page := make([]byte, 4096)
	if _, err := EncodeLeafPage(page, testStoreID, 1, leafRef.LogicalID, body); err != nil {
		t.Fatal(err)
	}
	got, err := OpenLeafPage(page, leafRef, bounds)
	if err != nil || !bytes.Equal(got, body) || cap(got) != len(got) {
		t.Fatalf("OpenLeafPage: len=%d cap=%d err=%v", len(got), cap(got), err)
	}
	hdr, payload, err := storeframe.OpenPage(page)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateLeafPageLoaded(hdr, payload, leafRef, bounds); err != nil {
		t.Fatalf("ValidateLeafPageLoaded: %v", err)
	}
	if _, err := EncodeLeafPage(page, testStoreID, 1, leafRef.LogicalID, make([]byte, TermLeafHeaderBytes-1)); !errors.Is(err, ErrInvalidWrite) {
		t.Fatalf("short leaf = %v", err)
	}
	if _, err := EncodeLeafPage(make([]byte, 128<<10), testStoreID, 1, leafRef.LogicalID, make([]byte, TermLeafMaxBytes+1)); !errors.Is(err, ErrInvalidWrite) {
		t.Fatalf("oversized leaf = %v", err)
	}
	badRef := leafRef
	badRef.Kind = storeframe.PagePrimaryExactPack
	if _, err := OpenLeafPage(page, badRef, bounds); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("wrong kind = %v", err)
	}
	page[len(page)-1] ^= 1
	if _, err := OpenLeafPage(page, leafRef, bounds); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("tampered checksum = %v", err)
	}
}

func TestCatalogPageRoundTripAndRepeatPack(t *testing.T) {
	const pageSize = uint32(4096)
	layout, bounds := testBounds(t, 16, 1)
	leafAt := func(i int) storeframe.PageRef {
		return storeframe.PageRef{
			Offset:    layout.DataStart + uint64(i)*uint64(pageSize),
			LogicalID: uint64(2 + i), Generation: 1,
			Length: pageSize, Kind: storeframe.PagePrimaryExactLeaf,
		}
	}
	entries := []CatalogEntry{
		{Leaf: leafAt(0), Member: 0, FirstTile: 0, Flags: CatalogRunCut, Prefix: []byte("alpha")},
		{Leaf: leafAt(1), Member: 0, FirstTile: 0, Flags: CatalogPiece, Prefix: []byte("beta")},
		{Leaf: leafAt(2), Member: 0, FirstTile: 4096, Flags: CatalogPiece, Prefix: []byte("beta")},
		{Leaf: leafAt(3), Member: 0, FirstTile: 0, Prefix: []byte("gamma")},
	}
	catRef := storeframe.PageRef{
		Offset: layout.DataStart + 8*uint64(pageSize), LogicalID: 10, Generation: 1,
		Length: pageSize, Kind: storeframe.PagePrimaryExactCatalog,
	}
	page := make([]byte, pageSize)
	if _, err := EncodeCatalogLeafPage(page, testStoreID, 1, catRef.LogicalID, entries); err != nil {
		t.Fatal(err)
	}
	view, err := OpenCatalogPage(page, catRef, bounds)
	if err != nil {
		t.Fatal(err)
	}
	if view.Level() != 0 || view.Len() != len(entries) {
		t.Fatalf("level=%d len=%d", view.Level(), view.Len())
	}
	hdr, payload, _ := storeframe.OpenPage(page)
	if err := ValidateCatalogPageLoaded(hdr, payload, catRef, bounds); err != nil {
		t.Fatalf("ValidateCatalogPageLoaded: %v", err)
	}
	at := 0
	if err := view.ForEachEntry(func(e CatalogEntry) error {
		want := entries[at]
		if e.Leaf != want.Leaf || e.Member != want.Member || e.FirstTile != want.FirstTile ||
			e.Flags != want.Flags || !bytes.Equal(e.Prefix, want.Prefix) || e.LegacyCuts {
			t.Fatalf("entry %d = %+v, want %+v", at, e, want)
		}
		at++
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Zero-alloc warm ForEachEntry.
	allocs := testing.AllocsPerRun(50, func() {
		if err := view.ForEachEntry(func(CatalogEntry) error { return nil }); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("ForEachEntry allocs = %.1f, want 0", allocs)
	}

	// Early error propagation.
	sentinel := errors.New("stop")
	if err := view.ForEachEntry(func(CatalogEntry) error { return sentinel }); !errors.Is(err, sentinel) {
		t.Fatalf("ForEachEntry err = %v, want sentinel", err)
	}

	// Reject out-of-order full prefixes.
	if _, err := EncodeCatalogLeafPage(page, testStoreID, 1, catRef.LogicalID, []CatalogEntry{entries[3], entries[0]}); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenCatalogPage(page, catRef, bounds); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("out-of-order admitted: %v", err)
	}

	// Reject non-ascending tiles on equal full prefixes.
	if _, err := EncodeCatalogLeafPage(page, testStoreID, 1, catRef.LogicalID, []CatalogEntry{entries[2], entries[1]}); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenCatalogPage(page, catRef, bounds); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("non-ascending tiles admitted: %v", err)
	}

	// Accept truncated equal prefixes even with equal tiles.
	trunc := bytes.Repeat([]byte{'z'}, CatalogPrefixBytes)
	if _, err := EncodeCatalogLeafPage(page, testStoreID, 1, catRef.LogicalID, []CatalogEntry{
		{Leaf: leafAt(0), FirstTile: 0, Prefix: trunc},
		{Leaf: leafAt(1), FirstTile: 0, Prefix: trunc},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenCatalogPage(page, catRef, bounds); err != nil {
		t.Fatalf("truncated equal prefixes rejected: %v", err)
	}

	// Repeated-pack layout 1.
	pack := storeframe.PageRef{
		Kind: storeframe.PagePrimaryExactPack, Offset: layout.DataStart,
		Length: pageSize, Generation: 1, LogicalID: 2,
	}
	var packed [128]CatalogEntry
	for i := range packed {
		packed[i] = CatalogEntry{Leaf: pack, Member: uint16(i), Prefix: []byte{byte(i)}}
	}
	if _, err := EncodeCatalogLeafPage(page, testStoreID, 1, catRef.LogicalID, packed[:]); err != nil {
		t.Fatal(err)
	}
	view, err = OpenCatalogPage(page, catRef, bounds)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	if err := view.ForEachEntry(func(e CatalogEntry) error {
		if e.Leaf != pack || int(e.Member) != count || len(e.Prefix) != 1 || int(e.Prefix[0]) != count {
			t.Fatalf("packed entry %d = %+v", count, e)
		}
		count++
		return nil
	}); err != nil || count != len(packed) {
		t.Fatalf("packed count=%d err=%v", count, err)
	}
	// Corrupt first entry to set repeat-pack flag without prior pack ref.
	page[storeframe.PageHeaderSize+CatalogHeaderBytes+4] |= CatalogRepeatPack
	if _, err := storeframe.SealPage(page); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenCatalogPage(page, catRef, bounds); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("missing initial pack ref admitted: %v", err)
	}

	// Level-1 catalog index page.
	childA := storeframe.PageRef{Offset: layout.DataStart + 9*uint64(pageSize), LogicalID: 11, Generation: 1, Length: pageSize, Kind: storeframe.PagePrimaryExactCatalog}
	childB := storeframe.PageRef{Offset: layout.DataStart + 10*uint64(pageSize), LogicalID: 12, Generation: 1, Length: pageSize, Kind: storeframe.PagePrimaryExactCatalog}
	if _, err := EncodeCatalogIndexPage(page, testStoreID, 1, catRef.LogicalID, []storeframe.PageRef{childA, childB}); err != nil {
		t.Fatal(err)
	}
	view, err = OpenCatalogPage(page, catRef, bounds)
	if err != nil {
		t.Fatal(err)
	}
	if view.Level() != 1 || view.Len() != 2 {
		t.Fatalf("level1 level=%d len=%d", view.Level(), view.Len())
	}
	if got, ok := view.Child(1); !ok || got != childB {
		t.Fatalf("child 1 = (%+v, %v)", got, ok)
	}
	if err := view.ForEachEntry(func(CatalogEntry) error { return nil }); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("ForEachEntry on level 1 = %v", err)
	}
	// Reject self-reference cycle in level-1.
	self := childA
	self.LogicalID = catRef.LogicalID
	if _, err := EncodeCatalogIndexPage(page, testStoreID, 1, catRef.LogicalID, []storeframe.PageRef{self, childB}); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenCatalogPage(page, catRef, bounds); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("self-referencing level-1 admitted: %v", err)
	}
	// Reject > CatalogPrefixBytes prefix and invalid flags.
	if _, err := EncodeCatalogLeafPage(page, testStoreID, 1, catRef.LogicalID, []CatalogEntry{
		{Leaf: leafAt(0), Prefix: bytes.Repeat([]byte{'a'}, CatalogPrefixBytes+1)},
	}); !errors.Is(err, ErrInvalidWrite) {
		t.Fatalf("oversized prefix = %v", err)
	}
	if _, err := EncodeCatalogLeafPage(page, testStoreID, 1, catRef.LogicalID, []CatalogEntry{
		{Leaf: leafAt(0), Flags: 0x04, Prefix: []byte("a")},
	}); !errors.Is(err, ErrInvalidWrite) {
		t.Fatalf("invalid flags = %v", err)
	}
}

func TestPackAndInventoryPages(t *testing.T) {
	layout, bounds := testBounds(t, 8, 2)

	// Raw pack round-trip + helpers.
	if !PackHasRoom(0, 0, 100, 1024) || PackHasRoom(0, 0, 0, 1024) {
		t.Fatal("PackHasRoom mismatch")
	}
	if q, ok := PackRoundUp(4097, 4096); !ok || q != 8192 {
		t.Fatalf("PackRoundUp = (%d, %v)", q, ok)
	}
	var enc PackEncoder
	if err := enc.Prepare(2, 512); err != nil {
		t.Fatal(err)
	}
	want := [][]byte{bytes.Repeat([]byte{1, 2, 3}, 30), bytes.Repeat([]byte{9, 8}, 40)}
	for i, w := range want {
		if err := enc.Append(uint32(7+i), w); err != nil {
			t.Fatal(err)
		}
	}
	packBuf := make([]byte, 0, 1024)
	pack, err := enc.EncodeRaw(packBuf, 4096)
	if err != nil || !ValidPackFraming(pack) {
		t.Fatalf("EncodeRaw: err=%v valid=%v", err, ValidPackFraming(pack))
	}
	packRef := storeframe.PageRef{Offset: layout.DataStart, LogicalID: 11, Generation: 3, Length: 4096, Kind: storeframe.PagePrimaryExactPack}
	page := make([]byte, 4096)
	if _, err := EncodePackPage(page, testStoreID, 3, packRef.LogicalID, pack); err != nil {
		t.Fatal(err)
	}
	var dec PackDecoder
	if err := dec.Prepare(PackMaxPayloadBytes - PackHeaderBytes); err != nil {
		t.Fatal(err)
	}
	if err := OpenPackPage(page, packRef, bounds, &dec); err != nil {
		t.Fatal(err)
	}
	for i, w := range want {
		got, err := dec.Member(i, uint32(7+i))
		if err != nil || !bytes.Equal(got, w) {
			t.Fatalf("member %d: err=%v", i, err)
		}
	}
	// LZ4 pack round-trip.
	bigLeaves := [][]byte{bytes.Repeat([]byte("canonical-leaf-a/"), 700), bytes.Repeat([]byte("canonical-leaf-b/"), 700)}
	var encLZ4 PackEncoder
	if err := encLZ4.Prepare(2, len(bigLeaves[0])+len(bigLeaves[1])); err != nil {
		t.Fatal(err)
	}
	for i, l := range bigLeaves {
		if err := encLZ4.Append(uint32(i), l); err != nil {
			t.Fatal(err)
		}
	}
	lz4Pack, err := encLZ4.Encode(make([]byte, 0, 32<<10), 4096)
	if err != nil {
		t.Fatal(err)
	}
	lz4Page := make([]byte, 4096)
	if _, err := EncodePackPage(lz4Page, testStoreID, 3, 12, lz4Pack); err != nil {
		t.Fatal(err)
	}
	lz4Ref := storeframe.PageRef{Offset: layout.DataStart + 4096, LogicalID: 12, Generation: 3, Length: 4096, Kind: storeframe.PagePrimaryExactPack}
	if err := OpenPackPage(lz4Page, lz4Ref, bounds, &dec); err != nil {
		t.Fatal(err)
	}
	if dec.Codec() != "lz4" {
		t.Fatalf("codec = %q, want lz4", dec.Codec())
	}
	// Zero-alloc warm OpenPackPage on LZ4.
	allocs := testing.AllocsPerRun(50, func() {
		if err := OpenPackPage(lz4Page, lz4Ref, bounds, &dec); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("OpenPackPage LZ4 allocs = %.1f, want 0", allocs)
	}
	// Nil decoder and wrong ref kind.
	if err := OpenPackPage(lz4Page, lz4Ref, bounds, nil); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("nil decoder = %v", err)
	}
	badRef := lz4Ref
	badRef.Kind = storeframe.PagePrimaryExactLeaf
	if err := OpenPackPage(lz4Page, badRef, bounds, &dec); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("wrong kind = %v", err)
	}

	// Inventory page round-trip + validation.
	invRef := storeframe.PageRef{Offset: layout.DataStart + 2*4096, LogicalID: 20, Generation: 3, Length: 4096, Kind: storeframe.PagePrimaryExactInventory}
	nextInv := storeframe.PageRef{Offset: layout.DataStart + 3*4096, LogicalID: 21, Generation: 3, Length: 4096, Kind: storeframe.PagePrimaryExactInventory}
	invPage := make([]byte, 4096)
	if _, err := EncodeInventoryPage(invPage, testStoreID, 3, invRef.LogicalID, nextInv, []storeframe.PageRef{packRef, lz4Ref}); err != nil {
		t.Fatal(err)
	}
	inv, err := OpenInventoryPage(invPage, invRef, bounds)
	if err != nil {
		t.Fatal(err)
	}
	if inv.Len() != 2 || inv.Next() != nextInv {
		t.Fatalf("inv len=%d next=%+v", inv.Len(), inv.Next())
	}
	hdr, payload, _ := storeframe.OpenPage(invPage)
	if err := ValidateInventoryPageLoaded(hdr, payload, invRef, bounds); err != nil {
		t.Fatalf("ValidateInventoryPageLoaded: %v", err)
	}
	if e, ok := inv.Entry(1); !ok || e != lz4Ref {
		t.Fatalf("inv.Entry(1) = (%+v, %v)", e, ok)
	}
	if _, ok := inv.Entry(2); ok {
		t.Fatal("out-of-range Entry succeeded")
	}
	// Reject unsorted/overlapping refs.
	if _, err := EncodeInventoryPage(invPage, testStoreID, 3, invRef.LogicalID, storeframe.PageRef{}, []storeframe.PageRef{lz4Ref, packRef}); !errors.Is(err, ErrInvalidWrite) {
		t.Fatalf("unsorted inventory = %v", err)
	}
	// Reject self-referencing next.
	if _, err := EncodeInventoryPage(invPage, testStoreID, 3, invRef.LogicalID, invRef, []storeframe.PageRef{packRef}); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenInventoryPage(invPage, invRef, bounds); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("self next inventory admitted: %v", err)
	}
	// Reject invalid vxp1 payload inside pack page.
	if _, err := EncodePackPage(page, testStoreID, 3, 11, []byte("bad")); !errors.Is(err, ErrInvalidWrite) {
		t.Fatalf("bad pack framing = %v", err)
	}
}

func TestVisitRefsStreamsDeduplicatedGraph(t *testing.T) {
	const pageSize = uint32(4096)
	layout, _ := storeframe.MutableStoreLayout(pageSize)
	pages := make(map[storeframe.PageRef][]byte)
	nextOffset := layout.DataStart
	nextID := uint64(2)
	allocRef := func(kind storeframe.PageKind) storeframe.PageRef {
		r := storeframe.PageRef{Offset: nextOffset, LogicalID: nextID, Generation: 1, Length: pageSize, Kind: kind}
		nextOffset += uint64(pageSize)
		nextID++
		return r
	}

	// Build a shared pack holding member 0 for index 0 and member 1 for index 1.
	var pEnc vxp1.Encoder
	if err := pEnc.Prepare(2, 256); err != nil {
		t.Fatal(err)
	}
	if err := pEnc.Append(0, bytes.Repeat([]byte{0x11}, TermLeafHeaderBytes)); err != nil {
		t.Fatal(err)
	}
	if err := pEnc.Append(1, bytes.Repeat([]byte{0x22}, TermLeafHeaderBytes)); err != nil {
		t.Fatal(err)
	}
	packBytes, err := pEnc.EncodeRaw(make([]byte, 0, 1024), int(pageSize))
	if err != nil {
		t.Fatal(err)
	}
	packRef := allocRef(storeframe.PagePrimaryExactPack)
	packPage := make([]byte, pageSize)
	if _, err := EncodePackPage(packPage, testStoreID, 1, packRef.LogicalID, packBytes); err != nil {
		t.Fatal(err)
	}
	pages[packRef] = packPage

	// Index 0 has 2 singleton leaves + 1 pack member across a 2-level catalog.
	leaves := []storeframe.PageRef{allocRef(storeframe.PagePrimaryExactLeaf), allocRef(storeframe.PagePrimaryExactLeaf)}
	for _, lr := range leaves {
		p := make([]byte, pageSize)
		if _, err := EncodeLeafPage(p, testStoreID, 1, lr.LogicalID, make([]byte, TermLeafHeaderBytes)); err != nil {
			t.Fatal(err)
		}
		pages[lr] = p
	}
	l0a := allocRef(storeframe.PagePrimaryExactCatalog)
	l0b := allocRef(storeframe.PagePrimaryExactCatalog)
	l0aPage := make([]byte, pageSize)
	if _, err := EncodeCatalogLeafPage(l0aPage, testStoreID, 1, l0a.LogicalID, []CatalogEntry{
		{Leaf: leaves[0], Prefix: []byte("a")},
		{Leaf: leaves[1], Prefix: []byte("b")},
	}); err != nil {
		t.Fatal(err)
	}
	pages[l0a] = l0aPage
	l0bPage := make([]byte, pageSize)
	if _, err := EncodeCatalogLeafPage(l0bPage, testStoreID, 1, l0b.LogicalID, []CatalogEntry{
		{Leaf: packRef, Member: 0, Prefix: []byte("c")},
	}); err != nil {
		t.Fatal(err)
	}
	pages[l0b] = l0bPage
	l1 := allocRef(storeframe.PagePrimaryExactCatalog)
	l1Page := make([]byte, pageSize)
	if _, err := EncodeCatalogIndexPage(l1Page, testStoreID, 1, l1.LogicalID, []storeframe.PageRef{l0a, l0b}); err != nil {
		t.Fatal(err)
	}
	pages[l1] = l1Page

	// Index 1 shares the same packRef (member 1).
	idx1Cat := allocRef(storeframe.PagePrimaryExactCatalog)
	idx1Page := make([]byte, pageSize)
	if _, err := EncodeCatalogLeafPage(idx1Page, testStoreID, 1, idx1Cat.LogicalID, []CatalogEntry{
		{Leaf: packRef, Member: 1, Prefix: []byte("k")},
	}); err != nil {
		t.Fatal(err)
	}
	pages[idx1Cat] = idx1Page

	// Index 2 is empty.
	root := allocRef(storeframe.PagePrimaryExactRoot)
	rootPage := make([]byte, pageSize)
	if _, err := EncodeRootPage(rootPage, testStoreID, 1, root.LogicalID, []RootEntry{
		{Catalog: l1, LeafCount: 3},
		{Catalog: idx1Cat, LeafCount: 1},
		{},
	}); err != nil {
		t.Fatal(err)
	}
	pages[root] = rootPage

	bounds := Bounds{
		StoreID: testStoreID, Generation: 1, FileEnd: nextOffset,
		NextLogicalID: nextID, AllocationQuantum: pageSize, MaxPageSize: pageSize, IndexCount: 3,
	}
	withPage := func(ref storeframe.PageRef, read func([]byte) error) error {
		p, ok := pages[ref]
		if !ok {
			return fmt.Errorf("missing page %+v", ref)
		}
		return read(p)
	}

	// Verify concurrent read-only visits pass -race.
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			seen := make(map[storeframe.PageRef]struct{}, len(pages))
			if err := VisitRefs(root, bounds, withPage, func(ref storeframe.PageRef) error {
				if _, dup := seen[ref]; dup {
					t.Errorf("duplicate ref %+v", ref)
				}
				seen[ref] = struct{}{}
				return nil
			}); err != nil {
				t.Errorf("VisitRefs: %v", err)
			}
			if len(seen) != len(pages) {
				t.Errorf("visited %d pages, want %d", len(seen), len(pages))
			}
		}()
	}
	wg.Wait()

	// Reject mismatched LeafCount.
	badRoot := allocRef(storeframe.PagePrimaryExactRoot)
	badRootPage := make([]byte, pageSize)
	if _, err := EncodeRootPage(badRootPage, testStoreID, 1, badRoot.LogicalID, []RootEntry{
		{Catalog: l1, LeafCount: 2},
		{Catalog: idx1Cat, LeafCount: 1},
		{},
	}); err != nil {
		t.Fatal(err)
	}
	pages[badRoot] = badRootPage
	bounds.FileEnd = nextOffset
	bounds.NextLogicalID = nextID
	if err := VisitRefs(badRoot, bounds, withPage, func(storeframe.PageRef) error { return nil }); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("mismatched LeafCount = %v", err)
	}

	// Reject nil arguments.
	if err := VisitRefs(storeframe.PageRef{}, bounds, withPage, func(storeframe.PageRef) error { return nil }); !errors.Is(err, ErrInvalidWrite) {
		t.Fatalf("zero root = %v", err)
	}
	if err := VisitRefs(root, bounds, nil, func(storeframe.PageRef) error { return nil }); !errors.Is(err, ErrInvalidWrite) {
		t.Fatalf("nil withPage = %v", err)
	}
}

type fakePostingStripe struct {
	n     int
	slots []byte
}

func (f fakePostingStripe) Len() int              { return f.n }
func (f fakePostingStripe) ExplicitSlots() []byte { return f.slots }
func (f fakePostingStripe) PostingSlot(rank int) (uint8, bool) {
	if rank < 0 || rank >= f.n {
		return 0, false
	}
	if len(f.slots) == 0 {
		return uint8(rank), true
	}
	return f.slots[rank], true
}
func (f fakePostingStripe) RankAtSlot(slot uint8) (int, bool) {
	if len(f.slots) == 0 {
		if int(slot) < f.n {
			return int(slot), true
		}
		return 0, false
	}
	for r, id := range f.slots {
		if id == slot {
			return r, true
		}
	}
	return 0, false
}
func (f fakePostingStripe) AppendKey(dst []byte, rank int) ([]byte, bool) {
	return binary.AppendUvarint(dst, uint64(rank)), rank >= 0 && rank < f.n
}
func (f fakePostingStripe) AppendRawValue(dst []byte, rank int) ([]byte, bool, bool) {
	return append(dst, byte(rank)), rank%7 == 0, rank >= 0 && rank < f.n
}

func TestVisitPostingRowsAndSelected(t *testing.T) {
	const n = 200
	reverse := make([]byte, n)
	for i := range n {
		reverse[i] = byte(n - 1 - i)
	}
	for _, slots := range [][]byte{nil, reverse} {
		stripe := fakePostingStripe{n: n, slots: slots}
		scratch := make([]byte, 0, 64)
		var fullCount int
		var err error
		scratch, err = VisitPostingRows(stripe, 256, scratch, func(slot uint8, key, raw []byte, overflow bool) error {
			fullCount++
			if len(raw) != 1 || int(raw[0]) != fullCount-1 {
				t.Fatalf("unexpected row %d raw=%v", fullCount-1, raw)
			}
			return nil
		})
		if err != nil || fullCount != n {
			t.Fatalf("VisitPostingRows: count=%d err=%v", fullCount, err)
		}

		for _, ranks := range [][]int{{}, {0}, {n - 1}, {0, 63, 64, 127, 128, 191, 192, n - 1}} {
			var selected [4]uint64
			for _, r := range ranks {
				id, _ := stripe.PostingSlot(r)
				selected[id>>6] |= 1 << uint(id&63)
			}
			if len(ranks) != 1 {
				selected[3] |= 1 << 63 // dead slot bit
			}
			at := 0
			scratch, err = VisitSelectedPostingRows(stripe, 256, selected, scratch[:0], func(slot uint8, key, raw []byte, _ bool) error {
				wantSlot, _ := stripe.PostingSlot(ranks[at])
				if slot != wantSlot || int(raw[0]) != ranks[at] {
					t.Fatalf("at=%d got slot=%d val=%d want slot=%d val=%d", at, slot, raw[0], wantSlot, ranks[at])
				}
				at++
				return nil
			})
			if err != nil || at != len(ranks) {
				t.Fatalf("ranks=%v got at=%d err=%v", ranks, at, err)
			}
		}

		// Singleton dead slot on explicit stripe.
		if len(slots) > 0 {
			var dead [4]uint64
			dead[3] |= 1 << 63
			hit := false
			if _, err := VisitSelectedPostingRows(stripe, 256, dead, scratch[:0], func(uint8, []byte, []byte, bool) error {
				hit = true
				return nil
			}); err != nil || hit {
				t.Fatalf("dead singleton: hit=%v err=%v", hit, err)
			}
		}

		// Exceeding maxSlots fails closed.
		if _, err := VisitPostingRows(stripe, n-1, scratch[:0], func(uint8, []byte, []byte, bool) error { return nil }); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("maxSlots exceeded = %v", err)
		}
		if _, err := VisitSelectedPostingRows(stripe, n-1, [4]uint64{1}, scratch[:0], func(uint8, []byte, []byte, bool) error { return nil }); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("selected maxSlots exceeded = %v", err)
		}

		// Zero-alloc warm selected visit.
		var sel [4]uint64
		sel[0] = 1 | (1 << 17)
		sel[2] = 1 << 5
		allocs := testing.AllocsPerRun(50, func() {
			var e error
			scratch, e = VisitSelectedPostingRows(stripe, 256, sel, scratch[:0], func(uint8, []byte, []byte, bool) error {
				return nil
			})
			if e != nil {
				t.Fatal(e)
			}
		})
		if allocs != 0 {
			t.Fatalf("VisitSelectedPostingRows allocs = %.1f, want 0", allocs)
		}
	}
}
