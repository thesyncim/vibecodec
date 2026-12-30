package structural

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/thesyncim/vibecodec/alp"
)

func TestExportedHelpersAndEdgeCases(t *testing.T) {
	// Negative-year floor division in DaysFromCivil.
	if got, want := DaysFromCivil(-1, 12, 31), int64(-719529); got != want {
		t.Fatalf("DaysFromCivil(-1,12,31) = %d, want %d", got, want)
	}
	if got := DaysFromCivil(1970, 1, 1); got != 0 {
		t.Fatalf("DaysFromCivil(1970,1,1) = %d, want 0", got)
	}

	// CountRangeU32 matches CountRangeU32Scalar across edge lengths.
	for _, rows := range []int{0, 1, 3, 4, 7, 8, 15, 16, 33, 129} {
		data := make([]byte, rows*4)
		for i := range rows {
			binary.LittleEndian.PutUint32(data[i*4:], uint32(i*5))
		}
		if got, want := CountRangeU32(data, rows, 10, 45), CountRangeU32Scalar(data, rows, 10, 45); got != want {
			t.Fatalf("rows=%d got=%d want=%d", rows, got, want)
		}
	}

	// EncodeRawOffsets round-trip via ParseRawOffsets.
	rawRows := [][]byte{[]byte("a"), []byte("bc"), []byte(""), []byte("defg")}
	offBytes := EncodeRawOffsets(nil, rawRows)
	idx, rest, err := ParseRawOffsets(offBytes, len(rawRows))
	if err != nil || len(rest) != 0 || idx.Rows() != len(rawRows) {
		t.Fatalf("ParseRawOffsets: idx=%+v rest=%d err=%v", idx, len(rest), err)
	}
	total, ok := idx.TotalBytes()
	if !ok || total != 7 {
		t.Fatalf("TotalBytes = (%d, %v), want (7, true)", total, ok)
	}

	// UUIDCaseMode / UUIDCaseBits / Raw.
	mixedUUIDs := [][]byte{
		[]byte("550e8400-e29b-41d4-a716-446655440000"),
		[]byte("550E8400-E29B-41D4-A716-446655440001"),
		[]byte("550e8400-e29b-41d4-a716-446655440002"),
	}
	var sc StructuralScratch
	enc, kind := EncodeStructuralStringsInto(nil, mixedUUIDs, &sc)
	if kind != StructuralUUID {
		t.Fatalf("kind = %s, want uuid", kind)
	}
	var col StructuralColumn
	if err := DecodeStructuralColumnAdmittedInto(&col, enc); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(col.Raw(), enc) {
		t.Fatal("Raw() mismatch")
	}
	if col.UUIDCaseMode() != 2 || len(col.UUIDCaseBits()) != 1 || col.UUIDCaseBits()[0] != 0x02 {
		t.Fatalf("UUID case metadata mode=%d bits=%x", col.UUIDCaseMode(), col.UUIDCaseBits())
	}

	// TryEncodeALP rejects quoted and mixed rows.
	var asc alp.ALPScratch
	if _, ok := TryEncodeALP(nil, [][]byte{[]byte(`"1.23"`), []byte(`"4.56"`)}, &asc); ok {
		t.Fatal("TryEncodeALP accepted quoted strings")
	}
	if _, ok := TryEncodeALP(nil, [][]byte{[]byte(`1.23`), []byte(`"4.56"`)}, &asc); ok {
		t.Fatal("TryEncodeALP accepted mixed rows")
	}

	// Zero-alloc warm DecodeStructuralColumnInto.
	allocs := testing.AllocsPerRun(50, func() {
		if err := DecodeStructuralColumnInto(&col, enc); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("DecodeStructuralColumnInto allocs = %.1f, want 0", allocs)
	}
}
