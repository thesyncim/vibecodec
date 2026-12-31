package compactstream_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strconv"
	"testing"

	"github.com/thesyncim/vibecodec/compactstream"
	"github.com/thesyncim/vibedb-corpus/zonemap"
)

func makeStreamBytes(t *testing.T, enc compactstream.Encoding) []byte {
	t.Helper()
	raw, err := enc.AppendBinary(nil)
	if err != nil {
		t.Fatalf("AppendBinary: %v", err)
	}
	return raw
}

func assertRoundTrip(t *testing.T, name string, values [][]byte) {
	t.Helper()
	var sc compactstream.Scratch
	enc := sc.EncodeInto(values)
	raw := makeStreamBytes(t, enc)

	view, err := compactstream.Open(raw)
	if err != nil {
		t.Fatalf("%s: Open failed (kind=%d): %v", name, enc.Kind(), err)
	}
	if view.Count() != len(values) {
		t.Fatalf("%s: count=%d want %d", name, view.Count(), len(values))
	}
	if view.Encoded() != len(raw) {
		t.Fatalf("%s: encoded=%d want %d", name, view.Encoded(), len(raw))
	}
	var buf []byte
	for i, want := range values {
		var ok bool
		buf, ok = view.AppendValue(buf[:0], i)
		if !ok {
			t.Fatalf("%s: AppendValue(%d) failed (kind=%d)", name, i, view.Kind())
		}
		if !bytes.Equal(buf, want) {
			t.Fatalf("%s: row %d = %q, want %q (kind=%d)", name, i, buf, want, view.Kind())
		}
	}
	// Check admitted path agrees with Open.
	adm, ok := compactstream.Admitted(raw)
	if !ok || adm.Kind() != view.Kind() || adm.Count() != view.Count() {
		t.Fatalf("%s: Admitted mismatch", name)
	}
}

func TestRoundTripAllEncodings(t *testing.T) {
	const n = 256

	// Monotonic integers (Delta / DeltaPack / FOR).
	ints := make([][]byte, n)
	for i := range n {
		ints[i] = strconv.AppendInt(nil, int64(1000+i*3), 10)
	}
	assertRoundTrip(t, "monotonic_ints", ints)

	// Random-ish bounded integers (FOR).
	forInts := make([][]byte, n)
	for i := range n {
		forInts[i] = strconv.AppendInt(nil, int64(5000+(i*37)%128), 10)
	}
	assertRoundTrip(t, "bounded_ints", forInts)

	// Low-cardinality dictionary strings.
	dict := make([][]byte, n)
	choices := [][]byte{[]byte(`"us-east-1"`), []byte(`"us-west-2"`), []byte(`"eu-central-1"`), []byte(`"ap-south-1"`)}
	for i := range n {
		dict[i] = choices[i%len(choices)]
	}
	assertRoundTrip(t, "dict_strings", dict)

	// Front-coded / prefix integers.
	prefix := make([][]byte, n)
	for i := range n {
		prefix[i] = []byte(fmt.Sprintf(`"user-%06d"`, i))
	}
	assertRoundTrip(t, "prefix_ints", prefix)

	// Dates (YYYY-MM-DD).
	dates := make([][]byte, n)
	for i := range n {
		dates[i] = compactstream.AppendCompactDate(nil, int32(compactstream.DaysBeforeYear(2024)+i))
	}
	assertRoundTrip(t, "dates", dates)

	// Structural timestamps.
	ts := make([][]byte, n)
	for i := range n {
		ts[i] = []byte(fmt.Sprintf(`"2025-01-%02dT%02d:%02d:00Z"`, 1+(i/24)%28, i%24, (i*7)%60))
	}
	assertRoundTrip(t, "timestamps", ts)

	// Structural UUIDs.
	uuids := make([][]byte, n)
	for i := range n {
		uuids[i] = []byte(fmt.Sprintf(`"550e8400-e29b-41d4-a716-44665544%04x"`, i))
	}
	assertRoundTrip(t, "uuids", uuids)

	// Structural IPv4.
	ips := make([][]byte, n)
	for i := range n {
		ips[i] = []byte(fmt.Sprintf(`"10.0.%d.%d"`, i/256, i%256))
	}
	assertRoundTrip(t, "ipv4", ips)
}

func TestIntegerScansAndIntervals(t *testing.T) {
	const n = 512
	vals := make([][]byte, n)
	for i := range n {
		vals[i] = strconv.AppendInt(nil, int64(100+(i*17)%64), 10)
	}
	var sc compactstream.Scratch
	raw := makeStreamBytes(t, sc.EncodeInto(vals))
	view, err := compactstream.Open(raw)
	if err != nil {
		t.Fatal(err)
	}

	wantEq, wantLT := 0, 0
	for i := range n {
		x := int64(100 + (i*17)%64)
		if x == 120 {
			wantEq++
		}
		if x < 130 {
			wantLT++
		}
	}
	if got, ok := view.IntegerEqual(120); !ok || got != wantEq {
		t.Fatalf("IntegerEqual(120) = (%d,%v), want (%d,true)", got, ok, wantEq)
	}
	if got, ok := view.IntegerOrdered(130, zonemap.UnifiedIntegerLess); !ok || got != wantLT {
		t.Fatalf("IntegerOrdered(<130) = (%d,%v), want (%d,true)", got, ok, wantLT)
	}
	wantBetween := 0
	for i := range n {
		x := int64(100 + (i*17)%64)
		if x >= 110 && x < 140 {
			wantBetween++
		}
	}
	if got, ok := view.IntegerInterval(compactstream.UnifiedIntegerInterval{Lower: 110, Upper: 140}); !ok || got != wantBetween {
		t.Fatalf("IntegerInterval([110,140)) = (%d,%v), want (%d,true)", got, ok, wantBetween)
	}
}

func TestVCC1CrossDeltaAndCrossFD(t *testing.T) {
	const n = 128
	colA := make([][]byte, n)
	colB := make([][]byte, n)
	catA := make([][]byte, n)
	catB := make([][]byte, n)
	regions := [][]byte{[]byte(`"us-east"`), []byte(`"us-west"`), []byte(`"eu-west"`), []byte(`"ap-east"`)}
	countries := [][]byte{[]byte(`"US"`), []byte(`"US"`), []byte(`"DE"`), []byte(`"JP"`)}

	for i := range n {
		// Non-linear pseudorandom base so FOR is used and CrossDelta wins clearly.
		a := int64(10_000 + ((i * 2654435761) % 999983))
		b := a + 30
		if i == 50 {
			b += 99999 // outlier exception
		}
		colA[i] = strconv.AppendInt(nil, a, 10)
		colB[i] = strconv.AppendInt(nil, b, 10)
		k := i % 4
		catA[i] = regions[k]
		catB[i] = countries[k]
	}

	var sc compactstream.Scratch
	var vcc compactstream.VCCShapeScratch
	vcc.Reset()

	encA := sc.EncodeInto(colA)
	encA, _ = vcc.MaybeEncodeShapeVCC1(0, encA)
	rawA := makeStreamBytes(t, encA)
	encB := sc.EncodeInto(colB)
	encB, usedDelta := vcc.MaybeEncodeShapeVCC1(1, encB)
	if !usedDelta || encB.Kind() != compactstream.KindCrossDelta {
		t.Fatalf("expected CrossDelta, got used=%v kind=%d", usedDelta, encB.Kind())
	}

	rawB := makeStreamBytes(t, encB)
	vA, err := compactstream.Open(rawA)
	if err != nil {
		t.Fatal(err)
	}
	vB, err := compactstream.Open(rawB)
	if err != nil {
		t.Fatal(err)
	}
	if !vB.ValidateCrossDeltaRef(1, &vA) {
		t.Fatal("ValidateCrossDeltaRef failed")
	}
	var buf []byte
	for i := range n {
		refVal, ok := vA.VCCIntAt(i)
		if !ok {
			t.Fatalf("VCCIntAt(%d) failed", i)
		}
		buf, ok = vB.AppendCrossDeltaAt(buf[:0], i, refVal)
		if !ok || !bytes.Equal(buf, colB[i]) {
			t.Fatalf("row %d: got %q (%v), want %q", i, buf, ok, colB[i])
		}
	}

	// CrossFD check.
	vcc.Reset()
	encCA := sc.EncodeInto(catA)
	encCA, _ = vcc.MaybeEncodeShapeVCC1(0, encCA)
	rawCA := makeStreamBytes(t, encCA)
	encCB := sc.EncodeInto(catB)
	encCB, usedFD := vcc.MaybeEncodeShapeVCC1(1, encCB)
	if !usedFD || encCB.Kind() != compactstream.KindCrossFD {
		t.Fatalf("expected CrossFD, got used=%v kind=%d", usedFD, encCB.Kind())
	}
	vCA, err := compactstream.Open(rawCA)
	if err != nil {
		t.Fatal(err)
	}
	vCB, err := compactstream.Open(makeStreamBytes(t, encCB))
	if err != nil {
		t.Fatal(err)
	}
	if !vCB.ValidateCrossFDRef(1, &vCA) {
		t.Fatal("ValidateCrossFDRef failed")
	}
	for i := range n {
		refID, ok := vCA.VCCDictIDAt(i)
		if !ok {
			t.Fatalf("VCCDictIDAt(%d) failed", i)
		}
		buf, ok = vCB.AppendCrossFDAt(buf[:0], i, refID)
		if !ok || !bytes.Equal(buf, catB[i]) {
			t.Fatalf("CrossFD row %d: got %q (%v), want %q", i, buf, ok, catB[i])
		}
	}
}

func TestCorruptFailClosed(t *testing.T) {
	for _, bad := range [][]byte{
		nil,
		{},
		{1, 2, 3},
		bytes.Repeat([]byte{0xff}, 16),
	} {
		if _, err := compactstream.Open(bad); !errors.Is(err, compactstream.ErrCorrupt) {
			t.Fatalf("Open(%x) = %v, want ErrCorrupt", bad, err)
		}
	}

	// Oversized row counts (including 32-bit negative wrap 0xFFFFFFFF) fail closed.
	for _, count := range []uint32{compactstream.MaxStripeRows + 1, math.MaxUint32} {
		var hdr [12 + 8]byte
		hdr[0] = compactstream.KindFOR
		hdr[1] = 0
		binary.LittleEndian.PutUint32(hdr[4:8], count)
		binary.LittleEndian.PutUint16(hdr[10:12], 8)
		if _, err := compactstream.Open(hdr[:]); !errors.Is(err, compactstream.ErrCorrupt) {
			t.Fatalf("Open(count=%d) = %v, want ErrCorrupt", count, err)
		}
	}
}

func TestCountIntegerEqualWrappedFOR(t *testing.T) {
	// width=4, base=MaxInt64-5: delta=10 wraps to MinInt64+4.
	base := int64(math.MaxInt64 - 5)
	var raw [12 + 8 + 2]byte
	raw[0] = compactstream.KindFOR
	raw[1] = 4
	binary.LittleEndian.PutUint32(raw[4:8], 4)
	binary.LittleEndian.PutUint16(raw[10:12], 10)
	binary.LittleEndian.PutUint64(raw[12:20], uint64(base))
	// Deltas: 0, 10, 10, 5 packed 4-bit little-endian.
	raw[20] = 0 | (10 << 4)
	raw[21] = 10 | (5 << 4)

	v, err := compactstream.Open(raw[:])
	if err != nil {
		t.Fatalf("Open wrapped FOR: %v", err)
	}
	for _, tc := range []struct {
		needle int64
		want   int
	}{
		{base, 1},
		{int64(uint64(base) + 5), 1},
		{int64(uint64(base) + 10), 2}, // wrapped negative value (< base)
		{int64(uint64(base) + 15), 0},
		{0, 0},
	} {
		got, ok := v.IntegerEqual(tc.needle)
		if !ok || got != tc.want {
			t.Fatalf("IntegerEqual(%d) = (%d, %v), want (%d, true)", tc.needle, got, ok, tc.want)
		}
	}
}

func TestZeroAllocsWarm(t *testing.T) {
	vals := make([][]byte, 256)
	for i := range vals {
		vals[i] = strconv.AppendInt(nil, int64(42+(i*7)%32), 10)
	}
	var sc compactstream.Scratch
	raw := makeStreamBytes(t, sc.EncodeInto(vals))
	view, err := compactstream.Open(raw)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 0, 64)
	if a := testing.AllocsPerRun(50, func() {
		_, _ = compactstream.Open(raw)
	}); a != 0 {
		t.Fatalf("Open: got %.2f allocs/run, want 0", a)
	}
	if a := testing.AllocsPerRun(50, func() {
		buf, _ = view.AppendValue(buf[:0], 17)
	}); a != 0 {
		t.Fatalf("AppendValue: got %.2f allocs/run, want 0", a)
	}
}

func FuzzOpenStream(f *testing.F) {
	vals := [][]byte{[]byte("10"), []byte("11"), []byte("12"), []byte("13")}
	var sc compactstream.Scratch
	seed, _ := sc.EncodeInto(vals).AppendBinary(nil)
	f.Add(seed)
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		v, err := compactstream.Open(data)
		if err != nil {
			return
		}
		var buf []byte
		if v.Count() > 0 && v.Kind() != compactstream.KindCrossDelta && v.Kind() != compactstream.KindCrossFD {
			_, _ = v.AppendValue(buf[:0], 0)
			_, _ = v.AppendValue(buf[:0], v.Count()-1)
		}
	})
}

func BenchmarkEncode_4096_Ints(b *testing.B) {
	vals := make([][]byte, 4096)
	for i := range vals {
		vals[i] = strconv.AppendInt(nil, int64(1_000_000+i*13), 10)
	}
	var sc compactstream.Scratch
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = sc.EncodeInto(vals)
	}
}

func BenchmarkIntegerEqual_4096(b *testing.B) {
	vals := make([][]byte, 4096)
	for i := range vals {
		vals[i] = strconv.AppendInt(nil, int64(1000+(i*2654435761)%4096), 10)
	}
	var sc compactstream.Scratch
	raw, err := sc.EncodeInto(vals).AppendBinary(nil)
	if err != nil {
		b.Fatal(err)
	}
	view, err := compactstream.Open(raw)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, ok := view.IntegerEqual(1200); !ok {
			b.Fatalf("unsupported kind=%d", view.Kind())
		}
	}
}

func BenchmarkDecodeAll_4096_Ints(b *testing.B) {
	vals := make([][]byte, 4096)
	for i := range vals {
		vals[i] = strconv.AppendInt(nil, int64(100+(i*17)%64), 10)
	}
	var sc compactstream.Scratch
	raw, err := sc.EncodeInto(vals).AppendBinary(nil)
	if err != nil {
		b.Fatal(err)
	}
	view, err := compactstream.Open(raw)
	if err != nil {
		b.Fatal(err)
	}
	buf := make([]byte, 0, 32)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		for i := range 4096 {
			var ok bool
			buf, ok = view.AppendValue(buf[:0], i)
			if !ok {
				b.Fatal("decode failed")
			}
		}
	}
}
