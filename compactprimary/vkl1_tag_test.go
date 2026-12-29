package compactprimary_test

import (
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/thesyncim/vibecodec/compactprimary"
	"github.com/thesyncim/vibecodec/compactstream"
	"github.com/thesyncim/vibecodec/vkl1"
)

func TestVKL1KindTagsMatchCompactStreamAndCacheHits(t *testing.T) {
	if vkl1.CompactStreamFront != compactstream.KindFront {
		t.Fatalf("vkl1.CompactStreamFront=%d, want compactstream.KindFront=%d",
			vkl1.CompactStreamFront, compactstream.KindFront)
	}
	if vkl1.CompactStreamAlphabet != compactstream.KindAlphabet {
		t.Fatalf("vkl1.CompactStreamAlphabet=%d, want compactstream.KindAlphabet=%d",
			vkl1.CompactStreamAlphabet, compactstream.KindAlphabet)
	}

	// Build a 1024-row (16 restart blocks) front-coded key stream directly.
	const rows = vkl1.MinBlocks * compactstream.RestartRows
	const numBlocks = vkl1.MinBlocks
	data := make([]byte, numBlocks*4)
	for i := range rows {
		key := fmt.Appendf(nil, "k%08d", i)
		if i%compactstream.RestartRows == 0 {
			binary.LittleEndian.PutUint32(data[i/compactstream.RestartRows*4:], uint32(len(data)))
			data = binary.AppendUvarint(data, uint64(len(key)))
			data = append(data, key...)
			continue
		}
		// Full key encoded as front delta with shared=0.
		data = append(data, 0, byte(len(key)))
		data = append(data, key...)
	}

	firstOff := binary.LittleEndian.Uint32(data[0:])
	lastOff := binary.LittleEndian.Uint32(data[(numBlocks-1)*4:])

	var sc compactprimary.PointLookupScratch
	m := sc.VKL1()
	m.FitFront(data, rows, numBlocks, firstOff, lastOff)
	if !m.Matches(len(data), rows, firstOff, lastOff, compactstream.KindFront) {
		t.Fatalf("FitFront tag mismatch: Matches(..., KindFront=%d) returned false", compactstream.KindFront)
	}
	if m.State != vkl1.StateActive {
		t.Fatalf("expected StateActive after FitFront, got %d", m.State)
	}

	// Prove FindKeyPointScratch hits the cached tag without re-fitting:
	// flip State to StateDisabled; a cache miss would re-run FitFront and
	// reset State back to StateActive.
	keyView := compactstream.NewView(compactstream.KindFront, 0, rows, 0, nil, nil, data, len(data), nil)
	idx := compactprimary.KeyIndex{Key: keyView, Rows: rows}
	if r, ok := idx.FindKeyPointScratch([]byte("k00000512"), &sc); !ok || r != 512 {
		t.Fatalf("FindKeyPointScratch warm lookup = (%d,%v), want (512,true)", r, ok)
	}
	sc.VKL1().State = vkl1.StateDisabled
	if r, ok := idx.FindKeyPointScratch([]byte("k00000768"), &sc); !ok || r != 768 {
		t.Fatalf("FindKeyPointScratch cached-disabled lookup = (%d,%v), want (768,true)", r, ok)
	}
	if sc.VKL1().State != vkl1.StateDisabled {
		t.Fatalf("FindKeyPointScratch re-fitted despite matching leaf (State=%d, want StateDisabled)", sc.VKL1().State)
	}

	// Also verify FitAlpha tag matches compactstream.KindAlphabet.
	var alpha vkl1.LeafModel
	alpha.FitAlpha(data, len(data)*8, rows, numBlocks, 4, 0xf, 10, firstOff, lastOff)
	if !alpha.Matches(len(data), rows, firstOff, lastOff, compactstream.KindAlphabet) {
		t.Fatalf("FitAlpha tag mismatch: Matches(..., KindAlphabet=%d) returned false", compactstream.KindAlphabet)
	}
}
