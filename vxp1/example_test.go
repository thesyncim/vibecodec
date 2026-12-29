package vxp1_test

import (
	"bytes"
	"fmt"

	"github.com/thesyncim/vibecodec/vxp1"
)

func ExampleEncoder_rawAndLZ4() {
	var enc vxp1.Encoder
	if err := enc.Prepare(2, 16<<10); err != nil {
		panic(err)
	}
	if err := enc.Append(7, bytes.Repeat([]byte("leaf-"), 1200)); err != nil {
		panic(err)
	}
	wire, err := enc.Encode(make([]byte, 0, vxp1.MaxPayloadBytes), 4096)
	if err != nil {
		panic(err)
	}
	var dec vxp1.Decoder
	if err := dec.Prepare(vxp1.MaxPayloadBytes - vxp1.HeaderBytes); err != nil {
		panic(err)
	}
	if err := dec.Open(wire); err != nil {
		panic(err)
	}
	member, err := dec.Member(0, 7)
	if err != nil {
		panic(err)
	}
	fmt.Printf("codec=%s members=%d bytes=%d\n", dec.Codec(), dec.MemberCount(), len(member))
	// Output:
	// codec=lz4 members=1 bytes=6000
}
