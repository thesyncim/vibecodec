package crc32cpatch

import (
	"fmt"
	"hash/crc32"
	"math/rand/v2"
	"testing"

	"github.com/thesyncim/vibekit/crc32c"
)

func TestPatchBytesMatchesFullChecksum(t *testing.T) {
	rng := rand.New(rand.NewPCG(42, 99))
	for _, msgLen := range []int{1, 8, 64, 4096, 65536} {
		msg := make([]byte, msgLen)
		for i := range msg {
			msg[i] = byte(rng.Uint32())
		}
		oldCRC := crc32.Checksum(msg, crc32c.Table)
		for range 32 {
			spanLen := rng.IntN(min(33, msgLen+1))
			off := rng.IntN(msgLen - spanLen + 1)
			oldSpan := make([]byte, spanLen)
			newSpan := make([]byte, spanLen)
			copy(oldSpan, msg[off:off+spanLen])
			for i := range newSpan {
				newSpan[i] = byte(rng.Uint32())
			}
			tail := msgLen - (off + spanLen)
			patched := PatchBytes(oldCRC, oldSpan, newSpan, tail)

			updated := append([]byte(nil), msg...)
			copy(updated[off:off+spanLen], newSpan)
			want := crc32.Checksum(updated, crc32c.Table)
			if patched != want {
				t.Fatalf("len=%d off=%d span=%d tail=%d: got=%#x want=%#x", msgLen, off, spanLen, tail, patched, want)
			}
		}
	}
}

func TestPatchBytesEdgeCasesAndZeroAlloc(t *testing.T) {
	base := []byte("hello world, crc32c gf2 patch!")
	c := crc32.Checksum(base, crc32c.Table)
	if got := PatchBytes(c, nil, nil, 10); got != c {
		t.Fatalf("empty span changed crc: %#x != %#x", got, c)
	}
	if got := PatchBytes(c, base[:4], base[:4], 8); got != c {
		t.Fatalf("identical span changed crc: %#x != %#x", got, c)
	}
	allocs := testing.AllocsPerRun(1000, func() {
		_ = PatchBytes(c, base[6:11], []byte("WORLD"), len(base)-11)
	})
	if allocs != 0 {
		t.Fatalf("PatchBytes allocs = %.2f, want 0", allocs)
	}
}

func ExamplePatchBytes() {
	msg := []byte("header:0001:payload")
	oldCRC := crc32.Checksum(msg, crc32c.Table)
	patched := PatchBytes(oldCRC, []byte("0001"), []byte("0042"), len(":payload"))
	want := crc32.Checksum([]byte("header:0042:payload"), crc32c.Table)
	fmt.Printf("match=%v\n", patched == want)
	// Output:
	// match=true
}

func FuzzPatchBytes(f *testing.F) {
	f.Add([]byte("abcdef0123456789"), []byte("WXYZ"), 3, 5)
	f.Fuzz(func(t *testing.T, msg, rep []byte, off, extra int) {
		if len(msg) == 0 || len(rep) == 0 {
			return
		}
		if len(rep) > len(msg) {
			rep = rep[:len(msg)]
		}
		if off < 0 {
			off = -off
		}
		off %= len(msg) - len(rep) + 1
		_ = extra
		oldCRC := crc32.Checksum(msg, crc32c.Table)
		patched := PatchBytes(oldCRC, msg[off:off+len(rep)], rep, len(msg)-(off+len(rep)))
		updated := append([]byte(nil), msg...)
		copy(updated[off:], rep)
		if want := crc32.Checksum(updated, crc32c.Table); patched != want {
			t.Fatalf("mismatch: got=%#x want=%#x", patched, want)
		}
	})
}

var benchSink uint32

func BenchmarkPatchBytes_8B_Tail64KiB(b *testing.B) {
	oldSpan := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	newSpan := []byte{8, 7, 6, 5, 4, 3, 2, 1}
	crc := uint32(0x12345678)
	b.ReportAllocs()
	for range b.N {
		benchSink ^= PatchBytes(crc, oldSpan, newSpan, 65536)
	}
}
