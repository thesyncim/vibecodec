package primaryleaf

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/thesyncim/vibecodec/compactstream"
	"github.com/thesyncim/vibecodec/storeframe"
	"github.com/thesyncim/vibejson"
	"github.com/thesyncim/vibejson/x/canonical"
)

func TestW19B3CanonicalAliasAndExtractRow(t *testing.T) {
	// Compile-time assertion that CanonicalSpanIndex aliases canonical.SpanIndex.
	var c canonical.SpanIndex
	var p CanonicalSpanIndex = c
	if p.Valid() {
		t.Fatal("zero CanonicalSpanIndex should be invalid")
	}

	src := []byte(`{"b":2,"a":"hi"}`)
	var spans [16]UnifiedTokenSpan
	outDst := make([]byte, 0, 64)
	out, cert, ok := AppendFastASCIISpans(outDst, src, spans[:0], 8)
	if !ok || !cert.Valid() {
		t.Fatalf("AppendFastASCIISpans failed: ok=%v valid=%v", ok, cert.Valid())
	}
	if string(out) != `{"a":"hi","b":2}` || string(cert.Bytes()) != `{"a":"hi","b":2}` || len(cert.Spans()) != 2 {
		t.Fatalf("unexpected canonical output=%q spans=%v", out, cert.Spans())
	}

	asciiOut, isCanon, ok := AppendFastCanonicalASCII(make([]byte, 0, 64), src, 8)
	if !ok || isCanon || string(asciiOut) != `{"a":"hi","b":2}` {
		t.Fatalf("AppendFastCanonicalASCII failed: out=%q isCanon=%v ok=%v", asciiOut, isCanon, ok)
	}
	if end, ok := ScanPlainASCIIString([]byte(`"abc"`), 0); !ok || end != 5 {
		t.Fatalf("ScanPlainASCIIString end=%d ok=%v", end, ok)
	}
	if end, ok := ScanASCIINumber([]byte(`1234`), 0); !ok || end != 4 {
		t.Fatalf("ScanASCIINumber end=%d ok=%v", end, ok)
	}

	planner := NewUnifiedLeafPlanner()
	recs := []CommonPrimaryLeafRecord{
		{Key: []byte("k1"), Value: CommonPrimaryLeafValue{Inline: []byte(`{"a":1,"b":"x"}`)}},
		{Key: []byte("k2"), Value: CommonPrimaryLeafValue{Inline: []byte(`{"a":2,"b":"y"}`)}},
	}
	planner.Records = recs
	planner.ResetExtractState()
	for i := range recs {
		if err := planner.ExtractRow(i, len(recs)); err != nil {
			t.Fatalf("ExtractRow(%d): %v", i, err)
		}
	}
	if len(planner.Rows) != 2 || len(planner.Shapes) != 1 {
		t.Fatalf("rows=%d shapes=%d", len(planner.Rows), len(planner.Shapes))
	}
}

func makeTestStripe(t *testing.T, storeID [16]byte, bucket BucketID, gen uint64, recs []CommonPrimaryLeafRecord) ([]byte, CompactPrimaryStripeView, *UnifiedLeafPlanner, *CompactStripeBuildScratch) {
	t.Helper()
	planner := NewUnifiedLeafPlanner()
	var sc CompactStripeBuildScratch
	payload, err := BuildCompactPrimaryStripePayloadWithDict(recs, planner, &sc, nil)
	if err != nil {
		t.Fatalf("BuildCompactPrimaryStripePayloadWithDict: %v", err)
	}
	hdr := CommonPrimaryLeafHeader{StoreID: storeID, Generation: gen, Bucket: bucket}
	dst := make([]byte, CommonPrimaryLeafMaxExtentBytes)
	page, err := EncodeSmallestCompactPrimaryStripe(dst, hdr, payload)
	if err != nil {
		t.Fatalf("EncodeSmallestCompactPrimaryStripe: %v", err)
	}
	pageHdr, rawPayload, err := storeframe.OpenPage(page)
	if err != nil {
		t.Fatalf("OpenPage: %v", err)
	}
	ref := storeframe.PageRef{
		Offset:     4096 * 16,
		Length:     uint32(len(page)),
		LogicalID:  pageHdr.LogicalID,
		Generation: gen,
		Kind:       storeframe.PagePrimaryLeaf,
	}
	bounds := CommonPrimaryLeafBounds{
		FileEnd:           1 << 20,
		NextLogicalID:     CommonPrimaryLeafFirstDynamicLogicalID + 100,
		AllocationQuantum: storeframe.PhysicalPageQuantum,
	}
	view, err := OpenCompactPrimaryStripe(page, storeID, bucket, ref, gen, bounds)
	if err != nil {
		t.Fatalf("OpenCompactPrimaryStripe: %v", err)
	}
	if err := ValidateCompactPrimaryStripeLoaded(pageHdr, rawPayload, storeID, bucket, ref, gen, bounds); err != nil {
		t.Fatalf("ValidateCompactPrimaryStripeLoaded: %v", err)
	}
	if PrimaryLeafClass(page) != CommonPrimaryLeafCompact {
		t.Fatalf("PrimaryLeafClass = %d, want %d", PrimaryLeafClass(page), CommonPrimaryLeafCompact)
	}
	return page, view, planner, &sc
}

func TestCompactStripeRoundTripProjectPatchAndScan(t *testing.T) {
	storeID := [16]byte{11, 22, 33}
	bucket := BucketID(1)
	const n = 80
	recs := make([]CommonPrimaryLeafRecord, n)
	for i := range n {
		recs[i] = CommonPrimaryLeafRecord{
			Key:          []byte(fmt.Sprintf("user:%08d", i)),
			Value:        CommonPrimaryLeafValue{Inline: []byte(fmt.Sprintf(`{"active":true,"age":%d,"city":"nyc"}`, 20+(i%40)))},
			Slot:         uint8(i),
			StampWall:    1000 + int64(i%5),
			StampLogical: int32(i % 2),
		}
	}
	page, view, planner, sc := makeTestStripe(t, storeID, bucket, 5, recs)
	if view.Len() != n || !view.HasStamps() {
		t.Fatalf("len=%d stamped=%v", view.Len(), view.HasStamps())
	}
	if st, ok := view.StampAt(7); !ok || st.Wall != 1002 || st.Logical != 1 {
		t.Fatalf("StampAt(7) = %+v ok=%v", st, ok)
	}

	// Verify StripeHeaderData round-trip.
	pageHdr, rawPayload, err := storeframe.OpenPage(page)
	if err != nil {
		t.Fatal(err)
	}
	hd, ok := BuildStripeHeaderData(9, rawPayload, pageHdr, storeID, bucket, &view)
	if !ok || !hd.Matches(9, pageHdr, len(rawPayload), storeID, bucket) {
		t.Fatalf("BuildStripeHeaderData/Matches failed: ok=%v", ok)
	}
	var mat CompactPrimaryStripeView
	hd.MaterializeInto(&mat, rawPayload, pageHdr, storeID, bucket)
	if mat.Len() != view.Len() || !mat.HasStamps() {
		t.Fatalf("MaterializeInto mismatch: len=%d stamped=%v", mat.Len(), mat.HasStamps())
	}
	if st, ok := mat.StampAt(7); !ok || st.Wall != 1002 || st.Logical != 1 {
		t.Fatalf("materialized StampAt(7)=%+v ok=%v", st, ok)
	}

	// Key lookup + AppendValue + ValueLength + RenderRecordsInto.
	var vbuf [256]byte
	for i := range n {
		rank, found := view.FindKey(recs[i].Key)
		if !found || rank != i {
			t.Fatalf("FindKey(%q) = %d %v, want %d", recs[i].Key, rank, found, i)
		}
		got, ok := view.AppendValue(vbuf[:0], i)
		if !ok || !bytes.Equal(got, recs[i].Value.Inline) {
			t.Fatalf("AppendValue(%d) = %q want %q", i, got, recs[i].Value.Inline)
		}
		vl, ok := view.ValueLength(i)
		if !ok || vl != len(recs[i].Value.Inline) {
			t.Fatalf("ValueLength(%d) = %d want %d", i, vl, len(recs[i].Value.Inline))
		}
	}
	rendered, heap, err := view.RenderRecordsInto(nil, nil)
	if err != nil || len(rendered) != n || len(heap) == 0 {
		t.Fatalf("RenderRecordsInto failed: n=%d err=%v", len(rendered), err)
	}

	// Resolved counts & OpenScalarColumn.
	var ageRes, cityRes UnifiedHoleResolver
	if err := ageRes.SetPath([]byte("/age")); err != nil {
		t.Fatal(err)
	}
	if err := cityRes.SetPath([]byte("/city")); err != nil {
		t.Fatal(err)
	}
	if cnt, ok := view.CountResolvedIntegerEqual(&ageRes, 25); !ok || cnt != 2 {
		t.Fatalf("CountResolvedIntegerEqual(25) = %d %v, want 2", cnt, ok)
	}
	if cnt, ok := view.CountResolvedIntegerOrdered(&ageRes, 30, compactstream.UnifiedIntegerLess); !ok || cnt != 20 {
		t.Fatalf("CountResolvedIntegerOrdered(<30) = %d %v, want 20", cnt, ok)
	}
	if ext, ok := view.CountResolvedIntegerExtrema(&ageRes); !ok || !ext.Found || ext.Min != 20 || ext.Max != 59 {
		t.Fatalf("CountResolvedIntegerExtrema = %+v %v", ext, ok)
	}
	if cnt, ok := view.CountResolvedDictionaryEqual(&cityRes, []byte(`"nyc"`)); !ok || cnt != n {
		t.Fatalf("CountResolvedDictionaryEqual = %d %v", cnt, ok)
	}
	var refs CompactColumnRefs
	col, ok := view.OpenScalarColumn(&cityRes, &refs)
	if !ok || col.Absent() {
		t.Fatalf("OpenScalarColumn failed: ok=%v absent=%v", ok, col.Absent())
	}
	if cv, ok := col.AppendValue(vbuf[:0], 0); !ok || string(cv) != `"nyc"` {
		t.Fatalf("col.AppendValue(0) = %q ok=%v", cv, ok)
	}

	// VisitResolvedProjection + zero-alloc warm check.
	resolvers := []UnifiedHoleResolver{ageRes, cityRes}
	shapeSeen := make([]int, view.ShapeCount())
	shapeWork := make([]UnifiedProjectionShapeWorkspace, view.ShapeCount())
	streamWork := make([]UnifiedProjectionStreamWorkspace, view.ShapeCount()*len(resolvers))
	fields := make([]UnifiedProjectionField, len(resolvers))
	valScratch := make([]byte, 0, 256)
	rowsVisited := 0
	supported, stopped, _, err := view.VisitResolvedProjection(
		resolvers, shapeSeen, shapeWork, streamWork, fields, valScratch, -1,
		func(row int, fs []UnifiedProjectionField) error {
			if fs[0].Kind != UnifiedProjectionFieldInteger || fs[0].Integer != int64(20+row%40) {
				t.Fatalf("row %d age=%+v", row, fs[0])
			}
			if fs[1].Kind != UnifiedProjectionFieldBorrowedJSON || string(fs[1].JSON) != `"nyc"` {
				t.Fatalf("row %d city=%+v", row, fs[1])
			}
			rowsVisited++
			return nil
		},
	)
	if err != nil || !supported || stopped || rowsVisited != n {
		t.Fatalf("VisitResolvedProjection supported=%v stopped=%v rows=%d err=%v", supported, stopped, rowsVisited, err)
	}
	allocs := testing.AllocsPerRun(50, func() {
		_, _, _, _ = view.VisitResolvedProjection(
			resolvers, shapeSeen, shapeWork, streamWork, fields, valScratch[:0], -1,
			func(int, []UnifiedProjectionField) error { return nil },
		)
	})
	if allocs != 0 {
		t.Fatalf("VisitResolvedProjection allocated %.2f allocs/op, want 0", allocs)
	}

	// COW PatchStableCanonicalReplacementScalarPatch + PatchCompactPrimaryStripeReplacements.
	newVal := []byte(`{"active":true,"age":99,"city":"nyc"}`)
	var spanBuf [16]UnifiedTokenSpan
	outDst := make([]byte, 0, len(newVal))
	canonOut, cert, ok := AppendFastASCIISpans(outDst, newVal, spanBuf[:0], 8)
	if !ok || !cert.Valid() {
		t.Fatal("AppendFastASCIISpans failed")
	}
	patchCert, _, resolved, err := view.PatchStableCanonicalReplacementScalarPatch(recs[3].Key, recs[3].Slot, cert, nil)
	if err != nil || !resolved || !patchCert.Valid() || patchCert.Exact() {
		t.Fatalf("PatchStableCanonicalReplacementScalarPatch patch=%+v resolved=%v err=%v", patchCert, resolved, err)
	}
	patchDst := make([]byte, CommonPrimaryLeafMaxExtentBytes)
	repls := []CommonPrimaryUnifiedReplacement{{
		Key:         recs[3].Key,
		Value:       canonOut,
		Slot:        recs[3].Slot,
		Stamp:       RowStamp{Wall: 2000, Logical: 0},
		ScalarPatch: patchCert,
	}}
	patched, patchedOK, err := view.PatchCompactPrimaryStripeReplacements(patchDst, 6, repls, planner, sc)
	if err != nil || !patchedOK {
		t.Fatalf("PatchCompactPrimaryStripeReplacements ok=%v err=%v", patchedOK, err)
	}
	patchedView, ok := AdmittedCompactPrimaryStripe(patched, storeID, bucket)
	if !ok {
		t.Fatal("AdmittedCompactPrimaryStripe failed on patched page")
	}
	if got, ok := patchedView.AppendValue(vbuf[:0], 3); !ok || string(got) != string(canonOut) {
		t.Fatalf("patched row 3 = %q, want %q", got, canonOut)
	}
	if st, ok := patchedView.StampAt(3); !ok || st.Wall != 2000 || st.Logical != 0 {
		t.Fatalf("patched stamp row 3 = %+v ok=%v", st, ok)
	}

	// Sequential scan decoder + fast skeleton prepare/clear.
	var dec CompactPrimaryScanDecoder
	var fast CompactPrimaryScanFast
	dec.Prepare(&view, bucket)
	fast.Prepare(&dec, &view, bucket)
	var rowBuf [512]byte
	for i := range n {
		shape := view.RowShape(i)
		ord := view.ShapeOrdinal(i, shape)
		kv, keyEnd, ok := dec.AppendKeyAndValue(rowBuf[:0], &view, bucket, i, shape, ord)
		if !ok {
			t.Fatalf("AppendKeyAndValue(%d) failed", i)
		}
		if !bytes.Equal(kv[:keyEnd], recs[i].Key) || !bytes.Equal(kv[keyEnd:], recs[i].Value.Inline) {
			t.Fatalf("scan row %d mismatch: key=%q val=%q", i, kv[:keyEnd], kv[keyEnd:])
		}
	}
	dec.ClearBorrowed()
	fast.ClearBorrowed()
	if dec.Supported() || fast.MaxRowBytes() != 0 {
		t.Fatal("ClearBorrowed did not reset decoder/fast state")
	}

	// Clone generation check.
	cloneDst := make([]byte, len(page))
	cloned, err := CloneCompactPrimaryStripeGeneration(cloneDst, page, 9)
	if err != nil {
		t.Fatalf("CloneCompactPrimaryStripeGeneration: %v", err)
	}
	clonedHdr, _, err := storeframe.OpenPage(cloned)
	if err != nil || clonedHdr.Generation != 9 {
		t.Fatalf("cloned gen=%d err=%v", clonedHdr.Generation, err)
	}

	// Verify CompiledPointer field type compiles properly on scratch.
	var ptr vibejson.CompiledPointer
	sc.SummaryPointers = []vibejson.CompiledPointer{ptr}
	_ = sc.SummaryPointers
}
