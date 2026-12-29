package bloom

import (
	"fmt"
	"math"
	"math/bits"
	"strings"
	"testing"
)

func TestSplitBlockBloom64(t *testing.T) {
	var f SplitBlockBloom64
	if f.Active() || f.LenBlocks() != 0 || f.ByteSize() != 0 {
		t.Fatal("zero value must be inactive")
	}
	if !f.MayContainUint64(42) || !f.MayContainBytes([]byte("abc")) {
		t.Fatal("inactive filter must admit all")
	}

	const n = 10_000
	f.Reset(n)
	if !f.Active() || f.LenBlocks() == 0 || f.ByteSize() != f.LenBlocks()*64 {
		t.Fatal("reset filter must be active")
	}
	for i := range n {
		f.InsertUint64(uint64(i))
	}
	for i := range n {
		if !f.MayContainUint64(uint64(i)) {
			t.Fatalf("false negative for key %d", i)
		}
	}

	fp := 0
	const probes = 20_000
	for i := n; i < n+probes; i++ {
		if f.MayContainUint64(uint64(i)) {
			fp++
		}
	}
	fpr := float64(fp) / probes
	if fpr > 0.02 {
		t.Fatalf("FPR too high: %.4f (%d/%d)", fpr, fp, probes)
	}

	// MayContainHashesMask parity against single MayContainHash.
	hashes := make([]uint64, 64)
	var wantMask uint64
	for i := range 64 {
		h := SplitBlockHashUint64(uint64(i*2 + n - 64))
		hashes[i] = h
		if f.MayContainHash(h) {
			wantMask |= uint64(1) << uint(i)
		}
	}
	if got := f.MayContainHashesMask(hashes); got != wantMask {
		t.Fatalf("MayContainHashesMask = %#x, want %#x", got, wantMask)
	}
	if bits.OnesCount64(wantMask) == 0 {
		t.Fatal("expected at least one hit in mask test")
	}

	// Inactive/empty mask contract.
	f.Disable()
	if f.Active() || !f.MayContainUint64(999_999) {
		t.Fatal("disabled filter must admit all")
	}
	if got := f.MayContainHashesMask(hashes); got != ^uint64(0) {
		t.Fatalf("inactive 64-hash mask = %#x, want all ones", got)
	}
	if got := f.MayContainHashesMask(hashes[:5]); got != (1<<5)-1 {
		t.Fatalf("inactive 5-hash mask = %#x, want 0x1f", got)
	}

	// ResetWithMaxBytes honors cap.
	f.ResetWithMaxBytes(1_000_000, 128)
	if f.ByteSize() != 128 {
		t.Fatalf("ByteSize = %d, want 128", f.ByteSize())
	}
}

func TestDenseDomainFilter(t *testing.T) {
	var d DenseDomainFilter
	if d.Active() {
		t.Fatal("zero value must be inactive")
	}
	if d.Reset(10, 5) || d.Active() {
		t.Fatal("inverted range must disable filter")
	}
	if d.Reset(0, DenseDomainFilterMax) || d.Active() {
		t.Fatal("span > DenseDomainFilterMax must return false")
	}
	if !d.Reset(-100, -100+DenseDomainFilterMax-1) || !d.Active() {
		t.Fatal("span == DenseDomainFilterMax must succeed")
	}
	d.InsertInt64(-100)
	d.InsertInt64(0)
	d.InsertInt64(-100 + DenseDomainFilterMax - 1)
	if !d.MayContainInt64(-100) || !d.MayContainInt64(0) || !d.MayContainInt64(-100+DenseDomainFilterMax-1) {
		t.Fatal("false negative in DenseDomainFilter")
	}
	if d.MayContainInt64(-99) || d.MayContainInt64(-101) || d.MayContainInt64(DenseDomainFilterMax) {
		t.Fatal("false positive in exact DenseDomainFilter")
	}
	if !d.MayContainUint64(uint64(0)) {
		t.Fatal("MayContainUint64 failed for 0")
	}
	if d.OverlapsRange(-200, -101) || d.OverlapsRange(100, 50) {
		t.Fatal("expected non-overlapping range")
	}
	if !d.OverlapsRange(-101, -100) || !d.OverlapsRange(0, 100) {
		t.Fatal("expected overlapping range")
	}
}

func TestJoinKeyFilter(t *testing.T) {
	var f JoinKeyFilter
	if f.Active() || !f.MayContainInt64(1) || !f.MayContainBytes([]byte("x")) || !f.MayOverlapInt64Range(0, 1) {
		t.Fatal("zero value must admit all")
	}

	// Empty int64 set rejects all.
	f.BuildInt64(nil)
	if f.MayContainInt64(0) || f.MayOverlapInt64Range(-10, 10) {
		t.Fatal("empty filter must reject all")
	}

	// Dense int64 set.
	f.BuildInt64([]int64{10, 20, 30})
	if !f.Dense.Active() || !f.MayContainInt64(20) || f.MayContainInt64(21) || f.MayContainInt64(9) {
		t.Fatal("dense int64 filter mismatch")
	}
	if f.MayOverlapInt64Range(0, 9) || !f.MayOverlapInt64Range(9, 10) {
		t.Fatal("range overlap mismatch")
	}

	// Wide int64 set falls back to SplitBlockBloom64.
	f.BuildInt64([]int64{math.MinInt64, 0, math.MaxInt64})
	if f.Dense.Active() || !f.IntBloom.Active() {
		t.Fatal("wide int64 set must use IntBloom")
	}
	if !f.MayContainInt64(math.MinInt64) || !f.MayContainInt64(0) || !f.MayContainInt64(math.MaxInt64) {
		t.Fatal("false negative in wide JoinKeyFilter")
	}

	// Streaming BeginBytes / AddBytes.
	f.BeginBytes(4)
	f.AddBytes([]byte("alpha"))
	f.AddBytes([]byte("beta"))
	if !f.MayContainBytes([]byte("alpha")) || !f.MayContainBytes([]byte("beta")) {
		t.Fatal("false negative in streaming byte filter")
	}

	// BuildBytes + BuildJSONStrings (short and > 256B).
	longKey := strings.Repeat("k", 300)
	f.BuildJSONStrings([]string{"tenant_01", longKey})
	if !f.MayContainBytes([]byte(`"tenant_01"`)) || !f.MayContainBytes([]byte(`"`+longKey+`"`)) {
		t.Fatal("false negative in BuildJSONStrings")
	}

	// Reset disables filter while keeping backing storage.
	f.Reset()
	if f.Active() || !f.MayContainBytes([]byte("anything")) {
		t.Fatal("reset filter must admit all")
	}
}

func TestBloomZeroAllocs(t *testing.T) {
	keys := make([]int64, 128)
	bkeys := make([][]byte, 128)
	for i := range keys {
		keys[i] = int64(i * 3)
		bkeys[i] = []byte(fmt.Sprintf("key-%03d", i))
	}
	var jf JoinKeyFilter
	jf.BuildInt64(keys)
	jf.BuildBytes(bkeys)
	probe := bkeys[17]
	var bf SplitBlockBloom64
	bf.Reset(len(keys))
	for _, k := range keys {
		bf.InsertUint64(uint64(k))
	}
	hashes := make([]uint64, 64)
	for i := range hashes {
		hashes[i] = SplitBlockHashUint64(uint64(i))
	}

	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{"Bloom_Reset", func() { bf.Reset(len(keys)) }},
		{"Bloom_MayContainUint64", func() { _ = bf.MayContainUint64(42) }},
		{"Bloom_MayContainHashesMask", func() { _ = bf.MayContainHashesMask(hashes) }},
		{"Join_BuildInt64_Dense", func() { jf.BuildInt64(keys) }},
		{"Join_BuildBytes", func() { jf.BuildBytes(bkeys) }},
		{"Join_MayContainBytes", func() { _ = jf.MayContainBytes(probe) }},
	} {
		if a := testing.AllocsPerRun(50, tc.fn); a != 0 {
			t.Fatalf("%s: got %.2f allocs/run, want 0", tc.name, a)
		}
	}
}

func BenchmarkSplitBlockBloom64(b *testing.B) {
	const n = 4096
	var f SplitBlockBloom64
	f.Reset(n)
	hashes := make([]uint64, 64)
	for i := range n {
		f.InsertUint64(uint64(i))
	}
	for i := range hashes {
		hashes[i] = SplitBlockHashUint64(uint64(i + n))
	}
	b.Run("ProbeSingle", func(b *testing.B) {
		b.ReportAllocs()
		var i uint64
		for b.Loop() {
			_ = f.MayContainHash(hashes[i&63])
			i++
		}
	})
	b.Run("ProbeMask64", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = f.MayContainHashesMask(hashes)
		}
	})
}
