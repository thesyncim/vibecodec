package fielddelta_test

import (
	"fmt"

	"github.com/thesyncim/vibecodec/fielddelta"
)

func ExampleSpliceCanonicalJSONIntField() {
	doc := []byte(`{"id":1,"cnt":41}`)
	out, newVal, unchanged, ok := fielddelta.SpliceCanonicalJSONIntField(
		make([]byte, 0, 32), doc, []byte(`"cnt":`), fielddelta.OpAddInt64, 1,
	)
	fmt.Printf("ok=%v unchanged=%v val=%d doc=%s\n", ok, unchanged, newVal, out)
	// Output:
	// ok=true unchanged=false val=42 doc={"id":1,"cnt":42}
}
