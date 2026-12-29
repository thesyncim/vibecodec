package backupimage_test

import (
	"bytes"
	"fmt"
	"io"

	"github.com/thesyncim/vibecodec/backupimage"
)

func ExampleCodec_EncodeAllInto() {
	codec, err := backupimage.NewCodec(backupimage.Options{ChunkBytes: backupimage.MinChunkBytes})
	if err != nil {
		panic(err)
	}
	src := bytes.Repeat([]byte("vibecodec-bki1-chunk-"), 256)
	wire, encStats, err := codec.EncodeAllInto(nil, src)
	if err != nil {
		panic(err)
	}
	out, decStats, err := codec.DecodeAllInto(nil, wire)
	if err != nil {
		panic(err)
	}
	fmt.Printf("equal=%v raw=%d chunks=%d compressed=%d\n",
		bytes.Equal(src, out), decStats.RawBytes, encStats.Chunks, encStats.CompressedChunks)
	// Output:
	// equal=true raw=5376 chunks=2 compressed=2
}

func ExampleStreamWriter() {
	payload := bytes.Repeat([]byte("snapshot-page-"), 128)
	var wire bytes.Buffer
	sw, err := backupimage.NewStreamWriter(&wire, backupimage.Options{ChunkBytes: backupimage.MinChunkBytes})
	if err != nil {
		panic(err)
	}
	if _, err := sw.Write(payload); err != nil {
		panic(err)
	}
	if err := sw.Close(); err != nil {
		panic(err)
	}

	sr, err := backupimage.NewStreamReader(&wire)
	if err != nil {
		panic(err)
	}
	decoded, err := io.ReadAll(sr)
	if err != nil {
		panic(err)
	}
	fmt.Printf("equal=%v raw=%d chunks=%d\n",
		bytes.Equal(payload, decoded), sr.Stats().RawBytes, sr.Stats().Chunks)
	// Output:
	// equal=true raw=1792 chunks=1
}

func ExampleDelta() {
	var d backupimage.Delta
	buf, err := d.Reserve("table.vjr", 4096, 0, 5, 1024, "txn.vtm")
	if err != nil {
		panic(err)
	}
	copy(buf, "hello")
	name, off, _, data, err := d.Take()
	if err != nil {
		panic(err)
	}
	fmt.Printf("name=%s off=%d data=%s\n", name, off, data)
	// Output:
	// name=table.vjr off=4096 data=hello
}
