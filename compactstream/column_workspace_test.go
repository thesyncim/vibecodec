package compactstream

import (
	"bytes"
	"fmt"
	"testing"
)

func dictionaryColumn(n, distinct int) [][]byte {
	values := make([][]byte, n)
	for i := range values {
		values[i] = fmt.Appendf(nil, "%05d", distinct-1-i%distinct)
	}
	return values
}

func BenchmarkCheckpointDictionary(b *testing.B) {
	values := dictionaryColumn(768, 32)
	for _, cold := range []bool{false, true} {
		b.Run(fmt.Sprintf("cold=%t", cold), func(b *testing.B) {
			var s Scratch
			b.ReportAllocs()
			for b.Loop() {
				if cold {
					s = Scratch{}
				}
				s.MeasureDictionary(values)
				if e := s.FinishDictionary(values); len(e.data) != 480 {
					b.Fatal(len(e.data))
				}
				s.ClearBorrowed()
			}
		})
	}
}

func BenchmarkCheckpointShape(b *testing.B) {
	var a, b2 Scratch
	var ints [768]int64
	for i := range ints {
		ints[i] = int64(i * 61 % 317)
	}
	first := a.encodeFOR(1, ints[:])
	for i := range ints {
		ints[i] = int64(i * 79 % 293)
	}
	second := b2.encodeFOR(1, ints[:])
	for _, cold := range []bool{false, true} {
		b.Run(fmt.Sprintf("cold=%t", cold), func(b *testing.B) {
			var s VCCShapeScratch
			b.ReportAllocs()
			for b.Loop() {
				if cold {
					s = VCCShapeScratch{}
				}
				s.Reset()
				s.MaybeEncodeShapeVCC1(0, first)
				s.MaybeEncodeShapeVCC1(1, second)
			}
		})
	}
}

func TestDictionaryPackedCensus(t *testing.T) {
	var s Scratch
	for _, distinct := range []int{1, 2, 3, 7, 9, 15, 16, 17, 31, 32, 63, 64, 127, 128, 255, 256, 257, 511, 512, 1025, 2049, MaxStripeRows, 3, 16} {
		n := min(MaxStripeRows, distinct*3+5)
		values := dictionaryColumn(n, distinct)
		if size := s.MeasureDictionaryWithLimit(values, 1); distinct >= compactDictionaryHashThreshold && size <= 1 {
			t.Fatal("census accepted an impossible bound")
		}
		size := s.MeasureDictionary(values)
		e := s.FinishDictionary(values)
		raw, err := e.AppendBinary(nil)
		if err != nil || len(raw) != size {
			t.Fatal(distinct, size, len(raw), err)
		}
		want := make([]byte, len(e.data))
		if e.width != 0 {
			for i := range values {
				compactPutBits(want, i*int(e.width), int(e.width), uint64(distinct-1-i%distinct))
			}
		}
		if !bytes.Equal(e.data, want) {
			t.Fatalf("packed ids differ at %d spellings", distinct)
		}
		s.ClearBorrowed()
		v, err := Open(raw)
		if err != nil {
			t.Fatal(distinct, err)
		}
		for i, value := range values {
			id, ok := v.DictionaryIDAt(i)
			if !ok || int(id) != distinct-1-i%distinct {
				t.Fatalf("row %d of %d id %d", i, distinct, id)
			}
			got, ok := v.DictionaryEntry(int(id))
			if !ok || !bytes.Equal(got, value) {
				t.Fatalf("row %d of %d got %q", i, distinct, got)
			}
		}
	}
}

func TestCheckpointDictionaryWorkspace(t *testing.T) {
	var s Scratch
	values := dictionaryColumn(768, 32)
	small := dictionaryColumn(768, 7)
	// Only warm measurement. The first sort and pack must use what
	// the census has already reserved, even after an epoch wrap.
	s.MeasureDictionary(values)
	s.dictionaryEpoch = ^uint32(0)
	for _, v := range [][][]byte{values, small, values} {
		s.MeasureDictionary(v)
		start := &s.dictRows[0]
		e := s.FinishDictionary(v)
		if len(e.data) == 0 || &e.data[0] != start || cap(e.data) != len(e.data) {
			t.Fatal("packed IDs must use only the completed census prefix")
		}
		s.ClearBorrowed()
	}
	if n := testing.AllocsPerRun(1, func() {
		for _, v := range [][][]byte{values, small, values} {
			s.MeasureDictionary(v)
			s.FinishDictionary(v)
			s.ClearBorrowed()
		}
	}); n != 0 {
		t.Fatalf("dictionary reuse allocated %g", n)
	}
}

func TestCheckpointShapeWorkspace(t *testing.T) {
	var s VCCShapeScratch
	var scratch Scratch
	// Alternate types and sizes to force the numeric buffer to move.
	// A date cannot refer to an integer, even if the series match.
	var ints [512]int64
	var dates [512]int32
	for i := range ints {
		ints[i] = int64(i * 61 % 317)
		dates[i] = int32(ints[i])
	}
	check := func() {
		s.Reset()
		if _, ok := s.MaybeEncodeShapeVCC1(0, scratch.encodeFOR(1, ints[:])); ok {
			t.Fatal("first hole has no base")
		}
		if _, ok := s.MaybeEncodeShapeVCC1(1, scratch.encodeDate(1, dates[:])); ok {
			t.Fatal("date used integer base")
		}
		for i := 2; i < vccMaxRefHoles-1; i++ {
			if _, ok := s.MaybeEncodeShapeVCC1(i, scratch.encodeFOR(1, ints[:i+20])); ok {
				t.Fatal("mismatched row count")
			}
		}
		used := len(s.numbers)
		e, ok := s.MaybeEncodeShapeVCC1(vccMaxRefHoles-1, scratch.encodeFOR(1, ints[:]))
		if !ok || e.data[0] != 0 || e.data[1] != 0 || len(s.numbers) != used {
			t.Fatal("moved base or consumed trial space")
		}
		if _, ok := s.MaybeEncodeShapeVCC1(vccMaxRefHoles, scratch.encodeFOR(1, ints[:])); ok {
			t.Fatal("accepted out-of-range hole")
		}
	}
	check()
	if n := testing.AllocsPerRun(1, check); n != 0 {
		t.Fatalf("shape reuse allocated %g", n)
	}
	s.Reset()
	if len(s.numbers) != 0 || s.bases != [vccMaxRefHoles]vccBase{} {
		t.Fatal("reset retained active references")
	}
}

func TestShapeRejectsTruncatedTrial(t *testing.T) {
	var s VCCShapeScratch
	for _, e := range []Encoding{
		NewEncoding(compactStreamFOR, 64, 16, make([]byte, 8), nil),
		NewEncoding(compactStreamDate, 32, 16, make([]byte, 4), nil),
		NewEncoding(compactStreamDictionary, 1, 16, []byte{1}, [][]byte{{1}, {2}}),
		NewEncoding(compactStreamDictionary, 2, 16, []byte{3, 0, 0, 0}, [][]byte{{1}, {2}}),
		NewEncoding(compactStreamDelta, 0, 16, []byte{255, 255, 255, 255}, nil),
		NewEncoding(compactStreamDeltaPack, 0, 16, []byte{4, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 64}, nil),
	} {
		if _, ok := s.MaybeEncodeShapeVCC1(0, e); ok || len(s.codes) != 0 || len(s.numbers) != 0 || s.bases[0].rows != 0 {
			t.Fatal("retained malformed trial", e.kind)
		}
	}
}

func TestShapeFullDirectoryReuse(t *testing.T) {
	var s VCCShapeScratch
	var scratch Scratch
	var values [MaxStripeRows]int64
	check := func() {
		s.Reset()
		for i := range vccMaxRefHoles {
			n := MaxStripeRows - i
			if _, ok := s.MaybeEncodeShapeVCC1(i, scratch.encodeFOR(1, values[:n])); ok {
				t.Fatal(i)
			}
		}
		if cap(s.numbers) > maxShapeValues || len(s.numbers) < maxShapeValues-256 {
			t.Fatal(len(s.numbers), cap(s.numbers))
		}
	}
	if n := testing.AllocsPerRun(3, check); n != 0 {
		t.Fatal(n)
	}
}
