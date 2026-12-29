package tablet_test

import (
	"testing"

	"github.com/thesyncim/vibecodec/tablet"
)

func FuzzOpenPage(f *testing.F) {
	hdr := tablet.PageHeader{
		StoreID:       testStoreID(),
		Generation:    1,
		LogicalID:     tablet.PrimaryLeafLogicalIDBase,
		PageSize:      4096,
		PayloadLength: 8,
		Kind:          tablet.PagePrimaryLeaf,
	}
	buf := make([]byte, 4096)
	p, _ := tablet.InitPage(buf, hdr)
	copy(p, "seeddata")
	_, _ = tablet.SealPage(buf)
	f.Add(buf)
	f.Add([]byte("SJPAGE00"))
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _, _ = tablet.OpenPage(data)
	})
}

func FuzzOpenTabletAnchorMap(f *testing.F) {
	img, _ := tablet.EncodeTabletAnchorMap(
		make([]byte, 2048),
		tablet.TabletAnchorMapHeader{TabletID: 1, Generation: 1},
		0,
		[]tablet.TabletAnchorMapAnchor{
			{Fence: []byte("m"), Bucket: 1},
			{Fence: []byte("z"), Bucket: 2},
		},
	)
	f.Add(img)
	f.Add([]byte("AMLAB000"))
	f.Fuzz(func(t *testing.T, data []byte) {
		view, err := tablet.OpenTabletAnchorMap(data)
		if err != nil {
			return
		}
		_ = view.RouteHashed(0, []byte("abc"))
	})
}

func FuzzOpenGlobalTabletCatalogNode(f *testing.F) {
	storeID := testStoreID()
	ref := tablet.PageRef{Offset: 4096, LogicalID: tablet.GlobalTabletCatalogRootLogicalID, Generation: 1, Length: tablet.GlobalTabletCatalogRootBytes, Kind: tablet.PagePrimaryCatalog}
	bounds := tablet.GlobalTabletCatalogBounds{StoreID: storeID, SelectedRootGeneration: 1, FileEnd: 1 << 20, NextLogicalID: tablet.GlobalTabletCatalogFirstDynamicLogicalID + 8}
	f.Add([]byte("SJPAGE00"))
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = tablet.OpenGlobalTabletCatalogNode(data, ref, bounds)
	})
}

func FuzzOpenGlobalTabletCatalogLocator(f *testing.F) {
	storeID := testStoreID()
	locID, _ := tablet.GlobalTabletCatalogLocatorLogicalID(0)
	ref := tablet.PageRef{Offset: 4096, LogicalID: locID, Generation: 1, Length: tablet.GlobalTabletCatalogLocatorBytes, Kind: tablet.PagePrimaryLocator}
	bounds := tablet.GlobalTabletCatalogBounds{StoreID: storeID, SelectedRootGeneration: 1, FileEnd: 1 << 20, NextLogicalID: tablet.GlobalTabletCatalogFirstDynamicLogicalID + 8}
	img, _ := tablet.EncodeGlobalTabletCatalogLocatorPage(
		make([]byte, tablet.GlobalTabletCatalogLocatorBytes),
		storeID, 1, 0, 0, bounds,
		[]tablet.GlobalTabletCatalogLocatorEntry{{LocalID: 0, PageID: 0, RowSlot: 0, State: tablet.GlobalTabletCatalogLocatorLive}},
	)
	f.Add(img)
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = tablet.OpenGlobalTabletCatalogLocator(data, ref, bounds)
	})
}
