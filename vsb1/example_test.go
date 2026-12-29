package vsb1_test

import (
	"fmt"

	"github.com/thesyncim/vibecodec/vsb1"
)

func ExampleAppendInto() {
	id := vsb1.Identity{
		Generation: 12,
		RowCount:   4096,
	}
	sec := vsb1.Sections{
		VZM1: []byte("zonemap"),
		TVC1: []byte("correlation"),
	}
	wire, err := vsb1.AppendInto(nil, id, sec)
	if err != nil {
		panic(err)
	}
	var view vsb1.View
	if err := vsb1.OpenInto(wire, &view); err != nil {
		panic(err)
	}
	fmt.Printf("gen=%d rows=%d vzm1=%s tvc1=%s\n", view.Identity.Generation, view.Identity.RowCount, view.Sections.VZM1, view.Sections.TVC1)
	// Output:
	// gen=12 rows=4096 vzm1=zonemap tvc1=correlation
}
