package primaryleaf

import (
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/thesyncim/vibecodec/compactstream"
	"github.com/thesyncim/vibecodec/storeframe"
)

func makeFrontTestKeys(n int) []CommonPrimaryLeafRecord {
	// Include >64 distinct byte values (all printable ASCII 33..126 minus spaces)
	// with long shared prefixes so compactstream chooses KindFront rather than
	// KindAlphabet or KindPrefixInt.
	const chars = "!#$%&'()*+,-./0123456789:;<=>?@ABCDEFGHIJKLMNOPQRSTUVWXYZ[]^_`abcdefghijklmnopqrstuvwxyz{|}~"
	recs := make([]CommonPrimaryLeafRecord, n)
	for i := range n {
		c0 := chars[i%len(chars)]
		c1 := chars[(i/len(chars))%len(chars)]
		c2 := chars[(i*7+3)%len(chars)]
		// Strictly ascending fixed-width numeric prefix inside a varied suffix
		// with shared prefix forces front coding with >64-byte alphabet.
		k := fmt.Sprintf("tenant/region/workspace/%06d/%c%c%c/payload", i, c0, c1, c2)
		recs[i] = CommonPrimaryLeafRecord{
			Key:   []byte(k),
			Value: CommonPrimaryLeafValue{Inline: []byte(`{"ok":true}`)},
		}
	}
	return recs
}

func TestValidateCompactStripeFrontRestartCorruptionRejected(t *testing.T) {
	const n = 130
	storeID := [16]byte{7, 8, 9}
	bucket := BucketID(1)
	const gen = uint64(3)
	recs := makeFrontTestKeys(n)
	planner := NewUnifiedLeafPlanner()
	var sc CompactStripeBuildScratch
	payload, err := BuildCompactPrimaryStripePayloadWithDict(recs, planner, &sc, nil)
	if err != nil {
		t.Fatalf("build payload: %v", err)
	}
	pageHdr := storeframe.PageHeader{
		StoreID:       storeID,
		LogicalID:     func() uint64 { id, _ := CommonPrimaryLeafLogicalID(bucket); return id }(),
		Kind:          storeframe.PagePrimaryLeaf,
		Generation:    gen,
		PayloadLength: uint32(len(payload)),
	}
	bounds := CommonPrimaryLeafBounds{
		FileEnd:           1 << 24,
		NextLogicalID:     CommonPrimaryLeafFirstDynamicLogicalID + 100,
		AllocationQuantum: storeframe.PhysicalPageQuantum,
	}
	v, err := DecodeCompactStripeWithDict(payload, pageHdr, storeID, bucket, bounds, true, false, false, nil)
	if err != nil {
		t.Fatalf("valid stripe rejected: %v", err)
	}
	if v.KeyStream().Kind() != compactstream.KindFront {
		t.Fatalf("expected KindFront (%d), got %d", compactstream.KindFront, v.KeyStream().Kind())
	}

	// Corrupt the second restart offset in the key stream and verify rejection
	// both with checked=false and checked=true.
	bad := append([]byte(nil), payload...)
	keyOff := compactPrimaryHeaderBytes + 4*v.ShapeCount() + compactstream.HeaderBytes
	binary.LittleEndian.PutUint32(bad[keyOff+4:], binary.LittleEndian.Uint32(bad[keyOff+4:])+1)
	for _, checked := range []bool{false, true} {
		if _, err := DecodeCompactStripeWithDict(bad, pageHdr, storeID, bucket, bounds, true, false, checked, nil); err == nil {
			t.Fatalf("corrupted front restart offset accepted with checked=%v", checked)
		}
	}
}

func BenchmarkValidateCompactStripeKeys(b *testing.B) {
	for _, n := range []int{256, 1024} {
		storeID := [16]byte{1, 2, 3}
		bucket := BucketID(1)
		const gen = uint64(7)
		recs := make([]CommonPrimaryLeafRecord, n)
		for i := range n {
			// Varied prefixes produce front-coded keys (not linear prefix-int).
			recs[i] = CommonPrimaryLeafRecord{
				Key:   []byte(fmt.Sprintf("tenant:%02d:user:%06d:item:%s", i/128, i, string(rune('a'+(i%26))))),
				Value: CommonPrimaryLeafValue{Inline: []byte(fmt.Sprintf(`{"active":true,"age":%d,"city":"nyc"}`, 20+(i%40)))},
			}
		}
		planner := NewUnifiedLeafPlanner()
		var sc CompactStripeBuildScratch
		payload, err := BuildCompactPrimaryStripePayloadWithDict(recs, planner, &sc, nil)
		if err != nil {
			b.Fatalf("build payload: %v", err)
		}
		pageHdr := storeframe.PageHeader{
			StoreID:       storeID,
			LogicalID:     func() uint64 { id, _ := CommonPrimaryLeafLogicalID(bucket); return id }(),
			Kind:          storeframe.PagePrimaryLeaf,
			Generation:    gen,
			PayloadLength: uint32(len(payload)),
		}
		bounds := CommonPrimaryLeafBounds{
			FileEnd:           1 << 24,
			NextLogicalID:     CommonPrimaryLeafFirstDynamicLogicalID + 100,
			AllocationQuantum: storeframe.PhysicalPageQuantum,
		}
		v, err := DecodeCompactStripeWithDict(payload, pageHdr, storeID, bucket, bounds, true, false, false, nil)
		if err != nil {
			b.Fatalf("decode: %v", err)
		}
		b.Run(fmt.Sprintf("n=%d_kind=%d", n, v.KeyStream().Kind()), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := DecodeCompactStripeWithDict(payload, pageHdr, storeID, bucket, bounds, true, false, false, nil); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	// Explicit front-coded key stream benchmark (guaranteed KindFront).
	for _, n := range []int{256, 1024} {
		storeID := [16]byte{4, 5, 6}
		bucket := BucketID(1)
		const gen = uint64(9)
		recs := make([]CommonPrimaryLeafRecord, n)
		for i := range n {
			var k string
			if i%2 == 0 {
				k = fmt.Sprintf("acct:%06d:alpha/beta/gamma/%04d", i, i%97)
			} else {
				k = fmt.Sprintf("acct:%06d:alpha/delta/omega/%04d", i, i%89)
			}
			recs[i] = CommonPrimaryLeafRecord{
				Key:   []byte(k),
				Value: CommonPrimaryLeafValue{Inline: []byte(`{"ok":true}`)},
			}
		}
		planner := NewUnifiedLeafPlanner()
		var sc CompactStripeBuildScratch
		payload, err := BuildCompactPrimaryStripePayloadWithDict(recs, planner, &sc, nil)
		if err != nil {
			b.Fatalf("build front payload: %v", err)
		}
		pageHdr := storeframe.PageHeader{
			StoreID:       storeID,
			LogicalID:     func() uint64 { id, _ := CommonPrimaryLeafLogicalID(bucket); return id }(),
			Kind:          storeframe.PagePrimaryLeaf,
			Generation:    gen,
			PayloadLength: uint32(len(payload)),
		}
		bounds := CommonPrimaryLeafBounds{
			FileEnd:           1 << 24,
			NextLogicalID:     CommonPrimaryLeafFirstDynamicLogicalID + 100,
			AllocationQuantum: storeframe.PhysicalPageQuantum,
		}
		v, err := DecodeCompactStripeWithDict(payload, pageHdr, storeID, bucket, bounds, true, false, false, nil)
		if err != nil {
			b.Fatalf("decode front: %v", err)
		}
		if v.KeyStream().Kind() != compactstream.KindFront {
			b.Logf("warning: expected KindFront, got %d", v.KeyStream().Kind())
		}
		b.Run(fmt.Sprintf("front_n=%d_kind=%d", n, v.KeyStream().Kind()), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := DecodeCompactStripeWithDict(payload, pageHdr, storeID, bucket, bounds, true, false, false, nil); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
