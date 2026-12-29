package structural

import (
	"encoding/binary"
	"fmt"
	"testing"
)

func TestCountRangeU32AndScratchLifecycle(t *testing.T) {
	for _, rows := range []int{0, 1, 7, 8, 15, 16, 17, 63, 128} {
		data := make([]byte, rows*4)
		for i := range rows {
			binary.LittleEndian.PutUint32(data[i*4:], uint32(i*3))
		}
		for _, r := range [][2]uint32{{0, 0}, {0, 10}, {10, 50}, {100, 300}, {500, 600}} {
			got := CountRangeU32(data, rows, r[0], r[1])
			want := countStructuralRangeU32Scalar(data, rows, r[0], r[1])
			if got != want {
				t.Fatalf("rows=%d range=[%d,%d] got=%d want=%d", rows, r[0], r[1], got, want)
			}
		}
	}

	var sc StructuralScratch
	_, _ = EncodeStructuralStringsInto(nil, [][]byte{[]byte("alpha"), []byte("beta")}, &sc)
	sc.ClearBorrowed()
	if sc.RetainedBytes() < 0 {
		t.Fatal("negative RetainedBytes")
	}
	var nilSc *StructuralScratch
	nilSc.ClearBorrowed()
	if nilSc.RetainedBytes() != 0 {
		t.Fatal("nil RetainedBytes != 0")
	}
}

func ExampleCountRangeU32() {
	data := make([]byte, 8*4)
	for i := range 8 {
		binary.LittleEndian.PutUint32(data[i*4:], uint32(i*10))
	}
	fmt.Println(CountRangeU32(data, 8, 20, 50))
	// Output:
	// 4
}

func TestStructuralParityExports(t *testing.T) {
	if Magic0 != 'V' || Magic1 != 'S' || Version != 1 || MaxRows != 1<<24 {
		t.Fatalf("unexpected header constants: %q %q %d %d", Magic0, Magic1, Version, MaxRows)
	}
	hdr := AppendHeader(nil, StructuralRaw, 3)
	if !HasHeader(hdr) || HasHeader(hdr[:2]) {
		t.Fatalf("HasHeader mismatch on %x", hdr)
	}

	var uuidBytes [16]byte
	const uuidStr = "550e8400-e29b-41d4-a716-446655440000"
	upper, ok := ParseUUIDStrict(uuidBytes[:], []byte(uuidStr))
	if !ok || upper {
		t.Fatalf("ParseUUIDStrict failed: upper=%v ok=%v", upper, ok)
	}
	if got := string(FormatUUID(nil, uuidBytes[:], false)); got != uuidStr {
		t.Fatalf("FormatUUID = %q, want %q", got, uuidStr)
	}
	if addr, ok := ParseIPStrict([]byte("10.20.30.40")); !ok || addr.String() != "10.20.30.40" {
		t.Fatalf("ParseIPStrict(v4) = (%v, %v)", addr, ok)
	}
	if addr, ok := ParseIPStrict([]byte("2001:db8::1")); !ok || addr.String() != "2001:db8::1" {
		t.Fatalf("ParseIPStrict(v6) = (%v, %v)", addr, ok)
	}
	if _, ok := ParseIPStrict([]byte("::ffff:10.0.0.1")); ok {
		t.Fatal("ParseIPStrict accepted IPv4-mapped IPv6")
	}

	if TimestampUnitScale(0) != 1_000_000_000 || TimestampUnitScale(3) != 1_000_000 ||
		TimestampUnitScale(6) != 1_000 || TimestampUnitScale(9) != 1 {
		t.Fatal("TimestampUnitScale mismatch")
	}
	if !IsLeapYear(2024) || IsLeapYear(2025) || DaysInMonth(2024, 2) != 29 || DaysInMonth(2025, 2) != 28 {
		t.Fatal("calendar helper mismatch")
	}
	if DaysFromCivil(1970, 1, 1) != 0 || DaysFromCivil(1970, 1, 2) != 1 {
		t.Fatal("DaysFromCivil mismatch")
	}

	var sc StructuralScratch
	sc.SetRawBuf(make([]byte, 0, 64))
	if cap(sc.RawBuf()) < 64 {
		t.Fatal("SetRawBuf/RawBuf lost capacity")
	}

	tsRows := make([][]byte, 64)
	for i := range tsRows {
		tsRows[i] = []byte(fmt.Sprintf("2026-06-15T12:%02d:%02dZ", i/60, i%60))
	}
	if _, kind := EncodeBestInto(nil, tsRows, 8, &sc); kind != StructuralRaw {
		t.Fatalf("EncodeBestInto tight limit = %s, want raw", kind)
	}
	enc, kind := EncodeBestInto(nil, tsRows, 4096, &sc)
	if kind != StructuralTimestamp {
		t.Fatalf("EncodeBestInto = %s, want timestamp", kind)
	}
	col, err := DecodeStructuralColumn(enc)
	if err != nil {
		t.Fatalf("DecodeStructuralColumn: %v", err)
	}
	if n, ok := col.RowLen(0); !ok || n != len(tsRows[0]) {
		t.Fatalf("RowLen(0) = (%d, %v), want (%d, true)", n, ok, len(tsRows[0]))
	}
	if col.TimestampMinDelta() != 0 || col.TimestampMaxDelta() == 0 {
		t.Fatalf("unexpected delta bounds: min=%d max=%d", col.TimestampMinDelta(), col.TimestampMaxDelta())
	}

	rawEnc, rawKind := EncodeStructuralStringsInto(nil, [][]byte{[]byte("a"), []byte("bb")}, &sc)
	if rawKind != StructuralRaw {
		t.Fatalf("raw kind = %s", rawKind)
	}
	rawCol, err := DecodeStructuralColumn(rawEnc)
	if err != nil {
		t.Fatal(err)
	}
	if rawCol.RawOffsets().Rows() != 2 || len(rawCol.RawData()) != 3 {
		t.Fatalf("RawOffsets/RawData mismatch: rows=%d dataLen=%d", rawCol.RawOffsets().Rows(), len(rawCol.RawData()))
	}

	fsstRows := make([][]byte, 128)
	for i := range fsstRows {
		fsstRows[i] = []byte(fmt.Sprintf("https://api.example.com/v1/tenants/%02d/items/%04d", i%8, i))
	}
	fsstEnc, fsstKind := EncodeStructuralStringsInto(nil, fsstRows, &sc)
	if fsstKind != StructuralFSST {
		t.Fatalf("fsst kind = %s", fsstKind)
	}
	fsstCol, err := DecodeStructuralColumn(fsstEnc)
	if err != nil {
		t.Fatal(err)
	}
	if fsstCol.FSST() == nil || fsstCol.FSST().SymCount() == 0 {
		t.Fatal("FSST() returned empty decoder")
	}
}

func ExampleFormatUUID() {
	var raw [16]byte
	_, _ = ParseUUIDStrict(raw[:], []byte("550e8400-e29b-41d4-a716-446655440000"))
	fmt.Println(string(FormatUUID(nil, raw[:], true)))
	// Output:
	// 550E8400-E29B-41D4-A716-446655440000
}

func FuzzParseIPStrict(f *testing.F) {
	f.Add([]byte("127.0.0.1"))
	f.Add([]byte("2001:db8::1"))
	f.Add([]byte("::ffff:10.0.0.1"))
	f.Fuzz(func(t *testing.T, data []byte) {
		addr, ok := ParseIPStrict(data)
		if ok && addr.Is4In6() {
			t.Fatalf("accepted IPv4-mapped IPv6 %q", data)
		}
	})
}
