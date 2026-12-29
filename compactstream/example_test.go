package compactstream_test

import (
	"fmt"

	"github.com/thesyncim/vibecodec/compactstream"
)

func ExampleEncode() {
	values := [][]byte{
		[]byte("100"),
		[]byte("102"),
		[]byte("104"),
		[]byte("106"),
	}
	enc := compactstream.Encode(values)
	wire, err := enc.AppendBinary(nil)
	if err != nil {
		panic(err)
	}
	view, err := compactstream.Open(wire)
	if err != nil {
		panic(err)
	}
	cell, _ := view.AppendValue(nil, 2)
	fmt.Printf("count=%d cell=%s\n", view.Count(), cell)
	// Output:
	// count=4 cell=104
}
