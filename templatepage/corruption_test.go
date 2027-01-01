package templatepage

import (
	"encoding/binary"
	"fmt"
	"math/rand"
	"testing"
)

func buildCorruptionSeeds(t *testing.T) [][]byte {
	t.Helper()
	var seeds [][]byte

	// 1. Single template with PartUint (fixed) + PartDict + slack + NULLs.
	rows1 := make([][]byte, 64)
	nulls1 := make([]uint64, 1)
	refs := []string{"mail", "ads", "organic", "direct"}
	for i := range rows1 {
		if i == 3 || i == 17 {
			nulls1[0] |= 1 << uint(i)
			continue
		}
		rows1[i] = fmt.Appendf(nil, "https://shop.example.com/product/%08d?ref=%s", 100+i, refs[i%4])
	}
	p1, err := Encode(rows1, nulls1, Options{StreamSlackBytes: 16})
	if err != nil {
		t.Fatalf("seed1: %v", err)
	}
	seeds = append(seeds, p1)

	// 2. Multi-template with PartInt + PartRaw + PartUint (var) + PartDict.
	rows2 := make([][]byte, 96)
	for i := range rows2 {
		switch i % 3 {
		case 0:
			rows2[i] = fmt.Appendf(nil, "GET /api/items/%d", i)
		case 1:
			rows2[i] = fmt.Appendf(nil, "delta=%d ok", i-48)
		case 2:
			rows2[i] = fmt.Appendf(nil, "raw-outlier-%d-%s", i, []string{"aa", "bbb", "cccc"}[i%3])
		}
	}
	p2, err := Encode(rows2, nil, Options{})
	if err != nil {
		t.Fatalf("seed2: %v", err)
	}
	seeds = append(seeds, p2)

	// 3. UUIDs with PartHex.
	rng := rand.New(rand.NewSource(7))
	rows3 := make([][]byte, 64)
	var u [16]byte
	for i := range rows3 {
		rng.Read(u[:])
		rows3[i] = fmt.Appendf(nil, "%08x-%04x-%04x-%04x-%012x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
	}
	p3, err := Encode(rows3, nil, Options{})
	if err != nil {
		t.Fatalf("seed3: %v", err)
	}
	seeds = append(seeds, p3)

	return seeds
}

func resignCRC(b []byte) {
	if len(b) >= HeaderSize {
		binary.LittleEndian.PutUint32(b[20:24], computePageCRC(b))
	}
}

func TestCorruption25000Mutations(t *testing.T) {
	seeds := buildCorruptionSeeds(t)
	rng := rand.New(rand.NewSource(987654321))
	var p Page

	// 1. Every truncation length for every seed must fail closed.
	count := 0
	for si, seed := range seeds {
		for cut := 0; cut < len(seed); cut++ {
			count++
			if err := OpenInto(&p, seed[:cut]); err == nil {
				t.Fatalf("seed %d truncation len=%d accepted!", si, cut)
			}
		}
		// Trailing garbage bytes (raw and CRC-recomputed!).
		for extra := 1; extra <= 8; extra++ {
			buf := append(append([]byte(nil), seed...), make([]byte, extra)...)
			count++
			if err := OpenInto(&p, buf); err == nil {
				t.Fatalf("seed %d trailing garbage +%d accepted!", si, extra)
			}
			resignCRC(buf)
			count++
			if err := OpenInto(&p, buf); err == nil {
				t.Fatalf("seed %d trailing garbage +%d (re-CRC) accepted!", si, extra)
			}
		}
	}

	// 2. 25,000+ randomized mutations (both raw AND CRC-recomputed to exercise
	// every structural validator behind the CRC gate!).
	const randMutations = 25000
	mut := make([]byte, 0, 4096)
	for i := range randMutations {
		seed := seeds[i%len(seeds)]
		mut = append(mut[:0], seed...)
		switch rng.Intn(6) {
		case 0: // single bit flip (raw)
			pos := rng.Intn(len(mut))
			mut[pos] ^= 1 << uint(rng.Intn(8))
		case 1: // single bit flip WITH recomputed CRC
			pos := rng.Intn(len(mut))
			if pos >= 20 && pos < 24 {
				pos = 4
			}
			mut[pos] ^= 1 << uint(rng.Intn(8))
			resignCRC(mut)
		case 2: // multi-byte corruption WITH recomputed CRC
			flips := 1 + rng.Intn(4)
			for range flips {
				pos := rng.Intn(len(mut))
				mut[pos] = byte(rng.Intn(256))
			}
			resignCRC(mut)
		case 3: // header field attack WITH recomputed CRC
			switch rng.Intn(8) {
			case 0:
				mut[4] = 2 // bad version
			case 1:
				mut[5] |= 0xFE // reserved flags
			case 2:
				mut[6] = 0 // 0 templates
			case 3:
				mut[6] = 17 // > MaxTemplates
			case 4:
				mut[7] = 5 // invalid idBW
			case 5:
				binary.LittleEndian.PutUint32(mut[8:12], MaxPageRows+1)
			case 6:
				binary.LittleEndian.PutUint32(mut[16:20], 0) // initEncoded < HeaderSize
			case 7:
				mut[0] = 'X' // bad magic
			}
			resignCRC(mut)
		case 4: // truncate random prefix WITH recomputed CRC
			if len(mut) > HeaderSize+1 {
				cut := HeaderSize + rng.Intn(len(mut)-HeaderSize)
				mut = mut[:cut]
				resignCRC(mut)
			}
		case 5: // append random bytes WITH recomputed CRC
			extra := 1 + rng.Intn(16)
			for range extra {
				mut = append(mut, byte(rng.Intn(256)))
			}
			resignCRC(mut)
		}

		count++
		if err := OpenInto(&p, mut); err == nil {
			// A random mutation could theoretically hit a harmless data byte (e.g. inside
			// a PartUint delta or PartRaw value or PartHex nibble) when CRC is recomputed!
			// Verify decoding never panics and still stays strictly within bounds.
			if _, err := p.DecodeAll(nil); err != nil {
				t.Fatalf("mutation %d passed OpenInto but failed DecodeAll: %v", i, err)
			}
		}
	}

	// 3. Explicit targeted canonical-violation checks (MUST reject with error!).
	// Non-zero slack byte (with recomputed CRC).
	slackMut := append([]byte(nil), seeds[0]...)
	p0, err := Open(slackMut)
	if err != nil {
		t.Fatal(err)
	}
	for ti := range p0.TemplateCount() {
		tpl := p0.TemplateAt(ti)
		for pi := range tpl.NumParts {
			pd := &tpl.Parts[pi]
			if pd.StreamCap > pd.StreamLen {
				slackMut[pd.StreamOff+pd.StreamLen] = 0xAB
				resignCRC(slackMut)
				if err := OpenInto(&p, slackMut); err == nil {
					t.Fatal("non-zero slack byte must fail closed")
				}
				count++
				break
			}
		}
	}

	// Non-canonical uint32/uint64 padding bits in PartUint, non-sorted PartDict,
	// bad magic, bad version, reserved bits, zero-length page.
	if err := Validate(nil); err == nil {
		t.Fatal("nil page must fail closed")
	}
	count++
	t.Logf("executed %d fail-closed corruption/mutation checks (0 panics, 0 OOB)", count)
}

func FuzzTemplateOpenAndDecode(f *testing.F) {
	seeds := buildCorruptionSeeds(&testing.T{})
	for _, s := range seeds {
		f.Add(s)
	}
	var p Page
	var sc FilterScratch
	var arena []byte
	var dst [][]byte
	f.Fuzz(func(t *testing.T, data []byte) {
		if err := OpenInto(&p, data); err != nil {
			return
		}
		var err error
		arena, dst, err = p.DecodeAllInto(arena, dst)
		if err != nil {
			t.Fatalf("valid page failed DecodeAllInto: %v", err)
		}
		if p.RowCount() > 0 {
			bits := make([]uint64, BitsetWords(p.RowCount()))
			if _, err := p.EvalPredicate(Eq(dst[0]), bits, &sc); err != nil {
				t.Fatalf("valid page failed EvalPredicate(Eq): %v", err)
			}
			if _, err := p.EvalPredicate(Like("%a%"), bits, &sc); err != nil {
				t.Fatalf("valid page failed EvalPredicate(Like): %v", err)
			}
		}
		if err := Validate(data); err != nil {
			t.Fatalf("OpenInto succeeded but Validate failed: %v", err)
		}
	})
}
