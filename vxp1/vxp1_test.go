package vxp1

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
)

func TestRoundTripRawAndLZ4(t *testing.T) {
	var enc Encoder
	if err := enc.Prepare(4, 16<<10); err != nil {
		t.Fatal(err)
	}
	var dec Decoder
	if err := dec.Prepare(MaxPayloadBytes - HeaderBytes); err != nil {
		t.Fatal(err)
	}

	// Raw case (quantum too coarse for LZ4 to save an extent).
	leafA := bytes.Repeat([]byte("alpha"), 40)
	leafB := bytes.Repeat([]byte("bravo"), 60)
	if err := enc.Append(3, leafA); err != nil {
		t.Fatal(err)
	}
	if err := enc.Append(9, leafB); err != nil {
		t.Fatal(err)
	}
	wire := make([]byte, 0, MaxPayloadBytes)
	wire, err := enc.Encode(wire, 4096)
	if err != nil {
		t.Fatal(err)
	}
	if !ValidFraming(wire) {
		t.Fatal("ValidFraming rejected valid raw pack")
	}
	if err := dec.Open(wire); err != nil {
		t.Fatal(err)
	}
	if got := dec.Codec(); got != "raw" {
		t.Fatalf("codec = %q, want raw", got)
	}
	if dec.MemberCount() != 2 {
		t.Fatalf("count = %d, want 2", dec.MemberCount())
	}
	gotA, err := dec.Member(0, 3)
	if err != nil || !bytes.Equal(gotA, leafA) {
		t.Fatalf("member 0 mismatch: %v", err)
	}
	gotB, err := dec.Member(1, 9)
	if err != nil || !bytes.Equal(gotB, leafB) {
		t.Fatalf("member 1 mismatch: %v", err)
	}
	if _, err := dec.Member(0, 99); !errors.Is(err, ErrIndex) {
		t.Fatalf("expected ErrIndex, got %v", err)
	}
	if id, err := dec.MemberIndexID(1); err != nil || id != 9 {
		t.Fatalf("MemberIndexID(1) = (%d, %v), want (9, nil)", id, err)
	}

	// LZ4 case (highly compressible multi-quantum pack).
	enc.Reset()
	big := bytes.Repeat([]byte("compressible-exact-leaf-"), 400)
	if err := enc.Append(7, big); err != nil {
		t.Fatal(err)
	}
	rawWire, err := enc.EncodeRaw(make([]byte, 0, MaxPayloadBytes), 4096)
	if err != nil {
		t.Fatal(err)
	}
	lz4Wire, err := enc.Encode(make([]byte, 0, MaxPayloadBytes), 4096)
	if err != nil {
		t.Fatal(err)
	}
	if len(lz4Wire) >= len(rawWire) {
		t.Fatalf("expected lz4 smaller than raw: %d >= %d", len(lz4Wire), len(rawWire))
	}
	if err := dec.Open(lz4Wire); err != nil {
		t.Fatal(err)
	}
	if got := dec.Codec(); got != "lz4" {
		t.Fatalf("codec = %q, want lz4", got)
	}
	gotBig, err := dec.Member(0, 7)
	if err != nil || !bytes.Equal(gotBig, big) {
		t.Fatalf("lz4 member mismatch: %v", err)
	}
}

func TestRejectCorruptionAndBounds(t *testing.T) {
	var enc Encoder
	if err := enc.Prepare(0, 16); !errors.Is(err, ErrBounds) {
		t.Fatalf("expected ErrBounds, got %v", err)
	}
	if err := enc.Prepare(2, 1024); err != nil {
		t.Fatal(err)
	}
	if err := enc.Append(1, nil); !errors.Is(err, ErrBounds) {
		t.Fatalf("expected ErrBounds for empty leaf, got %v", err)
	}
	if err := enc.Append(1, bytes.Repeat([]byte("x"), 32)); err != nil {
		t.Fatal(err)
	}
	wire, err := enc.EncodeRaw(make([]byte, 0, MaxPayloadBytes), 4096)
	if err != nil {
		t.Fatal(err)
	}
	var dec Decoder
	if err := dec.Prepare(1024); err != nil {
		t.Fatal(err)
	}

	// Flip reserved byte, checksum, and directory length.
	bad := bytes.Clone(wire)
	bad[30] = 1
	if err := dec.Open(bad); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt for reserved byte, got %v", err)
	}
	bad = bytes.Clone(wire)
	bad[24] ^= 0xff
	if err := dec.Open(bad); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt for crc mismatch, got %v", err)
	}
	bad = bytes.Clone(wire)
	// Break directory contiguity and re-sign CRC.
	binary.LittleEndian.PutUint16(bad[HeaderBytes+6:], 10)
	binary.LittleEndian.PutUint32(bad[24:], Checksum(bad[HeaderBytes:]))
	if err := dec.Open(bad); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt for bad directory, got %v", err)
	}
	// Small output buffer rejected without growing.
	if _, err := enc.EncodeRaw(make([]byte, 0, 8), 4096); !errors.Is(err, ErrBounds) {
		t.Fatalf("expected ErrBounds for small dst, got %v", err)
	}
}

func TestPreparedZeroAlloc(t *testing.T) {
	var enc Encoder
	if err := enc.Prepare(4, 16<<10); err != nil {
		t.Fatal(err)
	}
	var dec Decoder
	if err := dec.Prepare(16<<10 + 4*MemberBytes); err != nil {
		t.Fatal(err)
	}
	leaf := bytes.Repeat([]byte("zero-alloc-"), 200)
	dst := make([]byte, 0, MaxPayloadBytes)
	allocs := testing.AllocsPerRun(100, func() {
		enc.Reset()
		if err := enc.Append(1, leaf); err != nil {
			t.Fatal(err)
		}
		if err := enc.Append(2, leaf); err != nil {
			t.Fatal(err)
		}
		var err error
		dst, err = enc.Encode(dst[:0], 4096)
		if err != nil {
			t.Fatal(err)
		}
		if err := dec.Open(dst); err != nil {
			t.Fatal(err)
		}
		if _, err := dec.Member(1, 2); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("allocs = %v, want 0", allocs)
	}
}

func TestQuantumBoundaryLZ4TieKeepsRaw(t *testing.T) {
	var enc Encoder
	if err := enc.Prepare(1, 8<<10); err != nil {
		t.Fatal(err)
	}
	if err := enc.Append(5, bytes.Repeat([]byte("a"), 512)); err != nil {
		t.Fatal(err)
	}
	wire, err := enc.Encode(make([]byte, 0, MaxPayloadBytes), 4096)
	if err != nil {
		t.Fatal(err)
	}
	if wire[4] != CodecRaw {
		t.Fatalf("single-quantum pack should stay raw, got codec=%d", wire[4])
	}
	if _, ok := RoundUp(100, 64); !ok {
		t.Fatal("RoundUp failed")
	}
	if _, ok := RoundUp(100, 48); ok {
		t.Fatal("RoundUp accepted non-power-of-two quantum")
	}
}

func FuzzOpen(f *testing.F) {
	var enc Encoder
	_ = enc.Prepare(2, 4096)
	_ = enc.Append(1, bytes.Repeat([]byte("seed"), 16))
	seed, _ := enc.Encode(make([]byte, 0, MaxPayloadBytes), 4096)
	f.Add(seed)
	f.Add([]byte("VXP1"))
	var dec Decoder
	_ = dec.Prepare(MaxPayloadBytes - HeaderBytes)
	f.Fuzz(func(t *testing.T, data []byte) {
		if err := dec.Open(data); err == nil {
			for i := range dec.MemberCount() {
				id, err := dec.MemberIndexID(i)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := dec.Member(i, id); err != nil {
					t.Fatal(err)
				}
			}
		}
	})
}
