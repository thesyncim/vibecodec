package structural

import (
	"encoding/binary"
	"fmt"
	"testing"
)

func TestCountRangeU32AndScratchLifecycle(t *testing.T) {
	for _, rows := range []int{0, 1, 7, 8, 15, 16, 17, 63, 128} {
		data := make([]byte, rows*4)
		for i := range rows {
			binary.LittleEndian.PutUint32(data[i*4:], uint32(i*3))
		}
		for _, r := range [][2]uint32{{0, 0}, {0, 10}, {10, 50}, {100, 300}, {500, 600}} {
			got := CountRangeU32(data, rows, r[0], r[1])
			want := countStructuralRangeU32Scalar(data, rows, r[0], r[1])
			if got != want {
				t.Fatalf("rows=%d range=[%d,%d] got=%d want=%d", rows, r[0], r[1], got, want)
			}
		}
	}

	var sc StructuralScratch
	_, _ = EncodeStructuralStringsInto(nil, [][]byte{[]byte("alpha"), []byte("beta")}, &sc)
	sc.ClearBorrowed()
	if sc.RetainedBytes() < 0 {
		t.Fatal("negative RetainedBytes")
	}
	var nilSc *StructuralScratch
	nilSc.ClearBorrowed()
	if nilSc.RetainedBytes() != 0 {
		t.Fatal("nil RetainedBytes != 0")
	}
}

func ExampleCountRangeU32() {
	data := make([]byte, 8*4)
	for i := range 8 {
		binary.LittleEndian.PutUint32(data[i*4:], uint32(i*10))
	}
	fmt.Println(CountRangeU32(data, 8, 20, 50))
	// Output:
	// 4
}
