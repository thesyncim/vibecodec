package vjw1

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"testing"
)

func testJournalHeader() JournalHeader {
	var sid, jid [16]byte
	sid[0], jid[0] = 0x11, 0x22
	return JournalHeader{
		Format:         JournalFormat,
		StoreID:        sid,
		JournalID:      jid,
		PageSize:       4096,
		SectorSize:     MinSectorSize,
		BaseGeneration: 1,
		BaseSequence:   10,
		Capacity:       64 << 10,
		RecycleCount:   1,
	}
}

func TestJournalHeaderRoundTripAndValidation(t *testing.T) {
	h := testJournalHeader()
	h.AdaptiveCapacity = true
	h.InitialCapacity = AdaptiveInitialCapacityBytes
	h.MaxCapacity = 256 << 10
	h.ImageProof[0] = 0xab

	var buf [JournalHeaderSize]byte
	encoded, err := EncodeJournalHeader(buf[:], h)
	if err != nil {
		t.Fatalf("EncodeJournalHeader: %v", err)
	}
	got, err := DecodeJournalHeader(encoded)
	if err != nil {
		t.Fatalf("DecodeJournalHeader: %v", err)
	}
	if got != h {
		t.Fatalf("header mismatch:\ngot  %+v\nwant %+v", got, h)
	}
	if !SectorHeaderAuthenticated(encoded, JournalHeaderSize) {
		t.Fatal("expected authenticated header sector")
	}

	// Corrupted magic and checksum must fail closed.
	bad := buf
	bad[0] ^= 0xff
	if _, err := DecodeJournalHeader(bad[:]); !errors.Is(err, ErrJournalCorrupt) {
		t.Fatalf("bad magic err=%v, want ErrJournalCorrupt", err)
	}
	bad = buf
	bad[40] ^= 0x01
	if _, err := DecodeJournalHeader(bad[:]); !errors.Is(err, ErrJournalCorrupt) {
		t.Fatalf("bad checksum err=%v, want ErrJournalCorrupt", err)
	}
	// Reserved byte must be rejected.
	bad = buf
	bad[140] = 1
	WriteCRC32CTrailer(bad[:], JournalHeaderSize-8)
	if _, err := DecodeJournalHeader(bad[:]); !errors.Is(err, ErrJournalCorrupt) {
		t.Fatalf("non-zero reserved err=%v, want ErrJournalCorrupt", err)
	}
	// Conflicting flags must be rejected.
	invalid := testJournalHeader()
	invalid.PortableCapacity = true
	if _, err := EncodeJournalHeader(buf[:], invalid); !errors.Is(err, ErrJournalCorrupt) {
		t.Fatalf("portable without sealed err=%v", err)
	}
}

func TestStampedAndFieldDeltaRoundTrip(t *testing.T) {
	stamp := RowStamp{Wall: 1700000000, Logical: 7}
	sv, err := AppendStampedValue(nil, stamp, []byte(`{"v":1}`))
	if err != nil {
		t.Fatalf("AppendStampedValue: %v", err)
	}
	entry := BatchEntry{Kind: RecordKindStampedPut, Key: []byte("k"), Value: sv}
	gotStamp, gotVal, ok := entry.StampedValue()
	if !ok || gotStamp != stamp || string(gotVal) != `{"v":1}` {
		t.Fatalf("StampedValue = (%+v, %q, %v)", gotStamp, gotVal, ok)
	}
	if _, err := AppendStampedValue(nil, RowStamp{}, []byte("x")); !errors.Is(err, ErrInvalidWrite) {
		t.Fatalf("expected ErrInvalidWrite for zero stamp, got %v", err)
	}

	for _, tc := range []struct {
		op  uint8
		val int64
		key string
	}{
		{FieldDeltaOpAddInt64, 42, `"cnt":`},
		{FieldDeltaOpAddInt64, -123456789, `"bal":`},
		{FieldDeltaOpSetInt64, 0, `"n":`},
	} {
		raw, err := AppendFieldDeltaValue(nil, tc.op, tc.val, []byte(tc.key))
		if err != nil {
			t.Fatalf("AppendFieldDeltaValue(%v): %v", tc, err)
		}
		op, val, fk, ok := DecodeFieldDeltaValue(raw)
		if !ok || op != tc.op || val != tc.val || string(fk) != tc.key {
			t.Fatalf("DecodeFieldDeltaValue = (%d, %d, %q, %v), want %+v", op, val, fk, ok, tc)
		}
	}
}

func TestStandaloneAndBatchRecordRoundTrip(t *testing.T) {
	// Standalone Put + FieldDelta.
	fdVal, err := AppendFieldDeltaValue(nil, FieldDeltaOpAddInt64, -5, []byte(`"x":`))
	if err != nil {
		t.Fatal(err)
	}
	dst := make([]byte, 4096)
	for _, rec := range []Record{
		{Sequence: 1, Generation: 2, Kind: RecordKindPut, Key: []byte("k1"), Value: []byte("v1")},
		{Sequence: 2, Generation: 3, Kind: RecordKindDelete, Key: []byte("k2")},
		{Sequence: 3, Generation: 4, Kind: RecordKindFieldDelta, Key: []byte("k3"), Value: fdVal},
	} {
		n, err := EncodeRecord(dst, MinSectorSize, rec)
		if err != nil {
			t.Fatalf("EncodeRecord(%d): %v", rec.Kind, err)
		}
		got, padded, err := DecodeRecord(dst[:n], MinSectorSize, rec.Sequence, nil, nil, false)
		if err != nil || padded != n {
			t.Fatalf("DecodeRecord(%d): err=%v padded=%d want=%d", rec.Kind, err, padded, n)
		}
		if got.Kind != rec.Kind || !bytes.Equal(got.Key, rec.Key) || !bytes.Equal(got.Value, rec.Value) {
			t.Fatalf("standalone mismatch: got %+v want %+v", got, rec)
		}
	}

	// Corrupt checksum produces truncatable tail error.
	bad := append([]byte(nil), dst[:MinSectorSize]...)
	bad[10] ^= 0xff
	if _, _, err := DecodeRecord(bad, MinSectorSize, 3, nil, nil, false); !errors.Is(err, ErrTruncatableTail) {
		t.Fatalf("expected ErrTruncatableTail, got %v", err)
	}

	// Atomic batch, delta batch, conditional batch.
	entries := []BatchEntry{
		{Kind: RecordKindPut, Key: []byte("a"), Value: []byte("1")},
		{Kind: RecordKindDelete, Key: []byte("b")},
	}
	plan, ok := PrepareBatch(MinSectorSize, entries)
	if !ok {
		t.Fatal("PrepareBatch failed")
	}
	rec := Record{Sequence: 4, Generation: 5, Kind: RecordKindBatch, Entries: entries}
	n, err := EncodeBatchFrame(dst, MinSectorSize, rec, plan, false)
	if err != nil {
		t.Fatalf("EncodeBatchFrame: %v", err)
	}
	got, padded, err := DecodeRecord(dst[:n], MinSectorSize, 4, nil, nil, false)
	if err != nil || padded != n || len(got.Entries) != 2 {
		t.Fatalf("DecodeRecord(batch): err=%v padded=%d entries=%d", err, padded, len(got.Entries))
	}

	var mid [16]byte
	mid[0] = 0x99
	cond := ConditionalHeader{MarkerID: mid, MarkerEpoch: 3, TxnID: 7}
	cplan, ok := PrepareConditionalBatch(MinSectorSize, entries)
	if !ok {
		t.Fatal("PrepareConditionalBatch failed")
	}
	crec := Record{Sequence: 5, Generation: 6, Kind: RecordKindConditionalBatch, Entries: entries, Conditional: cond}
	cn, err := EncodeBatchFrame(dst, MinSectorSize, crec, cplan, true)
	if err != nil {
		t.Fatalf("EncodeBatchFrame(cond): %v", err)
	}
	cgot, cpadded, err := DecodeRecord(dst[:cn], MinSectorSize, 5, nil, nil, false)
	if err != nil || cpadded != cn || cgot.Conditional != cond {
		t.Fatalf("DecodeRecord(cond): err=%v padded=%d cond=%+v", err, cpadded, cgot.Conditional)
	}

	// Window & conditional chain validation.
	fam, de, al, ak, err := ValidateRecordInWindow(crec, uint64(len(entries)), 5, RecordFamilyEmpty, 5, 0, 0)
	if err != nil || fam != RecordFamilyAtomic || al != 6 || ak != RecordKindConditionalBatch || de != 5 {
		t.Fatalf("ValidateRecordInWindow unexpected: fam=%d al=%d ak=%d err=%v", fam, al, ak, err)
	}
	chain, err := (ConditionalChain{}).Advance(crec)
	if err != nil {
		t.Fatalf("ConditionalChain.Advance: %v", err)
	}
	if _, err := chain.Advance(crec); !errors.Is(err, ErrRecordInvalid) {
		t.Fatalf("expected non-increasing txnID rejection, got %v", err)
	}
}

func TestCompressedBatchRecordRoundTripAndZeroAllocs(t *testing.T) {
	const count = 128
	entries := make([]BatchEntry, count)
	for i := range count {
		entries[i] = BatchEntry{
			Kind:  RecordKindPut,
			Key:   []byte(fmt.Sprintf("tenant/acme/orders/2026/%06d", i)),
			Value: []byte(fmt.Sprintf(`{"order":%d,"status":"settled","amount":12345}`, i)),
		}
	}
	plan, ok := PrepareBatch(MinSectorSize, entries)
	if !ok {
		t.Fatal("PrepareBatch failed")
	}
	buf := make([]byte, plan.PaddedSize())
	var encSc, decSc Scratch
	wireKind, _ := WireKindFor(RecordKindBatch)
	compPadded, ok := EncodeCompressedBatchRecordInto(buf, MinSectorSize, wireKind, 11, 22, entries, plan.PaddedSize(), &encSc)
	if !ok || compPadded >= plan.PaddedSize() {
		t.Fatalf("EncodeCompressedBatchRecordInto: ok=%v comp=%d raw=%d", ok, compPadded, plan.PaddedSize())
	}
	scratch := make([]BatchEntry, 0, count)
	got, padded, err := DecodeRecord(buf[:compPadded], MinSectorSize, 11, scratch, &decSc, false)
	if err != nil || padded != compPadded || got.Kind != RecordKindBatch || len(got.Entries) != count {
		t.Fatalf("DecodeRecord(compressed): err=%v padded=%d want=%d kind=%d len=%d", err, padded, compPadded, got.Kind, len(got.Entries))
	}
	for i := range count {
		if got.Entries[i].Kind != entries[i].Kind || !bytes.Equal(got.Entries[i].Key, entries[i].Key) || !bytes.Equal(got.Entries[i].Value, entries[i].Value) {
			t.Fatalf("entry %d mismatch", i)
		}
	}
	// Warm zero-alloc decode.
	allocs := testing.AllocsPerRun(100, func() {
		r, _, derr := DecodeRecord(buf[:compPadded], MinSectorSize, 11, scratch, &decSc, false)
		if derr != nil || len(r.Entries) != count {
			t.Fatal(derr)
		}
	})
	if allocs != 0 {
		t.Fatalf("DecodeRecord(compressed) allocs = %.2f, want 0", allocs)
	}
	// Tampering compressed body magic after re-sealing CRC must return semantic (non-truncatable) error.
	bad := append([]byte(nil), buf[:compPadded]...)
	bodyEnd := RecordPrefixSize + int(binary.LittleEndian.Uint32(bad[28:32]))
	bad[RecordPrefixSize] ^= 0xff
	WriteRecordTrailer(bad, bodyEnd, 22, Checksum(bad[:bodyEnd]))
	if _, _, err := DecodeRecord(bad, MinSectorSize, 11, scratch, &decSc, false); !errors.Is(err, ErrRecordInvalid) || errors.Is(err, ErrTruncatableTail) {
		t.Fatalf("expected non-truncatable ErrRecordInvalid, got %v", err)
	}
}

func FuzzDecodeRecord(f *testing.F) {
	var hdr [JournalHeaderSize]byte
	_, _ = EncodeJournalHeader(hdr[:], testJournalHeader())
	f.Add(hdr[:], uint32(MinSectorSize), uint64(1))
	dst := make([]byte, MinSectorSize)
	n, _ := EncodeRecord(dst, MinSectorSize, Record{Sequence: 1, Generation: 2, Kind: RecordKindPut, Key: []byte("k"), Value: []byte("v")})
	f.Add(dst[:n], uint32(MinSectorSize), uint64(1))
	f.Fuzz(func(t *testing.T, src []byte, sector uint32, seq uint64) {
		_, _ = DecodeJournalHeader(src)
		var sc Scratch
		_, _, _ = DecodeRecord(src, sector, seq, nil, &sc, true)
	})
}

func ExampleEncodeJournalHeader() {
	var sid, jid [16]byte
	sid[0], jid[0] = 1, 2
	h := JournalHeader{
		Format:         JournalFormat,
		StoreID:        sid,
		JournalID:      jid,
		PageSize:       4096,
		SectorSize:     MinSectorSize,
		BaseGeneration: 1,
		Capacity:       64 << 10,
		RecycleCount:   1,
	}
	var buf [JournalHeaderSize]byte
	raw, err := EncodeJournalHeader(buf[:], h)
	if err != nil {
		panic(err)
	}
	got, err := DecodeJournalHeader(raw)
	if err != nil {
		panic(err)
	}
	fmt.Println(got.PageSize, got.SectorSize, got.BaseGeneration)
	// Output:
	// 4096 512 1
}
