package storeframe

import (
	"bytes"
	"encoding/hex"
	"errors"
	"testing"
)

var testStoreID = [16]byte{
	0x10, 0x21, 0x32, 0x43, 0x54, 0x65, 0x76, 0x87,
	0x98, 0xa9, 0xba, 0xcb, 0xdc, 0xed, 0xfe, 0x0f,
}

func TestPostingPageGoldenFormat0(t *testing.T) {
	// Format-0 PageIndexPosting golden vector (4 KiB page, single segment, 2 entries).
	const pageSize = uint32(4096)
	header := PostingPageHeader{
		StoreID:    testStoreID,
		Generation: 7,
		LogicalID:  4,
		PageSize:   pageSize,
		IndexID:    1,
	}
	segments := []PostingSegment{{
		StreamID:    9,
		TupleHash:   0xfedc_ba98_7654_3210,
		Certificate: []byte(`"format0"`),
		Entries: []PostingEntry{
			{Chunk: 3, Bits: uint64(1) << 5},
			{Chunk: 5, Bits: uint64(1)<<1 | uint64(1)<<7},
		},
	}}
	encoded, err := EncodePostingPage(make([]byte, pageSize), header, segments, 32, 2)
	if err != nil {
		t.Fatal(err)
	}
	goldenRows := map[int]string{
		0x0000: "534a504147453030000040000200000000100000630000000700000000000000",
		0x0020: "0400000000000000102132435465768798a9bacbdcedfe0f0000000000000000",
		0x0040: "0000000001000000010000003000000013000000000000000000000000000000",
		0x0060: "090000000300000005000000030000001032547698badcfe0000000000000000",
		0x0080: "5000000013000000020000000000090022666f726d617430220a058200000000",
		0x0fe0: "000000000000000000000000000000000000000000000000aff25697500da968",
	}
	for off, wantHex := range goldenRows {
		want, err := hex.DecodeString(wantHex)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(encoded[off:off+len(want)], want) {
			t.Fatalf("offset %#x mismatch:\n got: %x\nwant: %x", off, encoded[off:off+len(want)], want)
		}
	}

	view, err := OpenPostingPage(encoded, 32, 2)
	if err != nil {
		t.Fatal(err)
	}
	if view.Len() != 1 {
		t.Fatalf("Len = %d, want 1", view.Len())
	}
	seg, ok := view.Lookup(9)
	if !ok || !bytes.Equal(seg.Certificate(), []byte(`"format0"`)) {
		t.Fatalf("Lookup(9) mismatch: ok=%v cert=%q", ok, seg.Certificate())
	}
	it := seg.Iterator()
	var got []PostingEntry
	for {
		e, ok := it.Next()
		if !ok {
			break
		}
		got = append(got, e)
	}
	if len(got) != 2 || got[0] != segments[0].Entries[0] || got[1] != segments[0].Entries[1] {
		t.Fatalf("entries mismatch: %+v", got)
	}
	count, size, err := PostingPagePrefix(segments[0].Entries, 4)
	if err != nil || count != 1 || size != 1 {
		t.Fatalf("PostingPagePrefix = (%d, %d, %v), want (1, 1, nil)", count, size, err)
	}
}

func TestInlineSuperblockGoldenFormat0(t *testing.T) {
	// Format-0 SJINL000 empty inline superblock golden vector (4 KiB fixed root).
	const pageSize = uint32(4096)
	var state [InlineSuperblockStateSize]byte
	// Encoding of format0EmptyState(7, 4096): NextLogicalID=1, MaxPageSize=64KiB,
	// MaxKeyBytes=256, InlineValueBytes=512, MaxDocumentBytes=4MiB.
	r0, _ := hex.DecodeString("0000000000000000000000000000000001000000000000000000000000000000")
	r1, _ := hex.DecodeString("0000000000000000000000000000010000000000000000000000000000000000")
	r2, _ := hex.DecodeString("0000000000010000000200000000400000000000000000000000000000000000")
	copy(state[0:], r0)
	copy(state[32:], r1)
	copy(state[96:], r2)

	hdr := SuperblockHeader{
		StoreID:    testStoreID,
		Generation: 7,
		FileEnd:    4 * uint64(pageSize),
		PageSize:   pageSize,
	}
	encoded, err := EncodeInlineEnvelope(make([]byte, InlineSuperblockSize), hdr, state[:], nil)
	if err != nil {
		t.Fatal(err)
	}
	goldenRows := map[int]string{
		0x0000: "534a494e4c303030000000000010000000000000001000000700000000000000",
		0x0020: "f8ffffffffffffff004000000000000000000000000000000000000000000000",
		0x0040: "0000000000000000102132435465768798a9bacbdcedfe0f0000000000000000",
		0x0fe0: "000000000000000000000000000000000000000000000000a6756b5d598a94a2",
	}
	for off, wantHex := range goldenRows {
		want, _ := hex.DecodeString(wantHex)
		if !bytes.Equal(encoded[off:off+len(want)], want) {
			t.Fatalf("offset %#x mismatch:\n got: %x\nwant: %x", off, encoded[off:off+len(want)], want)
		}
	}
	gotHdr, gotState, gotTail, err := DecodeInlineEnvelope(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if gotHdr != hdr || !bytes.Equal(gotState, state[:]) || len(gotTail) != InlineSuperblockChecksumFrom-InlineSuperblockStateEnd {
		t.Fatalf("decoded envelope mismatch: %+v", gotHdr)
	}
	// Slot offset alternation.
	if off, err := SuperblockSlotOffset(1, 4096); err != nil || off != 0 {
		t.Fatalf("slot 1 = (%d, %v)", off, err)
	}
	if off, err := SuperblockSlotOffset(2, 4096); err != nil || off != 4096 {
		t.Fatalf("slot 2 = (%d, %v)", off, err)
	}
	// Free delta record round-trip.
	var recBuf [InlineFreeDeltaRecordSize]byte
	wantRec := InlineFreeDeltaRecord{Op: 1, Offset: 8192, Length: 4096, RetiredGeneration: 5}
	EncodeInlineFreeDeltaRecord(recBuf[:], wantRec)
	gotRec, err := DecodeInlineFreeDeltaRecord(recBuf[:])
	if err != nil || gotRec != wantRec {
		t.Fatalf("free delta mismatch: %+v %v", gotRec, err)
	}
	// Corrupt CRC fails closed.
	corrupt := bytes.Clone(encoded)
	corrupt[100] ^= 1
	if _, _, _, err := DecodeInlineEnvelope(corrupt); !errors.Is(err, ErrSuperblockCorrupt) {
		t.Fatalf("expected ErrSuperblockCorrupt, got %v", err)
	}
}

func TestPageCatalogCanonicalAndSegmentChain(t *testing.T) {
	def := PageCatalogDefinition{
		Indexes: []PageCatalogIndex{
			{Name: "by_email", Paths: []string{"/email"}, Unique: true},
			{Name: "by_email_dup", Paths: []string{"/email"}, Unique: false},
			{Name: "by_region_ts", Paths: []string{"/region", "/ts"}},
		},
		TinIndexes: []PageCatalogTinIndex{
			{Name: "body_ft", Path: "/body"},
		},
		SkipPaths: []string{"/ts", "/amount"},
		Schema: &PageCatalogSchema{
			Root: PageCatalogSchemaObject,
			Fields: []PageCatalogSchemaField{
				{Path: "/email", Types: PageCatalogSchemaString, Required: true},
				{Path: "/ts", Types: PageCatalogSchemaNumber | PageCatalogSchemaInteger},
			},
		},
	}
	cat, err := BuildCanonicalPageCatalog(def)
	if err != nil {
		t.Fatal(err)
	}
	if cat.PhysicalIndexCount() != 2 {
		t.Fatalf("physical count = %d, want 2", cat.PhysicalIndexCount())
	}
	raw := cat.AppendCanonical(nil)
	reopened, err := OpenCanonicalPageCatalog(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !cat.Equal(reopened) {
		t.Fatal("reopened catalog not byte-equal")
	}
	// Reject tin shadowing exact alias.
	bad := def
	bad.TinIndexes = []PageCatalogTinIndex{{Name: "by_email", Path: "/body"}}
	if _, err := BuildCanonicalPageCatalog(bad); !errors.Is(err, ErrPageCatalogDefinition) {
		t.Fatalf("expected ErrPageCatalogDefinition, got %v", err)
	}
	// Segment encode + chain open round-trip.
	const pageSize = uint32(4096)
	segCount, ok := cat.SegmentCountFor(pageSize)
	if !ok || segCount != 1 {
		t.Fatalf("SegmentCountFor = (%d, %v), want (1, true)", segCount, ok)
	}
	bounds := PageCatalogBounds{
		StoreID: testStoreID, Generation: 3, PageSize: pageSize,
		DataStart: 8192, FileEnd: 16384, NextLogicalID: 10,
		TotalBytes: uint32(cat.CanonicalSize()), ExpectedDigest: cat.Digest(),
	}
	segPage, err := EncodePageCatalogSegment(make([]byte, pageSize), PageCatalogSegmentHeader{
		StoreID: testStoreID, Generation: 3, LogicalID: 2, Ordinal: 0,
	}, cat, bounds)
	if err != nil {
		t.Fatal(err)
	}
	chainCat, err := OpenPageCatalogChain([]PageCatalogChainPage{{
		Ref:  PageRef{Offset: 8192, LogicalID: 2, Generation: 3, Length: pageSize, Kind: PageCatalogSegment},
		Page: segPage,
	}}, bounds)
	if err != nil {
		t.Fatal(err)
	}
	if !cat.Equal(chainCat) {
		t.Fatal("chain catalog mismatch")
	}
}

func FuzzOpenPageAndCatalog(f *testing.F) {
	cat, _ := BuildCanonicalPageCatalog(PageCatalogDefinition{
		Indexes: []PageCatalogIndex{{Name: "k", Paths: []string{"/k"}}},
	})
	f.Add(cat.AppendCanonical(nil))
	f.Add([]byte("SJCATC00"))
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = OpenCanonicalPageCatalog(data)
		_, _, _ = OpenPage(data)
		_, _, _, _ = DecodeInlineEnvelope(data)
		_, _ = OpenPostingPage(data, 64, 8)
	})
}
