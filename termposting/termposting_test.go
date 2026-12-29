package termposting

import (
	"errors"
	"fmt"
	"testing"
)

func allLive() [TileChunks]uint64 {
	var live [TileChunks]uint64
	for i := range live {
		live[i] = ^uint64(0)
	}
	return live
}

func verifyRoundTrip(t *testing.T, name string, posting, live [TileChunks]uint64, wantCodec Codec) {
	t.Helper()
	var comp [MaxPayloadBytes]byte
	rec, n, err := Build(comp[:], 7, &posting, &live)
	if err != nil {
		t.Fatalf("%s: Build: %v", name, err)
	}
	if rec.Codec != wantCodec {
		t.Fatalf("%s: codec=%s want=%s (bytes=%d)", name, rec.Codec, wantCodec, rec.EncodedBytes)
	}
	view, err := Open(rec, comp[:n], &live)
	if err != nil {
		t.Fatalf("%s: Open: %v", name, err)
	}
	var expanded [TileChunks]uint64
	if !view.MasksInto(&expanded) || expanded != posting {
		t.Fatalf("%s: MasksInto mismatch", name)
	}
	var iterOut [TileChunks]uint64
	it := view.Iterator()
	for {
		m, ok := it.Next()
		if !ok {
			break
		}
		if m.Bits == 0 {
			t.Fatalf("%s: iterator emitted empty mask", name)
		}
		iterOut[m.Chunk] |= m.Bits
	}
	if iterOut != posting {
		t.Fatalf("%s: iterator mismatch", name)
	}
}

func TestAllSixCodecsRoundTrip(t *testing.T) {
	live := allLive()

	// Empty
	verifyRoundTrip(t, "empty", [TileChunks]uint64{}, live, Empty)

	// AllLive
	verifyRoundTrip(t, "all-live", live, live, AllLive)

	// Runs
	var runs [TileChunks]uint64
	setRange(&runs, 100, 900)
	setRange(&runs, 1500, 2200)
	verifyRoundTrip(t, "runs", runs, live, Runs)

	// SparseRows
	var sparseRows [TileChunks]uint64
	for _, r := range []int{1, 17, 130, 500, 1200} {
		sparseRows[r>>6] |= uint64(1) << (r & 63)
	}
	verifyRoundTrip(t, "sparse-rows", sparseRows, live, SparseRows)

	// SparseMasks (clustered bits in a few chunks)
	var sparseMasks [TileChunks]uint64
	sparseMasks[3] = 0x5555_5555_5555_5555
	sparseMasks[29] = 0xAAAA_AAAA_AAAA_AAAA
	verifyRoundTrip(t, "sparse-masks", sparseMasks, live, SparseMasks)

	// Dense (every other bit across the whole tile)
	var dense [TileChunks]uint64
	for i := range dense {
		dense[i] = 0x5555_5555_5555_5555
	}
	verifyRoundTrip(t, "dense", dense, live, Dense)
}

func TestRejectCorruptAndDeadSlot(t *testing.T) {
	live := allLive()
	live[0] &^= 1
	var bad [TileChunks]uint64
	bad[0] = 1
	var comp [MaxPayloadBytes]byte
	if _, _, err := Build(comp[:], 0, &bad, &live); !errors.Is(err, ErrInvalidPosting) {
		t.Fatalf("expected ErrInvalidPosting for dead slot, got %v", err)
	}

	var dense [TileChunks]uint64
	for i := range dense {
		dense[i] = 0x5555_5555_5555_5555
	}
	live = allLive()
	rec, n, err := Build(comp[:], 1, &dense, &live)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Placement != Manifest || n != DenseBytes {
		t.Fatalf("expected manifest placement of %d bytes, got %d (%d)", DenseBytes, n, rec.Placement)
	}
	comp[0] ^= 1
	if _, err := Open(rec, comp[:n], &live); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt for tampered component, got %v", err)
	}
}

func TestZeroAllocBuildOpenIterate(t *testing.T) {
	live := allLive()
	var runs [TileChunks]uint64
	setRange(&runs, 10, 400)
	setRange(&runs, 1024, 1500)
	var comp [MaxPayloadBytes]byte
	allocs := testing.AllocsPerRun(500, func() {
		rec, n, err := Build(comp[:], 9, &runs, &live)
		if err != nil {
			t.Fatal(err)
		}
		v, err := Open(rec, comp[:n], &live)
		if err != nil {
			t.Fatal(err)
		}
		it := v.Iterator()
		for {
			if _, ok := it.Next(); !ok {
				break
			}
		}
	})
	if allocs != 0 {
		t.Fatalf("allocs = %.2f, want 0", allocs)
	}
}

func ExampleBuild() {
	live := [TileChunks]uint64{}
	for i := range live {
		live[i] = ^uint64(0)
	}
	var posting [TileChunks]uint64
	posting[0] = 0xffff
	posting[1] = 0xffff
	var comp [MaxPayloadBytes]byte
	rec, _, err := Build(comp[:], 0, &posting, &live)
	if err != nil {
		panic(err)
	}
	fmt.Printf("codec=%s rows=%d bytes=%d\n", rec.Codec, rec.Rows, rec.EncodedBytes)
	// Output:
	// codec=runs rows=32 bytes=4
}

func FuzzOpen(f *testing.F) {
	f.Add(uint8(SparseRows), uint16(1), uint16(1), []byte{1})
	f.Add(uint8(Runs), uint16(32), uint16(2), []byte{0, 31})
	f.Fuzz(func(t *testing.T, codec uint8, rows, encBytes uint16, payload []byte) {
		live := allLive()
		var p Posting
		p.Codec = Codec(codec)
		p.Rows = rows
		p.EncodedBytes = encBytes
		if len(payload) <= InlineBytes && int(encBytes) <= InlineBytes {
			p.Placement = Inline
			copy(p.Inline[:], payload)
			_, _ = Open(p, nil, &live)
		} else if len(payload) <= MaxPayloadBytes {
			p.Placement = Manifest
			p.ComponentID = computeComponentID(p.Codec, rows, payload)
			_, _ = Open(p, payload, &live)
		} else {
			p.Placement = Manifest
			_, _ = Open(p, payload, &live)
		}
	})
}

var benchMaskSink uint64

func BenchmarkIterateDense(b *testing.B) {
	live := allLive()
	var dense [TileChunks]uint64
	for i := range dense {
		dense[i] = 0x5555_5555_5555_5555
	}
	var comp [MaxPayloadBytes]byte
	rec, n, err := Build(comp[:], 0, &dense, &live)
	if err != nil {
		b.Fatal(err)
	}
	v, err := Open(rec, comp[:n], &live)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for range b.N {
		it := v.Iterator()
		for {
			m, ok := it.Next()
			if !ok {
				break
			}
			benchMaskSink ^= m.Bits
		}
	}
}
