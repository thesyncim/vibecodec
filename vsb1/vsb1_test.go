package vsb1

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/thesyncim/vibekit/crc32c"
	"github.com/thesyncim/vibemem/memlife"
)

func TestRoundTripMmapAndCorruption(t *testing.T) {
	id := Identity{
		StoreID:     [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
		Generation:  42,
		PrimaryRoot: PageRef{Offset: 8192, LogicalID: 7, Generation: 41, Length: 4096, Kind: 1},
		FileEnd:     65536,
		RowCount:    32768,
	}
	sec := Sections{
		VZM1: []byte("vzm1-payload"),
		TBI1: []byte("tbi1-payload-bytes"),
		TDI1: []byte("tdi1-payload-bytes-extra"),
		TVC1: []byte("tvc1-payload"),
		VCS1: []byte("vst1-payload-stats"),
	}
	raw, err := AppendInto(nil, id, sec)
	if err != nil {
		t.Fatalf("AppendInto: %v", err)
	}
	var v View
	if err := OpenInto(raw, &v); err != nil {
		t.Fatalf("OpenInto: %v", err)
	}
	if v.Identity != id {
		t.Fatalf("identity mismatch: got %+v want %+v", v.Identity, id)
	}
	if !bytes.Equal(v.Sections.VZM1, sec.VZM1) ||
		!bytes.Equal(v.Sections.TBI1, sec.TBI1) ||
		!bytes.Equal(v.Sections.TDI1, sec.TDI1) ||
		!bytes.Equal(v.Sections.TVC1, sec.TVC1) ||
		!bytes.Equal(v.Sections.VCS1, sec.VCS1) {
		t.Fatal("section payload mismatch")
	}

	path := filepath.Join(t.TempDir(), "table.vsb1")
	if err := WriteFileAtomicVSB1(path, raw); err != nil {
		t.Fatalf("WriteFileAtomicVSB1: %v", err)
	}
	mf, err := OpenMmap(path)
	if err != nil {
		t.Fatalf("OpenMmap: %v", err)
	}
	if mf.View.Identity != id || !bytes.Equal(mf.View.Sections.TVC1, sec.TVC1) || !bytes.Equal(mf.View.Sections.VCS1, sec.VCS1) {
		t.Fatal("mmap view mismatch")
	}
	if err := mf.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := mf.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	for _, cut := range []int{0, 4, HeaderLen - 1, HeaderLen, len(raw) - 1} {
		var tmp View
		if err := OpenInto(raw[:cut], &tmp); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("trunc %d: %v", cut, err)
		}
	}
	badCRC := append([]byte(nil), raw...)
	badCRC[len(badCRC)-1] ^= 1
	var tmp View
	if err := OpenInto(badCRC, &tmp); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("bad crc: %v", err)
	}
	trail := append(append([]byte(nil), raw...), 0)
	if err := OpenInto(trail, &tmp); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("trailing byte: %v", err)
	}
	badOff := append([]byte(nil), raw...)
	binary.LittleEndian.PutUint32(badOff[baseHdrLen:baseHdrLen+4], HeaderLen+1)
	end := len(badOff) - TrailerLen
	binary.LittleEndian.PutUint32(badOff[end:], crc32c.Checksum(badOff[:end]))
	if err := OpenInto(badOff, &tmp); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("bad offset: %v", err)
	}
}

func TestZeroAllocs(t *testing.T) {
	id := Identity{Generation: 1, RowCount: 128}
	sec := Sections{TBI1: []byte("abc"), TVC1: []byte("def")}
	raw, _ := AppendInto(nil, id, sec)
	dst := make([]byte, 0, len(raw))
	var v View
	dst, _ = AppendInto(dst[:0], id, sec)
	_ = OpenInto(raw, &v)
	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{"AppendInto", func() { dst, _ = AppendInto(dst[:0], id, sec) }},
		{"OpenInto", func() { _ = OpenInto(raw, &v) }},
	} {
		if a := testing.AllocsPerRun(50, tc.fn); a != 0 {
			t.Fatalf("%s: got %.2f allocs/run, want 0", tc.name, a)
		}
	}
}

func TestMemLifecycle(t *testing.T) {
	disable := memlife.EnableDebugTracking()
	defer disable()
	before := memlife.Snapshot()

	id := Identity{Generation: 3, RowCount: 64}
	raw, err := AppendInto(nil, id, Sections{VZM1: []byte("z"), VCS1: []byte("s")})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "ok.vsb1")
	if err := WriteFileAtomicVSB1(path, raw); err != nil {
		t.Fatal(err)
	}
	mf, err := OpenMmap(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := mf.Close(); err != nil {
		t.Fatal(err)
	}
	if err := mf.Close(); err != nil {
		t.Fatal(err)
	}

	badPath := filepath.Join(dir, "bad.vsb1")
	bad := append([]byte(nil), raw...)
	bad[len(bad)-1] ^= 0xff
	if err := os.WriteFile(badPath, bad, 0o600); err != nil {
		t.Fatal(err)
	}
	if leaked, err := OpenMmap(badPath); err == nil {
		_ = leaked.Close()
		t.Fatal("corrupt VSB1 opened unexpectedly")
	}

	memlife.AssertDeltaZero(t, before, memlife.TagStoreIOArena)
}

func FuzzOpen(f *testing.F) {
	id := Identity{Generation: 7, RowCount: 10}
	seed, _ := AppendInto(nil, id, Sections{VZM1: []byte{1}, TBI1: []byte{2, 3}})
	f.Add(seed)
	f.Add([]byte("VSB1"))
	f.Fuzz(func(t *testing.T, data []byte) {
		var v View
		if err := OpenInto(data, &v); err != nil {
			return
		}
		re, err := AppendInto(nil, v.Identity, v.Sections)
		if err != nil {
			t.Fatalf("re-encode valid view failed: %v", err)
		}
		if !bytes.Equal(re, data) {
			t.Fatal("canonical round-trip mismatch")
		}
	})
}

func BenchmarkOpenInto_4KiB(b *testing.B) {
	id := Identity{Generation: 99, RowCount: 4096}
	payload := bytes.Repeat([]byte{0x5a}, 1024)
	raw, err := AppendInto(nil, id, Sections{
		VZM1: payload,
		TBI1: payload,
		TDI1: payload,
		TVC1: payload,
	})
	if err != nil {
		b.Fatal(err)
	}
	var v View
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := OpenInto(raw, &v); err != nil {
			b.Fatal(err)
		}
	}
}
