package termposting_test

import (
	"fmt"

	"github.com/thesyncim/vibecodec/termposting"
)

func ExampleNewTrustedIterator() {
	var live, posting [termposting.TileChunks]uint64
	for i := range live {
		live[i] = ^uint64(0)
	}
	posting[2] = 1<<3 | 1<<9
	var comp [termposting.MaxPayloadBytes]byte
	rec, n, err := termposting.Build(comp[:], 0, &posting, &live)
	if err != nil {
		panic(err)
	}
	if _, err := termposting.Open(rec, comp[:n], &live); err != nil {
		panic(err)
	}
	it := termposting.NewTrustedIterator(rec, comp[:n], &live)
	mask, ok := it.Next()
	fmt.Printf("ok=%v chunk=%d bits=%#x\n", ok, mask.Chunk, mask.Bits)
	// Output:
	// ok=true chunk=2 bits=0x208
}
