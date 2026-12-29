package alp

import (
	"bytes"
	"math"
	"testing"
)

func TestAccessorsDecimalFORAndDelta(t *testing.T) {
	if HeaderLen != 16 {
		t.Fatalf("HeaderLen = %d, want 16", HeaderLen)
	}

	// Nil safety.
	var nilScratch *ALPScratch
	if got := nilScratch.RetainedBytes(); got != 0 {
		t.Fatalf("nil ALPScratch.RetainedBytes = %d, want 0", got)
	}
	var nilView *ALPView
	if nilView.Width() != 0 || nilView.Base() != 0 || nilView.DeltaBase() != 0 ||
		nilView.MinVal() != 0 || nilView.MaxVal() != 0 || nilView.Packed() != nil ||
		nilView.ExcPosAt(0) != math.MaxUint32 || nilView.ExcLenAt(0) != 0 ||
		nilView.FindExcIndex(0) != -1 {
		t.Fatal("nil ALPView accessor did not return zero/sentinel values")
	}

	// Decimal FOR with exceptions (scientific notation and "-0.00").
	rows := make([][]byte, 64)
	for i := range rows {
		switch i {
		case 5:
			rows[i] = []byte("1.25e+02")
		case 31:
			rows[i] = []byte("-0.00")
		default:
			rows[i] = FormatCanonicalDecimal(nil, int64(1000+i*17), 2)
		}
	}
	var sc ALPScratch
	enc, mode := EncodeALPDecimalStringsInto(nil, rows, true, &sc)
	if mode != ALPModeDecimalFOR {
		t.Fatalf("mode = %v, want ALPModeDecimalFOR", mode)
	}
	if sc.RetainedBytes() <= 0 {
		t.Fatalf("RetainedBytes = %d, want > 0 after encode", sc.RetainedBytes())
	}

	var v ALPView
	rest, err := OpenALP(enc, &v)
	if err != nil || len(rest) != 0 {
		t.Fatalf("OpenALP: rest=%d err=%v", len(rest), err)
	}
	if v.Mode() != ALPModeDecimalFOR || v.Rows() != len(rows) || v.Scale() != 2 {
		t.Fatalf("unexpected metadata: mode=%v rows=%d scale=%d", v.Mode(), v.Rows(), v.Scale())
	}
	if v.MinVal() > v.MaxVal() || len(v.Packed()) == 0 {
		t.Fatalf("unexpected range/packed: min=%d max=%d packed=%d", v.MinVal(), v.MaxVal(), len(v.Packed()))
	}
	if v.Base() != v.MinVal() || v.DeltaBase() != 0 {
		t.Fatalf("unexpected bases: base=%d dBase=%d min=%d", v.Base(), v.DeltaBase(), v.MinVal())
	}
	if v.Exceptions() != 2 {
		t.Fatalf("Exceptions = %d, want 2", v.Exceptions())
	}
	if v.ExcPosAt(0) != 5 || v.ExcLenAt(0) != uint16(len("1.25e+02")) {
		t.Fatalf("exc[0] = pos:%d len:%d", v.ExcPosAt(0), v.ExcLenAt(0))
	}
	if v.ExcPosAt(1) != 31 || v.ExcLenAt(1) != uint16(len("-0.00")) {
		t.Fatalf("exc[1] = pos:%d len:%d", v.ExcPosAt(1), v.ExcLenAt(1))
	}
	if v.ExcPosAt(-1) != math.MaxUint32 || v.ExcPosAt(2) != math.MaxUint32 ||
		v.ExcLenAt(-1) != 0 || v.ExcLenAt(2) != 0 {
		t.Fatal("out-of-range exception accessors did not return sentinels")
	}
	if v.FindExcIndex(5) != 0 || v.FindExcIndex(31) != 1 || v.FindExcIndex(6) != -1 {
		t.Fatal("FindExcIndex mismatch")
	}

	// CountALPDecimalRange must match FilterALPDecimalRangeInto across bounds.
	for _, tc := range []struct {
		lo, hi         ALPDecimal
		loIncl, hiIncl bool
	}{
		{ALPDecimal{0, 2}, ALPDecimal{1500, 2}, true, true},
		{ALPDecimal{1000, 2}, ALPDecimal{1000, 2}, true, true},
		{ALPDecimal{1000, 2}, ALPDecimal{1000, 2}, false, true},
		{ALPDecimal{-1, 0}, ALPDecimal{0, 0}, true, true},
		{ALPDecimal{100, 0}, ALPDecimal{200, 0}, true, true},
		{ALPDecimal{50000, 2}, ALPDecimal{60000, 2}, true, true},
	} {
		cnt, err := v.CountALPDecimalRange(tc.lo, tc.hi, tc.loIncl, tc.hiIncl)
		if err != nil {
			t.Fatalf("CountALPDecimalRange: %v", err)
		}
		hits, err := v.FilterALPDecimalRangeInto(nil, tc.lo, tc.hi, tc.loIncl, tc.hiIncl)
		if err != nil {
			t.Fatalf("FilterALPDecimalRangeInto: %v", err)
		}
		if cnt != len(hits) {
			t.Fatalf("range [%+v,%+v] (%v,%v): count=%d filter=%d", tc.lo, tc.hi, tc.loIncl, tc.hiIncl, cnt, len(hits))
		}
	}

	// Warm zero-alloc check for CountALPDecimalRange and FormatCanonicalDecimal.
	lo, hi := ALPDecimal{1000, 2}, ALPDecimal{1500, 2}
	if allocs := testing.AllocsPerRun(100, func() {
		if _, err := v.CountALPDecimalRange(lo, hi, true, true); err != nil {
			panic(err)
		}
	}); allocs != 0 {
		t.Fatalf("CountALPDecimalRange allocated %v allocs/op, want 0", allocs)
	}
	var fmtBuf [32]byte
	if got := FormatCanonicalDecimal(fmtBuf[:0], -42, 3); !bytes.Equal(got, []byte("-0.042")) {
		t.Fatalf("FormatCanonicalDecimal(-42, 3) = %q, want -0.042", got)
	}
	if allocs := testing.AllocsPerRun(100, func() {
		_ = FormatCanonicalDecimal(fmtBuf[:0], -1234567, 4)
	}); allocs != 0 {
		t.Fatalf("FormatCanonicalDecimal allocated %v allocs/op, want 0", allocs)
	}
}

func TestAccessorsDecimalDeltaAndCountRangeInt64(t *testing.T) {
	rows := make([][]byte, 128)
	m := int64(20_000)
	for i := range rows {
		m += int64(1 + (i % 5))
		rows[i] = FormatCanonicalDecimal(nil, m, 3)
	}
	var sc ALPScratch
	enc, mode := EncodeALPDecimalStringsInto(nil, rows, false, &sc)
	if mode != ALPModeDecimalDelta {
		t.Fatalf("mode = %v, want ALPModeDecimalDelta", mode)
	}
	var v ALPView
	if _, err := OpenALP(enc, &v); err != nil {
		t.Fatal(err)
	}
	if v.DeltaBase() <= 0 || v.Width() >= 64 || len(v.Packed()) == 0 {
		t.Fatalf("unexpected delta metadata: dBase=%d width=%d packed=%d", v.DeltaBase(), v.Width(), len(v.Packed()))
	}
	cnt, err := v.CountALPDecimalRange(ALPDecimal{20010, 3}, ALPDecimal{20100, 3}, true, false)
	if err != nil {
		t.Fatal(err)
	}
	hits, err := v.FilterALPDecimalRangeInto(nil, ALPDecimal{20010, 3}, ALPDecimal{20100, 3}, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if cnt != len(hits) {
		t.Fatalf("delta count=%d != filter=%d", cnt, len(hits))
	}

	// CountRangeInt64 parity with scalar implementation across sizes.
	vals := make([]int64, 130)
	for i := range vals {
		vals[i] = int64(i*7 - 400)
	}
	lo, hi := int64(-100), int64(150)
	loU := uint64(lo)
	span := uint64(hi) - loU
	for _, n := range []int{0, 1, 7, 8, 15, 16, 64, 130} {
		got := CountRangeInt64(vals[:n], loU, span)
		want := alpCountRangeInt64Scalar(vals[:n], loU, span)
		if got != want {
			t.Fatalf("CountRangeInt64 n=%d: got=%d want=%d", n, got, want)
		}
	}
}
