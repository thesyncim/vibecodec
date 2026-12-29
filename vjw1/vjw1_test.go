package vjw1

import (
	"bytes"
	"fmt"
	"testing"
)

func TestVJW1RoundTripAndCanonicalOrder(t *testing.T) {
	const n = 256
	entries := make([]Entry, n)
	for i := range n {
		entries[i] = Entry{
			Kind:  1,
			Key:   []byte(fmt.Sprintf("tenant/acme/orders/2026/06/%06d", i)),
			Value: []byte(fmt.Sprintf(`{"order":%d,"status":"settled","amount":12345}`, i)),
		}
	}
	var sc Scratch
	body, ok := EncodeBatchBodyInto(entries, 0, &sc)
	if !ok {
		t.Fatalf("EncodeBatchBodyInto returned false")
	}
	var decSc Scratch
	got, err := DecodeBatchBodyInto(body, n, 0, true, nil, &decSc)
	if err != nil {
		t.Fatalf("DecodeBatchBodyInto: %v", err)
	}
	if len(got) != n {
		t.Fatalf("len=%d want=%d", len(got), n)
	}
	for i := range n {
		if got[i].Kind != entries[i].Kind || !bytes.Equal(got[i].Key, entries[i].Key) || !bytes.Equal(got[i].Value, entries[i].Value) {
			t.Fatalf("entry %d mismatch", i)
		}
	}
	// Reject corrupted header, flags, and truncated payloads
	badHdr := append([]byte(nil), body...)
	badHdr[0] ^= 0xff
	if _, err := DecodeBatchBodyInto(badHdr, n, 0, true, nil, &decSc); err == nil {
		t.Fatalf("expected error on corrupted magic")
	}
	badFlags := append([]byte(nil), body...)
	badFlags[12] = 1
	if _, err := DecodeBatchBodyInto(badFlags, n, 0, true, nil, &decSc); err == nil {
		t.Fatalf("expected error on non-zero flags")
	}
	if _, err := DecodeBatchBodyInto(body[:len(body)-3], n, 0, true, nil, &decSc); err == nil {
		t.Fatalf("expected error on truncated payload")
	}
	// Reject non-canonical order when requireCanonicalOrder=true
	unsorted := []Entry{
		{Kind: 1, Key: []byte("b/key"), Value: bytes.Repeat([]byte("x"), 64)},
		{Kind: 1, Key: []byte("a/key"), Value: bytes.Repeat([]byte("x"), 64)},
	}
	ubody, ok := EncodeBatchBodyInto(unsorted, 0, &sc)
	if ok {
		if _, err := DecodeBatchBodyInto(ubody, 2, 0, true, nil, &decSc); err != ErrCorrupt {
			t.Fatalf("expected ErrCorrupt for unsorted canonical decode, got %v", err)
		}
	}
	DrainCompressorCache()
}

func TestVJW1ZeroAllocsWarm(t *testing.T) {
	const n = 128
	entries := make([]Entry, n)
	for i := range n {
		entries[i] = Entry{
			Kind:  1,
			Key:   []byte(fmt.Sprintf("prefix/common/key/%06d", i)),
			Value: []byte(`{"payload":"highly-compressible-repeated-value-block"}`),
		}
	}
	var encSc, decSc Scratch
	body, ok := EncodeBatchBodyInto(entries, 0, &encSc)
	if !ok {
		t.Fatal("encode failed")
	}
	dst := make([]Entry, 0, n)
	// Warm up
	if _, err := DecodeBatchBodyInto(body, n, 0, true, dst, &decSc); err != nil {
		t.Fatal(err)
	}
	allocs := testing.AllocsPerRun(200, func() {
		if _, err := DecodeBatchBodyInto(body, n, 0, true, dst, &decSc); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("DecodeBatchBodyInto allocs = %.2f, want 0", allocs)
	}
}

func FuzzDecodeBatchBodyInto(f *testing.F) {
	f.Add([]byte{'V', 'J', 'W', '1', 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, uint32(1))
	f.Fuzz(func(t *testing.T, body []byte, count uint32) {
		var sc Scratch
		_, _ = DecodeBatchBodyInto(body, count, 1<<20, true, nil, &sc)
	})
}
