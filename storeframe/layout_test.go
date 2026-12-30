package storeframe

import (
	"errors"
	"testing"
)

func TestMutableStoreLayout(t *testing.T) {
	l4k, err := MutableStoreLayout(4096)
	if err != nil {
		t.Fatal(err)
	}
	if l4k.RootOffsets != ([SuperblockCopies]uint64{0, 4096}) {
		t.Fatalf("4k RootOffsets = %v", l4k.RootOffsets)
	}
	if l4k.MaterializationJournalOffsets != ([materializationJournalCopies]uint64{8192, 12288}) {
		t.Fatalf("4k journal offsets = %v", l4k.MaterializationJournalOffsets)
	}
	if l4k.DataStart != 16384 {
		t.Fatalf("4k DataStart = %d, want 16384", l4k.DataStart)
	}

	l16k, err := MutableStoreLayout(16384)
	if err != nil {
		t.Fatal(err)
	}
	if l16k.DataStart != 49152 {
		t.Fatalf("16k DataStart = %d, want 49152", l16k.DataStart)
	}

	for _, bad := range []uint32{0, 1024, 6000, MaxPhysicalPageSize * 2} {
		if _, err := MutableStoreLayout(bad); !errors.Is(err, ErrInvalidWrite) {
			t.Fatalf("MutableStoreLayout(%d) = %v, want ErrInvalidWrite", bad, err)
		}
	}
}

func TestValidPageExtentSizeAndSealInitializedPage(t *testing.T) {
	if !ValidPageExtentSize(PagePrimaryExactPack, 12288) {
		t.Fatal("expected 12 KiB pack extent to be valid")
	}
	if ValidPageExtentSize(PagePrimaryExactRoot, 12288) {
		t.Fatal("expected non-power-of-two root extent to be invalid")
	}
	var storeID [16]byte
	storeID[0] = 7
	page := make([]byte, 4096)
	payload, err := InitPage(page, PageHeader{
		StoreID: storeID, Generation: 1, LogicalID: 2,
		PageSize: 4096, PayloadLength: 8, Kind: PagePrimaryExactLeaf,
	})
	if err != nil {
		t.Fatal(err)
	}
	copy(payload, "12345678")
	if _, err := SealInitializedPage(page); err != nil {
		t.Fatal(err)
	}
	hdr, got, err := OpenPage(page)
	if err != nil || string(got) != "12345678" || hdr.LogicalID != 2 {
		t.Fatalf("OpenPage = (%+v, %q, %v)", hdr, got, err)
	}
}
