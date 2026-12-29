package storeframe_test

import (
	"fmt"

	"github.com/thesyncim/vibecodec/storeframe"
)

func ExampleBuildCanonicalPageCatalog() {
	cat, err := storeframe.BuildCanonicalPageCatalog(storeframe.PageCatalogDefinition{
		Indexes: []storeframe.PageCatalogIndex{
			{Name: "by_email", Paths: []string{"/email"}, Unique: true},
			{Name: "email_alias", Paths: []string{"/email"}},
		},
		SkipPaths: []string{"/created_at"},
	})
	if err != nil {
		panic(err)
	}
	reopened, err := storeframe.OpenCanonicalPageCatalog(cat.AppendCanonical(nil))
	if err != nil {
		panic(err)
	}
	fmt.Printf("equal=%v physical=%d segments=%d\n",
		cat.Equal(reopened), reopened.PhysicalIndexCount(), reopened.SegmentCount())
	// Output:
	// equal=true physical=1 segments=1
}
