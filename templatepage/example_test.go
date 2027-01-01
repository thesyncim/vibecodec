package templatepage_test

import (
	"fmt"

	"github.com/thesyncim/vibecodec/templatepage"
)

func Example() {
	rows := make([][]byte, 32)
	refs := []string{"mail", "ads", "organic", "direct"}
	for i := range rows {
		rows[i] = fmt.Appendf(nil, "https://shop.example.com/product/%08d?ref=%s", 1000+i, refs[i%len(refs)])
	}

	pageBytes, err := templatepage.Encode(rows, nil, templatepage.Options{})
	if err != nil {
		panic(err)
	}
	page, err := templatepage.Open(pageBytes)
	if err != nil {
		panic(err)
	}

	// Push down an equality predicate directly on encoded parts.
	bits := make([]uint64, templatepage.BitsetWords(page.RowCount()))
	var sc templatepage.FilterScratch
	exact, err := page.EvalPredicate(
		templatepage.EqString("https://shop.example.com/product/00001005?ref=ads"),
		bits,
		&sc,
	)
	if err != nil {
		panic(err)
	}

	// Update a single row in place; only the product ID part stream changes.
	upd, err := templatepage.UpdateRows(pageBytes, []templatepage.RowUpdate{
		{Row: 5, Value: []byte("https://shop.example.com/product/00001020?ref=ads")},
	})
	if err != nil {
		panic(err)
	}
	updated, err := templatepage.Open(upd.Page)
	if err != nil {
		panic(err)
	}
	val, _, err := updated.DecodeRow(5, nil)
	if err != nil {
		panic(err)
	}

	fmt.Printf("templates=%d exact=%v matched=%d inPlace=%v updated=%s\n",
		page.TemplateCount(), exact, (bits[0]>>5)&1, upd.InPlace, val)
	// Output:
	// templates=1 exact=true matched=1 inPlace=true updated=https://shop.example.com/product/00001020?ref=ads
}
