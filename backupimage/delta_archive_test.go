package backupimage_test

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"testing"

	"github.com/thesyncim/vibecodec/backupimage"
)

func TestDeltaReserveTakeCompactAndFinish(t *testing.T) {
	var d backupimage.Delta
	const maxBytes = 256 << 10

	// Write a compressible 96 KiB entry and an excluded "txn.vtm" entry.
	big := bytes.Repeat([]byte("vibedb-wal-record-0123456789abcd"), 3*1024)
	dst, err := d.Reserve("table.vjr", 4096, 0, uint64(len(big)), maxBytes, "txn.vtm")
	if err != nil {
		t.Fatalf("Reserve table.vjr: %v", err)
	}
	copy(dst, big)
	marker := []byte("marker-bytes")
	mdst, err := d.Reserve("txn.vtm", 4096, 0, uint64(len(marker)), maxBytes, "txn.vtm")
	if err != nil {
		t.Fatalf("Reserve txn.vtm: %v", err)
	}
	copy(mdst, marker)
	rawLen := len(d)

	if err := d.Compact("txn.vtm"); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if len(d) >= rawLen {
		t.Fatalf("Compact did not shrink compressible entry: before=%d after=%d", rawLen, len(d))
	}

	// Finish keeps packed form valid.
	if err := d.Finish("txn.vtm"); err != nil {
		t.Fatalf("Finish: %v", err)
	}

	// Inflater decodes packed entry back byte-for-byte and borrows unpacked txn.vtm.
	var inf backupimage.Inflater
	rest := d
	name, off, size, got, err := inf.Take(&rest, 4096, 1<<30, 1<<20, "txn.vtm")
	if err != nil {
		t.Fatalf("Inflater.Take table.vjr: %v", err)
	}
	if string(name) != "table.vjr" || off != 4096 || size != 0 || !bytes.Equal(got, big) {
		t.Fatalf("Inflater.Take table.vjr mismatch: name=%q off=%d size=%d len=%d", name, off, size, len(got))
	}
	name, off, size, got, err = inf.Take(&rest, 4096, 1<<30, 1<<20, "txn.vtm")
	if err != nil || string(name) != "txn.vtm" || off != 4096 || size != 0 || !bytes.Equal(got, marker) {
		t.Fatalf("Inflater.Take txn.vtm mismatch: name=%q off=%d size=%d got=%q err=%v", name, off, size, got, err)
	}

	// Inflater.Apply streams blocks cleanly.
	rest = d
	var streamed []byte
	err = inf.Apply(&rest, 4096, 1<<30, 1<<20, "txn.vtm", func(n string, o int64, s uint64, chunk []byte) error {
		if n != "table.vjr" || s != 0 {
			return errors.New("unexpected target")
		}
		if o != 4096+int64(len(streamed)) {
			return errors.New("unexpected offset")
		}
		streamed = append(streamed, chunk...)
		return nil
	})
	if err != nil || !bytes.Equal(streamed, big) {
		t.Fatalf("Inflater.Apply mismatch: len=%d err=%v", len(streamed), err)
	}

	// Overflow path on off == 0 && size != 0 returns ErrOverflow.
	var full backupimage.Delta
	if _, err := full.Reserve("grow", 0, 1024, 1024, 128, "txn.vtm"); !errors.Is(err, backupimage.ErrGap) {
		t.Fatalf("expected ErrGap on n > maxBytes, got %v", err)
	}
	buf, err := full.Reserve("a", 4096, 0, 64, 128, "txn.vtm")
	if err != nil {
		t.Fatal(err)
	}
	clear(buf)
	if _, err := full.Reserve("b", 0, 1024, 64, 128, "txn.vtm"); !errors.Is(err, backupimage.ErrOverflow) {
		t.Fatalf("expected ErrOverflow, got %v", err)
	}
}

func TestPackedAppenderAndStreamRecord(t *testing.T) {
	payload := bytes.Repeat([]byte("block-packed-delta-stream-payload-"), 2500) // > 64 KiB
	rawBuf := make([]byte, backupimage.BlockSize)
	readBuf := make([]byte, backupimage.BlockSize)
	var d backupimage.Delta
	var a backupimage.PackedAppender
	if err := a.Begin(d, "tbl.vjr", 8192, uint64(len(payload)), 256<<10, 1<<20, rawBuf, readBuf); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer a.Release()
	if err := a.Write(payload[:30000]); err != nil {
		t.Fatal(err)
	}
	if err := a.Write(payload[30000:]); err != nil {
		t.Fatal(err)
	}
	if err := a.Finish(&d); err != nil {
		t.Fatalf("Finish: %v", err)
	}

	var inf backupimage.Inflater
	name, off, _, got, err := inf.Take(&d, 4096, 1<<30, 1<<20, "txn.vtm")
	if err != nil || string(name) != "tbl.vjr" || off != 8192 || !bytes.Equal(got, payload) {
		t.Fatalf("PackedAppender round-trip failed: name=%q off=%d len=%d err=%v", name, off, len(got), err)
	}

	// StreamRecord coalesces small records and emits oversized records directly.
	var emitted []byte
	out := backupimage.SplitOutput{
		Write: func(b []byte) error {
			emitted = append(emitted, b...)
			return nil
		},
	}
	var sa backupimage.PackedAppender
	sbuf := make([]byte, 128)
	if err := sa.StreamRecord(&out, "r", sbuf, []byte("small1"), 100); err != nil {
		t.Fatal(err)
	}
	if err := sa.StreamRecord(&out, "r", sbuf, []byte("small2"), 106); err != nil {
		t.Fatal(err)
	}
	if err := sa.FlushRecords(&out); err != nil {
		t.Fatal(err)
	}
	oversized := bytes.Repeat([]byte("X"), 200)
	if err := sa.StreamRecord(&out, "r", sbuf, oversized, 112); err != nil {
		t.Fatal(err)
	}
	if int(out.Size) != len(emitted) {
		t.Fatalf("SplitOutput.Size = %d, want %d", out.Size, len(emitted))
	}
	sd := backupimage.Delta(emitted)
	_, off1, _, g1, err := sd.Take()
	if err != nil || off1 != 100 || string(g1) != "small1small2" {
		t.Fatalf("coalesced record = (%d, %q, %v)", off1, g1, err)
	}
	_, off2, _, g2, err := sd.Take()
	if err != nil || off2 != 112 || !bytes.Equal(g2, oversized) {
		t.Fatalf("oversized record = (%d, len=%d, %v)", off2, len(g2), err)
	}
}

func TestArchiveWindowAckAndChain(t *testing.T) {
	const maxCap = uint64(64 << 20)
	w0, ok := backupimage.NewSplitWindow(10, 100, 0, 12, 12, 103, maxCap)
	if !ok || w0.BaseSequence() != 100 {
		t.Fatalf("NewSplitWindow w0 = (%+v, %v), baseSeq=%d", w0, ok, w0.BaseSequence())
	}
	if _, ok := backupimage.NewSplitWindow(10, 100, 20, 10, 12, 103, maxCap); ok {
		t.Fatal("expected NewSplitWindow to reject start > end")
	}

	ack := backupimage.MakeSplitAck(42, 4096, maxCap, 512)
	if base, off := ack.Position(40, 512); base != 42 || off != 4096 {
		t.Fatalf("SplitAck.Position = (%d, %d), want (42, 4096)", base, off)
	}

	id := backupimage.ArchiveIdentity{
		Parked:         sha256.Sum256([]byte("park")),
		StoreID:        [16]byte{1, 2, 3},
		JournalID:      [16]byte{4, 5, 6},
		BaseGeneration: 13,
		BaseSequence:   104,
		ImageProof:     sha256.Sum256([]byte("proof")),
	}
	p0 := []byte("0123456789ab")
	frame0 := backupimage.AppendSplitArchive(nil, id, []backupimage.SplitWindow{w0}, p0, 1024)
	if frame0 == nil {
		t.Fatal("AppendSplitArchive frame0 returned nil")
	}
	b, seq, ok := backupimage.SingleArchiveBase(frame0, id, 1024)
	if !ok || b != 10 || seq != 100 {
		t.Fatalf("SingleArchiveBase = (%d, %d, %v), want (10, 100, true)", b, seq, ok)
	}

	// Build a valid extension frame chained onto frame0.
	id1 := id
	id1.BaseGeneration = 15
	id1.BaseSequence = 106
	id1.ImageProof = sha256.Sum256([]byte("proof2"))
	w1, ok := backupimage.NewSplitWindow(id.BaseGeneration, id.BaseSequence, 0, 5, 14, 106, maxCap)
	if !ok {
		t.Fatal("NewSplitWindow w1 failed")
	}
	p1 := []byte("hello")
	frame1 := backupimage.AppendSplitArchive(nil, id1, []backupimage.SplitWindow{w1}, p1, 1024)
	chain := append(append([]byte{}, frame0...), frame1...)

	// Append a torn tail; ScanArchiveChain must stop cleanly at valid boundary.
	withTail := append(append([]byte{}, chain...), []byte("torn-tail")...)
	var windows []backupimage.SplitWindow
	var payload []byte
	prefix, total, valid := backupimage.ScanArchiveChain(
		withTail, 4096, 16, maxCap, 1<<20,
		func(w backupimage.SplitWindow) bool { windows = append(windows, w); return true },
		func(chunk []byte, _ bool) bool { payload = append(payload, chunk...); return true },
	)
	if valid != len(chain) || total != len(p0)+len(p1) || len(windows) != 2 || !bytes.Equal(payload, append(p0, p1...)) {
		t.Fatalf("ScanArchiveChain = (total=%d, valid=%d, wins=%d, payload=%q)", total, valid, len(windows), payload)
	}
	if b, seq, ok := backupimage.ArchiveBaseAt(prefix[:], id1); !ok || b != 10 || seq != 100 {
		t.Fatalf("ArchiveBaseAt(latest prefix) = (%d, %d, %v), want (10, 100, true)", b, seq, ok)
	}
	if count, parsed, ok := backupimage.ParseArchiveHeader(prefix[:]); !ok || count != 1 || parsed != id1 {
		t.Fatalf("ParseArchiveHeader mismatch: count=%d ok=%v", count, ok)
	}

	// Corrupt byte inside frame1 must NOT emit w1 or p1.
	bad := append([]byte{}, chain...)
	bad[len(bad)-1] ^= 0xff
	windows = nil
	payload = nil
	_, total, valid = backupimage.ScanArchiveChain(
		bad, 4096, 16, maxCap, 1<<20,
		func(w backupimage.SplitWindow) bool { windows = append(windows, w); return true },
		func(chunk []byte, _ bool) bool { payload = append(payload, chunk...); return true },
	)
	if valid != len(frame0) || total != len(p0) || len(windows) != 1 || !bytes.Equal(payload, p0) {
		t.Fatalf("corrupt extension leaked unverified data: total=%d valid=%d wins=%d payload=%q", total, valid, len(windows), payload)
	}

	// ExtendCRC32C matches chained checksum without mutating input.
	data := []byte("abcdef123456")
	orig := append([]byte{}, data...)
	full := backupimage.ExtendCRC32C(0, data)
	split := backupimage.ExtendCRC32C(backupimage.ExtendCRC32C(0, data[:5]), data[5:])
	if full != split || !bytes.Equal(data, orig) {
		t.Fatalf("ExtendCRC32C mismatch: full=%#x split=%#x", full, split)
	}
}

func FuzzDeltaAndArchive(f *testing.F) {
	var d backupimage.Delta
	if buf, err := d.Reserve("k", 4096, 0, 8, 1024, "txn.vtm"); err == nil {
		copy(buf, "12345678")
		f.Add([]byte(d))
	}
	f.Add([]byte("VSP1\x01\x00\x00\x00"))
	f.Fuzz(func(t *testing.T, data []byte) {
		dd := backupimage.Delta(data)
		var inf backupimage.Inflater
		for i := 0; i < 8 && len(dd) > 0; i++ {
			if _, _, _, _, err := inf.Take(&dd, 0, 1<<30, 1<<20, "txn.vtm"); err != nil {
				break
			}
		}
		_, _, _ = backupimage.ScanArchiveChain(data, 1<<20, 64, 1<<30, 1<<20, nil, nil)
	})
}
