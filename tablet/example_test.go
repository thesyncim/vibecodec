package tablet_test

import (
	"fmt"

	"github.com/thesyncim/vibecodec/tablet"
)

func ExampleEncodeTabletAnchorMap() {
	var storeID [16]byte
	storeID[0] = 1
	img, err := tablet.EncodeTabletAnchorMap(
		make([]byte, 2048),
		tablet.TabletAnchorMapHeader{TabletID: 1, Generation: 1},
		0,
		[]tablet.TabletAnchorMapAnchor{
			{Fence: []byte("users/100"), Bucket: 1},
			{Fence: []byte("users/200"), Bucket: 2},
		},
	)
	if err != nil {
		panic(err)
	}
	view, err := tablet.OpenTabletAnchorMap(img)
	if err != nil {
		panic(err)
	}
	r := view.Route(storeID, []byte("users/150"))
	fmt.Printf("buckets=%d routed=%d\n", view.BucketCount(), r.Bucket)
	// Output:
	// buckets=3 routed=1
}

func ExampleGlobalTabletCatalogCatalogGeometry() {
	bounds, ok := tablet.GlobalTabletCatalogCatalogGeometry(1000, 255)
	if !ok {
		panic("geometry unavailable")
	}
	fmt.Printf("levels=%d pointPages=%d leafFanout>=28:%v\n",
		bounds.Levels, bounds.PointPages, bounds.LeafFanout >= tablet.GlobalTabletCatalogMinimumNodeFanout)
	// Output:
	// levels=2 pointPages=2 leafFanout>=28:true
}
