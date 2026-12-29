package vli1

import (
	"encoding/binary"
	"fmt"
	"math/rand"
	"sort"
	"testing"
)

func TestVLI1ParseASCIIDecimal(t *testing.T) {
	cases := []struct {
		in   string
		want uint64
		ok   bool
	}{
		{"0", 0, true},
		{"42", 42, true},
		{"12345678", 12345678, true},
		{"9999999999999999999", 9999999999999999999, true},
		{"18446744073709551615", 0, false}, // 20 digits > vli1MaxDecimalDigits (19)
		{"", 0, false},
		{"-1", 0, false},
		{"12a4", 0, false},
		{"1234567a", 0, false},
		{"99999999999999999999", 0, false},
	}
	for _, tc := range cases {
		got, ok := ParseASCIIDecimal([]byte(tc.in))
		if ok != tc.ok || got != tc.want {
			t.Fatalf("ParseASCIIDecimal(%q) = (%d, %v), want (%d, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
	var word [8]byte
	copy(word[:], "98765432")
	got, ok := ParseASCIIDecimal8SWAR(binary.LittleEndian.Uint64(word[:]))
	if !ok || got != 98765432 {
		t.Fatalf("ParseASCIIDecimal8SWAR = (%d, %v), want (98765432, true)", got, ok)
	}
}

func TestVLI1BuildSearchAndSIMDParity(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	for _, n := range []int{1, 2, 7, 16, 31, 64, 128, 256} {
		keys := make([]uint64, n)
		cur := uint64(100)
		for i := range keys {
			cur += uint64(1 + rng.Intn(50))
			keys[i] = cur
		}
		var m Model
		m.Build(keys, 0)
		queries := make([]uint64, 0, 64)
		queries = append(queries, 0, keys[0]-1, keys[0], keys[n-1], keys[n-1]+10)
		for i := 0; i < 40; i++ {
			queries = append(queries, keys[rng.Intn(n)]+uint64(rng.Intn(3)))
		}
		for _, q := range queries {
			lo, hi := 0, n-1
			if m.active != 0 && q >= m.base {
				lo, hi = m.Bounds(n, q)
			}
			gotScalar := vli1UpperBoundScalar(keys, lo, hi, q)
			gotImpl := vli1UpperBound(keys, lo, hi, q)
			if gotScalar != gotImpl {
				t.Fatalf("n=%d q=%d: scalar=%d impl=%d", n, q, gotScalar, gotImpl)
			}
			want := sort.Search(n, func(i int) bool { return keys[i] > q })
			if m.active == 0 || q >= m.base {
				if gotImpl != want {
					t.Fatalf("n=%d q=%d: upperBound=%d want=%d", n, q, gotImpl, want)
				}
			}
			floor, exact := SearchFloor(keys, &m, q)
			if want == 0 {
				if exact {
					t.Fatalf("n=%d q=%d: unexpected exact %d", n, q, floor)
				}
			} else {
				wantExact := keys[want-1] == q
				if floor != want-1 || exact != wantExact {
					t.Fatalf("n=%d q=%d: floor=(%d,%v) want=(%d,%v)", n, q, floor, exact, want-1, wantExact)
				}
			}
		}
	}
}

func TestVLI1BuildASCIIDecimal(t *testing.T) {
	const n = 256
	raw := make([]string, n)
	search := make([]uint64, n)
	for i := range n {
		raw[i] = fmt.Sprintf("user:%08d", i*7+10)
		search[i] = uint64(i*7 + 10)
	}
	var m Model
	ok := m.BuildASCIIDecimal(search, n, 0, 5, []byte("user:"), func(i int) []byte { return []byte(raw[i]) })
	if !ok {
		t.Fatalf("BuildASCIIDecimal returned false")
	}
	for i := range n {
		idx, found := SearchFloor(search, &m, search[i])
		if !found || idx != i {
			t.Fatalf("i=%d: got (%d,%v)", i, idx, found)
		}
	}
}

func TestVLI1ZeroAllocsWarm(t *testing.T) {
	keys := make([]uint64, 512)
	for i := range keys {
		keys[i] = uint64(i * 13)
	}
	var m Model
	m.Build(keys, 0)
	allocs := testing.AllocsPerRun(500, func() {
		idx, ok := SearchFloor(keys, &m, 1300)
		if !ok || idx != 100 {
			t.Fatalf("bad result: (%d,%v)", idx, ok)
		}
	})
	if allocs != 0 {
		t.Fatalf("SearchFloor allocs = %.2f, want 0", allocs)
	}
}

func FuzzVLI1ParseASCIIDecimal(f *testing.F) {
	f.Add([]byte("0"))
	f.Add([]byte("12345678901234567890"))
	f.Add([]byte("99999999"))
	f.Add([]byte("1234x678"))
	f.Fuzz(func(t *testing.T, data []byte) {
		v, ok := ParseASCIIDecimal(data)
		if ok {
			if len(data) == 0 {
				t.Fatalf("empty input succeeded")
			}
			for _, b := range data {
				if b < '0' || b > '9' {
					t.Fatalf("non-digit accepted: %q", data)
				}
			}
			_ = v
		}
	})
}
