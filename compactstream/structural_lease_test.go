package compactstream

import (
	"bytes"
	"github.com/thesyncim/vibecodec/tabledict"
	"testing"
)

func BenchmarkStructuralRejection(b *testing.B) {
	values := [][]byte{[]byte(`"cat"`), []byte(`"dog"`)}
	rows := make([][]byte, len(values))
	b.ReportAllocs()
	for b.Loop() {
		s := Scratch{skipFSST: true, structuralRows: rows}
		if _, ok := s.tryEncodeStructural(values, 100); ok {
			b.Fatal("unexpected encoding")
		}
		s.ClearBorrowed()
	}
}

func TestStructuralLeaseLifetime(t *testing.T) {
	values := make([][]byte, 64)
	for i := range values {
		values[i] = []byte("VRT1\x01xxx")
		if i != 0 {
			values[i] = append(values[i], "the repeated suffix for the table"...)
		}
	}
	var s Scratch
	s.SetTableDict(new(tabledict.TableDict))
	s.SetFSSTHintBody(values[1])
	s.measureDictionary(values)
	enc, ok := s.tryEncodeStructuralVRT1(values, 65535)
	if !ok {
		t.Fatal("missing tuple candidate")
	}
	raw := bytes.Clone(enc.data)
	var other Scratch
	for range 3 {
		other.tryEncodeStructuralString([][]byte{[]byte(`"1.2.3.4"`), []byte(`"1.2.3.5"`)}, 256, false)
		other.ClearBorrowed()
	}
	if !bytes.Equal(raw, enc.data) {
		t.Fatal("winner borrowed a returned lease")
	}
	// Both a short retry and a partial row decode can leave an older tail.
	s.measureDictionary(values[:2])
	s.tryEncodeStructuralString([][]byte{[]byte(`"x"`), nil}, 100, false)
	s.ClearBorrowed()
	if s.tableDict != nil || s.fsstHintBody != nil || cap(s.structuralRows) < len(values) || cap(s.dict[0]) == 0 {
		t.Fatal("scratch did not detach or lost capacity")
	}
	for _, slots := range append(s.dict[:], s.structuralRows) {
		for _, v := range slots[:cap(slots)] {
			if v != nil {
				t.Fatal("input retained")
			}
		}
	}
	if n := testing.AllocsPerRun(30, func() {
		got, ok := s.tryEncodeStructuralVRT1(values, 65535)
		if !ok || !bytes.Equal(got.data, raw) {
			t.Fatal("non-deterministic tuple candidate")
		}
		s.ClearBorrowed()
	}); n != 0 {
		t.Fatalf("tuple trial allocated %g", n)
	}
}
