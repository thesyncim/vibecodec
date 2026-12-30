package primaryleaf

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync"
	"testing"
	"unsafe"

	"github.com/thesyncim/vibecodec/storeframe"
	"github.com/thesyncim/vibejson"
	"github.com/thesyncim/vibekit/keyhash"
)

func testBounds() CommonPrimaryLeafBounds {
	return CommonPrimaryLeafBounds{
		FileEnd:           1 << 20,
		NextLogicalID:     PrimaryFirstDynamicLogicalID + 1000,
		AllocationQuantum: 4096,
	}
}

func testStoreID() [16]byte {
	var id [16]byte
	for i := range id {
		id[i] = byte(i + 1)
	}
	return id
}

func TestPrimaryLogicalIDNamespaceIsContiguousAndCollisionFree(t *testing.T) {
	ranges := [...]struct {
		name       string
		first, end uint64
	}{
		{"primary leaves", PrimaryLeafLogicalIDBase, PrimaryLeafLogicalIDLimit},
		{"primary anchors", PrimaryAnchorLogicalIDBase, PrimaryAnchorLogicalIDLimit},
		{"tablet roots", PrimaryTabletRootLogicalIDBase, PrimaryTabletRootLogicalIDLimit},
		{"primary locators", PrimaryLocatorLogicalIDBase, PrimaryLocatorLogicalIDLimit},
		{"catalog leaves", PrimaryCatalogLeafLogicalIDBase, PrimaryCatalogLeafLogicalIDLimit},
		{"catalog branches", PrimaryCatalogBranchLogicalIDBase, PrimaryCatalogBranchLogicalIDLimit},
		{"catalog root", PrimaryCatalogRootLogicalID, PrimaryCatalogRootLogicalID + 1},
		{"tablet routes", PrimaryTabletRouteLogicalIDBase, PrimaryTabletRouteLogicalIDLimit},
	}
	for rank, current := range ranges {
		if current.first >= current.end {
			t.Fatalf("%s range is empty: [%d,%d)", current.name, current.first, current.end)
		}
		if rank != 0 && ranges[rank-1].end != current.first {
			t.Fatalf(
				"namespace gap or collision: %s ends at %d, %s starts at %d",
				ranges[rank-1].name, ranges[rank-1].end,
				current.name, current.first,
			)
		}
	}
	if PrimaryFirstDynamicLogicalID != ranges[len(ranges)-1].end {
		t.Fatalf(
			"first dynamic logical ID = %d, want %d",
			PrimaryFirstDynamicLogicalID, ranges[len(ranges)-1].end,
		)
	}
	if PrimaryLeafLogicalIDLimit-PrimaryLeafLogicalIDBase != uint64(PrimaryBucketIDLimit) {
		t.Fatal("primary leaf band does not cover every BucketID exactly once")
	}
}

func TestTabletLocalIdentityBucketRoundTrip(t *testing.T) {
	cases := [][2]uint32{
		{0, 0},
		{0, TabletLocalIdentityLocalCount - 1},
		{TabletLocalIdentityTabletCount - 1, 0},
		{TabletLocalIdentityTabletCount - 1, TabletLocalIdentityLocalCount - 1},
		{42, 1337},
	}
	for _, tc := range cases {
		bucket, ok := MakeTabletLocalIdentityBucket(tc[0], tc[1])
		if !ok {
			t.Fatalf("MakeTabletLocalIdentityBucket(%d, %d) failed", tc[0], tc[1])
		}
		gotTablet, gotLocal, ok := SplitTabletLocalIdentityBucket(bucket)
		if !ok || gotTablet != tc[0] || gotLocal != uint16(tc[1]) {
			t.Fatalf("Split(%d) = (%d, %d, %v), want (%d, %d, true)", bucket, gotTablet, gotLocal, ok, tc[0], tc[1])
		}
		logicalID, ok := CommonPrimaryLeafLogicalID(BucketID(bucket))
		if !ok || logicalID != PrimaryLeafLogicalIDBase+uint64(bucket) {
			t.Fatalf("CommonPrimaryLeafLogicalID(%d) = (%d, %v)", bucket, logicalID, ok)
		}
	}
	if _, ok := MakeTabletLocalIdentityBucket(TabletLocalIdentityTabletCount, 0); ok {
		t.Fatal("expected tablet overflow rejection")
	}
	if _, ok := MakeTabletLocalIdentityBucket(0, TabletLocalIdentityLocalCount); ok {
		t.Fatal("expected local overflow rejection")
	}
	if _, _, ok := SplitTabletLocalIdentityBucket(TabletLocalIdentityBucketCount); ok {
		t.Fatal("expected bucket overflow rejection")
	}
	if _, ok := CommonPrimaryLeafLogicalID(BucketID(PrimaryBucketIDLimit)); ok {
		t.Fatal("expected logical ID overflow rejection")
	}
}

func TestCanonicalFormAndIntHelpers(t *testing.T) {
	ws := NewCanonicalWorkspace(64, 4096)
	raw := []byte(`{ "b" : 2 , "a" : "\u0041" }`)
	entries := make([]vibejson.IndexEntry, 64)
	index, err := vibejson.BuildIndex(raw, entries)
	if err != nil {
		t.Fatalf("BuildIndex: %v", err)
	}
	if IndexIsCanonical(index, &ws) {
		t.Fatal("non-canonical input reported canonical")
	}
	if _, ok := CanonicalSpanIndexOf(index, &ws, nil); ok {
		t.Fatal("CanonicalSpanIndexOf accepted non-canonical input")
	}
	out, cert, err := AppendCanonicalIndexedSpans(nil, index, &ws, make([]UnifiedTokenSpan, 0, 16))
	if err != nil {
		t.Fatalf("AppendCanonicalIndexedSpans: %v", err)
	}
	want := []byte(`{"a":"A","b":2}`)
	if !bytes.Equal(out, want) || !cert.Valid() || !bytes.Equal(cert.Bytes(), want) || len(cert.Spans()) != 2 {
		t.Fatalf("got out=%q valid=%v spans=%v", out, cert.Valid(), cert.Spans())
	}
	out2, err := AppendCanonicalIndexed(nil, index, &ws)
	if err != nil || !bytes.Equal(out2, want) {
		t.Fatalf("AppendCanonicalIndexed = (%q, %v), want %q", out2, err, want)
	}

	canonIdx, err := vibejson.BuildIndex(want, entries)
	if err != nil {
		t.Fatalf("BuildIndex(want): %v", err)
	}
	if !IndexIsCanonical(canonIdx, &ws) || !IndexIsCanonicalValidatedTape(canonIdx, &ws) {
		t.Fatal("canonical input rejected")
	}
	if _, err := AppendCanonicalIndexed(nil, vibejson.Index{}, &ws); !errors.Is(err, ErrInvalidWrite) {
		t.Fatalf("empty tape err = %v, want ErrInvalidWrite", err)
	}
	if _, _, err := AppendCanonicalIndexedSpans(nil, vibejson.Index{}, &ws, nil); !errors.Is(err, ErrInvalidWrite) {
		t.Fatalf("empty tape spans err = %v, want ErrInvalidWrite", err)
	}

	for _, v := range []int64{0, 1, -1, 42, -42, 123456789, 999999999999999999, -999999999999999999, math.MinInt64, math.MaxInt64} {
		b := AppendCanonicalInt(nil, v)
		if got := CanonicalIntRenderedLen(v); got != len(b) {
			t.Fatalf("CanonicalIntRenderedLen(%d) = %d, want %d (%q)", v, got, len(b), b)
		}
		gotV, ok := CanonicalIntValue(b)
		wantOK := v >= -999999999999999999 && v <= 999999999999999999
		if ok != wantOK || (wantOK && gotV != v) {
			t.Fatalf("CanonicalIntValue(%q) = (%d, %v), want (%d, %v)", b, gotV, ok, v, wantOK)
		}
		zz := AppendZigzagVarint(nil, v)
		if got := ZigzagVarintLen(v); got != len(zz) {
			t.Fatalf("ZigzagVarintLen(%d) = %d, want %d", v, got, len(zz))
		}
		dec, n := DecodeZigzagVarint(zz)
		if n != len(zz) || dec != v {
			t.Fatalf("DecodeZigzagVarint(%d) = (%d, %d), want (%d, %d)", v, dec, n, v, len(zz))
		}
	}
	if v, ok := ExactDecimalInt64Value([]byte("12.00")); !ok || v != 12 {
		t.Fatalf("ExactDecimalInt64Value(12.00) = (%d, %v)", v, ok)
	}
	if got := AppendCanonicalUint6(nil, 42); !bytes.Equal(got, []byte("42")) {
		t.Fatalf("AppendCanonicalUint6(42) = %q", got)
	}
	if got := AppendFixedUint8(nil, 7); !bytes.Equal(got, []byte("00000007")) {
		t.Fatalf("AppendFixedUint8(7) = %q", got)
	}
	if CanonicalIntMaxDigits != 18 {
		t.Fatalf("CanonicalIntMaxDigits = %d, want 18", CanonicalIntMaxDigits)
	}

	// ScalarPatchValueClass + TokenUvarintLen.
	if cost, scalar := ScalarPatchValueClass([]byte("true")); cost != 1 || !scalar {
		t.Fatalf("true: (%d, %v)", cost, scalar)
	}
	if cost, scalar := ScalarPatchValueClass([]byte("false")); cost != 1 || !scalar {
		t.Fatalf("false: (%d, %v)", cost, scalar)
	}
	if cost, scalar := ScalarPatchValueClass([]byte("null")); cost != 1 || !scalar {
		t.Fatalf("null: (%d, %v)", cost, scalar)
	}
	if cost, scalar := ScalarPatchValueClass([]byte("10")); cost != 1+ZigzagVarintLen(10) || !scalar {
		t.Fatalf("10: (%d, %v)", cost, scalar)
	}
	shortStr := []byte(`"` + string(bytes.Repeat([]byte("a"), 10)) + `"`)
	if cost, scalar := ScalarPatchValueClass(shortStr); cost != 1+len(shortStr) || scalar {
		t.Fatalf("short string: (%d, %v)", cost, scalar)
	}
	longStr := []byte(`"` + string(bytes.Repeat([]byte("a"), 140)) + `"`)
	if cost, scalar := ScalarPatchValueClass(longStr); cost != 1+TokenUvarintLen(uint32(len(longStr)))+len(longStr) || scalar {
		t.Fatalf("long string: (%d, %v)", cost, scalar)
	}
	for _, tc := range []struct {
		v    uint32
		want int
	}{
		{0, 1}, {127, 1}, {128, 2}, {1<<14 - 1, 2}, {1 << 14, 3}, {1<<21 - 1, 3}, {1 << 21, 4}, {1 << 28, 5},
	} {
		if got := TokenUvarintLen(tc.v); got != tc.want {
			t.Fatalf("TokenUvarintLen(%d) = %d, want %d", tc.v, got, tc.want)
		}
	}
}

func makeTemplate(t *testing.T, staticParts ...string) (holes int, ends, static []byte) {
	t.Helper()
	holes = len(staticParts) - 1
	ends = make([]byte, len(staticParts)*4)
	for i, part := range staticParts {
		static = append(static, part...)
		binary.LittleEndian.PutUint32(ends[i*4:], uint32(len(static)))
	}
	return holes, ends, static
}

func TestHoleResolverAndZeroAlloc(t *testing.T) {
	var r UnifiedHoleResolver
	for _, bad := range []string{"", "/", "a", "/~", "/~2"} {
		if err := r.SetPath([]byte(bad)); !errors.Is(err, ErrInvalidWrite) {
			t.Fatalf("SetPath(%q) err = %v, want ErrInvalidWrite", bad, err)
		}
	}
	if err := r.SetPath([]byte("/a~1b/c~0d/0")); err != nil {
		t.Fatalf("SetPath escaped: %v", err)
	}
	if r.SegmentCount() != 3 || !bytes.Equal(r.Segment(0), []byte("a/b")) || !bytes.Equal(r.Segment(1), []byte("c~d")) || r.SegmentIndex(2) != 0 {
		t.Fatalf("unexpected segments: %d %q %q %d", r.SegmentCount(), r.Segment(0), r.Segment(1), r.SegmentIndex(2))
	}
	if _, ok := r.TopLevelSegment(); ok {
		t.Fatal("nested path reported top-level")
	}
	if err := r.SetPath([]byte("/01")); err != nil {
		t.Fatal(err)
	}
	if r.SegmentIndex(0) != -1 {
		t.Fatal("leading zero accepted as array index")
	}
	if err := r.SetPath([]byte("/99999999")); err != nil {
		t.Fatal(err)
	}
	if r.SegmentIndex(0) != -1 {
		t.Fatal("oversized index accepted")
	}

	// Template resolution: {"a":<0>,"b":{"c":<1>,"d":[<2>,<3>]}}
	holes, ends, static := makeTemplate(t, `{"a":`, `,"b":{"c":`, `,"d":[`, `,`, `]}}`)
	if err := r.SetPath([]byte("/b/d/1")); err != nil {
		t.Fatal(err)
	}
	if got := r.ResolveTemplate(holes, ends, static); got != 3 {
		t.Fatalf("ResolveTemplate(/b/d/1) = %d, want 3", got)
	}
	if err := r.SetPath([]byte("/b")); err != nil {
		t.Fatal(err)
	}
	if got := r.ResolveTemplate(holes, ends, static); got != UnifiedHoleContainer {
		t.Fatalf("ResolveTemplate(/b) = %d, want UnifiedHoleContainer", got)
	}
	if err := r.SetPath([]byte("/missing")); err != nil {
		t.Fatal(err)
	}
	if got := r.ResolveTemplate(holes, ends, static); got != UnifiedHoleAbsent {
		t.Fatalf("ResolveTemplate(/missing) = %d, want UnifiedHoleAbsent", got)
	}
	if got := r.ResolveTemplate(holes, ends[:2], static); got != UnifiedHoleContainer {
		t.Fatalf("truncated ends = %d, want UnifiedHoleContainer", got)
	}

	// Duplicate keys: ResolveWalk returns first, ResolveWalkLast returns last.
	dupDoc := []byte(`{"x":{"y":null},"x":null,"z":null}`)
	if err := r.SetPath([]byte("/x")); err != nil {
		t.Fatal(err)
	}
	if _, idx, ok := r.FillTemplate(3, func() []byte {
		_, e, _ := makeTemplate(t, `{"x":{"y":`, `},"x":`, `,"z":`, `}`)
		return e
	}(), []byte(`{"x":{"y":},"x":,"z":}`)); !ok {
		t.Fatal("FillTemplate failed")
	} else {
		_, firstRes, done := r.ResolveWalk(r.filled, idx.Entries, 0, 0, true, 0)
		if !done || firstRes != UnifiedHoleContainer {
			t.Fatalf("ResolveWalk dup = (%d, %v), want Container", firstRes, done)
		}
		_, lastRes, matched, walkOK := r.ResolveWalkLast(r.filled, idx.Entries, 0, 0, 0)
		if !walkOK || !matched || lastRes != 1 {
			t.Fatalf("ResolveWalkLast dup = (%d, %v, %v), want (1, true, true)", lastRes, matched, walkOK)
		}
	}

	// PathSpanOf with escaped key and array traversal.
	doc := []byte(`{"a\/b":[10,{"k":42}]}`)
	if err := r.SetPath([]byte("/a~1b/1/k")); err != nil {
		t.Fatal(err)
	}
	start, end, found, err := r.PathSpanOf(doc)
	if err != nil || !found || string(doc[start:end]) != "42" {
		t.Fatalf("PathSpanOf = (%d, %d, %v, %v), want 42", start, end, found, err)
	}
	if _, _, found, err := r.PathSpanOf(dupDoc); err != nil || found {
		t.Fatalf("PathSpanOf missing = (%v, %v)", found, err)
	}
	if _, _, _, err := r.PathSpanOf([]byte("{broken")); err == nil {
		t.Fatal("expected error for corrupt JSON")
	}

	// Zero-alloc warmed ResolveTemplate & PathSpanOf.
	if err := r.SetPath([]byte("/b/d/1")); err != nil {
		t.Fatal(err)
	}
	_ = r.ResolveTemplate(holes, ends, static)
	allocs := testing.AllocsPerRun(100, func() {
		if got := r.ResolveTemplate(holes, ends, static); got != 3 {
			t.Fatalf("got %d", got)
		}
	})
	if allocs != 0 {
		t.Fatalf("ResolveTemplate allocs = %v, want 0", allocs)
	}
	if err := r.SetPath([]byte("/a~1b/1/k")); err != nil {
		t.Fatal(err)
	}
	_, _, _, _ = r.PathSpanOf(doc)
	allocs = testing.AllocsPerRun(100, func() {
		s, e, ok, err := r.PathSpanOf(doc)
		if err != nil || !ok || e-s != 2 {
			t.Fatalf("unexpected %d %d %v %v", s, e, ok, err)
		}
	})
	if allocs != 0 {
		t.Fatalf("PathSpanOf allocs = %v, want 0", allocs)
	}
}

func TestCommonLeafGeometryPlacementAndValidation(t *testing.T) {
	if unsafe.Sizeof(CommonPrimaryUnifiedScalarPatch{}) != 6 {
		t.Fatalf("CommonPrimaryUnifiedScalarPatch size = %d, want 6", unsafe.Sizeof(CommonPrimaryUnifiedScalarPatch{}))
	}
	if unsafe.Sizeof(CommonPrimaryLeafRecord{}) != 96 && unsafe.Sizeof(uintptr(0)) == 8 {
		t.Fatalf("CommonPrimaryLeafRecord size = %d, want 96 on 64-bit", unsafe.Sizeof(CommonPrimaryLeafRecord{}))
	}

	// Scalar patch certificate.
	exact := NewCommonPrimaryUnifiedScalarPatch(0, 0, 0, 0)
	if !exact.Valid() || !exact.Exact() || exact.OldBodyLength() != 0 {
		t.Fatalf("exact patch unexpected: valid=%v exact=%v old=%d", exact.Valid(), exact.Exact(), exact.OldBodyLength())
	}
	cert := NewCommonPrimaryUnifiedScalarPatch(3, 19, 5, 7)
	if !cert.Valid() || cert.Exact() || cert.BodyOffset() != 3 || cert.CanonicalOffset() != 19 || cert.OldBodyLength() != 5 || cert.CanonicalLength() != 7 {
		t.Fatalf("cert mismatch: %+v", cert)
	}
	if (CommonPrimaryUnifiedScalarPatch{}).Valid() {
		t.Fatal("zero patch reported valid")
	}

	// RowStamp & Record helpers.
	var rec CommonPrimaryLeafRecord
	if !rec.Stamp().IsZero() || !rec.Stamp().Valid() {
		t.Fatal("zero stamp invalid")
	}
	rec.SetStamp(RowStamp{Wall: 12345, Logical: 7})
	if rec.Stamp() != (RowStamp{Wall: 12345, Logical: 7}) || !StampedPrimaryRecords([]CommonPrimaryLeafRecord{rec}) {
		t.Fatal("stamp round-trip failed")
	}
	if (RowStamp{Wall: -1}).Valid() {
		t.Fatal("negative stamp accepted")
	}

	// Overflow value helpers.
	var rawRef [storeframe.PageRefSize]byte
	wantRef := storeframe.PageRef{
		Offset:     1 << 20,
		LogicalID:  PrimaryFirstDynamicLogicalID + 5,
		Generation: 3,
		Length:     4096,
		Kind:       storeframe.PageOverflow,
	}
	storeframe.EncodePageRef(rawRef[:], wantRef)
	if got := DecodePrimaryOverflowRef(rawRef[:]); got != wantRef {
		t.Fatalf("DecodePrimaryOverflowRef = %+v, want %+v", got, wantRef)
	}
	if got := DecodePrimaryOverflowRef(rawRef[:4]); got != (storeframe.PageRef{}) {
		t.Fatalf("short overflow ref decoded: %+v", got)
	}
	if !(CommonPrimaryLeafValue{Overflow: wantRef}).IsOverflow() {
		t.Fatal("overflow value not flagged")
	}
	if (CommonPrimaryLeafValue{Inline: []byte("x"), Overflow: wantRef}).IsOverflow() {
		t.Fatal("inline value with overflow field flagged")
	}

	// LayoutFor & StructuralBytes.
	narrow := LayoutFor(CommonPrimaryLeafWide, 100, CommonPrimaryLeafNarrowBytes)
	wide := LayoutFor(CommonPrimaryLeafWide, 100, CommonPrimaryLeafWideBytes)
	if narrow.CheckpointWidth != 1 || wide.CheckpointWidth != 2 || narrow.HeapStart == 0 || wide.HeapStart == 0 {
		t.Fatalf("unexpected layouts: narrow=%+v wide=%+v", narrow, wide)
	}
	if CommonPrimaryLeafStructuralBytes(CommonPrimaryLeafCompact, 0, 4096) != storeframe.PageHeaderSize+40+storeframe.PageTrailerSize {
		t.Fatal("compact structural bytes mismatch")
	}
	if LayoutFor(CommonPrimaryLeafCompact, 1, 4096).HeapStart != 0 {
		t.Fatal("compact class returned slotted layout")
	}

	// LeafHash 8-byte fast path parity with keyhash.KeyHashBytes.
	seed := testStoreID()
	for n := 0; n <= 32; n++ {
		key := make([]byte, n)
		for i := range key {
			key[i] = byte(i*17 + 3)
		}
		h := LeafHash(seed, key)
		if want := keyhash.KeyHashBytes(seed, key); h != want {
			t.Fatalf("LeafHash(len=%d) = %x, want %x", n, h, want)
		}
		g1, g2 := LeafGroups(h)
		if g1 == g2 {
			t.Fatalf("LeafGroups returned duplicate group %d", g1)
		}
		slot := LeafCandidate(h, 0)
		if !LeafNormalCandidate(h, slot) {
			t.Fatalf("LeafCandidate not normal: slot=%d", slot)
		}
	}

	// Placement of 256 keys.
	records := make([]CommonPrimaryLeafRecord, CommonPrimaryLeafWideSlots)
	for i := range records {
		records[i] = CommonPrimaryLeafRecord{Key: fmt.Appendf(nil, "key:%05d", i)}
	}
	if err := PlaceCommonPrimaryLeafRecords(CommonPrimaryLeafWide, seed, records); err != nil {
		t.Fatalf("PlaceCommonPrimaryLeafRecords: %v", err)
	}
	var seen [CommonPrimaryLeafWideSlots]bool
	for _, r := range records {
		if seen[r.Slot] {
			t.Fatalf("duplicate slot %d", r.Slot)
		}
		seen[r.Slot] = true
	}
	if err := PlaceCommonPrimaryLeafRecords(CommonPrimaryLeafWide, [16]byte{}, records); !errors.Is(err, ErrInvalidWrite) {
		t.Fatalf("zero seed err = %v", err)
	}

	// Bounds & reference validation.
	bounds := testBounds()
	if !ValidateBounds(bounds) {
		t.Fatal("valid bounds rejected")
	}
	layout, err := storeframe.MutableStoreLayout(bounds.AllocationQuantum)
	if err != nil {
		t.Fatal(err)
	}
	leafID, _ := CommonPrimaryLeafLogicalID(0)
	goodLeaf := storeframe.PageRef{
		Offset:     layout.DataStart,
		LogicalID:  leafID,
		Generation: 2,
		Length:     4096,
		Kind:       storeframe.PagePrimaryLeaf,
	}
	if !ValidateExpectedRef(goodLeaf, 0, 2, bounds) {
		t.Fatal("valid leaf ref rejected")
	}
	if ValidateExpectedRef(goodLeaf, 0, 1, bounds) {
		t.Fatal("future generation leaf ref accepted")
	}
	goodOverflow := storeframe.PageRef{
		Offset:     layout.DataStart + 4096,
		LogicalID:  PrimaryFirstDynamicLogicalID + 1,
		Generation: 2,
		Length:     4096,
		Kind:       storeframe.PageOverflow,
	}
	if !ValidateOverflow(goodOverflow, leafID, 2, bounds) {
		t.Fatal("valid overflow ref rejected")
	}
	if ValidateOverflow(goodOverflow, goodOverflow.LogicalID, 2, bounds) {
		t.Fatal("self-referencing overflow accepted")
	}
	buf := make([]byte, 16)
	if !BytesOverlap(buf[:8], buf[4:12]) || BytesOverlap(buf[:4], buf[4:8]) {
		t.Fatal("BytesOverlap mismatch")
	}
}

func unifiedTestCorpus(n int) []CommonPrimaryLeafRecord {
	records := make([]CommonPrimaryLeafRecord, n)
	longNote := bytes.Repeat([]byte("steady state with a very long note "), 4)
	for i := range n {
		key := fmt.Appendf(nil, "doc:%08d", i)
		var doc []byte
		switch {
		case i%17 == 0:
			doc = fmt.Appendf(nil,
				`{"unique-%d":{"deep":[%d,{"x-%d":null}]},"f":%d.5,"e":1e%d}`,
				i, i, i, i, 1+i%7)
		case i%11 == 0:
			doc = fmt.Appendf(nil,
				"{ \"zz\" : \"\\u0041-%d\" ,\n \"aa\" : [ true , false , null ] , \"mm\" : -%d }",
				i, i%100000)
		default:
			nTags := 2 + i%3
			var b bytes.Buffer
			fmt.Fprintf(&b,
				`{"active":%t,"country":"%s","id":%d,"name":"user-%d","note":"%s","profile":{"joined":"20%02d-01-02","region":"eu-west-1","tier":"%s"},"score":%d,"tags":[`,
				i%3 == 0, []string{"PT", "US", "DE", "FR"}[i%4], i, i,
				longNote, i%25, []string{"free", "pro", "team"}[i%3], i%1000)
			for tIdx := range nTags {
				if tIdx > 0 {
					b.WriteByte(',')
				}
				fmt.Fprintf(&b, `"%s"`, []string{"alpha", "beta", "gamma", "delta"}[(i+tIdx)%4])
			}
			b.WriteString(`]}`)
			doc = append([]byte(nil), b.Bytes()...)
		}
		records[i] = CommonPrimaryLeafRecord{
			Key:   key,
			Value: CommonPrimaryLeafValue{Inline: doc},
		}
	}
	return records
}

func TestUnifiedLeafPlannerExtractPlanAndPool(t *testing.T) {
	corpus := unifiedTestCorpus(128)
	p := AcquireUnifiedLeafPlanner()
	defer ReleaseUnifiedLeafPlanner(p)

	summaryRows := 0
	summaryResets := 0
	p.OnSummaryReset = func() { summaryResets++ }
	p.OnSummaryRow = func(_ []byte) error { summaryRows++; return nil }

	count, extent, err := p.PlanLeaf(testStoreID(), corpus)
	if err != nil {
		t.Fatalf("PlanLeaf: %v", err)
	}
	if count <= 0 || count > len(corpus) || extent < CommonPrimaryLeafNarrowBytes || extent > CommonPrimaryLeafMaxExtentBytes {
		t.Fatalf("unexpected PlanLeaf result: count=%d extent=%d", count, extent)
	}
	if summaryResets != 1 || summaryRows != len(corpus) {
		t.Fatalf("summary hooks: resets=%d rows=%d, want 1/%d", summaryResets, summaryRows, len(corpus))
	}
	if p.CapacityBytes() == 0 {
		t.Fatal("CapacityBytes returned 0")
	}

	// Graph records produce identical row count and plan.
	graphRecs := make([]PrimaryGraphRecord, len(corpus))
	for i, r := range corpus {
		graphRecs[i] = BorrowPrimaryGraphRecord(r.Key, r.Value.Inline)
	}
	if err := p.ExtractPrimaryGraph(graphRecs, true); err != nil {
		t.Fatalf("ExtractPrimaryGraph: %v", err)
	}
	gPlan, err := p.PlanPrefix(min(count, len(graphRecs)))
	if err != nil || gPlan.LiveRows == 0 || gPlan.ContentBytes <= commonPrimaryUnifiedHeaderBytes {
		t.Fatalf("graph PlanPrefix failed: %+v err=%v", gPlan, err)
	}
	if p.SlotAt(5) != 5 {
		t.Fatalf("SlotAt(5) = %d, want 5", p.SlotAt(5))
	}

	// CanonicalSpanIndex certificate check.
	cert, ok, err := p.CanonicalSpanIndex([]byte(`{"a":1,"b":"x"}`))
	if err != nil || !ok || !cert.Valid() || len(cert.Spans()) != 2 {
		t.Fatalf("CanonicalSpanIndex = (%v, %v, %v)", cert.Valid(), ok, err)
	}
	if _, ok, err := p.CanonicalSpanIndex([]byte("VRT1\x01\x00\x00\x00")); err != nil || ok {
		t.Fatalf("expected VRT1 decline, got (%v, %v)", ok, err)
	}

	// Overflow invalidates summaries.
	invalidated := false
	p.OnSummaryInvalidate = func() { invalidated = true }
	ovRecs := []CommonPrimaryLeafRecord{
		{Key: []byte("a"), Value: CommonPrimaryLeafValue{Overflow: storeframe.PageRef{LogicalID: PrimaryFirstDynamicLogicalID + 1}}},
	}
	if err := p.Extract(ovRecs); err != nil || !invalidated || p.Rows[0].Shape != -1 {
		t.Fatalf("overflow extract mismatch: err=%v invalidated=%v", err, invalidated)
	}

	// Opaque mode skips JSON parsing.
	p.OnSummaryRow = nil
	p.SetOpaqueValues(true)
	if err := p.Extract([]CommonPrimaryLeafRecord{
		{Key: []byte("a"), Value: CommonPrimaryLeafValue{Inline: []byte{0xff, 0x00, 0xfe}}},
	}); err != nil {
		t.Fatalf("opaque extract: %v", err)
	}
	p.SetOpaqueValues(false)

	// Fixed-schema fast path and fallback.
	fixedDocs := []CommonPrimaryLeafRecord{
		{Key: []byte("k1"), Value: CommonPrimaryLeafValue{Inline: []byte(`{"id":1,"s":"aa"}`)}},
		{Key: []byte("k2"), Value: CommonPrimaryLeafValue{Inline: []byte(`{"id":22,"s":"bbb"}`)}},
	}
	p.SetBulkFixedSchema(2, len(`{"id":,"s":}`), []uint16{6, 5, 1}, []uint16{1, 4, 2, 5})
	if err := p.Extract(fixedDocs); err != nil || len(p.Shapes) != 1 || p.Shapes[0].Holes != 2 {
		t.Fatalf("fixed schema extract failed: err=%v shapes=%+v", err, p.Shapes)
	}
	p.SetBulkFixedSchema(0, 0, nil, nil)

	// Inserted trivial bytes helper.
	if got := CommonPrimaryUnifiedInsertedTrivialBytes([]byte("abc"), 10); got != 14 {
		t.Fatalf("InsertedTrivialBytes = %d, want 14", got)
	}
	if got := CommonPrimaryUnifiedInsertedTrivialBytes(bytes.Repeat([]byte("k"), 130), 10); got != 142 {
		t.Fatalf("InsertedTrivialBytes escaped = %d, want 142", got)
	}
	if got := CommonPrimaryUnifiedInsertedTrivialBytes(nil, 10); got != 0 {
		t.Fatalf("InsertedTrivialBytes empty key = %d, want 0", got)
	}
}

func TestUnifiedLeafPlannerConcurrentPoolRace(t *testing.T) {
	corpus := unifiedTestCorpus(64)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				p := AcquireUnifiedLeafPlanner()
				recs := make([]CommonPrimaryLeafRecord, len(corpus))
				copy(recs, corpus)
				if _, _, err := p.PlanLeaf(testStoreID(), recs); err != nil {
					t.Errorf("PlanLeaf: %v", err)
				}
				ReleaseUnifiedLeafPlanner(p)
			}
		}()
	}
	wg.Wait()
}
