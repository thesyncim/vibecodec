package columnbatch

import (
	"encoding/binary"
	"slices"
	"sync"
	"testing"
)

func lifetimeStripe(t testing.TB, width int) []byte {
	t.Helper()
	var in Batch
	specs := make([]ColSpec, width)
	for i := range specs {
		specs[i] = ColSpec{Name: "metric", Type: TypeInt64}
	}
	in.ResetSchema(specs...)
	in.Rows = 256
	for i := range in.Cols {
		for r := range in.Rows {
			in.Cols[i].AppendInt64(int64(i + r%128))
		}
	}
	stripe, err := EncodeBatch(nil, &in)
	if err != nil {
		t.Fatal(err)
	}
	return stripe
}

func BenchmarkVerifiedStripeLifetime(b *testing.B) {
	stripe := lifetimeStripe(b, 64)
	b.Run("Cold", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			var vs VerifiedStripe
			if err := OpenVerifiedStripe(stripe, &vs); err != nil || vs.NumCols() != 64 || vs.ColType(63) != TypeInt64 {
				b.Fatal(err)
			}
		}
	})
	b.Run("Rebind", func(b *testing.B) {
		b.ReportAllocs()
		var vs VerifiedStripe
		if err := OpenVerifiedStripe(stripe, &vs); err != nil {
			b.Fatal(err)
		}
		for b.Loop() {
			if err := OpenVerifiedStripe(stripe, &vs); err != nil || vs.NumCols() != 64 || vs.ColType(63) != TypeInt64 {
				b.Fatal(err)
			}
		}
	})
	b.Run("ManyAggregates", func(b *testing.B) {
		b.ReportAllocs()
		var sc CompressedOpScratch
		var dst TimeBucketDictResult
		var specs [20]TimeBucketAggSpec
		for i := range specs {
			specs[i] = TimeBucketAggSpec{Col: i + 1, Op: TimeBucketAggCountCol}
		}
		run := func() {
			ok, err := AggregateEncodedTimeBucketDict(stripe, 0, 32, false, -1, specs[:], nil, false, &dst, &sc)
			if err != nil || !ok || len(dst.Keys) != 4 {
				b.Fatalf("handled=%v buckets=%d err=%v", ok, len(dst.Keys), err)
			}
		}
		run()
		for b.Loop() {
			run()
		}
	})
}

func BenchmarkColdRangePredicate(b *testing.B) {
	const rows = MaxBatchRows
	var c Column
	var values [rows]int64
	for i := range values {
		values[i] = int64(i * 397 % 4096)
	}
	forPayload := make([]byte, 10)
	forPayload[1] = 12
	forPayload = c.packFORInt64(forPayload, values[:], 0, 0, 12)
	vs := buildBenchStripe(TypeInt64, rows, EncDeltaFOR, forPayload)
	dst := make([]uint32, 0, rows)
	b.ReportAllocs()
	for b.Loop() {
		got, ok, err := FilterEncodedInt64Range(vs, 0, 100, 399, true, true, dst, nil)
		if !ok || err != nil || len(got) != 300 {
			b.Fatalf("handled=%v found=%d err=%v", ok, len(got), err)
		}
	}
}

func TestVerifiedStripeLifetime(t *testing.T) {
	stripe := lifetimeStripe(t, 64)
	short := buildBenchStripe(TypeBool, 1, EncConst, []byte{1})
	bad := slices.Clone(stripe)
	bad[len(bad)-1] ^= 1
	var vs VerifiedStripe
	if a := testing.AllocsPerRun(25, func() {
		if err := OpenVerifiedStripe(stripe, &vs); err != nil {
			t.Fatal(err)
		}
		_, _, _, _, data, ok := vs.ColLayout(3)
		if !ok || cap(data) != len(data) || cap(vs.SourceBytes()) != len(stripe) {
			t.Fatal("unclipped borrowed span")
		}
		if err := OpenVerifiedStripe(bad, &vs); err != ErrBadCRC || vs.SourceBytes() != nil || vs.NumCols() != 0 || vs.Rows() != 0 {
			t.Fatalf("failed bind retained a stripe: %v", err)
		}
	}); a != 0 {
		t.Fatalf("cold stripe bind: %v allocations", a)
	}
	if err := OpenVerifiedStripe(stripe, &vs); err != nil {
		t.Fatal(err)
	}
	copyOfView := vs
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 100 {
			if copyOfView.ColType(0) != TypeInt64 || copyOfView.NumCols() != 64 {
				t.Error("rebind mutated another handle")
				return
			}
		}
	})
	for range 100 {
		if err := OpenVerifiedStripe(short, &vs); err != nil || vs.ColType(0) != TypeBool {
			t.Fatal(err)
		}
		vs.Clear()
	}
	wg.Wait()
}

func TestColdPackedRangeWindow(t *testing.T) {
	const rows = 2*filterWindowRows + 13
	var vals [rows]int64
	var codes [rows]uint32
	nulls := make([]byte, NullWords(rows)*8)
	var want []uint32
	for i := range vals {
		vals[i] = int64(i % 31)
		codes[i] = uint32(vals[i])
		if i%13 == 0 {
			nulls[i/8] |= 1 << (i % 8)
		} else if vals[i] >= 5 && vals[i] <= 23 {
			want = append(want, uint32(i))
		}
	}
	var col Column
	payload := append(slices.Clone(nulls), 0, 5)
	payload = binary.LittleEndian.AppendUint64(payload, 0)
	payload = col.packFORInt64(payload, vals[:], 0, 0, 5)
	stripe := buildCraftedStripe(rows, craftedCol{name: "i", colType: TypeInt64, enc: EncDeltaFOR, payload: payload})
	ci := stripeColInfo{rows: rows, hasNulls: true, nullData: nulls}
	packed := packUint32(nil, codes[:], 5)
	dst := make([]uint32, 0, rows)
	if a := testing.AllocsPerRun(25, func() {
		got, ok, err := FilterEncodedInt64Range(stripe, 0, 5, 23, true, true, dst, nil)
		if err != nil || !ok || !slices.Equal(got, want) {
			t.Fatalf("FOR range: handled=%v err=%v rows=%d", ok, err, len(got))
		}
		got, err = ci.filterPackedCodes(packed, 5, 31, 5, 23, dst, nil)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("dictionary range: err=%v rows=%d", err, len(got))
		}
	}); a != 0 {
		t.Fatalf("cold predicate: %v allocations", a)
	}
}

func TestTimeBucketScratchReuse(t *testing.T) {
	stripe := lifetimeStripe(t, 24)
	var specs [20]TimeBucketAggSpec
	for i := range specs {
		specs[i] = TimeBucketAggSpec{Col: i + 1, Op: TimeBucketAggCountCol}
	}
	var sc CompressedOpScratch
	var dst TimeBucketDictResult
	if a := testing.AllocsPerRun(25, func() {
		ok, err := AggregateEncodedTimeBucketDict(stripe, 0, 32, false, -1, specs[:], nil, false, &dst, &sc)
		if !ok || err != nil || len(dst.Keys) != 4 || len(dst.Aggs) != 80 || dst.Aggs[79].Count != 64 {
			t.Fatalf("many aggregates: handled=%v err=%v", ok, err)
		}
		for _, ci := range dst.aggCols {
			if ci.data != nil || ci.nullData != nil {
				t.Fatal("retained stripe")
			}
		}
	}); a != 0 {
		t.Fatalf("many aggregates: %v allocations", a)
	}
	payload := make([]byte, 10)
	payload[1] = 8
	for i := range 256 {
		payload = append(payload, byte(i%128))
	}
	stripe = buildBenchStripe(TypeInt64, 256, EncDeltaFOR, payload)
	var buckets []TimeBucketCount
	for range 3 {
		var ok bool
		var err error
		buckets, ok, err = AggregateEncodedTimeBuckets(stripe, 0, 1, buckets, &sc)
		if !ok || err != nil || len(buckets) != 128 || buckets[0].Count != 2 {
			t.Fatalf("bucket reuse: handled=%v err=%v len=%d", ok, err, len(buckets))
		}
	}
}
