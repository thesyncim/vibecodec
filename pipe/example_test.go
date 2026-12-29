package pipe_test

import (
	"fmt"

	"github.com/thesyncim/vibecodec/pipe"
)

func ExampleBuildDictColumn() {
	rows := [][]byte{
		[]byte("us-east-1"),
		[]byte("eu-west-1"),
		[]byte("us-east-1"),
		[]byte("ap-south-1"),
	}
	col := pipe.BuildDictColumn(rows, nil)
	var bs pipe.DictBitset
	sel := pipe.EvalDictPrefixFilter(col, []byte("us-"), &bs, nil)
	fmt.Printf("card=%d matched=%v\n", col.Card(), sel)
	// Output:
	// card=3 matched=[0 2]
}

func ExampleEvalFORDeltaRangeSumInto() {
	block := pipe.PackFORDeltaBlock([]int64{10, 20, 30, 40, 50})
	res, sel, err := pipe.EvalFORDeltaRangeSumInto([]pipe.FORDeltaBlock{block}, 20, 40, nil, true)
	if err != nil {
		panic(err)
	}
	fmt.Printf("count=%d sum=%d overflow=%v sel=%v\n", res.Count, res.Sum, res.Overflow, sel)
	// Output:
	// count=3 sum=90 overflow=false sel=[1 2 3]
}

func ExampleHashJoinCountInto() {
	buildKeys := []int64{1, 2, 2, 3}
	probeKeys := []int64{2, 3, 4}
	var sc pipe.RadixJoinScratch
	fmt.Printf("matches=%d\n", pipe.HashJoinCountInto(buildKeys, probeKeys, &sc))
	// Output:
	// matches=3
}
