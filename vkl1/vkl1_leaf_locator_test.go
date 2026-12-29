package vkl1

import (
	"encoding/binary"
	"fmt"
	"reflect"
	"testing"
)

func typeHasPointer(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Map, reflect.Chan, reflect.Func, reflect.Interface, reflect.String, reflect.UnsafePointer:
		return true
	case reflect.Struct:
		for i := range t.NumField() {
			if typeHasPointer(t.Field(i).Type) {
				return true
			}
		}
	case reflect.Array:
		return typeHasPointer(t.Elem())
	}
	return false
}

func encodeFrontStream(keys [][]byte) []byte {
	numBlocks := (len(keys) + CompactStreamRestart - 1) / CompactStreamRestart
	out := make([]byte, numBlocks*4)
	for b := range numBlocks {
		k := keys[b*CompactStreamRestart]
		binary.LittleEndian.PutUint32(out[b*4:], uint32(len(out)))
		var uvar [binary.MaxVarintLen64]byte
		n := binary.PutUvarint(uvar[:], uint64(len(k)))
		out = append(out, uvar[:n]...)
		out = append(out, k...)
	}
	return out
}

func encodeAlphaStream(keys [][]byte, symWidth int) ([]byte, int) {
	numBlocks := (len(keys) + CompactStreamRestart - 1) / CompactStreamRestart
	out := make([]byte, numBlocks*4)
	for b := range numBlocks {
		k := keys[b*CompactStreamRestart]
		binary.LittleEndian.PutUint32(out[b*4:], uint32(len(out)))
		var uvar [binary.MaxVarintLen64]byte
		n := binary.PutUvarint(uvar[:], uint64(len(k)))
		out = append(out, uvar[:n]...)
		out = append(out, 0) // lengthWidth == 0
		bitStart := len(out) * 8
		needBytes := (len(k)*symWidth + 7) / 8
		out = append(out, make([]byte, needBytes)...)
		for i, c := range k {
			bp := bitStart + i*symWidth
			for bit := range symWidth {
				if (c>>uint(bit))&1 != 0 {
					out[(bp+bit)>>3] |= 1 << uint((bp+bit)&7)
				}
			}
		}
	}
	return out, len(out) * 8
}

func TestLeafModelPointerFree(t *testing.T) {
	if typeHasPointer(reflect.TypeOf(LeafModel{})) {
		t.Fatal("LeafModel contains a Go pointer")
	}
}

func TestVKL1FrontModelLocateAndRestart(t *testing.T) {
	const rows = 1024
	const numBlocks = rows / CompactStreamRestart
	keys := make([][]byte, rows)
	for i := range rows {
		keys[i] = []byte(fmt.Sprintf("acct:%08d", i*3+100))
	}
	data := encodeFrontStream(keys)
	var m LeafModel
	if !m.FitFront(data, rows, numBlocks, 0, uint32(len(data))) {
		t.Fatalf("FitFront failed")
	}
	if m.State != StateActive {
		t.Fatalf("State = %d, want StateActive", m.State)
	}
	if !m.Matches(len(data), rows, 0, uint32(len(data)), CompactStreamFront) {
		t.Fatalf("expected tag match")
	}
	if m.Matches(len(data)+1, rows, 0, uint32(len(data)), CompactStreamFront) {
		t.Fatalf("expected tag mismatch")
	}
	for i := range rows {
		rank, exact, ok := LocateFrontBlock(data, numBlocks, keys[i], &m)
		if !ok {
			t.Fatalf("key %d: got (%d, %v, %v)", i, rank, exact, ok)
		}
		if i%CompactStreamRestart == 0 {
			if !exact || rank != i {
				t.Fatalf("restart key %d: got (%d, %v), want (%d, true)", i, rank, exact, i)
			}
		} else {
			wantNextBlock := (i / CompactStreamRestart) + 1
			if exact || rank != wantNextBlock {
				t.Fatalf("inner key %d: got (%d, %v), want block=%d", i, rank, exact, wantNextBlock)
			}
		}
	}
	if rank, exact, ok := LocateFrontBlock(data, numBlocks, []byte("acct:00000000"), &m); !ok || exact || rank != 0 {
		t.Fatalf("expected before-min (0, false, true), got (%d, %v, %v)", rank, exact, ok)
	}
	if rank, exact, ok := LocateFrontBlock(data, numBlocks, []byte("acct:99999999"), &m); ok || exact || rank != -1 {
		t.Fatalf("expected prefix-mismatch decline (-1, false, false), got (%d, %v, %v)", rank, exact, ok)
	}
	if rank, exact, ok := LocateFrontBlock(data, numBlocks, []byte("acct:00009999"), &m); !ok || exact || rank != numBlocks {
		t.Fatalf("expected after-max (%d, false, true), got (%d, %v, %v)", numBlocks, rank, exact, ok)
	}
}

func TestVKL1AlphaModelLocateAndRestart(t *testing.T) {
	const rows = 1024
	const numBlocks = rows / CompactStreamRestart
	const symWidth = 4
	const symMask = uint64(0xf)
	const alphaLen = uint64(16)
	keys := make([][]byte, rows)
	for i := range rows {
		keys[i] = []byte{byte((i >> 8) & 0xf), byte((i >> 4) & 0xf), byte(i & 0xf)}
	}
	data, dataBits := encodeAlphaStream(keys, symWidth)
	var m LeafModel
	if !m.FitAlpha(data, dataBits, rows, numBlocks, symWidth, symMask, alphaLen, 0, uint32(len(data))) {
		t.Fatalf("FitAlpha failed")
	}
	if m.State != StateActive || m.Mode != ModeAlphabet || m.DigitLen != 3 || m.AlphaN != alphaLen {
		t.Fatalf("unexpected model state: %+v", m)
	}
	wordMask := uint64((1 << (3 * symWidth)) - 1)
	for i := range rows {
		target := keys[i]
		targetVal, ok := EncodeAlphabetKey(target, alphaLen)
		if !ok {
			t.Fatalf("EncodeAlphabetKey(%d) failed", i)
		}
		targetWord := uint64(target[0]) | uint64(target[1])<<4 | uint64(target[2])<<8
		rank, exact, ok := LocateAlphaBlock(data, dataBits, rows, numBlocks, 3, symWidth, symMask, alphaLen, true, targetWord, wordMask, target, targetVal, &m)
		if !ok {
			t.Fatalf("LocateAlphaBlock(%d) failed", i)
		}
		if i%CompactStreamRestart == 0 {
			if !exact || rank != i {
				t.Fatalf("alpha restart key %d: got (%d, %v), want (%d, true)", i, rank, exact, i)
			}
		} else if exact || rank != (i/CompactStreamRestart)+1 {
			t.Fatalf("alpha inner key %d: got (%d, %v), want block=%d", i, rank, exact, (i/CompactStreamRestart)+1)
		}
	}
}

func TestVKL1AlphabetAndUvarintPrimitives(t *testing.T) {
	var buf [32]byte
	for _, v := range []uint64{0, 1, 127, 128, 16383, 16384, 1<<32 - 1, ^uint64(0)} {
		n := binary.PutUvarint(buf[:], v)
		got, gn, ok := ReadCompactUvarint(buf[:n])
		if !ok || gn != n || got != v {
			t.Fatalf("ReadCompactUvarint(%d) = (%d, %d, %v)", v, got, gn, ok)
		}
	}
	if _, _, ok := ReadCompactUvarint([]byte{0x80}); ok {
		t.Fatalf("expected truncated uvarint failure")
	}
	data := []byte{0x10, 0x32} // codes 0,1,2,3 (4-bit)
	cmp, valid := CmpAlphabetCodes(data, 16, 0, 4, 4, 0xf, 16, []byte{0, 1, 2, 3})
	if !valid || cmp != 0 {
		t.Fatalf("CmpAlphabetCodes eq = (%d, %v)", cmp, valid)
	}
	cmp, valid = CmpAlphabetCodes(data, 16, 0, 4, 4, 0xf, 16, []byte{0, 1, 2, 4})
	if !valid || cmp != -1 {
		t.Fatalf("CmpAlphabetCodes lt = (%d, %v)", cmp, valid)
	}
	cmp, valid = CmpAlphabetWord(data, 16, 0, 4, 4, 4, 0xf, 16, 0xffff, 0x3210, []byte{0, 1, 2, 3})
	if !valid || cmp != 0 {
		t.Fatalf("CmpAlphabetWord eq = (%d, %v)", cmp, valid)
	}
}

func TestVKL1ZeroAllocsWarm(t *testing.T) {
	const rows = 1024
	const numBlocks = rows / CompactStreamRestart
	keys := make([][]byte, rows)
	for i := range rows {
		keys[i] = []byte(fmt.Sprintf("acct:%08d", i*5+10))
	}
	data := encodeFrontStream(keys)
	var m LeafModel
	if !m.FitFront(data, rows, numBlocks, 0, uint32(len(data))) {
		t.Fatalf("FitFront failed")
	}
	target := keys[300]
	allocs := testing.AllocsPerRun(500, func() {
		_, _, ok := LocateFrontBlock(data, numBlocks, target, &m)
		if !ok {
			t.Fatalf("unexpected !ok")
		}
	})
	if allocs != 0 {
		t.Fatalf("LocateFrontBlock allocs = %.2f, want 0", allocs)
	}
}

func ExampleLocateFrontBlock() {
	const rows = 1024
	const numBlocks = rows / CompactStreamRestart
	keys := make([][]byte, rows)
	for i := range rows {
		keys[i] = []byte(fmt.Sprintf("acct:%08d", i*3+100))
	}
	data := encodeFrontStream(keys)
	var m LeafModel
	m.FitFront(data, rows, numBlocks, 0, uint32(len(data)))
	rank, exact, ok := LocateFrontBlock(data, numBlocks, keys[256], &m)
	fmt.Printf("rank=%d exact=%v ok=%v\n", rank, exact, ok)
	// Output:
	// rank=256 exact=true ok=true
}

func FuzzVKL1LocateFrontNeverPanics(f *testing.F) {
	keys := make([][]byte, 128)
	for i := range keys {
		keys[i] = []byte(fmt.Sprintf("k:%06d", i))
	}
	data := encodeFrontStream(keys)
	f.Add(data, []byte("k:000042"))
	f.Add([]byte{0xff, 0xff}, []byte("a"))
	f.Fuzz(func(t *testing.T, buf, target []byte) {
		if len(buf) == 0 {
			return
		}
		var m LeafModel
		if m.FitFront(buf, 128, 2, 0, uint32(len(buf))) {
			_, _, _ = LocateFrontBlock(buf, 2, target, &m)
		}
	})
}

var vkl1BenchSink int

func BenchmarkLocateFrontBlock(b *testing.B) {
	const rows = 4096
	const numBlocks = rows / CompactStreamRestart
	keys := make([][]byte, rows)
	for i := range rows {
		keys[i] = []byte(fmt.Sprintf("acct:%08d", i*3+100))
	}
	data := encodeFrontStream(keys)
	var m LeafModel
	if !m.FitFront(data, rows, numBlocks, 0, uint32(len(data))) {
		b.Fatal("FitFront failed")
	}
	b.ReportAllocs()
	for i := range b.N {
		rank, _, _ := LocateFrontBlock(data, numBlocks, keys[(i*97)%rows], &m)
		vkl1BenchSink += rank
	}
}
