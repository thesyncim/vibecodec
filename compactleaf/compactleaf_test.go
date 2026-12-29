package compactleaf

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"strconv"
	"testing"

	"github.com/thesyncim/vibecodec/compactstream"
)

// buildTestStripe builds a valid single-shape StripeView with 3 scalar holes:
// {"region":<dict>,"id":<int>,"amount":<int>}
func buildTestStripe(t testing.TB, rows int, vcc1 bool) StripeView {
	t.Helper()
	regions := make([][]byte, rows)
	ids := make([][]byte, rows)
	amounts := make([][]byte, rows)
	choices := [][]byte{[]byte(`"us-east"`), []byte(`"us-west"`), []byte(`"eu-west"`), []byte(`"ap-south"`)}
	for i := range rows {
		regions[i] = choices[i%len(choices)]
		id := int64(1000 + ((i * 2654435761) % 999983))
		amt := id + 50
		if !vcc1 {
			amt = int64(10 + (i*7)%100)
		} else if i == 17 {
			amt += 5000 // outlier exception
		}
		ids[i] = strconv.AppendInt(nil, id, 10)
		amounts[i] = strconv.AppendInt(nil, amt, 10)
	}

	var sc compactstream.Scratch
	var vcc compactstream.VCCShapeScratch
	vcc.Reset()

	var streams []byte
	enc0 := sc.EncodeInto(regions)
	if vcc1 {
		enc0, _ = vcc.MaybeEncodeShapeVCC1(0, enc0)
	}
	var err error
	streams, err = enc0.AppendBinary(streams)
	if err != nil {
		t.Fatal(err)
	}
	enc1 := sc.EncodeInto(ids)
	if vcc1 {
		enc1, _ = vcc.MaybeEncodeShapeVCC1(1, enc1)
	}
	streams, err = enc1.AppendBinary(streams)
	if err != nil {
		t.Fatal(err)
	}
	enc2 := sc.EncodeInto(amounts)
	if vcc1 {
		enc2, _ = vcc.MaybeEncodeShapeVCC1(2, enc2)
	}
	streams, err = enc2.AppendBinary(streams)
	if err != nil {
		t.Fatal(err)
	}

	// Build inline template for {"region":,"id":,"amount":}
	parts := []string{`{"region":`, `,"id":`, `,"amount":`, `}`}
	var static []byte
	var ends [4]uint32
	for i, p := range parts {
		static = append(static, p...)
		ends[i] = uint32(len(static))
	}
	tmpl := make([]byte, 8+len(ends)*4+len(static))
	binary.LittleEndian.PutUint16(tmpl[0:2], 3)
	binary.LittleEndian.PutUint32(tmpl[4:8], uint32(len(static)))
	for i, e := range ends {
		binary.LittleEndian.PutUint32(tmpl[8+i*4:], e)
	}
	copy(tmpl[8+len(ends)*4:], static)

	shape := make([]byte, 16+len(tmpl)+len(streams))
	binary.LittleEndian.PutUint32(shape[0:4], uint32(rows))
	binary.LittleEndian.PutUint16(shape[4:6], 3)
	binary.LittleEndian.PutUint32(shape[8:12], uint32(len(tmpl)))
	binary.LittleEndian.PutUint32(shape[12:16], uint32(len(streams)))
	copy(shape[16:], tmpl)
	copy(shape[16+len(tmpl):], streams)

	var dir [4]byte
	binary.LittleEndian.PutUint32(dir[:], uint32(len(shape)))

	var payload [12]byte
	if vcc1 {
		payload[11] = compactPrimaryHasVCC1
	}

	return StripeView{
		Payload:    payload[:],
		Rows:       rows,
		ShapeCount: 1,
		ShapeWidth: 0,
		ShapeDir:   dir[:],
		ShapeData:  shape,
	}
}

func TestLateMatFilterAggAndGroupBy(t *testing.T) {
	const rows = 512
	v := buildTestStripe(t, rows, false)

	var sc LateMatScratch
	q := &LeafQuery{
		Preds: []LeafPredicate{
			{Key: []byte("region"), Op: LeafPredEqString, Str: []byte("us-east")},
			{Key: []byte("amount"), Op: LeafPredRangeInt, IntLo: 30, IntHi: 80, LoIncl: true, HiIncl: true},
		},
		Project: [][]byte{[]byte("region"), []byte("amount")},
	}

	wantMatched := 0
	wantSum := int64(0)
	for i := range rows {
		if i%4 != 0 {
			continue
		}
		amt := int64(10 + (i*7)%100)
		if amt >= 30 && amt <= 80 {
			wantMatched++
			wantSum += amt
		}
	}

	gotMatched := 0
	var gotSum int64
	matched, supported, err := v.ExecuteLateMat(q, &sc, func(row int, vals [][]byte, missing uint64) error {
		if missing != 0 {
			t.Fatalf("unexpected missing mask %#x", missing)
		}
		if !bytes.Equal(vals[0], []byte(`"us-east"`)) {
			t.Fatalf("row %d region=%q", row, vals[0])
		}
		x, ok := compactstream.CanonicalIntValue(vals[1])
		if !ok {
			t.Fatalf("bad amount %q", vals[1])
		}
		gotSum += x
		gotMatched++
		return nil
	})
	if err != nil || !supported || matched != wantMatched || gotMatched != wantMatched || gotSum != wantSum {
		t.Fatalf("ExecuteLateMat: matched=%d/%d sum=%d/%d supported=%v err=%v", matched, wantMatched, gotSum, wantSum, supported, err)
	}

	// ExecuteLateMatAgg.
	specs := []LeafAggSpec{
		{Op: LeafAggCountStar},
		{Op: LeafAggSumInt, Key: []byte("amount")},
	}
	var acc [2]LeafAggAcc
	aggMatched, aggSupp, err := v.ExecuteLateMatAgg(q, specs, acc[:], &sc)
	if err != nil || !aggSupp || aggMatched != wantMatched {
		t.Fatalf("ExecuteLateMatAgg: matched=%d want=%d supp=%v err=%v", aggMatched, wantMatched, aggSupp, err)
	}
	if acc[0].Count != int64(wantMatched) || acc[1].IntVal != wantSum {
		t.Fatalf("agg mismatch: count=%d/%d sum=%d/%d", acc[0].Count, wantMatched, acc[1].IntVal, wantSum)
	}

	// ExecuteLateMatGroupBy.
	var gs GroupByScratch
	gbQ := &LeafQuery{}
	gbSpecs := []LeafAggSpec{{Op: LeafAggSumInt, Key: []byte("amount")}}
	gbMatched, gbSupp, err := v.ExecuteLateMatGroupBy(gbQ, LeafGroupKey{Key: []byte("region")}, gbSpecs, &gs)
	if err != nil || !gbSupp || gbMatched != rows {
		t.Fatalf("ExecuteLateMatGroupBy: matched=%d supp=%v err=%v", gbMatched, gbSupp, err)
	}
	if len(gs.Groups) != 4 {
		t.Fatalf("expected 4 groups, got %d", len(gs.Groups))
	}
	var totalSum int64
	for _, g := range gs.Groups {
		totalSum += g.Aggs[0].IntVal
	}
	var wantTotal int64
	for i := range rows {
		wantTotal += int64(10 + (i*7)%100)
	}
	if totalSum != wantTotal {
		t.Fatalf("groupby totalSum=%d want=%d", totalSum, wantTotal)
	}
}

func TestLateMatVCC1(t *testing.T) {
	const rows = 256
	v := buildTestStripe(t, rows, true)

	var sc LateMatScratch
	q := &LeafQuery{
		Preds: []LeafPredicate{
			{Key: []byte("region"), Op: LeafPredEqString, Str: []byte("us-west")},
		},
		Project: [][]byte{[]byte("id"), []byte("amount")},
	}
	matched, supported, err := v.ExecuteLateMat(q, &sc, func(row int, vals [][]byte, missing uint64) error {
		id, ok1 := compactstream.CanonicalIntValue(vals[0])
		amt, ok2 := compactstream.CanonicalIntValue(vals[1])
		if !ok1 || !ok2 {
			t.Fatalf("row %d decode failed: %q %q", row, vals[0], vals[1])
		}
		want := id + 50
		if row == 17 {
			want += 5000
		}
		if amt != want {
			t.Fatalf("row %d: amt=%d want=%d", row, amt, want)
		}
		return nil
	})
	if err != nil || !supported || matched != rows/4 {
		t.Fatalf("VCC1 ExecuteLateMat: matched=%d want=%d supp=%v err=%v", matched, rows/4, supported, err)
	}
}

func TestZeroAllocsWarm(t *testing.T) {
	v := buildTestStripe(t, 512, false)
	var sc LateMatScratch
	q := &LeafQuery{
		Preds: []LeafPredicate{
			{Key: []byte("region"), Op: LeafPredEqString, Str: []byte("us-east")},
		},
	}
	specs := []LeafAggSpec{{Op: LeafAggCountStar}, {Op: LeafAggSumInt, Key: []byte("amount")}}
	var acc [2]LeafAggAcc
	_, _, _ = v.ExecuteLateMatAgg(q, specs, acc[:], &sc)
	if a := testing.AllocsPerRun(50, func() {
		acc = [2]LeafAggAcc{}
		_, _, _ = v.ExecuteLateMatAgg(q, specs, acc[:], &sc)
	}); a != 0 {
		t.Fatalf("ExecuteLateMatAgg: got %.2f allocs/run, want 0", a)
	}
}

func TestFailClosedEmptyAndCorrupt(t *testing.T) {
	var nilView *StripeView
	var sc LateMatScratch
	if _, supp, err := nilView.ExecuteLateMat(&LeafQuery{}, &sc, nil); err != nil || supp {
		t.Fatalf("nil stripe: supp=%v err=%v", supp, err)
	}
	var empty StripeView
	if matched, supp, err := empty.ExecuteLateMat(&LeafQuery{}, &sc, nil); err != nil || !supp || matched != 0 {
		t.Fatalf("empty stripe: matched=%d supp=%v err=%v", matched, supp, err)
	}
	if _, ok := openUnionKVWithDict([]byte{1, 2}, 4, nil); ok {
		t.Fatal("expected truncated union KV to fail closed")
	}
}

func FuzzOpenUnionKV(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{4, 0, 0, 0})
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = openUnionKVWithDict(data, 4, nil)
	})
}

func BenchmarkLateMatAgg_4096(b *testing.B) {
	v := buildTestStripe(b, 4096, false)
	var sc LateMatScratch
	q := &LeafQuery{
		Preds: []LeafPredicate{
			{Key: []byte("region"), Op: LeafPredEqString, Str: []byte("us-east")},
			{Key: []byte("amount"), Op: LeafPredRangeInt, IntLo: 20, IntHi: 80, LoIncl: true, HiIncl: true},
		},
	}
	specs := []LeafAggSpec{{Op: LeafAggCountStar}, {Op: LeafAggSumInt, Key: []byte("amount")}}
	var acc [2]LeafAggAcc
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		acc = [2]LeafAggAcc{}
		_, supp, err := v.ExecuteLateMatAgg(q, specs, acc[:], &sc)
		if err != nil || !supp {
			b.Fatalf("agg failed: supp=%v err=%v", supp, err)
		}
	}
}

func BenchmarkLateMatGroupBy_4096(b *testing.B) {
	v := buildTestStripe(b, 4096, false)
	var gs GroupByScratch
	q := &LeafQuery{}
	specs := []LeafAggSpec{{Op: LeafAggSumInt, Key: []byte("amount")}}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, supp, err := v.ExecuteLateMatGroupBy(q, LeafGroupKey{Key: []byte("region")}, specs, &gs)
		if err != nil || !supp {
			b.Fatalf("groupby failed: supp=%v err=%v", supp, err)
		}
	}
}

func ExampleStripeView_ExecuteLateMat() {
	const rows = 4
	regions := [][]byte{[]byte(`"us"`), []byte(`"eu"`), []byte(`"us"`), []byte(`"ap"`)}
	amounts := [][]byte{[]byte("10"), []byte("20"), []byte("30"), []byte("40")}
	var sc compactstream.Scratch
	var streams []byte
	streams, _ = sc.EncodeInto(regions).AppendBinary(streams)
	streams, _ = sc.EncodeInto(amounts).AppendBinary(streams)
	parts := []string{`{"region":`, `,"amount":`, `}`}
	var static []byte
	var ends [3]uint32
	for i, p := range parts {
		static = append(static, p...)
		ends[i] = uint32(len(static))
	}
	tmpl := make([]byte, 8+12+len(static))
	binary.LittleEndian.PutUint16(tmpl[0:2], 2)
	binary.LittleEndian.PutUint32(tmpl[4:8], uint32(len(static)))
	for i, e := range ends {
		binary.LittleEndian.PutUint32(tmpl[8+i*4:], e)
	}
	copy(tmpl[20:], static)
	shape := make([]byte, 16+len(tmpl)+len(streams))
	binary.LittleEndian.PutUint32(shape[0:4], rows)
	binary.LittleEndian.PutUint16(shape[4:6], 2)
	binary.LittleEndian.PutUint32(shape[8:12], uint32(len(tmpl)))
	binary.LittleEndian.PutUint32(shape[12:16], uint32(len(streams)))
	copy(shape[16:], tmpl)
	copy(shape[16+len(tmpl):], streams)
	var dir [4]byte
	binary.LittleEndian.PutUint32(dir[:], uint32(len(shape)))

	view := StripeView{Rows: rows, ShapeCount: 1, ShapeDir: dir[:], ShapeData: shape}
	var lsc LateMatScratch
	var acc [1]LeafAggAcc
	q := &LeafQuery{Preds: []LeafPredicate{{Key: []byte("region"), Op: LeafPredEqString, Str: []byte("us")}}}
	matched, ok, _ := view.ExecuteLateMatAgg(q, []LeafAggSpec{{Op: LeafAggSumInt, Key: []byte("amount")}}, acc[:], &lsc)
	fmt.Printf("ok=%v matched=%d sum=%d\n", ok, matched, acc[0].IntVal)
	// Output:
	// ok=true matched=2 sum=40
}
