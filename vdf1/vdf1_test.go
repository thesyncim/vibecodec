package vdf1

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/thesyncim/vibekit/crc32c"
)

func TestFuncDepParityAndExceptions(t *testing.T) {
	rng := rand.New(rand.NewPCG(31, 41))
	const rows = 4096
	countries := []string{"BR", "DE", "FR", "GB", "JP", "US"}
	currencies := []string{"BRL", "EUR", "EUR", "GBP", "JPY", "USD"}
	codesA := make([]uint32, rows)
	curVals := make([][]byte, rows)
	curValid := make([]bool, rows)

	for i := range rows {
		if i%37 == 0 {
			codesA[i] = NullCode
			if i%74 == 0 {
				curVals[i] = []byte("USD")
				curValid[i] = true
			}
			continue
		}
		idx := rng.IntN(len(countries))
		codesA[i] = uint32(idx)
		cur := currencies[idx]
		if i%113 == 0 {
			if i%226 == 0 {
				curVals[i] = []byte("EUR")
				curValid[i] = true
			} else {
				curValid[i] = false
			}
			continue
		}
		curVals[i] = []byte(cur)
		curValid[i] = true
	}

	raw, err := BuildInto(nil, codesA, len(countries), curVals, curValid, 5)
	if err != nil {
		t.Fatalf("BuildInto: %v", err)
	}
	if got := string(raw[:4]); got != "VDF1" {
		t.Fatalf("magic = %q, want VDF1", got)
	}
	var fd View
	if err := OpenInto(raw, &fd); err != nil {
		t.Fatalf("OpenInto: %v", err)
	}
	if fd.Rows() != rows || fd.CardA() != len(countries) || fd.CardB() != 5 || fd.Bytes() != len(raw) {
		t.Fatalf("unexpected header: rows=%d cardA=%d cardB=%d bytes=%d", fd.Rows(), fd.CardA(), fd.CardB(), fd.Bytes())
	}
	if fd.ExceptionCount() == 0 {
		t.Fatal("expected exceptions > 0")
	}

	// Verify sorted dictB & LookupB.
	for i := 0; i < fd.CardB(); i++ {
		e := fd.EntryB(i)
		idx, ok := fd.LookupB(e)
		if !ok || idx != i {
			t.Fatalf("LookupB(%q) = (%d, %v), want (%d, true)", e, idx, ok, i)
		}
	}
	if _, ok := fd.LookupB([]byte("CHF")); ok {
		t.Fatal("unexpected hit for CHF")
	}

	// Verify ExceptionAt monotonicity.
	for i := 0; i < fd.ExceptionCount(); i++ {
		id, cb := fd.ExceptionAt(i)
		if int(id) >= rows || (cb != NullCode && int(cb) >= fd.CardB()) {
			t.Fatalf("bad exception[%d]: (%d, %d)", i, id, cb)
		}
		if i > 0 {
			prevID, _ := fd.ExceptionAt(i - 1)
			if id <= prevID {
				t.Fatalf("non-ascending exceptions at %d: %d <= %d", i, id, prevID)
			}
		}
	}

	// Verify exact row-by-row DecodeCodesInto & LookupRowCode.
	gotCodes, err := fd.DecodeCodesInto(nil, codesA)
	if err != nil {
		t.Fatal(err)
	}
	for i := range rows {
		if single := fd.LookupRowCode(uint32(i), codesA[i]); single != gotCodes[i] {
			t.Fatalf("LookupRowCode[%d] = %d, want %d", i, single, gotCodes[i])
		}
		if !curValid[i] {
			if gotCodes[i] != NullCode {
				t.Fatalf("row %d want NULL, got %d", i, gotCodes[i])
			}
			continue
		}
		if !bytes.Equal(fd.EntryB(int(gotCodes[i])), curVals[i]) {
			t.Fatalf("row %d: got %q want %q", i, fd.EntryB(int(gotCodes[i])), curVals[i])
		}
	}

	// >5% exceptions declines cleanly with ErrNoBenefit.
	noiseB := make([][]byte, rows)
	for i := range rows {
		noiseB[i] = []byte(countries[rng.IntN(len(countries))])
	}
	if _, err := BuildInto(nil, codesA, len(countries), noiseB, nil, 5); !errors.Is(err, ErrNoBenefit) {
		t.Fatalf("expected ErrNoBenefit on random colB, got %v", err)
	}
}

func TestFuncDepEdgeCasesAndCorruption(t *testing.T) {
	// 1. Empty input.
	raw, err := BuildInto(nil, nil, 0, nil, nil, 0)
	if err != nil {
		t.Fatalf("empty BuildInto: %v", err)
	}
	var fd View
	if err := OpenInto(raw, &fd); err != nil {
		t.Fatalf("empty OpenInto: %v", err)
	}
	if fd.Rows() != 0 || fd.CardA() != 0 || fd.CardB() != 0 || fd.ExceptionCount() != 0 {
		t.Fatalf("empty unexpected metadata")
	}

	// 2. All NULL colB.
	raw, err = BuildInto(nil, []uint32{0, 1, NullCode, 0}, 2, make([][]byte, 4), []bool{false, false, false, false}, 5)
	if err != nil {
		t.Fatalf("all-null BuildInto: %v", err)
	}
	if err := OpenInto(raw, &fd); err != nil {
		t.Fatalf("all-null OpenInto: %v", err)
	}
	if fd.CardB() != 0 || fd.ExceptionCount() != 0 {
		t.Fatalf("all-null got cardB=%d exc=%d", fd.CardB(), fd.ExceptionCount())
	}

	// 3. Single unique non-null value.
	usd := []byte("USD")
	raw, err = BuildInto(nil, []uint32{0, 1, 2, 0}, 4, [][]byte{usd, usd, usd, usd}, nil, 5)
	if err != nil {
		t.Fatalf("single-val BuildInto: %v", err)
	}
	if err := OpenInto(raw, &fd); err != nil {
		t.Fatalf("single-val OpenInto: %v", err)
	}
	if fd.CardB() != 1 || fd.MappedCode(3) != NullCode || fd.MappedCode(0) != 0 || fd.ExceptionCount() != 0 {
		t.Fatalf("single-val unexpected: cardB=%d m0=%d m3=%d exc=%d", fd.CardB(), fd.MappedCode(0), fd.MappedCode(3), fd.ExceptionCount())
	}

	// 4. HT growth (>64 unique) and conflict tie-breaking (smallest sorted code wins).
	const uniqueCount = 80
	cA := make([]uint32, 0, uniqueCount*2)
	vB := make([][]byte, 0, uniqueCount*2)
	for i := range uniqueCount {
		s := []byte(fmt.Sprintf("val-%03d", i))
		cA = append(cA, uint32(i), uint32(i))
		vB = append(vB, s, s)
	}
	vB[1] = []byte("val-079")
	raw, err = BuildInto(nil, cA, uniqueCount, vB, nil, 5)
	if err != nil {
		t.Fatalf("ht-grow tie BuildInto: %v", err)
	}
	if err := OpenInto(raw, &fd); err != nil {
		t.Fatalf("ht-grow tie OpenInto: %v", err)
	}
	if fd.CardB() != uniqueCount || fd.MappedCode(0) != 0 || fd.ExceptionCount() != 1 {
		t.Fatalf("tie-break got cardB=%d m0=%d exc=%d", fd.CardB(), fd.MappedCode(0), fd.ExceptionCount())
	}

	// Fail-closed corruption checks.
	for _, cut := range []int{0, 4, HeaderLen, len(raw) - 1} {
		var tmp View
		if err := OpenInto(raw[:cut], &tmp); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("trunc %d: %v", cut, err)
		}
	}
	bad := slices.Clone(raw)
	bad[len(bad)-1] ^= 0x80
	var tmp View
	if err := OpenInto(bad, &tmp); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("bad crc: %v", err)
	}
	copy(bad[:4], "XDF1")
	end := len(bad) - TrailerLen
	binary.LittleEndian.PutUint32(bad[end:], crc32c.Checksum(bad[:end]))
	if err := OpenInto(bad, &tmp); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("bad magic: %v", err)
	}

	// Unsorted dictB rejected fail-closed.
	unsorted := make([]byte, HeaderLen+4+12+2+TrailerLen)
	copy(unsorted[:4], "VDF1")
	unsorted[4] = Version
	binary.LittleEndian.PutUint32(unsorted[8:12], 2)  // rows
	binary.LittleEndian.PutUint32(unsorted[12:16], 1) // cardA
	binary.LittleEndian.PutUint32(unsorted[16:20], 2) // cardB
	binary.LittleEndian.PutUint32(unsorted[24:28], 2) // dataBLen
	// fdMap = [0]
	binary.LittleEndian.PutUint32(unsorted[HeaderLen:HeaderLen+4], 0)
	// offsets = [0, 1, 2]
	binary.LittleEndian.PutUint32(unsorted[HeaderLen+4:HeaderLen+8], 0)
	binary.LittleEndian.PutUint32(unsorted[HeaderLen+8:HeaderLen+12], 1)
	binary.LittleEndian.PutUint32(unsorted[HeaderLen+12:HeaderLen+16], 2)
	// dataB = "ba" (out of order!)
	unsorted[HeaderLen+16] = 'b'
	unsorted[HeaderLen+17] = 'a'
	uEnd := len(unsorted) - TrailerLen
	binary.LittleEndian.PutUint32(unsorted[uEnd:], crc32c.Checksum(unsorted[:uEnd]))
	if err := OpenInto(unsorted, &tmp); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("unsorted dictB: %v", err)
	}
}

func TestFuncDepZeroAllocs(t *testing.T) {
	rng := rand.New(rand.NewPCG(9, 12))
	const rows = 4096
	currencies := []string{"BRL", "EUR", "EUR", "GBP", "JPY", "USD"}
	codesA := make([]uint32, rows)
	curVals := make([][]byte, rows)
	for i := range rows {
		k := rng.IntN(len(currencies))
		codesA[i] = uint32(k)
		if i%250 == 0 {
			curVals[i] = []byte("CHF")
		} else {
			curVals[i] = []byte(currencies[k])
		}
	}
	raw, err := BuildInto(nil, codesA, len(currencies), curVals, nil, 5)
	if err != nil {
		t.Fatal(err)
	}
	var fd View
	if err := OpenInto(raw, &fd); err != nil {
		t.Fatal(err)
	}
	dst := make([]uint32, rows)
	target := []byte("EUR")
	dst, _ = fd.DecodeCodesInto(dst[:0], codesA)

	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{"OpenInto", func() { _ = OpenInto(raw, &fd) }},
		{"LookupB", func() { _, _ = fd.LookupB(target) }},
		{"LookupRowCode", func() { _ = fd.LookupRowCode(250, codesA[250]) }},
		{"DecodeCodesInto", func() { dst, _ = fd.DecodeCodesInto(dst[:0], codesA) }},
	} {
		if a := testing.AllocsPerRun(50, tc.fn); a != 0 {
			t.Fatalf("%s: got %.2f allocs/run, want 0", tc.name, a)
		}
	}
}

func FuzzVDF1(f *testing.F) {
	f.Add([]byte("VDF1"))
	f.Add([]byte{1, 2, 3, 4, 5, 6, 7, 8})
	f.Fuzz(func(t *testing.T, data []byte) {
		var tmp View
		_ = OpenInto(data, &tmp)
	})
}

func BenchmarkVDF1(b *testing.B) {
	const rows = 32768
	rng := rand.New(rand.NewPCG(77, 88))
	currencies := []string{"BRL", "EUR", "EUR", "GBP", "JPY", "USD"}
	codesA := make([]uint32, rows)
	curVals := make([][]byte, rows)
	for i := range rows {
		k := rng.IntN(len(currencies))
		codesA[i] = uint32(k)
		if i%500 == 0 {
			curVals[i] = []byte("CHF")
		} else {
			curVals[i] = []byte(currencies[k])
		}
	}
	raw, err := BuildInto(nil, codesA, len(currencies), curVals, nil, 5)
	if err != nil {
		b.Fatal(err)
	}
	var fd View
	_ = OpenInto(raw, &fd)
	dst := make([]uint32, rows)
	b.Run("DecodeCodes_32k", func(b *testing.B) {
		b.SetBytes(rows * 4)
		b.ReportAllocs()
		for b.Loop() {
			dst, _ = fd.DecodeCodesInto(dst[:0], codesA)
		}
	})
}
