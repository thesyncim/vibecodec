package pool

import "testing"

func TestPoolAndReuseHelpers(t *testing.T) {
	type buf struct {
		b []byte
		s []int64
	}
	p := NewPool(func() *buf { return &buf{b: make([]byte, 0, 64)} }, func(v *buf) bool {
		v.b = ReuseBytes(v.b, 128)
		v.s = ReuseCap(v.s, 16)
		return true
	})

	v := p.Get()
	v.b = append(v.b, "hello"...)
	v.s = append(v.s, 1, 2, 3)
	p.Put(v)
	p.Put(nil)

	if len(v.b) != 0 || cap(v.b) < 64 {
		t.Fatalf("unexpected byte slice after reset: len=%d cap=%d", len(v.b), cap(v.b))
	}
	if len(v.s) != 0 {
		t.Fatalf("unexpected int64 slice len after reset: %d", len(v.s))
	}
	if got := ReuseBytes(make([]byte, 256), 128); got != nil {
		t.Fatalf("expected oversized byte slice to be dropped")
	}
	if got := ReuseCap(make([]int64, 32), 16); got != nil {
		t.Fatalf("expected oversized int64 slice to be dropped")
	}
}
