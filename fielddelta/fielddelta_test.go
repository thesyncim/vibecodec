package fielddelta

import (
	"math"
	"testing"
)

func TestFieldNameAndStrictInt64(t *testing.T) {
	if got := string(FieldNameFromKeyToken([]byte(`"cnt":`))); got != "cnt" {
		t.Fatalf("got %q, want cnt", got)
	}
	if got := FieldNameFromKeyToken([]byte(`cnt:`)); got != nil {
		t.Fatalf("expected nil, got %q", got)
	}
	cases := []struct {
		in   string
		want int64
		ok   bool
	}{
		{"0", 0, true},
		{"-0", 0, true},
		{"42", 42, true},
		{"9223372036854775807", math.MaxInt64, true},
		{"-9223372036854775808", math.MinInt64, true},
		{"9223372036854775808", 0, false},
		{"-9223372036854775809", 0, false},
		{"", 0, false},
		{"-", 0, false},
		{"+1", 0, false},
		{"1.0", 0, false},
	}
	for _, tc := range cases {
		got, ok := ParseStrictInt64ASCII([]byte(tc.in))
		if ok != tc.ok || got != tc.want {
			t.Errorf("ParseStrictInt64ASCII(%q) = (%d, %v), want (%d, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestSpliceCanonicalJSONIntField(t *testing.T) {
	doc := []byte(`{"id":1,"meta":{"cnt":99,"s":"a\"b"},"cnt":-5,"tag":"ok"}`)
	dst := make([]byte, 0, 128)
	out, val, unchanged, ok := SpliceCanonicalJSONIntField(dst, doc, []byte(`"cnt":`), OpAddInt64, 12)
	if !ok || unchanged || val != 7 || string(out) != `{"id":1,"meta":{"cnt":99,"s":"a\"b"},"cnt":7,"tag":"ok"}` {
		t.Fatalf("add got (%q, %d, %v, %v)", out, val, unchanged, ok)
	}
	_, val, unchanged, ok = SpliceCanonicalJSONIntField(dst[:0], doc, []byte(`"cnt":`), OpSetInt64, -5)
	if !ok || !unchanged || val != -5 {
		t.Fatalf("unchanged set got (%d, %v, %v)", val, unchanged, ok)
	}
	// Overflow rejected.
	if _, _, _, ok := SpliceCanonicalJSONIntField(dst[:0], []byte(`{"n":9223372036854775807}`), []byte(`"n":`), OpAddInt64, 1); ok {
		t.Fatal("expected overflow rejection")
	}
	// Signed bit-width bound rejected.
	if _, _, _, ok := SpliceCanonicalJSONIntField(dst[:0], []byte(`{"n":100}`), []byte(`"n":`), OpWithin(OpAddInt64, 8), 50); ok {
		t.Fatal("expected int8 overflow rejection")
	}
	// Non-integer literals & leading zeros rejected.
	for _, bad := range []string{`{"n":1.5}`, `{"n":01}`, `{"n":"5"}`, `{"n":true}`, `{"meta":{"n":1}}`, `not-json`} {
		if _, _, _, ok := SpliceCanonicalJSONIntField(dst[:0], []byte(bad), []byte(`"n":`), OpAddInt64, 1); ok {
			t.Errorf("expected rejection for %s", bad)
		}
	}
	// Zero allocs on warm buffer.
	allocs := testing.AllocsPerRun(100, func() {
		_, _, _, ok := SpliceCanonicalJSONIntField(dst[:0], doc, []byte(`"cnt":`), OpAddInt64, 1)
		if !ok {
			t.Fatal("unexpected failure")
		}
	})
	if allocs != 0 {
		t.Fatalf("allocs = %v, want 0", allocs)
	}
}

func TestScanAndSkipJSON(t *testing.T) {
	raw := []byte(`  {"a":[1,"x\"y",{"z":true}],"b":42}`)
	ws := SkipJSONWS(raw, 0)
	if ws != 2 {
		t.Fatalf("ws = %d, want 2", ws)
	}
	end := SkipJSONValue(raw, ws, len(raw), true)
	if end != len(raw) {
		t.Fatalf("SkipJSONValue = %d, want %d", end, len(raw))
	}
	if _, ok := ParseCanonicalJSONIntFieldValue([]byte(`{"x":123}`), []byte(`"x":`)); !ok {
		t.Fatal("expected parse ok")
	}
}

func FuzzSpliceCanonicalJSONIntField(f *testing.F) {
	f.Add([]byte(`{"cnt":42}`), []byte(`"cnt":`), uint8(OpAddInt64), int64(3))
	f.Add([]byte(`{"a":"x\"y","n":-10}`), []byte(`"n":`), uint8(OpSetInt64), int64(99))
	dst := make([]byte, 0, 256)
	f.Fuzz(func(t *testing.T, doc, key []byte, op uint8, operand int64) {
		_, _, _, _ = SpliceCanonicalJSONIntField(dst[:0], doc, key, op&1, operand)
	})
}
