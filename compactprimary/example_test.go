package compactprimary_test

import (
	"fmt"

	"github.com/thesyncim/vibecodec/compactprimary"
)

func ExampleAppendStampSection() {
	stamps := []compactprimary.RowStamp{
		{Wall: 1700000000, Logical: 1},
		{Wall: 1700000000, Logical: 2},
		{Wall: 1700000005, Logical: 1},
	}
	section, _, err := compactprimary.AppendStampSection(nil, stamps, nil)
	if err != nil {
		panic(err)
	}
	view, ok := compactprimary.OpenStamps(section, len(stamps))
	if !ok {
		panic("invalid stamp section")
	}
	fmt.Printf("bytes=%d row2=%d:%d\n", len(section), view.At(2).Wall, view.At(2).Logical)
	// Output:
	// bytes=19 row2=1700000005:1
}

func ExampleUnionScratch_EncodeUnionObjects() {
	docs := [][]byte{
		[]byte(`{"id":1,"name":"alpha"}`),
		[]byte(`{"id":2,"note":"hi"}`),
	}
	var scratch compactprimary.UnionScratch
	raw, flags, err := scratch.EncodeUnionObjects(nil, docs, nil)
	scratch.ClearBorrowed()
	if err != nil {
		panic(err)
	}
	if err := compactprimary.ValidateUnionShape(raw, len(docs), flags, nil); err != nil {
		panic(err)
	}
	view, ok := compactprimary.OpenUnionShape(raw, nil, false)
	if !ok {
		panic("invalid union shape")
	}
	row, ok := view.AppendValue(nil, 1, nil)
	if !ok {
		panic("decode failed")
	}
	fmt.Println(string(row))
	// Output:
	// {"id":2,"note":"hi"}
}
