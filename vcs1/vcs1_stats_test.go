package vcs1

import (
	"fmt"
	"math"
	"testing"

	"github.com/thesyncim/vibekit/crc32c"
)

func TestVCS1RoundTripAndEstimation(t *testing.T) {
	const rows = 2000
	var b VCS1Builder
	b.Reset(7, rows)
	b.Cols = make([]VCS1ColSpec, 4)
	b.Cols[0].Reset(1, VCS1KindInt64)
	b.Cols[1].Reset(2, VCS1KindFloat64)
	b.Cols[2].Reset(3, VCS1KindBool)
	b.Cols[3].Reset(4, VCS1KindString)
	for i := range rows {
		b.Cols[0].AddInt64(int64(i))
		b.Cols[1].AddFloat64(float64(i) * 0.5)
		b.Cols[2].AddBool(i%4 == 0)
		if i%10 == 0 {
			b.Cols[3].AddNull()
		} else {
			b.Cols[3].AddString(fmt.Sprintf("region-%02d", i%8))
		}
	}
	raw, err := b.AppendInto(nil)
	if err != nil {
		t.Fatalf("AppendInto: %v", err)
	}
	var v VCS1StatsView
	if err := OpenVCS1Into(raw, &v); err != nil {
		t.Fatalf("OpenVCS1Into: %v", err)
	}
	if v.Generation != 7 || v.RowCount != rows || v.ColCount != 4 {
		t.Fatalf("unexpected header: gen=%d rows=%d cols=%d", v.Generation, v.RowCount, v.ColCount)
	}
	col0, ok := v.LookupColumn(1)
	if !ok {
		t.Fatalf("missing col 1")
	}
	frac := col0.EstimateRangeFraction(VCS1OrderKeyInt64(500), VCS1OrderKeyInt64(1000), true, true)
	if frac < 0.15 || frac > 0.35 {
		t.Fatalf("unexpected int range fraction: %f", frac)
	}
	col3, ok := v.LookupColumn(4)
	if !ok {
		t.Fatalf("missing col 4")
	}
	if math.Abs(col3.NullFraction()-0.1) > 0.01 {
		t.Fatalf("unexpected null fraction: %f", col3.NullFraction())
	}
	eq := col3.EstimateEqualFraction(VCS1HashString("region-01"), VCS1OrderKeyString("region-01"))
	if eq < 0.05 || eq > 0.25 {
		t.Fatalf("unexpected str eq fraction: %f", eq)
	}
	pfx := col3.EstimatePrefixFraction("region-")
	if pfx <= 0.5 {
		t.Fatalf("unexpected prefix fraction: %f", pfx)
	}
}

func TestVCS1FailClosedCorruption(t *testing.T) {
	var b VCS1Builder
	b.Reset(1, 32)
	b.Cols = make([]VCS1ColSpec, 1)
	b.Cols[0].Reset(1, VCS1KindInt64)
	for i := range 32 {
		b.Cols[0].AddInt64(int64(i))
	}
	raw, err := b.AppendInto(nil)
	if err != nil {
		t.Fatalf("AppendInto: %v", err)
	}
	var v VCS1StatsView
	// Truncation
	if err := OpenVCS1Into(raw[:len(raw)-1], &v); err != ErrVCS1Corrupt {
		t.Fatalf("truncated: got %v want ErrVCS1Corrupt", err)
	}
	// Bit flip
	bad := append([]byte(nil), raw...)
	bad[len(bad)/2] ^= 0x01
	if err := OpenVCS1Into(bad, &v); err != ErrVCS1Corrupt {
		t.Fatalf("bitflip: got %v want ErrVCS1Corrupt", err)
	}
	// Valid CRC but bad magic
	badMagic := append([]byte(nil), raw...)
	badMagic[0] ^= 0xff
	binaryPut := badMagic[len(badMagic)-4:]
	crc := crc32c.Checksum(badMagic[:len(badMagic)-4])
	binaryPut[0], binaryPut[1], binaryPut[2], binaryPut[3] = byte(crc), byte(crc>>8), byte(crc>>16), byte(crc>>24)
	if err := OpenVCS1Into(badMagic, &v); err != ErrVCS1Corrupt {
		t.Fatalf("bad magic: got %v want ErrVCS1Corrupt", err)
	}
}

func TestVCS1ZeroAllocsWarm(t *testing.T) {
	var b VCS1Builder
	b.Reset(3, 512)
	b.Cols = make([]VCS1ColSpec, 1)
	b.Cols[0].Reset(42, VCS1KindInt64)
	for i := range 512 {
		b.Cols[0].AddInt64(int64(i * 2))
	}
	raw, err := b.AppendInto(nil)
	if err != nil {
		t.Fatalf("AppendInto: %v", err)
	}
	var v VCS1StatsView
	allocs := testing.AllocsPerRun(500, func() {
		if err := OpenVCS1Into(raw, &v); err != nil {
			t.Fatal(err)
		}
		if _, ok := v.LookupColumn(42); !ok {
			t.Fatal("missing col 42")
		}
	})
	if allocs != 0 {
		t.Fatalf("OpenVCS1Into+LookupColumn allocs = %.2f, want 0", allocs)
	}
}

func FuzzOpenVCS1Into(f *testing.F) {
	f.Add([]byte("VST1"))
	f.Add(make([]byte, 64))
	f.Fuzz(func(t *testing.T, data []byte) {
		var v VCS1StatsView
		_ = OpenVCS1Into(data, &v)
	})
}
