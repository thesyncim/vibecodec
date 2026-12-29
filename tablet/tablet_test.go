package tablet_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/thesyncim/vibecodec/tablet"
)

func testStoreID() [16]byte {
	var id [16]byte
	for i := range id {
		id[i] = byte(i + 1)
	}
	return id
}

func refSipHash13(key [16]byte, msg []byte) uint64 {
	k0 := binary.LittleEndian.Uint64(key[0:8])
	k1 := binary.LittleEndian.Uint64(key[8:16])
	v0 := k0 ^ 0x736f6d6570736575
	v1 := k1 ^ 0x646f72616e646f6d
	v2 := k0 ^ 0x6c7967656e657261
	v3 := k1 ^ 0x7465646279746573
	round := func() {
		v0 += v1
		v1 = (v1 << 13) | (v1 >> 51)
		v1 ^= v0
		v0 = (v0 << 32) | (v0 >> 32)
		v2 += v3
		v3 = (v3 << 16) | (v3 >> 48)
		v3 ^= v2
		v0 += v3
		v3 = (v3 << 21) | (v3 >> 43)
		v3 ^= v0
		v2 += v1
		v1 = (v1 << 17) | (v1 >> 47)
		v1 ^= v2
		v2 = (v2 << 32) | (v2 >> 32)
	}
	i := 0
	for ; i+8 <= len(msg); i += 8 {
		m := binary.LittleEndian.Uint64(msg[i : i+8])
		v3 ^= m
		round()
		v0 ^= m
	}
	b := uint64(len(msg)) << 56
	for j, v := range msg[i:] {
		b |= uint64(v) << (8 * j)
	}
	v3 ^= b
	round()
	v0 ^= b
	v2 ^= 0xff
	round()
	round()
	round()
	return v0 ^ v1 ^ v2 ^ v3
}

func makeLeafRef(tabletID, localID uint32, gen, offset uint64, length uint32) tablet.PageRef {
	bucket, ok := tablet.MakeTabletLocalIdentityBucket(tabletID, localID)
	if !ok {
		panic("invalid bucket")
	}
	id, ok := tablet.CommonPrimaryLeafLogicalID(tablet.BucketID(bucket))
	if !ok {
		panic("invalid logical id")
	}
	return tablet.PageRef{
		Offset:     offset,
		LogicalID:  id,
		Generation: gen,
		Length:     length,
		Kind:       tablet.PagePrimaryLeaf,
	}
}

func makeAnchorRef(tabletID uint32, pageID uint8, gen, offset uint64) tablet.PageRef {
	id, ok := tablet.GlobalTabletCatalogAnchorLogicalID(tabletID, pageID)
	if !ok {
		panic("invalid anchor logical id")
	}
	return tablet.PageRef{
		Offset:     offset,
		LogicalID:  id,
		Generation: gen,
		Length:     tablet.SegmentedTabletRouterAnchorPageBytes,
		Kind:       tablet.PagePrimaryAnchor,
	}
}

type memGraph struct {
	storeID [16]byte
	nextOff uint64
	pages   map[tablet.PageRef][]byte
}

func newMemGraph(storeID [16]byte) *memGraph {
	return &memGraph{
		storeID: storeID,
		nextOff: 4096,
		pages:   make(map[tablet.PageRef][]byte),
	}
}

func (g *memGraph) alloc(size uint32) uint64 {
	off := g.nextOff
	aligned := (uint64(size) + 4095) &^ 4095
	g.nextOff += aligned
	return off
}

func (g *memGraph) put(ref tablet.PageRef, img []byte) tablet.PageRef {
	cp := bytes.Clone(img)
	g.pages[ref] = cp
	return ref
}

func (g *memGraph) bounds(gen uint64) tablet.GlobalTabletCatalogBounds {
	return tablet.GlobalTabletCatalogBounds{
		StoreID:                g.storeID,
		SelectedRootGeneration: gen,
		FileEnd:                g.nextOff + 1<<20,
		NextLogicalID:          tablet.GlobalTabletCatalogFirstDynamicLogicalID + 1024,
	}
}

func (g *memGraph) fetcher() tablet.PageFetcher {
	return func(ref tablet.PageRef) ([]byte, func(), error) {
		p, ok := g.pages[ref]
		if !ok {
			return nil, nil, fmt.Errorf("missing page %+v", ref)
		}
		return p, func() {}, nil
	}
}

type builtTablet struct {
	tabletID   uint32
	rootRef    tablet.PageRef
	locatorRef tablet.PageRef
	anchorRefs []tablet.PageRef
	leaves     []tablet.SegmentedTabletRouterLeaf
	segRoot    []byte
	locatorImg []byte
	rootImg    []byte
}

func (g *memGraph) buildTablet(tabletID uint32, gen uint64, leaves []tablet.SegmentedTabletRouterLeaf) builtTablet {
	for i := range leaves {
		if leaves[i].Ref == (tablet.PageRef{}) {
			leaves[i].Ref = makeLeafRef(tabletID, uint32(leaves[i].LocalID), gen, g.alloc(4096), 4096)
		}
	}
	layout, err := tablet.PlanTabletLayout(leaves)
	if err != nil {
		panic(err)
	}
	anchorRefs := make([]tablet.PageRef, layout.PageCount())
	for i := range anchorRefs {
		anchorRefs[i] = makeAnchorRef(tabletID, uint8(i), gen, g.alloc(tablet.SegmentedTabletRouterAnchorPageBytes))
	}
	rootDst := make([]byte, tablet.SegmentedTabletRouterRootBytes)
	locDst := make([]byte, tablet.SegmentedTabletRouterLocatorBytes)
	pagesDst := make([]byte, layout.PageCount()*tablet.SegmentedTabletRouterAnchorPageBytes)
	hdr := tablet.SegmentedTabletRouterHeader{
		StoreID:    g.storeID,
		TabletID:   tabletID,
		Generation: gen,
		AnchorKind: tablet.PagePrimaryAnchor,
		LeafKind:   tablet.PagePrimaryLeaf,
	}
	segRoot, segLoc, pages, pc, err := layout.Encode(rootDst, locDst, pagesDst, hdr, anchorRefs)
	if err != nil {
		panic(err)
	}
	for i := range pc {
		g.put(anchorRefs[i], pages[i*tablet.SegmentedTabletRouterAnchorPageBytes:(i+1)*tablet.SegmentedTabletRouterAnchorPageBytes])
	}
	entries, err := tablet.BuildGlobalTabletCatalogLocatorEntries(segLoc, leaves)
	if err != nil {
		panic(err)
	}
	bounds := g.bounds(gen)
	locImg, err := tablet.EncodeGlobalTabletCatalogLocatorPage(
		make([]byte, tablet.GlobalTabletCatalogLocatorBytes),
		g.storeID, gen, tabletID, 0, bounds, entries,
	)
	if err != nil {
		panic(err)
	}
	locLogical, _ := tablet.GlobalTabletCatalogLocatorLogicalID(tabletID)
	locRef := tablet.PageRef{
		Offset:     g.alloc(tablet.GlobalTabletCatalogLocatorBytes),
		LogicalID:  locLogical,
		Generation: gen,
		Length:     tablet.GlobalTabletCatalogLocatorBytes,
		Kind:       tablet.PagePrimaryLocator,
	}
	g.put(locRef, locImg)

	rootLogical, _ := tablet.GlobalTabletCatalogTabletRootLogicalID(tabletID)
	rootImg, err := tablet.EncodeGlobalTabletCatalogTabletRoot(
		make([]byte, tablet.GlobalTabletCatalogTabletBytes),
		tablet.PageHeader{
			StoreID:       g.storeID,
			Generation:    gen,
			LogicalID:     rootLogical,
			PageSize:      tablet.GlobalTabletCatalogTabletBytes,
			PayloadLength: tablet.GlobalTabletCatalogRootHeader + tablet.SegmentedTabletRouterRootBytes,
			Kind:          tablet.PageTabletRoute,
		},
		bounds, locRef, segRoot,
	)
	if err != nil {
		panic(err)
	}
	rootRef := tablet.PageRef{
		Offset:     g.alloc(tablet.GlobalTabletCatalogTabletBytes),
		LogicalID:  rootLogical,
		Generation: gen,
		Length:     tablet.GlobalTabletCatalogTabletBytes,
		Kind:       tablet.PageTabletRoute,
	}
	g.put(rootRef, rootImg)
	return builtTablet{
		tabletID:   tabletID,
		rootRef:    rootRef,
		locatorRef: locRef,
		anchorRefs: anchorRefs,
		leaves:     leaves,
		segRoot:    segRoot,
		locatorImg: locImg,
		rootImg:    rootImg,
	}
}

func (g *memGraph) buildCatalog2Level(gen uint64, tablets []builtTablet, floors [][]byte) (tablet.PageRef, tablet.PageRef) {
	leafLogical, _ := tablet.GlobalTabletCatalogCatalogLeafLogicalID(0)
	leafEntries := make([]tablet.GlobalTabletCatalogNodeEntry, len(tablets))
	for i, bt := range tablets {
		leafEntries[i] = tablet.GlobalTabletCatalogNodeEntry{Floor: floors[i], ID: bt.tabletID, Ref: bt.rootRef}
	}
	bounds := g.bounds(gen)
	leafImg, err := tablet.EncodeGlobalTabletCatalogNode(
		make([]byte, tablet.GlobalTabletCatalogNodeBytes),
		tablet.GlobalTabletCatalogNodeHeader{
			StoreID:     g.storeID,
			Generation:  gen,
			LogicalID:   leafLogical,
			PageID:      0,
			Level:       tablet.GlobalTabletCatalogLeaf,
			Bounds:      bounds,
			Kind:        tablet.PagePrimaryCatalog,
			ChildKind:   tablet.PageTabletRoute,
			ChildLength: tablet.GlobalTabletCatalogTabletBytes,
		},
		leafEntries,
	)
	if err != nil {
		panic(err)
	}
	leafRef := tablet.PageRef{
		Offset:     g.alloc(tablet.GlobalTabletCatalogNodeBytes),
		LogicalID:  leafLogical,
		Generation: gen,
		Length:     tablet.GlobalTabletCatalogNodeBytes,
		Kind:       tablet.PagePrimaryCatalog,
	}
	g.put(leafRef, leafImg)

	rootSize := tablet.PrimaryCatalogRootExtent(1)
	rootImg, err := tablet.EncodeGlobalTabletCatalogNode(
		make([]byte, rootSize),
		tablet.GlobalTabletCatalogNodeHeader{
			StoreID:        g.storeID,
			Generation:     gen,
			LogicalID:      tablet.GlobalTabletCatalogRootLogicalID,
			PageID:         0,
			Level:          tablet.GlobalTabletCatalogRoot,
			RootChildLevel: tablet.GlobalTabletCatalogLeaf,
			Bounds:         bounds,
			Kind:           tablet.PagePrimaryCatalog,
			ChildKind:      tablet.PagePrimaryCatalog,
			ChildLength:    tablet.GlobalTabletCatalogNodeBytes,
		},
		[]tablet.GlobalTabletCatalogNodeEntry{{ID: 0, Ref: leafRef}},
	)
	if err != nil {
		panic(err)
	}
	rootRef := tablet.PageRef{
		Offset:     g.alloc(rootSize),
		LogicalID:  tablet.GlobalTabletCatalogRootLogicalID,
		Generation: gen,
		Length:     rootSize,
		Kind:       tablet.PagePrimaryCatalog,
	}
	g.put(rootRef, rootImg)
	return rootRef, leafRef
}

func TestPageFramingAndKeyHash(t *testing.T) {
	storeID := testStoreID()
	msg := make([]byte, 96)
	for i := range msg {
		msg[i] = byte(i*3 + 7)
	}
	for n := 0; n <= len(msg); n++ {
		if got, want := tablet.KeyHashBytes(storeID, msg[:n]), refSipHash13(storeID, msg[:n]); got != want {
			t.Fatalf("KeyHashBytes len=%d: got %016x want %016x", n, got, want)
		}
	}
	if allocs := testing.AllocsPerRun(200, func() { _ = tablet.KeyHashBytes(storeID, msg) }); allocs != 0 {
		t.Fatalf("KeyHashBytes allocs=%v want 0", allocs)
	}

	hdr := tablet.PageHeader{
		StoreID:       storeID,
		Generation:    3,
		LogicalID:     tablet.PrimaryLeafLogicalIDBase,
		PageSize:      4096,
		PayloadLength: 16,
		Kind:          tablet.PagePrimaryLeaf,
	}
	buf := make([]byte, 4096)
	payload, err := tablet.InitPage(buf, hdr)
	if err != nil {
		t.Fatalf("InitPage: %v", err)
	}
	copy(payload, "hello world 1234")
	if _, err := tablet.SealPage(buf); err != nil {
		t.Fatalf("SealPage: %v", err)
	}
	gotHdr, gotPayload, err := tablet.OpenPage(buf)
	if err != nil || gotHdr != hdr || string(gotPayload) != "hello world 1234" {
		t.Fatalf("OpenPage mismatch: hdr=%+v payload=%q err=%v", gotHdr, gotPayload, err)
	}
	// CopyPageWithGeneration
	dst := make([]byte, 4096)
	if err := tablet.CopyPageWithGeneration(dst, buf, 7); err != nil {
		t.Fatalf("CopyPageWithGeneration: %v", err)
	}
	h2, _, err := tablet.OpenPage(dst)
	if err != nil || h2.Generation != 7 {
		t.Fatalf("CopyPageWithGeneration open: gen=%d err=%v", h2.Generation, err)
	}
	// Flip byte in payload => checksum error.
	buf[tablet.PageHeaderSize] ^= 0xff
	if _, _, err := tablet.OpenPage(buf); !errors.Is(err, tablet.ErrPageCorrupt) {
		t.Fatalf("expected ErrPageCorrupt, got %v", err)
	}
	// PageRef round-trip
	ref := tablet.PageRef{Offset: 8192, LogicalID: 42, Generation: 9, Length: 4096, Kind: tablet.PagePrimaryLeaf}
	var raw [tablet.PageRefSize]byte
	tablet.EncodePageRef(raw[:], ref)
	if got := tablet.DecodePageRef(raw[:]); got != ref || !ref.FitsIn(16384) || ref.FitsIn(10000) {
		t.Fatalf("PageRef round-trip failed: got=%+v", got)
	}
	// BucketID round-trip
	b, ok := tablet.MakeTabletLocalIdentityBucket(12345, 4095)
	if !ok {
		t.Fatal("MakeTabletLocalIdentityBucket failed")
	}
	tid, lid, ok := tablet.SplitTabletLocalIdentityBucket(b)
	if !ok || tid != 12345 || lid != 4095 {
		t.Fatalf("SplitTabletLocalIdentityBucket: tid=%d lid=%d ok=%v", tid, lid, ok)
	}
}

func TestTabletAnchorMapRoundTripAndBatch(t *testing.T) {
	storeID := testStoreID()
	anchors := make([]tablet.TabletAnchorMapAnchor, 40)
	for i := range anchors {
		anchors[i] = tablet.TabletAnchorMapAnchor{
			Fence:  []byte(fmt.Sprintf("tenant/acme/row-%04d", (i+1)*10)),
			Bucket: tablet.BucketID(i + 1),
		}
	}
	img, err := tablet.EncodeTabletAnchorMap(
		make([]byte, 8192),
		tablet.TabletAnchorMapHeader{TabletID: 7, Generation: 1},
		0, anchors,
	)
	if err != nil {
		t.Fatalf("EncodeTabletAnchorMap: %v", err)
	}
	view, err := tablet.OpenTabletAnchorMap(img)
	if err != nil {
		t.Fatalf("OpenTabletAnchorMap: %v", err)
	}
	if view.FenceCount() != 40 || view.BucketCount() != 41 {
		t.Fatalf("counts mismatch: fences=%d buckets=%d", view.FenceCount(), view.BucketCount())
	}
	if r := view.Route(storeID, []byte("tenant/acme/row-0005")); r.Bucket != 0 {
		t.Fatalf("expected bucket 0, got %d", r.Bucket)
	}
	if r := view.Route(storeID, []byte("tenant/acme/row-0010")); r.Bucket != 1 {
		t.Fatalf("expected bucket 1, got %d", r.Bucket)
	}
	if r := view.Route(storeID, []byte("tenant/acme/row-9999")); r.Bucket != 40 {
		t.Fatalf("expected bucket 40, got %d", r.Bucket)
	}
	// Cursor walk covers all 41 buckets.
	cur := view.LowerBound(nil)
	seen := 0
	for {
		b, ok := cur.Bucket()
		if !ok || int(b) != seen {
			t.Fatalf("cursor mismatch at %d: bucket=%d ok=%v", seen, b, ok)
		}
		seen++
		if !cur.Next() {
			break
		}
	}
	if seen != 41 {
		t.Fatalf("cursor visited %d, want 41", seen)
	}
	// Zero-alloc RouteHashed.
	k := []byte("tenant/acme/row-0255")
	h := tablet.KeyHashBytes(storeID, k)
	if allocs := testing.AllocsPerRun(500, func() { _ = view.RouteHashed(h, k) }); allocs != 0 {
		t.Fatalf("TabletAnchorMapView.RouteHashed allocs=%v want 0", allocs)
	}
	// ApplyBatch: delete, replace, insert (changing common prefix too).
	edited, err := view.ApplyBatch(
		make([]byte, 8192), make([]byte, 1024), 2,
		[]tablet.TabletAnchorMapEdit{
			{Operation: tablet.TabletAnchorMapInsert, Fence: []byte("alpha/0001"), Bucket: 100},
			{Operation: tablet.TabletAnchorMapReplace, Fence: []byte("tenant/acme/row-0020"), Bucket: 200},
			{Operation: tablet.TabletAnchorMapDelete, Fence: []byte("tenant/acme/row-0030")},
		},
	)
	if err != nil {
		t.Fatalf("ApplyBatch: %v", err)
	}
	v2, err := tablet.OpenTabletAnchorMap(edited)
	if err != nil {
		t.Fatalf("OpenTabletAnchorMap edited: %v", err)
	}
	if v2.BucketCount() != 41 {
		t.Fatalf("edited bucket count=%d want 41", v2.BucketCount())
	}
	if r := v2.Route(storeID, []byte("alpha/0001")); r.Bucket != 100 {
		t.Fatalf("inserted fence routed to %d want 100", r.Bucket)
	}
	if r := v2.Route(storeID, []byte("tenant/acme/row-0020")); r.Bucket != 200 {
		t.Fatalf("replaced fence routed to %d want 200", r.Bucket)
	}
	// Corruption check.
	corrupt := bytes.Clone(img)
	corrupt[len(corrupt)-1] ^= 1
	if _, err := tablet.OpenTabletAnchorMap(corrupt); !errors.Is(err, tablet.ErrTabletAnchorMapCorrupt) {
		t.Fatalf("expected ErrTabletAnchorMapCorrupt, got %v", err)
	}
	// Shortest fence + bucket compose/split.
	sep, err := tablet.ShortestTabletAnchorMapFence(make([]byte, 16), []byte("abc1"), []byte("abc999"))
	if err != nil || string(sep) != "abc9" {
		t.Fatalf("ShortestTabletAnchorMapFence: %q err=%v", sep, err)
	}
	cid, ok := tablet.ComposeTabletAnchorBucketID(10, 42, 12)
	if !ok {
		t.Fatal("ComposeTabletAnchorBucketID failed")
	}
	tid, lid, ok := tablet.SplitTabletAnchorBucketID(cid, 12)
	if !ok || tid != 10 || lid != 42 {
		t.Fatalf("SplitTabletAnchorBucketID: %d %d %v", tid, lid, ok)
	}
}

func TestGlobalTabletCatalogAndSegmentedRouter(t *testing.T) {
	storeID := testStoreID()
	g := newMemGraph(storeID)

	geom, ok := tablet.GlobalTabletCatalogCatalogGeometry(100000, 255)
	if !ok || geom.Levels != 3 || geom.LeafFanout < tablet.GlobalTabletCatalogMinimumNodeFanout {
		t.Fatalf("unexpected geometry: %+v ok=%v", geom, ok)
	}

	leaves := make([]tablet.SegmentedTabletRouterLeaf, 30)
	for i := range leaves {
		var fence []byte
		if i > 0 {
			fence = []byte(fmt.Sprintf("k%04d", i*10))
		}
		leaves[i] = tablet.SegmentedTabletRouterLeaf{
			LocalID: uint16(i),
			Fence:   fence,
			Zone:    tablet.BucketZone{byte(i), 1, 2, 3},
		}
	}
	var fp tablet.TabletFencePages
	fp.Plan(leaves)
	if !fp.Fits() {
		t.Fatal("TabletFencePages.Fits() returned false")
	}
	if !tablet.TabletFitsCuts(leaves, func(int) (int, int) { return 2, 8 }) {
		t.Fatal("TabletFitsCuts returned false")
	}

	bt := g.buildTablet(0, 1, leaves)
	bounds := g.bounds(1)
	catRootRef, catLeafRef := g.buildCatalog2Level(1, []builtTablet{bt}, [][]byte{nil})

	// NextNodeIDs via PageFetcher.
	nextLeaf, nextBranch, err := tablet.GlobalTabletCatalogNextNodeIDs(g.fetcher(), catRootRef, bounds)
	if err != nil || nextLeaf != 1 || nextBranch != 0 {
		t.Fatalf("NextNodeIDs: leaf=%d branch=%d err=%v", nextLeaf, nextBranch, err)
	}

	// Open & validate loaded catalog root, leaf, tablet root, locator, anchor.
	catRootPage := g.pages[catRootRef]
	catRoot, err := tablet.OpenGlobalTabletCatalogNode(catRootPage, catRootRef, bounds)
	if err != nil {
		t.Fatalf("OpenGlobalTabletCatalogNode root: %v", err)
	}
	hdr, payload, err := tablet.OpenPage(catRootPage)
	if err != nil {
		t.Fatalf("OpenPage catRoot: %v", err)
	}
	if err := tablet.ValidateGlobalTabletCatalogNodeLoaded(hdr, payload, catRootRef, bounds); err != nil {
		t.Fatalf("ValidateGlobalTabletCatalogNodeLoaded: %v", err)
	}
	if _, ok := tablet.AdmittedCachedGlobalTabletCatalogNode(hdr, payload, bounds); !ok {
		t.Fatal("AdmittedCachedGlobalTabletCatalogNode failed")
	}
	cr := catRoot.Route([]byte("k0155"))
	if cr.Ref != catLeafRef {
		t.Fatalf("root route mismatch: %+v want %+v", cr.Ref, catLeafRef)
	}

	// Tablet root & anchor routing + zero-alloc check.
	trPage := g.pages[bt.rootRef]
	tr, err := tablet.OpenGlobalTabletCatalogTabletRoot(trPage, bt.rootRef, bounds)
	if err != nil {
		t.Fatalf("OpenGlobalTabletCatalogTabletRoot: %v", err)
	}
	trHdr, trPayload, err := tablet.OpenPage(trPage)
	if err != nil {
		t.Fatalf("OpenPage tabletRoot: %v", err)
	}
	if err := tablet.ValidateGlobalTabletCatalogTabletRootLoaded(trHdr, trPayload, bt.rootRef, bounds); err != nil {
		t.Fatalf("ValidateGlobalTabletCatalogTabletRootLoaded: %v", err)
	}
	ar, ok := tr.RouteAnchor([]byte("k0155"))
	if !ok || ar.PageID != 0 {
		t.Fatalf("RouteAnchor: %+v ok=%v", ar, ok)
	}
	anchorPage := g.pages[ar.Ref]
	if err := tablet.ValidateGlobalTabletCatalogAnchor(anchorPage, ar.Ref, bounds); err != nil {
		t.Fatalf("ValidateGlobalTabletCatalogAnchor: %v", err)
	}
	anchor, err := tablet.OpenGlobalTabletCatalogAnchor(anchorPage, &tr, ar.PageID)
	if err != nil {
		t.Fatalf("OpenGlobalTabletCatalogAnchor: %v", err)
	}
	locPage := g.pages[bt.locatorRef]
	loc, err := tablet.OpenGlobalTabletCatalogLocator(locPage, bt.locatorRef, bounds)
	if err != nil {
		t.Fatalf("OpenGlobalTabletCatalogLocator: %v", err)
	}
	key := []byte("k0155")
	hash := tablet.KeyHashBytes(storeID, key)
	route, ok := anchor.RouteHashed(hash, key)
	if !ok || route.Bucket != 15 {
		t.Fatalf("anchor.RouteHashed: %+v ok=%v", route, ok)
	}
	if resolvedRef, _, ok := anchor.ResolveBucket(&loc, route.Bucket); !ok || resolvedRef != route.Ref {
		t.Fatalf("ResolveBucket mismatch: %+v ok=%v", resolvedRef, ok)
	}
	if allocs := testing.AllocsPerRun(500, func() { _, _ = anchor.RouteHashed(hash, key) }); allocs != 0 {
		t.Fatalf("anchor.RouteHashed allocs=%v want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(500, func() { _, _, _ = anchor.ResolveBucket(&loc, route.Bucket) }); allocs != 0 {
		t.Fatalf("anchor.ResolveBucket allocs=%v want 0", allocs)
	}

	// Tablet root InsertSplitLeaf, PlanLeafPartition, RemoveLeaf, RewriteAnchorHandles, RewriteAnchorRefs.
	gen2 := uint64(2)
	leftRef := makeLeafRef(0, 15, gen2, g.alloc(4096), 4096)
	rightRef := makeLeafRef(0, 30, gen2, g.alloc(4096), 4096)
	newAnchorRef := makeAnchorRef(0, 0, gen2, g.alloc(tablet.SegmentedTabletRouterAnchorPageBytes))
	splitRes, err := tr.InsertSplitLeaf(
		make([]byte, tablet.SegmentedTabletRouterRootBytes),
		make([]byte, tablet.GlobalTabletCatalogLocatorBytes),
		make([]byte, tablet.SegmentedTabletRouterAnchorPageBytes),
		make([]byte, tablet.SegmentedTabletRouterAnchorPageBytes),
		gen2, route, leftRef, 30, []byte("k0155"), rightRef, newAnchorRef, tablet.PageRef{}, &loc, &anchor,
	)
	if err != nil {
		t.Fatalf("InsertSplitLeaf: %v", err)
	}
	if splitRes.PageCount != 1 {
		t.Fatalf("unexpected split pageCount: %d", splitRes.PageCount)
	}
	g.put(newAnchorRef, splitRes.LeftPage)
	newLocLogical, _ := tablet.GlobalTabletCatalogLocatorLogicalID(0)
	newLocRef := tablet.PageRef{Offset: g.alloc(tablet.GlobalTabletCatalogLocatorBytes), LogicalID: newLocLogical, Generation: gen2, Length: tablet.GlobalTabletCatalogLocatorBytes, Kind: tablet.PagePrimaryLocator}
	g.put(newLocRef, splitRes.Locator)
	bounds2 := g.bounds(gen2)
	newTRImg, err := tablet.EncodeGlobalTabletCatalogTabletRoot(
		make([]byte, tablet.GlobalTabletCatalogTabletBytes),
		tablet.PageHeader{StoreID: storeID, Generation: gen2, LogicalID: bt.rootRef.LogicalID, PageSize: tablet.GlobalTabletCatalogTabletBytes, PayloadLength: tablet.GlobalTabletCatalogRootHeader + tablet.SegmentedTabletRouterRootBytes, Kind: tablet.PageTabletRoute},
		bounds2, newLocRef, splitRes.Root,
	)
	if err != nil {
		t.Fatalf("EncodeGlobalTabletCatalogTabletRoot gen2: %v", err)
	}
	newTRRef := tablet.PageRef{Offset: g.alloc(tablet.GlobalTabletCatalogTabletBytes), LogicalID: bt.rootRef.LogicalID, Generation: gen2, Length: tablet.GlobalTabletCatalogTabletBytes, Kind: tablet.PageTabletRoute}
	g.put(newTRRef, newTRImg)

	// RewriteHandle on catalog leaf.
	catLeaf, err := tablet.OpenGlobalTabletCatalogNode(g.pages[catLeafRef], catLeafRef, bounds)
	if err != nil {
		t.Fatalf("OpenGlobalTabletCatalogNode leaf: %v", err)
	}
	nextLeafImg, err := catLeaf.RewriteHandle(make([]byte, tablet.GlobalTabletCatalogNodeBytes), gen2, bounds2, 0, newTRRef)
	if err != nil {
		t.Fatalf("RewriteHandle: %v", err)
	}
	nextLeafRef := tablet.PageRef{Offset: g.alloc(tablet.GlobalTabletCatalogNodeBytes), LogicalID: catLeafRef.LogicalID, Generation: gen2, Length: tablet.GlobalTabletCatalogNodeBytes, Kind: tablet.PagePrimaryCatalog}
	g.put(nextLeafRef, nextLeafImg)
	// InsertChild on catalog leaf.
	bt2 := g.buildTablet(1, gen2, []tablet.SegmentedTabletRouterLeaf{{LocalID: 0}})
	bounds2 = g.bounds(gen2)
	nextLeaf2, err := tablet.OpenGlobalTabletCatalogNode(nextLeafImg, nextLeafRef, bounds2)
	if err != nil {
		t.Fatalf("OpenGlobalTabletCatalogNode nextLeaf: %v", err)
	}
	gen3 := uint64(3)
	bounds3 := g.bounds(gen3)
	bt2NewRef := tablet.PageRef{Offset: g.alloc(tablet.GlobalTabletCatalogTabletBytes), LogicalID: bt2.rootRef.LogicalID, Generation: gen3, Length: tablet.GlobalTabletCatalogTabletBytes, Kind: tablet.PageTabletRoute}
	_ = bt2NewRef
	insertedLeaf, err := nextLeaf2.InsertChild(make([]byte, tablet.GlobalTabletCatalogNodeBytes), gen3, bounds3, []byte("m0000"), 1, bt2.rootRef)
	if err != nil {
		t.Fatalf("InsertChild: %v", err)
	}
	insertedLeafRef := tablet.PageRef{Offset: g.alloc(tablet.GlobalTabletCatalogNodeBytes), LogicalID: catLeafRef.LogicalID, Generation: gen3, Length: tablet.GlobalTabletCatalogNodeBytes, Kind: tablet.PagePrimaryCatalog}
	g.put(insertedLeafRef, insertedLeaf)
	insertedView, err := tablet.OpenGlobalTabletCatalogNode(insertedLeaf, insertedLeafRef, bounds3)
	if err != nil || insertedView.Count() != 2 {
		t.Fatalf("insertedView count=%d err=%v", insertedView.Count(), err)
	}
	// PromoteRootInsertChildReplacing on a root->leaf view.
	// Build a fresh root with 2 leaves directly so PromoteRootInsertChildReplacing works.
	leaf0ID, _ := tablet.GlobalTabletCatalogCatalogLeafLogicalID(0)
	leaf1ID, _ := tablet.GlobalTabletCatalogCatalogLeafLogicalID(1)
	leaf2ID, _ := tablet.GlobalTabletCatalogCatalogLeafLogicalID(2)
	l0Ref := tablet.PageRef{Offset: g.alloc(tablet.GlobalTabletCatalogNodeBytes), LogicalID: leaf0ID, Generation: 1, Length: tablet.GlobalTabletCatalogNodeBytes, Kind: tablet.PagePrimaryCatalog}
	l1Ref := tablet.PageRef{Offset: g.alloc(tablet.GlobalTabletCatalogNodeBytes), LogicalID: leaf1ID, Generation: 1, Length: tablet.GlobalTabletCatalogNodeBytes, Kind: tablet.PagePrimaryCatalog}
	l2Ref := tablet.PageRef{Offset: g.alloc(tablet.GlobalTabletCatalogNodeBytes), LogicalID: leaf2ID, Generation: gen2, Length: tablet.GlobalTabletCatalogNodeBytes, Kind: tablet.PagePrimaryCatalog}
	b0ID, _ := tablet.GlobalTabletCatalogCatalogBranchLogicalID(0)
	b1ID, _ := tablet.GlobalTabletCatalogCatalogBranchLogicalID(1)
	b0Ref := tablet.PageRef{Offset: g.alloc(tablet.GlobalTabletCatalogNodeBytes), LogicalID: b0ID, Generation: gen2, Length: tablet.GlobalTabletCatalogNodeBytes, Kind: tablet.PagePrimaryCatalog}
	b1Ref := tablet.PageRef{Offset: g.alloc(tablet.GlobalTabletCatalogNodeBytes), LogicalID: b1ID, Generation: gen2, Length: tablet.GlobalTabletCatalogNodeBytes, Kind: tablet.PagePrimaryCatalog}
	bPromo := g.bounds(gen2)
	promoRootImg, err := tablet.EncodeGlobalTabletCatalogNode(
		make([]byte, tablet.GlobalTabletCatalogRootBytes),
		tablet.GlobalTabletCatalogNodeHeader{
			StoreID: storeID, Generation: 1, LogicalID: tablet.GlobalTabletCatalogRootLogicalID, PageID: 0,
			Level: tablet.GlobalTabletCatalogRoot, RootChildLevel: tablet.GlobalTabletCatalogLeaf,
			Bounds: bPromo, Kind: tablet.PagePrimaryCatalog, ChildKind: tablet.PagePrimaryCatalog, ChildLength: tablet.GlobalTabletCatalogNodeBytes,
		},
		[]tablet.GlobalTabletCatalogNodeEntry{
			{ID: 0, Ref: l0Ref},
			{Floor: []byte("m"), ID: 1, Ref: l1Ref},
		},
	)
	if err != nil {
		t.Fatalf("Encode promoRoot: %v", err)
	}
	promoRootRef := tablet.PageRef{Offset: g.alloc(tablet.GlobalTabletCatalogRootBytes), LogicalID: tablet.GlobalTabletCatalogRootLogicalID, Generation: 1, Length: tablet.GlobalTabletCatalogRootBytes, Kind: tablet.PagePrimaryCatalog}
	promoRootView, err := tablet.OpenGlobalTabletCatalogNode(promoRootImg, promoRootRef, bPromo)
	if err != nil {
		t.Fatalf("Open promoRoot: %v", err)
	}
	promo, err := promoRootView.PromoteRootInsertChildReplacing(
		make([]byte, tablet.GlobalTabletCatalogRootBytes),
		make([]byte, tablet.GlobalTabletCatalogNodeBytes),
		make([]byte, tablet.GlobalTabletCatalogNodeBytes),
		gen2, g.bounds(gen2), []byte("t"), 2, l2Ref, nil, 0, b0Ref, 1, b1Ref,
	)
	if err != nil {
		t.Fatalf("PromoteRootInsertChildReplacing: %v", err)
	}
	pView, err := tablet.OpenGlobalTabletCatalogNode(promo.Root, tablet.PageRef{Offset: promoRootRef.Offset, LogicalID: promoRootRef.LogicalID, Generation: gen2, Length: promoRootRef.Length, Kind: tablet.PagePrimaryCatalog}, g.bounds(gen2))
	if err != nil || pView.ChildLevel() != tablet.GlobalTabletCatalogBranch || pView.Count() != 2 {
		t.Fatalf("promoted root unexpected: level=%v count=%d err=%v", pView.ChildLevel(), pView.Count(), err)
	}
}

func TestResidentPrimaryRouterFullLifecycleAndConcurrency(t *testing.T) {
	storeID := testStoreID()
	g := newMemGraph(storeID)

	// Build 200 leaves with ASCII-decimal keys to exercise multi-block B-tree + vli1!
	const leafCount = 200
	leaves := make([]tablet.SegmentedTabletRouterLeaf, leafCount)
	for i := range leafCount {
		var fence []byte
		if i > 0 {
			fence = []byte(fmt.Sprintf("user-%06d", i))
		}
		leaves[i] = tablet.SegmentedTabletRouterLeaf{
			LocalID: uint16(i),
			Fence:   fence,
		}
	}
	bt := g.buildTablet(0, 1, leaves)
	catRoot, _ := g.buildCatalog2Level(1, []builtTablet{bt}, [][]byte{nil})
	router, err := tablet.BuildResidentPrimaryRouter(g.fetcher(), catRoot, g.bounds(1))
	if err != nil {
		t.Fatalf("BuildResidentPrimaryRouter: %v", err)
	}
	if router.Len() != leafCount {
		t.Fatalf("Len=%d want %d", router.Len(), leafCount)
	}
	nextTID, ok := router.NextTabletID()
	if !ok || nextTID != 1 {
		t.Fatalf("NextTabletID=%d ok=%v", nextTID, ok)
	}
	// Verify every key routes accurately.
	for i := range leafCount {
		var k []byte
		if i == 0 {
			k = []byte("user-000000")
		} else {
			k = []byte(fmt.Sprintf("user-%06d", i))
		}
		route, ok := router.Route(k)
		if !ok || route.Rank() != i || route.Bucket != tablet.BucketID(i) {
			t.Fatalf("Route(%q): rank=%d bucket=%d ok=%v", k, route.Rank(), route.Bucket, ok)
		}
	}
	// Zero-alloc routing + rank view.
	probe := []byte("user-000123")
	if allocs := testing.AllocsPerRun(500, func() { _, _ = router.Route(probe) }); allocs != 0 {
		t.Fatalf("Route allocs=%v want 0", allocs)
	}
	rv := router.BuildRankView()
	if rv.Len() != leafCount {
		t.Fatalf("RankView.Len=%d want %d", rv.Len(), leafCount)
	}
	if allocs := testing.AllocsPerRun(500, func() { _, _ = rv.RouteAtRank(123, 0) }); allocs != 0 {
		t.Fatalf("RankView.RouteAtRank allocs=%v want 0", allocs)
	}
	var locals [tablet.TabletLocalIdentityLocalCount / 64]uint64
	if !router.CopyTabletLocalIDs(0, &locals) || locals[0] != ^uint64(0) {
		t.Fatalf("CopyTabletLocalIDs unexpected: word0=%x", locals[0])
	}
	// Allocation upper bound sanity.
	if bound, ok := router.SplitLeafPartitionAllocationUpperBound(4, 64); !ok || bound == 0 {
		t.Fatalf("SplitLeafPartitionAllocationUpperBound: %d ok=%v", bound, ok)
	}

	// Concurrent seqlock UpdateLeaf + Route under -race.
	target, ok := router.RouteAtRank(50)
	if !ok {
		t.Fatal("RouteAtRank(50) failed")
	}
	updatedRef := makeLeafRef(0, 50, 2, g.alloc(4096), 4096)
	if !router.CanUpdateLeaf(target, updatedRef, 2) {
		t.Fatal("CanUpdateLeaf returned false")
	}
	var wg sync.WaitGroup
	var stop atomic.Bool
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				r, ok := router.Route([]byte("user-000050"))
				if !ok || r.Bucket != 50 {
					t.Errorf("concurrent Route failed: %+v ok=%v", r, ok)
					return
				}
			}
		}()
	}
	router.UpdateLeaf(target, updatedRef, 2)
	stop.Store(true)
	wg.Wait()
	if r, ok := router.RouteAtRank(50); !ok || r.Ref != updatedRef || router.Generation() != 2 {
		t.Fatalf("post-UpdateLeaf mismatch: %+v gen=%d", r, router.Generation())
	}

	// Structural COW: SplitLeaf, RemoveLeaf, ReplaceTablets.
	r50, _ := router.RouteAtRank(50)
	leftSplit := makeLeafRef(0, 50, 3, g.alloc(4096), 4096)
	rightSplit := makeLeafRef(0, 200, 3, g.alloc(4096), 4096)
	rAfterSplit, err := router.SplitLeaf(r50, leftSplit, 200, []byte("user-000050a"), rightSplit, 3)
	if err != nil || rAfterSplit.Len() != leafCount+1 {
		t.Fatalf("SplitLeaf: len=%d err=%v", rAfterSplit.Len(), err)
	}
	if route, ok := rAfterSplit.Route([]byte("user-000050b")); !ok || route.Bucket != 200 {
		t.Fatalf("split key routed to %+v ok=%v", route, ok)
	}
	rToRemove, _ := rAfterSplit.RouteAtRank(51)
	rAfterRemove, err := rAfterSplit.RemoveLeaf(rToRemove, 4)
	if err != nil || rAfterRemove.Len() != leafCount {
		t.Fatalf("RemoveLeaf: len=%d err=%v", rAfterRemove.Len(), err)
	}
	// ReplaceTablets: replace tablet 0 with 2 tablets (0 and 1).
	rReplaced, err := rAfterRemove.ReplaceTablets(0, []tablet.ResidentPrimaryTabletReplacement{
		{
			TabletID: 0,
			Leaves: []tablet.SegmentedTabletRouterLeaf{
				{LocalID: 0, Ref: makeLeafRef(0, 0, 5, g.alloc(4096), 4096)},
			},
		},
		{
			TabletID: 1,
			Floor:    []byte("m"),
			Leaves: []tablet.SegmentedTabletRouterLeaf{
				{LocalID: 0, Ref: makeLeafRef(1, 0, 5, g.alloc(4096), 4096)},
			},
		},
	}, 5)
	if err != nil || rReplaced.Len() != 2 {
		t.Fatalf("ReplaceTablets: len=%d err=%v", rReplaced.Len(), err)
	}
	if rt, ok := rReplaced.Route([]byte("z")); !ok || rt.Bucket != tablet.BucketID(tablet.TabletLocalIdentityLocalCount) {
		t.Fatalf("replaced tablet route: %+v ok=%v", rt, ok)
	}
}
