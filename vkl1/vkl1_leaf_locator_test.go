package vkl1

import (
	"encoding/binary"
	"fmt"
	"testing"
)

func encodeFrontStream(keys [][]byte) []byte {
	numBlocks := (len(keys) + compactStreamRestart - 1) / compactStreamRestart
	out := make([]byte, numBlocks*4)
	for b := range numBlocks {
		k := keys[b*compactStreamRestart]
		binary.LittleEndian.PutUint32(out[b*4:], uint32(len(out)))
		var uvar [binary.MaxVarintLen64]byte
		n := binary.PutUvarint(uvar[:], uint64(len(k)))
		out = append(out, uvar[:n]...)
		out = append(out, k...)
	}
	return out
}

func TestVKL1FrontModelLocateAndRestart(t *testing.T) {
	const rows = 1024
	const numBlocks = rows / compactStreamRestart
	keys := make([][]byte, rows)
	for i := range rows {
		keys[i] = []byte(fmt.Sprintf("acct:%08d", i*3+100))
	}
	data := encodeFrontStream(keys)
	var m vkl1LeafModel
	if !m.fitFront(data, rows, numBlocks, 0, uint32(len(data))) {
		t.Fatalf("fitFront failed")
	}
	if !m.matches(len(data), rows, 0, uint32(len(data)), compactStreamFront) {
		t.Fatalf("expected tag match")
	}
	if m.matches(len(data)+1, rows, 0, uint32(len(data)), compactStreamFront) {
		t.Fatalf("expected tag mismatch")
	}
	for i := range rows {
		rank, exact, ok := vkl1LocateFrontBlock(data, numBlocks, keys[i], &m)
		if !ok {
			t.Fatalf("key %d: got (%d, %v, %v)", i, rank, exact, ok)
		}
		if i%compactStreamRestart == 0 {
			if !exact || rank != i {
				t.Fatalf("restart key %d: got (%d, %v), want (%d, true)", i, rank, exact, i)
			}
		} else {
			wantNextBlock := (i / compactStreamRestart) + 1
			if exact || rank != wantNextBlock {
				t.Fatalf("inner key %d: got (%d, %v), want block=%d", i, rank, exact, wantNextBlock)
			}
		}
	}
	// Before min: block 0 > key, returns (0, false, true)
	if rank, exact, ok := vkl1LocateFrontBlock(data, numBlocks, []byte("acct:00000000"), &m); !ok || exact || rank != 0 {
		t.Fatalf("expected before-min (0, false, true), got (%d, %v, %v)", rank, exact, ok)
	}
	// Prefix mismatch declines cleanly (-1, false, false).
	if rank, exact, ok := vkl1LocateFrontBlock(data, numBlocks, []byte("acct:99999999"), &m); ok || exact || rank != -1 {
		t.Fatalf("expected prefix-mismatch decline (-1, false, false), got (%d, %v, %v)", rank, exact, ok)
	}
	// After max inside shared prefix: returns (numBlocks, false, true)
	if rank, exact, ok := vkl1LocateFrontBlock(data, numBlocks, []byte("acct:00009999"), &m); !ok || exact || rank != numBlocks {
		t.Fatalf("expected after-max (%d, false, true), got (%d, %v, %v)", numBlocks, rank, exact, ok)
	}
}

func TestVKL1AlphabetAndUvarintPrimitives(t *testing.T) {
	var buf [32]byte
	for _, v := range []uint64{0, 1, 127, 128, 16383, 16384, 1<<32 - 1, ^uint64(0)} {
		n := binary.PutUvarint(buf[:], v)
		got, gn, ok := readCompactUvarint(buf[:n])
		if !ok || gn != n || got != v {
			t.Fatalf("readCompactUvarint(%d) = (%d, %d, %v)", v, got, gn, ok)
		}
	}
	if _, _, ok := readCompactUvarint([]byte{0x80}); ok {
		t.Fatalf("expected truncated uvarint failure")
	}
	data := []byte{0x10, 0x32} // codes 0,1,2,3 (4-bit)
	cmp, valid := cmpAlphabetCodes(data, 16, 0, 4, 4, 0xf, 16, []byte{0, 1, 2, 3})
	if !valid || cmp != 0 {
		t.Fatalf("cmpAlphabetCodes eq = (%d, %v)", cmp, valid)
	}
	cmp, valid = cmpAlphabetCodes(data, 16, 0, 4, 4, 0xf, 16, []byte{0, 1, 2, 4})
	if !valid || cmp != -1 {
		t.Fatalf("cmpAlphabetCodes lt = (%d, %v)", cmp, valid)
	}
	cmp, valid = cmpAlphabetWord(data, 16, 0, 4, 4, 4, 0xf, 16, 0xffff, 0x3210, []byte{0, 1, 2, 3})
	if !valid || cmp != 0 {
		t.Fatalf("cmpAlphabetWord eq = (%d, %v)", cmp, valid)
	}
}

func TestVKL1ZeroAllocsWarm(t *testing.T) {
	const rows = 1024
	const numBlocks = rows / compactStreamRestart
	keys := make([][]byte, rows)
	for i := range rows {
		keys[i] = []byte(fmt.Sprintf("acct:%08d", i*5+10))
	}
	data := encodeFrontStream(keys)
	var m vkl1LeafModel
	if !m.fitFront(data, rows, numBlocks, 0, uint32(len(data))) {
		t.Fatalf("fitFront failed")
	}
	target := keys[300]
	allocs := testing.AllocsPerRun(500, func() {
		_, _, ok := vkl1LocateFrontBlock(data, numBlocks, target, &m)
		if !ok {
			t.Fatalf("unexpected !ok")
		}
	})
	if allocs != 0 {
		t.Fatalf("vkl1LocateFrontBlock allocs = %.2f, want 0", allocs)
	}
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
		var m vkl1LeafModel
		if m.fitFront(buf, 128, 2, 0, uint32(len(buf))) {
			_, _, _ = vkl1LocateFrontBlock(buf, 2, target, &m)
		}
	})
}
