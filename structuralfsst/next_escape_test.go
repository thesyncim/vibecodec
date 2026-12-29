package structuralfsst

import (
	"fmt"
	"testing"
)

func TestNextEscapeMatchesScalar(t *testing.T) {
	for _, n := range []int{0, 1, 15, 16, 17, 31, 32, 33, 64, 97} {
		buf := make([]byte, n)
		if got := NextEscape(buf); got != n {
			t.Fatalf("n=%d absent got=%d want=%d", n, got, n)
		}
		for _, pos := range []int{0, n / 2, n - 1} {
			if pos < 0 || pos >= n {
				continue
			}
			buf[pos] = EscapeCode
			if got := NextEscape(buf); got != pos {
				t.Fatalf("n=%d pos=%d got=%d", n, pos, got)
			}
			buf[pos] = 0
		}
	}
}

func ExampleNextEscape() {
	codes := []byte{1, 2, 3, EscapeCode, 'x', 4}
	fmt.Println(NextEscape(codes))
	// Output:
	// 3
}
