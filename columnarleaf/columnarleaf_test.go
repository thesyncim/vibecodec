package columnarleaf_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"testing"

	"github.com/thesyncim/vibecodec/columnarleaf"
	"github.com/thesyncim/vibecodec/columnbatch"
	"github.com/thesyncim/vibecodec/tablet"
)

func testLeafFixture(bucket columnarleaf.BucketID, pageLen uint32, gen uint64) ([16]byte, columnarleaf.CommonPrimaryLeafHeader, columnarleaf.PageRef, columnarleaf.CommonPrimaryLeafBounds) {
	var storeID [16]byte
	storeID[0] = 0x42
	storeID[15] = 0x99
	hdr := columnarleaf.CommonPrimaryLeafHeader{
		StoreID:    storeID,
		Generation: gen,
		Bucket:     bucket,
		PageSize:   pageLen,
	}
	logicalID, ok := columnarleaf.CommonPrimaryLeafLogicalID(bucket)
	if !ok {
		panic("invalid bucket")
	}
	bounds := columnarleaf.CommonPrimaryLeafBounds{
		FileEnd:           16 << 20,
		NextLogicalID:     columnarleaf.PrimaryFirstDynamicLogicalID + 1024,
		AllocationQuantum: columnarleaf.PhysicalPageQuantum,
	}
	ref := columnarleaf.PageRef{
		Offset:     1 << 20,
		LogicalID:  logicalID,
		Generation: gen,
		Length:     pageLen,
		Kind:       columnarleaf.PagePrimaryLeaf,
	}
	return storeID, hdr, ref, bounds
}

func makeSampleBatch(rows int) ([][]byte, *columnbatch.Batch) {
	b := columnbatch.GetBatch()
	b.ResetSchema(
		columnbatch.ColSpec{Name: "id", Type: columnbatch.TypeInt64},
		columnbatch.ColSpec{Name: "tag", Type: columnbatch.TypeBytes},
		columnbatch.ColSpec{Name: "val", Type: columnbatch.TypeFloat64},
	)
	keys := make([][]byte, rows)
	for i := range rows {
		keys[i] = fmt.Appendf(nil, "row/%06d", i)
		b.Cols[0].AppendInt64(int64(i * 10))
		if i%5 == 0 {
			b.Cols[1].AppendNull()
		} else {
			b.Cols[1].AppendString(fmt.Sprintf("service-%d", i%4))
		}
		b.Cols[2].AppendFloat64(float64(i) * 1.25)
	}
	b.Rows = rows
	return keys, b
}

func TestColumnarPrimaryLeafRoundTrip(t *testing.T) {
	keys, batch := makeSampleBatch(40)
	defer columnbatch.PutBatch(batch)

	var builder columnarleaf.ColumnarPrimaryLeafBuilder
	dst := make([]byte, columnarleaf.CommonPrimaryLeafMaxExtentBytes)
	storeID, hdr, _, bounds := testLeafFixture(7, 4096, 3)

	page, err := columnarleaf.EncodeBestColumnarPrimaryLeaf(dst, hdr, keys, batch, &builder)
	if err != nil {
		t.Fatalf("EncodeBestColumnarPrimaryLeaf: %v", err)
	}
	if builder.Size() <= 0 {
		t.Fatalf("builder.Size()=%d, want > 0", builder.Size())
	}
	if !columnarleaf.IsColumnarPrimaryLeafPage(page) {
		t.Fatalf("IsColumnarPrimaryLeafPage returned false")
	}

	_, _, ref, _ := testLeafFixture(7, uint32(len(page)), 3)
	view, err := columnarleaf.OpenColumnarPrimaryLeaf(page, storeID, 7, ref, 3, bounds)
	if err != nil {
		t.Fatalf("OpenColumnarPrimaryLeaf: %v", err)
	}
	if view.Len() != 40 || view.NumCols() != 3 || view.IsWide() || view.HasKeysOverflow() || view.HasStripeOverflow() {
		t.Fatalf("unexpected view metadata: len=%d cols=%d wide=%v", view.Len(), view.NumCols(), view.IsWide())
	}

	// Validate loaded + admitted cached path.
	ph, payload, err := columnarleaf.OpenPage(page)
	if err != nil {
		t.Fatalf("OpenPage: %v", err)
	}
	if err := columnarleaf.ValidateColumnarPrimaryLeafLoaded(ph, payload, storeID, 7, ref, 3, bounds); err != nil {
		t.Fatalf("ValidateColumnarPrimaryLeafLoaded: %v", err)
	}
	cached, ok := columnarleaf.AdmittedCachedColumnarPrimaryLeaf(ph, payload, storeID, 7)
	if !ok || cached.Len() != 40 {
		t.Fatalf("AdmittedCachedColumnarPrimaryLeaf ok=%v len=%d", ok, cached.Len())
	}

	// Key lookups.
	fk, ok := view.FirstKey()
	if !ok || !bytes.Equal(fk, keys[0]) {
		t.Fatalf("FirstKey=%q ok=%v, want %q", fk, ok, keys[0])
	}
	var keyBuf [columnarleaf.CommonPrimaryLeafMaxKeyBytes]byte
	for i, k := range keys {
		row, found := view.FindKey(k)
		if !found || row != i {
			t.Fatalf("FindKey(%q) = (%d, %v), want (%d, true)", k, row, found, i)
		}
		got, ok := view.AppendKey(keyBuf[:0], i)
		if !ok || !bytes.Equal(got, k) {
			t.Fatalf("AppendKey(%d) = (%q, %v), want %q", i, got, ok, k)
		}
	}
	if _, found := view.FindKey([]byte("row/999999")); found {
		t.Fatalf("unexpected hit for missing key")
	}

	// Decode all keys.
	decodedKeys, _, ok := view.DecodeKeysInto(nil, nil)
	if !ok || len(decodedKeys) != len(keys) {
		t.Fatalf("DecodeKeysInto len=%d ok=%v", len(decodedKeys), ok)
	}
	for i := range keys {
		if !bytes.Equal(decodedKeys[i], keys[i]) {
			t.Fatalf("key[%d]=%q, want %q", i, decodedKeys[i], keys[i])
		}
	}

	// Decode full, projected, single row, and schema match.
	out := columnbatch.GetBatch()
	defer columnbatch.PutBatch(out)
	if err := view.DecodeInto(out); err != nil {
		t.Fatalf("DecodeInto: %v", err)
	}
	if !view.MatchesSchema(out) {
		t.Fatalf("MatchesSchema returned false")
	}
	if out.Rows != 40 || out.Cols[0].I64[17] != 170 {
		t.Fatalf("unexpected decoded row 17: rows=%d id=%d", out.Rows, out.Cols[0].I64[17])
	}

	proj := columnbatch.GetBatch()
	defer columnbatch.PutBatch(proj)
	if err := view.DecodeProjectedInto(proj, []int{0, 2}); err != nil {
		t.Fatalf("DecodeProjectedInto: %v", err)
	}
	if proj.Rows != 40 || len(proj.Cols) != 2 || proj.Cols[1].F64[4] != 5.0 {
		t.Fatalf("unexpected projected decode: rows=%d cols=%d", proj.Rows, len(proj.Cols))
	}

	single := columnbatch.GetBatch()
	defer columnbatch.PutBatch(single)
	if err := view.DecodeRowProjectedInto(single, 12, []int{0, 1}); err != nil {
		t.Fatalf("DecodeRowProjectedInto: %v", err)
	}
	if single.Rows != 1 || single.Cols[0].I64[0] != 120 || !bytes.Equal(single.Cols[1].Bytes(0), []byte("service-0")) {
		t.Fatalf("unexpected single row decode: rows=%d", single.Rows)
	}

	builder.ResetScratch()
}

func TestColumnarPrimaryLeafEncodeAppendedAndRestamp(t *testing.T) {
	// Test both non-restart (15 -> 16) and exact restart-interval boundary (16 -> 17).
	for _, startRows := range []int{15, 16} {
		keys, batch := makeSampleBatch(startRows)
		var builder columnarleaf.ColumnarPrimaryLeafBuilder
		dst := make([]byte, columnarleaf.CommonPrimaryLeafMaxExtentBytes)
		storeID, hdr, _, bounds := testLeafFixture(3, 4096, 1)

		page, err := columnarleaf.EncodeBestColumnarPrimaryLeaf(dst, hdr, keys, batch, &builder)
		if err != nil {
			t.Fatalf("encode %d: %v", startRows, err)
		}
		_, _, ref, _ := testLeafFixture(3, uint32(len(page)), 1)
		view, err := columnarleaf.OpenColumnarPrimaryLeaf(page, storeID, 3, ref, 1, bounds)
		if err != nil {
			t.Fatalf("open %d: %v", startRows, err)
		}

		extKeys, extBatch := makeSampleBatch(startRows + 1)
		dst2 := make([]byte, columnarleaf.CommonPrimaryLeafMaxExtentBytes)
		page2, err := view.EncodeAppended(dst2, hdr, extKeys[startRows], extBatch, &builder)
		if err != nil {
			t.Fatalf("EncodeAppended %d: %v", startRows, err)
		}
		_, _, ref2, _ := testLeafFixture(3, uint32(len(page2)), 1)
		view2, err := columnarleaf.OpenColumnarPrimaryLeaf(page2, storeID, 3, ref2, 1, bounds)
		if err != nil {
			t.Fatalf("open appended %d: %v", startRows, err)
		}
		if view2.Len() != startRows+1 {
			t.Fatalf("len=%d, want %d", view2.Len(), startRows+1)
		}
		for i, k := range extKeys {
			r, ok := view2.FindKey(k)
			if !ok || r != i {
				t.Fatalf("startRows=%d FindKey(%q)=(%d,%v), want (%d,true)", startRows, k, r, ok, i)
			}
		}

		// Restamp to new generation and bucket.
		dst3 := make([]byte, len(page2))
		if err := columnarleaf.RestampColumnarPrimaryLeafPage(dst3, page2, 9, 42); err != nil {
			t.Fatalf("RestampColumnarPrimaryLeafPage: %v", err)
		}
		_, _, ref3, _ := testLeafFixture(42, uint32(len(dst3)), 9)
		if _, err := columnarleaf.OpenColumnarPrimaryLeaf(dst3, storeID, 42, ref3, 9, bounds); err != nil {
			t.Fatalf("open restamped: %v", err)
		}
		if _, err := columnarleaf.OpenColumnarPrimaryLeaf(dst3, storeID, 3, ref2, 9, bounds); !errors.Is(err, columnarleaf.ErrCommonPrimaryLeafCorrupt) {
			t.Fatalf("expected corrupt for stale bucket ref, got %v", err)
		}

		columnbatch.PutBatch(batch)
		columnbatch.PutBatch(extBatch)
	}
}

func TestColumnarPrimaryLeafCorruptFailClosed(t *testing.T) {
	keys, batch := makeSampleBatch(10)
	defer columnbatch.PutBatch(batch)

	var builder columnarleaf.ColumnarPrimaryLeafBuilder
	dst := make([]byte, columnarleaf.CommonPrimaryLeafMaxExtentBytes)
	storeID, hdr, _, bounds := testLeafFixture(1, 4096, 2)
	page, err := columnarleaf.EncodeBestColumnarPrimaryLeaf(dst, hdr, keys, batch, &builder)
	if err != nil {
		t.Fatal(err)
	}
	_, _, ref, _ := testLeafFixture(1, uint32(len(page)), 2)

	// Flip payload byte -> CRC mismatch.
	badCRC := append([]byte(nil), page...)
	badCRC[columnarleaf.PageHeaderSize+8] ^= 0x01
	if _, err := columnarleaf.OpenColumnarPrimaryLeaf(badCRC, storeID, 1, ref, 2, bounds); !errors.Is(err, columnarleaf.ErrCommonPrimaryLeafCorrupt) {
		t.Fatalf("expected ErrCommonPrimaryLeafCorrupt on flipped byte, got %v", err)
	}

	// Wrong storeID.
	var otherStore [16]byte
	otherStore[0] = 0x11
	if _, err := columnarleaf.OpenColumnarPrimaryLeaf(page, otherStore, 1, ref, 2, bounds); !errors.Is(err, columnarleaf.ErrCommonPrimaryLeafCorrupt) {
		t.Fatalf("expected ErrCommonPrimaryLeafCorrupt on wrong storeID, got %v", err)
	}

	// Unsorted keys rejected.
	badKeys := [][]byte{[]byte("b"), []byte("a")}
	small := columnbatch.GetBatch()
	defer columnbatch.PutBatch(small)
	small.ResetSchema(columnbatch.ColSpec{Name: "id", Type: columnbatch.TypeInt64})
	small.Cols[0].AppendInt64(1)
	small.Cols[0].AppendInt64(2)
	small.Rows = 2
	if _, err := columnarleaf.EncodeBestColumnarPrimaryLeaf(dst, hdr, badKeys, small, &builder); !errors.Is(err, columnarleaf.ErrInvalidWrite) {
		t.Fatalf("expected ErrInvalidWrite on unsorted keys, got %v", err)
	}
}

func makeSampleWideBatch(rows int) ([][]byte, *columnbatch.WideBatch) {
	wb := &columnbatch.WideBatch{
		Rows: rows,
		Cols: make([]columnbatch.Column, 5),
	}
	wb.Cols[0].Init(columnbatch.ColSpec{Name: "id", Type: columnbatch.TypeInt64})
	wb.Cols[1].Init(columnbatch.ColSpec{Name: "score", Type: columnbatch.TypeFloat64})
	wb.Cols[2].Init(columnbatch.ColSpec{Name: "flag", Type: columnbatch.TypeBool})
	wb.Cols[3].Init(columnbatch.ColSpec{Name: "msg", Type: columnbatch.TypeBytes})
	wb.Cols[4].Init(columnbatch.ColSpec{Name: "empty", Type: columnbatch.TypeInt64}) // all-null column

	keys := make([][]byte, rows)
	for i := range rows {
		keys[i] = fmt.Appendf(nil, "wk/%06d", i)
		wb.Cols[0].AppendInt64(int64(1000 + i))
		wb.Cols[1].AppendFloat64(float64(i) * 0.5)
		wb.Cols[2].AppendBool(true)
		if i == 0 {
			wb.Cols[3].AppendString("alpha error timeout service-east")
		} else if i == 1 {
			wb.Cols[3].AppendString("beta warning retry " + string(bytes.Repeat([]byte("z"), 80)))
		} else {
			wb.Cols[3].AppendString("gamma ok request handled")
		}
		wb.Cols[4].AppendNull()
	}
	return keys, wb
}

func TestColumnarWideLeafInlineAndSkip(t *testing.T) {
	keys, wb := makeSampleWideBatch(32)
	var wbBuilder columnarleaf.ColumnarWideLeafBuilder

	keyBlock, err := columnarleaf.EncodeColumnarKeyBlockInto(nil, keys)
	if err != nil {
		t.Fatalf("EncodeColumnarKeyBlockInto: %v", err)
	}
	skipMeta, err := columnarleaf.BuildColumnarWideSkipMetaInto(nil, wb, []int{3}, &wbBuilder)
	if err != nil {
		t.Fatalf("BuildColumnarWideSkipMetaInto: %v", err)
	}
	skipView, err := columnarleaf.OpenWideBlockSkipView(skipMeta, len(wb.Cols))
	if err != nil {
		t.Fatalf("OpenWideBlockSkipView: %v", err)
	}
	if !skipView.Valid() || skipView.ColCount() != 5 {
		t.Fatalf("unexpected skip view: valid=%v cols=%d", skipView.Valid(), skipView.ColCount())
	}
	minV, maxV, hasNull, allNull, ok := skipView.Int64Bounds(0)
	if !ok || hasNull || allNull || minV != 1000 || maxV != 1031 {
		t.Fatalf("Int64Bounds(0) = (%d,%d,%v,%v,%v)", minV, maxV, hasNull, allNull, ok)
	}
	if !skipView.CanSkipInt64Range(0, 0, 999, true, true) || skipView.CanSkipInt64Range(0, 1005, 1010, true, true) {
		t.Fatalf("unexpected CanSkipInt64Range")
	}
	if !skipView.CanSkipInt64Range(4, 0, 10, true, true) {
		t.Fatalf("all-null col 4 should skip")
	}
	if !skipView.CanSkipFloat64Range(1, 100, 200, true, true) || skipView.CanSkipFloat64Range(1, math.NaN(), 200, true, true) {
		t.Fatalf("unexpected CanSkipFloat64Range")
	}
	if !skipView.CanSkipBoolEq(2, false) || skipView.CanSkipBoolEq(2, true) {
		t.Fatalf("unexpected CanSkipBoolEq")
	}
	// Truncated max bytes (> 64 bytes) must remain sound.
	if skipView.CanSkipBytesEq(3, []byte("beta warning retry "+string(bytes.Repeat([]byte("z"), 80)))) {
		t.Fatalf("false skip on truncated max bytes")
	}
	if !skipView.CanSkipBytesEq(3, []byte("zzzzzzzz")) {
		t.Fatalf("expected skip above truncated max prefix")
	}
	if !skipView.HasVTT1(3) {
		t.Fatalf("expected VTT1 filter on col 3")
	}
	if skipView.CanSkipLike(3, []byte("%timeout%"), true) {
		t.Fatalf("false skip on present LIKE token")
	}
	if !skipView.CanSkipLike(3, []byte("%nonexistent_xyzzy%"), true) {
		t.Fatalf("expected skip on absent LIKE token")
	}
	if skipView.CanSkipTokens(3, [][]byte{[]byte("alpha"), []byte("timeout")}) {
		t.Fatalf("false skip on present tokens")
	}
	if !skipView.CanSkipTokens(3, [][]byte{[]byte("definitelymissing")}) {
		t.Fatalf("expected skip on absent token")
	}

	// Strip VTT1 keeps min/max bounds intact.
	stripped, err := columnarleaf.StripColumnarWideSkipVTT1Into(nil, skipMeta, len(wb.Cols))
	if err != nil {
		t.Fatalf("StripColumnarWideSkipVTT1Into: %v", err)
	}
	sv2, err := columnarleaf.OpenWideBlockSkipView(stripped, len(wb.Cols))
	if err != nil {
		t.Fatalf("OpenWideBlockSkipView stripped: %v", err)
	}
	if sv2.HasVTT1(3) || !sv2.CanSkipInt64Range(0, 0, 500, true, true) {
		t.Fatalf("stripped skip view unexpected state")
	}

	// Encode and open inline wide leaf.
	stripeData, err := columnbatch.EncodeWideStripe(nil, wb)
	if err != nil {
		t.Fatalf("EncodeWideStripe: %v", err)
	}
	storeID, hdr, _, bounds := testLeafFixture(9, 4096, 5)
	dst := make([]byte, columnarleaf.CommonPrimaryLeafMaxExtentBytes)
	page, fitted, err := columnarleaf.BuildColumnarWideLeafInline(dst, hdr, columnarleaf.WideKeys{Data: keyBlock}, stripeData, skipMeta, wb.Rows, len(wb.Cols), &wbBuilder)
	if err != nil || !fitted {
		t.Fatalf("BuildColumnarWideLeafInline: fitted=%v err=%v", fitted, err)
	}
	_, _, ref, _ := testLeafFixture(9, uint32(len(page)), 5)
	wv, err := columnarleaf.OpenColumnarWideLeafView(page, storeID, 9, ref, 5, bounds)
	if err != nil {
		t.Fatalf("OpenColumnarWideLeafView: %v", err)
	}
	if !wv.IsWide() || wv.Rows() != 32 || wv.Cols() != 5 || !wv.SkipMeta().HasVTT1(3) {
		t.Fatalf("unexpected wide view")
	}
	lk, ok := wv.LastKey(nil)
	if !ok || !bytes.Equal(lk, keys[len(keys)-1]) {
		t.Fatalf("LastKey=%q ok=%v, want %q", lk, ok, keys[len(keys)-1])
	}
	ph, payload, err := columnarleaf.OpenPage(page)
	if err != nil {
		t.Fatal(err)
	}
	cwv, ok := columnarleaf.AdmittedCachedColumnarWideLeaf(ph, payload, storeID, 9)
	if !ok || cwv.Rows() != 32 {
		t.Fatalf("AdmittedCachedColumnarWideLeaf ok=%v rows=%d", ok, cwv.Rows())
	}

	// Corrupt WSK1 CRC.
	badSkip := append([]byte(nil), skipMeta...)
	badSkip[len(badSkip)-1] ^= 0xff
	if _, err := columnarleaf.OpenWideBlockSkipView(badSkip, len(wb.Cols)); !errors.Is(err, columnarleaf.ErrCommonPrimaryLeafCorrupt) {
		t.Fatalf("expected corrupt on bad WSK1 CRC, got %v", err)
	}
	if _, err := columnarleaf.OpenWideBlockSkipView(skipMeta, 99); !errors.Is(err, columnarleaf.ErrCommonPrimaryLeafCorrupt) {
		t.Fatalf("expected corrupt on wrong expectCols, got %v", err)
	}
	wbBuilder.Reset()
}

func TestColumnarWideLeafExternalOverflow(t *testing.T) {
	keys, wb := makeSampleWideBatch(8)
	var wbBuilder columnarleaf.ColumnarWideLeafBuilder
	skipMeta, err := columnarleaf.BuildColumnarWideSkipMetaInto(nil, wb, nil, &wbBuilder)
	if err != nil {
		t.Fatal(err)
	}
	storeID, hdr, _, bounds := testLeafFixture(12, 4096, 4)
	keyRef := columnarleaf.PageRef{
		Offset:     2 << 20,
		LogicalID:  tablet.PrimaryFirstDynamicLogicalID + 10,
		Generation: 4,
		Length:     4096,
		Kind:       columnarleaf.PageOverflow,
	}
	stripeRef := columnarleaf.PageRef{
		Offset:     3 << 20,
		LogicalID:  tablet.PrimaryFirstDynamicLogicalID + 11,
		Generation: 4,
		Length:     8192,
		Kind:       columnarleaf.PageOverflow,
	}
	dst := make([]byte, columnarleaf.CommonPrimaryLeafMaxExtentBytes)
	page, err := columnarleaf.BuildColumnarWideLeafExternal(
		dst, hdr, wb.Rows, len(wb.Cols),
		columnarleaf.WideKeys{}, true, keys[0], keys[len(keys)-1], keyRef, 1234,
		nil, true, stripeRef, 5678,
		skipMeta, &wbBuilder,
	)
	if err != nil {
		t.Fatalf("BuildColumnarWideLeafExternal: %v", err)
	}
	_, _, ref, _ := testLeafFixture(12, uint32(len(page)), 4)
	wv, err := columnarleaf.OpenColumnarWideLeafView(page, storeID, 12, ref, 4, bounds)
	if err != nil {
		t.Fatalf("OpenColumnarWideLeafView external: %v", err)
	}
	if !wv.HasKeysOverflow() || !wv.HasStripeOverflow() {
		t.Fatalf("expected both overflow flags set")
	}
	if wv.KeyOverflowHead() != keyRef || wv.KeyBlockTotalBytes() != 1234 {
		t.Fatalf("unexpected key overflow ref/total: %+v %d", wv.KeyOverflowHead(), wv.KeyBlockTotalBytes())
	}
	if wv.StripeOverflowHead() != stripeRef || wv.StripeTotalBytes() != 5678 {
		t.Fatalf("unexpected stripe overflow ref/total: %+v %d", wv.StripeOverflowHead(), wv.StripeTotalBytes())
	}
	fk, ok := wv.FirstKey()
	if !ok || !bytes.Equal(fk, keys[0]) {
		t.Fatalf("FirstKey=%q ok=%v", fk, ok)
	}
	ek, ok := wv.ExtLastKey()
	if !ok || !bytes.Equal(ek, keys[len(keys)-1]) {
		t.Fatalf("ExtLastKey=%q ok=%v", ek, ok)
	}
	lk, ok := wv.LastKey(nil)
	if !ok || !bytes.Equal(lk, keys[len(keys)-1]) {
		t.Fatalf("LastKey=%q ok=%v", lk, ok)
	}

	// Non-zero reserved bytes in overflow ref must fail closed.
	corrupt := append([]byte(nil), page...)
	// VCLF header (24 bytes) + PageRef reserved byte offset 29
	corrupt[columnarleaf.PageHeaderSize+24+29] = 1
	if _, err := columnarleaf.OpenColumnarWideLeafView(corrupt, storeID, 12, ref, 4, bounds); !errors.Is(err, columnarleaf.ErrCommonPrimaryLeafCorrupt) {
		t.Fatalf("expected corrupt on non-zero ref reserved byte, got %v", err)
	}
}

func TestColumnarExtentClassesAndWarmAllocs(t *testing.T) {
	wants := [][2]int{
		{100, 4 << 10},
		{4096 - 72, 4 << 10},
		{4097 - 72, 8 << 10},
		{5000, 8 << 10},
		{10000, 12 << 10},
		{14000, 16 << 10},
		{18000, 20 << 10},
		{20000, 20 << 10},
		{22000, 24 << 10},
		{26000, 28 << 10},
		{28000, 28 << 10},
		{30000, 32 << 10},
		{34000, 36 << 10},
		{38000, 40 << 10},
		{40000, 40 << 10},
		{42000, 44 << 10},
		{46000, 48 << 10},
		{50000, 52 << 10},
		{54000, 56 << 10},
		{58000, 60 << 10},
		{60000, 60 << 10},
		{62000, 64 << 10},
		{70000, 72 << 10},
	}
	for _, tc := range wants {
		if got := columnarleaf.ColumnarPrimaryLeafExtentClass(tc[0]); got != tc[1] {
			t.Fatalf("ExtentClass(%d)=%d, want %d", tc[0], got, tc[1])
		}
	}

	keys, batch := makeSampleBatch(32)
	defer columnbatch.PutBatch(batch)
	var builder columnarleaf.ColumnarPrimaryLeafBuilder
	dst := make([]byte, columnarleaf.CommonPrimaryLeafMaxExtentBytes)
	storeID, hdr, _, bounds := testLeafFixture(5, 4096, 1)
	page, err := columnarleaf.EncodeBestColumnarPrimaryLeaf(dst, hdr, keys, batch, &builder)
	if err != nil {
		t.Fatal(err)
	}
	_, _, ref, _ := testLeafFixture(5, uint32(len(page)), 1)
	view, err := columnarleaf.OpenColumnarPrimaryLeaf(page, storeID, 5, ref, 1, bounds)
	if err != nil {
		t.Fatal(err)
	}
	target := keys[19]
	if allocs := testing.AllocsPerRun(50, func() {
		row, ok := view.FindKey(target)
		if !ok || row != 19 {
			t.Fatal("lookup failed")
		}
	}); allocs != 0 {
		t.Fatalf("FindKey warm allocs=%v, want 0", allocs)
	}
}

func ExampleEncodeBestColumnarPrimaryLeaf() {
	b := columnbatch.GetBatch()
	defer columnbatch.PutBatch(b)
	b.ResetSchema(columnbatch.ColSpec{Name: "id", Type: columnbatch.TypeInt64})
	b.Cols[0].AppendInt64(10)
	b.Cols[0].AppendInt64(20)
	b.Rows = 2
	keys := [][]byte{[]byte("k1"), []byte("k2")}

	var storeID [16]byte
	storeID[0] = 1
	hdr := columnarleaf.CommonPrimaryLeafHeader{StoreID: storeID, Generation: 1, Bucket: 0, PageSize: 4096}
	var builder columnarleaf.ColumnarPrimaryLeafBuilder
	dst := make([]byte, columnarleaf.CommonPrimaryLeafMaxExtentBytes)
	page, err := columnarleaf.EncodeBestColumnarPrimaryLeaf(dst, hdr, keys, b, &builder)
	if err != nil {
		panic(err)
	}
	logicalID, _ := columnarleaf.CommonPrimaryLeafLogicalID(0)
	ref := columnarleaf.PageRef{Offset: 1 << 20, LogicalID: logicalID, Generation: 1, Length: uint32(len(page)), Kind: columnarleaf.PagePrimaryLeaf}
	bounds := columnarleaf.CommonPrimaryLeafBounds{FileEnd: 4 << 20, NextLogicalID: columnarleaf.PrimaryFirstDynamicLogicalID + 16, AllocationQuantum: 4096}
	view, err := columnarleaf.OpenColumnarPrimaryLeaf(page, storeID, 0, ref, 1, bounds)
	if err != nil {
		panic(err)
	}
	row, found := view.FindKey([]byte("k2"))
	fmt.Printf("rows=%d found=%v row=%d\n", view.Len(), found, row)
	// Output: rows=2 found=true row=1
}

func TestOrdinalLeaf(t *testing.T) {
	_, wb := makeSampleWideBatch(8)
	stripe, err := columnbatch.EncodeWideStripe(nil, wb)
	if err != nil {
		t.Fatal(err)
	}
	var builder columnarleaf.ColumnarWideLeafBuilder
	skip, err := columnarleaf.BuildColumnarWideSkipMetaInto(nil, wb, nil, &builder)
	if err != nil {
		t.Fatal(err)
	}
	id, h, _, bounds := testLeafFixture(9, 4096, 5)
	dst := make([]byte, columnarleaf.CommonPrimaryLeafMaxExtentBytes)
	for _, base := range []uint64{0, 100, math.MaxUint64 - 7, math.MaxUint64 - 6} {
		keys := columnarleaf.WideKeys{Data: binary.BigEndian.AppendUint64(nil, base), Ordinal: true}
		page, fit, err := columnarleaf.BuildColumnarWideLeafInline(dst, h, keys, stripe, skip, 8, len(wb.Cols), &builder)
		if base > math.MaxUint64-7 {
			if err == nil {
				t.Fatal("accepted wrapping run")
			}
			continue
		}
		if !fit || err != nil {
			t.Fatal(err)
		}
		_, _, ref, _ := testLeafFixture(9, uint32(len(page)), 5)
		v, err := columnarleaf.OpenColumnarWideLeafView(page, id, 9, ref, 5, bounds)
		if err != nil {
			t.Fatal(err)
		}
		first, ok := v.FirstKey()
		if !ok || !bytes.Equal(first, keys.Data) || cap(first) != 8 {
			t.Fatal("first")
		}
		all, _, ok := v.DecodeKeysInto(nil, nil)
		if !ok || len(all) != 8 {
			t.Fatal("keys")
		}
		for i, key := range all {
			rank, ok := v.FindKey(key)
			got, valid := v.AppendKey(nil, i)
			if !ok || rank != i || !valid || !bytes.Equal(got, key) || binary.BigEndian.Uint64(key) != base+uint64(i) {
				t.Fatal(i)
			}
		}
		for _, key := range [][]byte{first[:7], append(bytes.Clone(first), 0), binary.BigEndian.AppendUint64(nil, base-1), binary.BigEndian.AppendUint64(nil, base+8)} {
			if _, ok := v.FindKey(key); ok {
				t.Fatalf("matched %x", key)
			}
		}
		ph, payload, err := columnarleaf.OpenPage(page)
		if err != nil {
			t.Fatal(err)
		}
		for _, flags := range []uint16{columnbatch.LeafFlagOrdinalKeys, columnbatch.LeafFlagWideSkip | columnbatch.LeafFlagOrdinalKeys | columnbatch.LeafFlagKeysOverflow, 255} {
			binary.LittleEndian.PutUint16(payload[4:6], flags)
			if _, ok := columnarleaf.AdmittedCachedColumnarWideLeaf(ph, payload, id, 9); ok {
				t.Fatalf("flags %x", flags)
			}
		}
		binary.LittleEndian.PutUint16(payload[4:6], columnbatch.LeafFlagWideSkip|columnbatch.LeafFlagOrdinalKeys)
		binary.BigEndian.PutUint64(payload[24:], math.MaxUint64)
		if _, ok := columnarleaf.AdmittedCachedColumnarWideLeaf(ph, payload, id, 9); ok {
			t.Fatal("admitted wrapping run")
		}
	}
}

func TestWideLeafSkipOwnership(t *testing.T) {
	keys, wb := makeSampleWideBatch(32)
	var builder columnarleaf.ColumnarWideLeafBuilder
	var meta, encoded, plain []byte
	if a := testing.AllocsPerRun(10, func() {
		var err error
		encoded, err = columnarleaf.EncodeColumnarKeyBlockInto(encoded[:0], keys)
		if err != nil {
			t.Fatal(err)
		}
		meta, err = columnarleaf.BuildColumnarWideSkipMetaInto(meta[:0], wb, []int{3}, &builder)
		if err != nil {
			t.Fatal(err)
		}
		builder.Reset()
		plain, err = columnarleaf.StripColumnarWideSkipVTT1Into(plain[:0], meta, len(wb.Cols))
		if err != nil {
			t.Fatal(err)
		}
	}); a != 0 {
		t.Fatalf("keys and WSK1 allocated %.2f", a)
	}
	wb.Cols[3].Refs[0] = ^uint64(0)
	if _, err := columnarleaf.BuildColumnarWideSkipMetaInto(nil, wb, nil, &builder); err != columnarleaf.ErrInvalidWrite {
		t.Fatal(err)
	}
	meta[len(meta)-1] ^= 1
	if _, err := columnarleaf.StripColumnarWideSkipVTT1Into(nil, meta, len(wb.Cols)); err != columnarleaf.ErrCommonPrimaryLeafCorrupt {
		t.Fatal(err)
	}
}
