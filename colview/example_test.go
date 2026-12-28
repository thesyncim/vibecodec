package colview_test

import (
	"fmt"

	"github.com/thesyncim/vibecodec/colview"
)

func ExampleTableView() {
	tv := colview.NewTableView([]colview.ColView{
		{
			Name:     "id",
			Kind:     colview.ColInt64,
			RowCount: 3,
			Ints:     []int64{10, 20, 30},
		},
		{
			Name:     "score",
			Kind:     colview.ColFloat64,
			RowCount: 3,
			Floats:   []float64{1.5, 0, 3.5},
			Nulls:    []uint64{1 << 1}, // row 1 is NULL
		},
	}, 3)
	if err := tv.Validate(); err != nil {
		panic(err)
	}
	for r := range tv.Len() {
		id, _ := tv.Int64(0, r)
		score, ok := tv.Float64(1, r)
		fmt.Printf("row=%d id=%d score_ok=%v score=%.1f\n", r, id, ok, score)
	}
	// Output:
	// row=0 id=10 score_ok=true score=1.5
	// row=1 id=20 score_ok=false score=0.0
	// row=2 id=30 score_ok=true score=3.5
}
