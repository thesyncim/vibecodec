# vibecodec

Pure-Go, zero-CGO SIMD columnar batch execution, compression codecs (`rans`, `alp`, `bwv1`, `structuralfsst`, `vcd1`, `vdf1`, `codec`, `vrs1`, `termposting`, `bp128`, `compactstream`), filters and packed-lane scanners (`bloom`, `swar`, `crc32cpatch`, `compactleaf`), sidecar bundle framing (`vsb1`), compressed-domain operators, and authenticated backup streaming (`columnbatch`, `colview`, `pipe`, `backupimage`) built on [`github.com/thesyncim/vibekit`](https://github.com/thesyncim/vibekit) and [`github.com/thesyncim/vibemem`](https://github.com/thesyncim/vibemem).

## Guarantees

- **Go 1.27+, zero CGO**: builds cleanly across `linux/amd64` (`GOEXPERIMENT=simd`), `linux/arm64`, `linux/386`, `windows/amd64`, `windows/arm64`, `windows/386`, and `darwin/arm64`.
- **Zero `unsafe` in repository source**: all batch storage, SWAR bitset filters, radix hash joins/aggregations, FSST symbol tables, `VCSD` stripe codecs, and `BKI1` backup streams are bounds-safe pure Go.
- **GC-invisible layout**: flat scalar slices (`[]int64`, `[]float64`, `[]uint64`, `[]uint8`, `[]uint32`, `[]byte`) with packed `Arena` refs (`(off << 24) | len`) — zero Go pointers per row or cell.
- **Zero steady-state allocations**: pooled `Batch`/`StripeEncoder` instances (poison-aware via `vibekit/bufpoison`), shared Castagnoli CRC-32C (`vibekit/crc32c`), reusable `pipe` scratch structs, reusable `backupimage.Codec`/stream buffers, and tiered off-heap slab stripe buffers (`vibemem.TieredSlab`).
- **Hardware SIMD with bit-identical scalar fallbacks**: optional Go 1.27 `GOEXPERIMENT=simd` (`simd/archsimd`) kernels on `arm64` (NEON) and `amd64` (AVX2 runtime-gated).

## Packages

| Package | Purpose |
| :--- | :--- |
| [`columnbatch`](columnbatch/) | GC-invisible vectorized batches (`MaxBatchRows = 4096`, `WideBatch` up to `65536`), `VCSD` stripe and `VCLF` leaf headers and restart-anchor front-coded key-block codec, `WSK1`/`VTT1` inline skip metadata, 11 encodings, direct compressed-domain filters/aggregates/joins/text matching, SIMD/SWAR kernels, FOR/Delta bit-packing, and `vibemem.TieredSlab` stripe leasing |
| [`colview`](colview/) | Pure-stdlib, zero-allocation typed slice view contract (`ColView`, `TableView`, `TableReader`) and 32-bit-safe null bitmap helpers |
| [`pipe`](pipe/) | Pointer-free compressed-domain execution operators (FOR-delta blocks, RLE aggregates/grouping, dict-code filters/joins/grouping, functional-dependency filters) and 256-way radix-partitioned SWAR hash joins and group-by aggregations |
| [`backupimage`](backupimage/) | Authenticated `BKI1` streaming backup image codec (`pierrec/lz4/v4` + Castagnoli CRC-32C), framed `Delta` LZ4 block packer/appender/inflater, and `VSP1` split-archive window/ack/chain verification codecs |
| [`rans`](rans/) | `VRA1` 8-lane interleaved rANS entropy codec with raw/const/rANS/delta-rANS/xor-rANS modes, pooled scratch (`vibemem/memlife`), and Castagnoli CRC-32C framing (`vibekit/crc32c`) |
| [`alp`](alp/) | `ALP1` Adaptive Lossless Floating-Point and exact JSON decimal spelling codec with SIMD (`arm64` NEON / `amd64` AVX-512) decode, compressed-domain range filtering/counting, and zero-alloc view/scratch accessors |
| [`bwv1`](bwv1/) | `BWV1` MSB-first ByteSlice / BitWeaving-V columnar view with leading constant bank elision and SIMD (`arm64` NEON / `amd64` AVX2) predicate scans |
| [`structuralfsst`](structuralfsst/) | Standalone structural `VS` v1 FSST string-column codec with 16-row offset checkpoints, O(1) random access, exported SIMD escape scanning (`NextEscape`), `DecodedLenWithTables`, `ValidateOffsets`, `NewOffsetIndex`, reusable encoder `Table`/`OffsetIndex`/`Decoder` APIs, and a 2-hit lock-free `CachedDecoder` |
| [`vcd1`](vcd1/) | `VCD1` cross-column integer/timestamp delta + PFOR wire codec with Castagnoli CRC-32C framing, optional opaque null-bitmap payload, and SIMD (`arm64` NEON / `amd64` AVX2) fused decode |
| [`vdf1`](vdf1/) | `VDF1` functional-dependency dictionary folding wire codec with Castagnoli CRC-32C framing, sorted dependent dictionary binary search, and sparse sorted exception patching |
| [`bloom`](bloom/) | Zero-allocation L1 cache-line `SplitBlockBloom64` (including 64-hash batch mask probing), exact `DenseDomainFilter` (`<= 65,536` keys / 8 KiB), and pushdown `JoinKeyFilter` |
| [`swar`](swar/) | Branchless SWAR packed-lane scanners for 7/8/10/16-bit widths (`CountEqual*`, `CountLess*`, `CountBetween*`) plus arbitrary 0..64-bit little-endian reservoir scanners and `GuardSIMD` / `CountTail` helpers |
| [`codec`](codec/) | Multi-frame columnar codecs: `AFM1` (ALP+Markov float64), `XCR1` (cross-column FD quotient), `HXP1` (hex-pack), `GSH1` (grammar/prefix shred), `CTR1` (tree), `UCT1` (unified table), and conditional MDL coding |
| [`structural`](structural/) | Structural `VS` v1 columnar string codec supporting `Raw`, `Timestamp` (strict RFC3339/SQL + calendar helpers + delta bitpack + exported `CountRangeU32`/`CountRangeU32Scalar` SIMD/SWAR range scans), `UUID` (`ParseUUIDStrict`/`FormatUUID`, `UUIDCaseMode`/`UUIDCaseBits`), `IP` (`ParseIPStrict`/`ParseIPv4Strict`), `ALP` decimal, `FSST`, `VRT1` byte-plane tuple, and `Template` (`VTP1` pattern-template via `templatepage`) codecs with frame header, `Raw()`, `EncodeRawOffsets`, `EncodeBestInto`/`RowLen`, `TryEncodeTemplate`, `TemplatePage`, and `UpdateTemplateColumnInto` helpers |
| [`tabledict`](tabledict/) | Append-only, content-deduplicated `VTD1` table dictionary (templates + canonical `VFC1`/`VFD1` FSST symbol tables and constants), `FSSTDecoder`/`TableDictFSSTColumn` accessors (`DecodedLen`, `Decoder`, `Offsets`, `Data`), SIMD block-length mask predicate scanners (`NEON`/`AVX2`), and top-level JSON key Bloom filters |
| [`vcs1`](vcs1/) | `VST1` columnar statistics block codec (equi-depth histograms, MCVs, HyperLogLog NDV, cross-column correlation metadata) with Castagnoli CRC-32C framing |
| [`vli1`](vli1/) | Lightweight linear piece model and SWAR ASCII-decimal parser (`ParseASCIIDecimal8SWAR`) with branchless/SIMD upper-bound search and read-only model accessors |
| [`tablet`](tablet/) | Pure-Go, zero-`unsafe` tablet page-codec and routing suite: `SJPAGE00` framing + Castagnoli CRC-32C trailers + SipHash-1-3 `KeyHashBytes`, `AMLAB000` front-coded `TabletAnchorMap` with `ApplyBatch`, `STRROOT0`/`PagePrimaryAnchor` `SegmentedTabletRouter` with fence geometry planning, 2-/3-level `GlobalTabletCatalog` node/tablet/locator/anchor codecs & admission validators, and persistent COW `ResidentPrimaryRouter` B-tree (`vli1`-accelerated, radix bucket index, seqlock leaf cells, O(1) `ResidentPrimaryRankView`) |
| [`columnarleaf`](columnarleaf/) | Pure-Go, zero-`unsafe` `VCLF` columnar primary leaf codecs and zero-copy views: standard and wide `WSK1`/`VTT1` skip-indexed leaves (inline or `PageOverflow`-backed), eight-byte ordinal runs with O(1) lookup and restart-anchor key blocks with O(log N) `FindKey`, `EncodeAppended`, `RestampColumnarPrimaryLeafPage`, and `columnbatch.WideSkipView` range/LIKE/token pruning |
| [`topk`](topk/) | Pure-Go, zero-`unsafe`, zero-warm-alloc dynamic threshold-propagating, zone-map block-skipping Top-K engine over `colview` columns with exact PG16 ordering (`ASC`/`DESC`, `NULLS FIRST`/`LAST`, `-0.0 == +0.0`, `NaN > +Inf`, `rowID` tie-break) and late-materialized payload rows |
| [`vkl1`](vkl1/) | Exported pointer-free (`noscan`) ephemeral 3-point leaf block locator (`LeafModel`, `LocateFrontBlock`, `LocateAlphaBlock`) for front-coded and alphabet-packed key streams with restart-block galloping verification |
| [`vjw1`](vjw1/) | Pure `VJW1` front-coded + LZ4 batch body wire codec with bounded pooled `*lz4.Compressor` cache and canonical key-order validation |
| [`vrs1`](vrs1/) | Schema-compiled `VRS1` typed columnar stripe codec (`Const`, `FOR`, `DeltaFOR`, `BoolPack`, `UUIDRaw`, `ALP`, `Structural`, inline `TextDict`) with Castagnoli CRC-32C framing and zero-alloc warm encode/decode/projection |
| [`termposting`](termposting/) | Pure-stdlib canonical 4,096-row tile posting-list codec (`Empty`, `AllLive`, `Dense`, `Runs`, `SparseMasks`, `SparseRows`) with deterministic SHA-256 `ComponentID` verification and zero-alloc streaming iteration (`NewTrustedIterator` for pre-admitted leaves) |
| [`vxp1`](vxp1/) | Pure-Go `VXP1` 64 KiB primary exact-index pack codec (raw or LZ4 block body, extent-quantum admission, CRC-32C integrity, zero-alloc prepared encoder/decoder) |
| [`fielddelta`](fielddelta/) | Pure-stdlib, zero-alloc canonical JSON top-level integer field scanner, strict `int64` parser, checked delta arithmetic, and in-place field-delta splicer |
| [`storeframe`](storeframe/) | Format-0 Store framing codecs: `SJPAGE00` page envelope & `PageRef` (`ValidPageExtentSize`, `SealInitializedPage`), `MutableStoreLayout`, `SJINL000` 4 KiB inline superblock envelope + free-delta records, `PageIndexPosting` packed delta/slot varint pages, and canonical `SJCATC00` page catalog + segment chain |
| [`primaryexact`](primaryexact/) | Pure-Go, zero-`unsafe` ordered-primary exact-index page codecs (`Root`, `Catalog` level 0/1 with layout-1 repeated-pack elision, `Leaf`, `VXP1` `Pack`, sorted `Inventory`), graph reference streamer (`VisitRefs`), and zero-alloc `PostingStripe` row visitors (`VisitPostingRows`, `VisitSelectedPostingRows`) built on `storeframe` and `vxp1` |
| [`bp128`](bp128/) | Pure-stdlib LSB-first bit-packed `uint32` codec with canonical padding validation, 3-bit/4-bit fast paths, and Go 1.27 SIMD (`arm64` NEON / `amd64` AVX2) 8-/16-/32-bit unpack kernels |
| [`crc32cpatch`](crc32cpatch/) | GF(2)-linear Castagnoli CRC-32C span patching in `O(len(diff) + log(tail))` with a 4 KiB L1-resident shift matrix and 0 B/op, 0 allocs/op |
| [`templatepage`](templatepage/) | Standalone `VTP1` pattern-template page codec (up to 16 templates, 4-bit IDs omitted when single-template, `PartUint`/`PartInt`/`PartDict`/`PartHex`/`PartRaw`, canonical single-way split, fast free-text bailout, strict size-gating, caller-owned `EncodeScratch`/`UpdateScratch` for zero-alloc warm `EncodeIntoWithScratch`/`EncodeIfSmallerWithScratch`/`UpdateRowsInto`, fail-closed `Open`/`OpenInto`/`Validate`, zero-alloc part-level `=`/`IN`/`LIKE`/`<`/`<=`/`>`/`>=`/`AND`/`OR` filter pushdown with exact/conservative soundness, and partial in-place updates via `crc32cpatch` with 75%-savings re-encode signal) |
| [`compactstream`](compactstream/) | Schema-free, self-delimiting columnar stream codec (`Dictionary`, `Front`, `FOR`, `Delta`, `Date`, `PrefixInt`, `DeltaPack`, `Alphabet`, `RankAffine`, `Structural`, `DictFSST`, `CrossDelta`, `CrossFD`) with bounded 64-row restart points, exported raw-field constructors, scratch/cursor/VCC1/canonical helpers, and Go 1.27 SIMD (`arm64` NEON / `amd64` AVX2) equality, interval, extrema, lookup tables, and prefix scanners |
| [`compactleaf`](compactleaf/) | Storage-independent compressed-domain predicate evaluation, late-materialization projection (`ExecuteLateMat`), streaming aggregations (`ExecuteLateMatAgg`), zero-alloc flat-array group-by (`ExecuteLateMatGroupBy`), and VCC1 cross-column execution over `StripeView` |
| [`compactprimary`](compactprimary/) | Pure VCS1 compact primary stripe codecs: canonical integer stream & 32-row SIMD batch decoders (`NEON`/`AVX2`), stripe shape geometry & overflow bitmaps, strict single-/multi-shape integer-group visitors, min/max summary framing & widening, conservative scalar replacement bounds, column-preserving merge helpers (`FOR`/`Delta`/`DeltaPack`/`Date`/`Dictionary`/`FSST`/`VCC1`), union column projection, direct/dictionary HLC `RowStamp` sections, union-template shape encoder/decoder with singleton KV bags, VCC1 cross-column hole rendering, typed bulk-ingest leaf encoder (`TypedIngestEncoder`), `VKL1`-accelerated front/alphabet key lookup, fast date/integer/alphabet scan formatters, NEON alphabet unpacker + blit helpers, and JSON template subfield parser |
| [`vsb1`](vsb1/) | Snapshot-pinned, Castagnoli CRC-32C-verified `VSB1` v2 sidecar bundle wire codec (`VZM1`, `TBI1`, `TDI1`, `TVC1`, `VST1`) with atomic write and read-only mmap loader (`vibemem/memlife` tracked) |

Internal support package:
- `internal/pool` — bounded, poison-aware typed `sync.Pool` wrapper and slice reuse helpers backed by `vibekit/bufpoison`.

## Encoding Matrix (`VCSD`)

| Encoding | ID | Best For |
| :--- | :---: | :--- |
| `EncRaw` | 1 | Uncompressed typed columns and null bitmaps |
| `EncDeltaFOR` | 2 | Delta / Frame-of-Reference bit-packed integers |
| `EncDict` | 3 | Low/medium-cardinality columns (`<= 2048` entries, inline head/tail fast path for `<= 16 B` cells) |
| `EncRLE` | 4 | Long constant runs |
| `EncConst` | 5 | Single constant non-null value |
| `EncAllNull` | 6 | All-NULL columns (zero value payload) |
| `EncLZ4` | 7 | General-purpose block compression (`pierrec/lz4/v4`) |
| `EncDoD` | 8 | Regular integer and timestamp series (delta-of-delta) |
| `EncALP` | 9 | Lossless floating-point values with exception patching |
| `EncFSST` | 10 | Pure-Go bounds-safe Fast Static Symbol Table text compression |
| `EncTemplate` | 11 | Semi-structured text and log lines (up to 16 templates, 16 typed slots) |

The [stripe directory](docs/architecture.md#vcsd-stripe-wire-format) stores one 12-byte entry per column. A reader can validate the prefix and fetch individual columns with independent CRC32C checks. Full decoders and compressed operators use the same entries.

## Quickstart

```go
package main

import (
	"fmt"

	"github.com/thesyncim/vibecodec/columnbatch"
)

func main() {
	b := columnbatch.GetBatch()
	defer columnbatch.PutBatch(b)

	b.ResetSchema(
		columnbatch.ColSpec{Name: "id", Type: columnbatch.TypeInt64},
		columnbatch.ColSpec{Name: "region", Type: columnbatch.TypeBytes},
		columnbatch.ColSpec{Name: "metric", Type: columnbatch.TypeFloat64},
	)
	for i := range 4 {
		b.Cols[0].AppendInt64(int64(i + 1))
		b.Cols[1].AppendString("us-east-1")
		b.Cols[2].AppendFloat64(float64(i) * 2.5)
	}
	b.Rows = 4

	wire, lease, err := columnbatch.EncodeBatchSlab(b)
	if err != nil {
		panic(err)
	}
	defer lease.Release()

	out := columnbatch.GetBatch()
	defer columnbatch.PutBatch(out)
	if err := columnbatch.DecodeBatchInto(out, wire); err != nil {
		panic(err)
	}
	sel := columnbatch.FilterInt64(columnbatch.OpGE, &out.Cols[0], 3, nil, nil)
	sum, count, _ := columnbatch.SumInt64(&out.Cols[0], sel)
	fmt.Printf("matched=%d sum=%d\n", count, sum)
}
```

## Benchmarks

Measured on **Apple M4 Max**, `go1.27.0 darwin/arm64`, `GOEXPERIMENT=simd`, `GOMAXPROCS=2`, `-benchmem -benchtime=500ms`:

| Package | Benchmark | Time | Throughput | Alloc |
| :--- | :--- | ---: | ---: | ---: |
| `columnbatch` | `FilterInt64_4096` | 2,814 ns/op | 11,645.53 MB/s | 0 B/op, 0 allocs/op |
| `columnbatch` | `SumInt64_4096` | 3,061 ns/op | 10,706.62 MB/s | 0 B/op, 0 allocs/op |
| `columnbatch` | `MinMaxInt64_4096` | 5,184 ns/op | 6,321.48 MB/s | 0 B/op, 0 allocs/op |
| `columnbatch` | `SumFloat64_4096` | 2,599 ns/op | 12,609.56 MB/s | 0 B/op, 0 allocs/op |
| `columnbatch` | `HashColumn64_Int64_4096` | 33,878 ns/op | 967.24 MB/s | 0 B/op, 0 allocs/op |
| `columnbatch` | `StripeEncode_4096` | 1,092,808 ns/op | 18.61 MB/s | 0 B/op, 0 allocs/op |
| `columnbatch` | `StripeDecodeInto_Warm_4096` | 28,164 ns/op | 722.27 MB/s | 0 B/op, 0 allocs/op |
| `columnbatch` | `StripeEncode_HighCard_4096` | 20,530,942 ns/op | 2.61 MB/s | 0 B/op, 0 allocs/op |
| `columnbatch` | `FilterBytesEQ_Dict_4096/hit` | 3,278 ns/op | — | 0 B/op, 0 allocs/op |
| `columnbatch` | `FilterBytesEQ_Dict_4096/miss` | 39.13 ns/op | — | 0 B/op, 0 allocs/op |
| `columnbatch` | `FilterBytesPrefix_Dict_4096` | 3,330 ns/op | — | 0 B/op, 0 allocs/op |
| `columnbatch` | `UnpackFORInt64_4096/bw8` | 2,858 ns/op | 11,466.99 MB/s | 0 B/op, 0 allocs/op |
| `columnbatch` | `UnpackFORInt64_4096/bw12` | 2,472 ns/op | 13,256.40 MB/s | 0 B/op, 0 allocs/op |
| `columnbatch` | `UnpackFORInt64_4096/bw16` | 1,689 ns/op | 19,401.71 MB/s | 0 B/op, 0 allocs/op |
| `columnbatch` | `UnpackDeltaInt64_4096/bw1` | 2,315 ns/op | 14,154.57 MB/s | 0 B/op, 0 allocs/op |
| `columnbatch` | `UnpackDeltaInt64_4096/bw8` | 3,469 ns/op | 9,446.81 MB/s | 0 B/op, 0 allocs/op |
| `columnbatch` | `UnpackUint32_4096/bw4` | 1,679 ns/op | 9,760.03 MB/s | 0 B/op, 0 allocs/op |
| `columnbatch` | `UnpackUint32_4096/bw8` | 1,470 ns/op | 11,146.08 MB/s | 0 B/op, 0 allocs/op |
| `columnbatch` | `SWARFilterPackedBitset_4096/bw8` | 8,543 ns/op | — | 0 B/op, 0 allocs/op |
| `colview` | `ColViewInt64Scan` | 4,747 ns/op | — | 0 B/op, 0 allocs/op |
| `vkl1` | `LocateFrontBlock` | 69.17 ns/op | — | 0 B/op, 0 allocs/op |
| `vrs1` | `EncodeAndOpen_512Rows` | 519,493 ns/op | 26.08 MB/s | 277 B/op, 0 allocs/op |
| `termposting` | `IterateDense` | 264.9 ns/op | — | 0 B/op, 0 allocs/op |
| `bp128` | `Unpack8_128` | 17.40 ns/op | 29,424.46 MB/s | 0 B/op, 0 allocs/op |
| `bp128` | `Unpack16_128` | 33.08 ns/op | 15,475.37 MB/s | 0 B/op, 0 allocs/op |
| `crc32cpatch` | `PatchBytes_8B_Tail64KiB` | 30.49 ns/op | — | 0 B/op, 0 allocs/op |
| `vsb1` | `OpenInto_4KiB` | 1,680 ns/op | 2,516.23 MB/s | 0 B/op, 0 allocs/op |
| `compactstream` | `Encode_4096_Ints` | 338,753 ns/op | — | 129 B/op, 0 allocs/op |
| `compactstream` | `IntegerEqual_4096` | 13,071 ns/op | — | 0 B/op, 0 allocs/op |
| `compactstream` | `DecodeAll_4096_Ints` | 77,293 ns/op | — | 0 B/op, 0 allocs/op |
| `compactleaf` | `LateMatAgg_4096` | 121,695 ns/op | — | 0 B/op, 0 allocs/op |
| `compactleaf` | `LateMatGroupBy_4096` | 95,947 ns/op | — | 7 B/op, 0 allocs/op |

## Documentation

- [Documentation Index](docs/README.md)
- [Architecture](docs/architecture.md)
- [API Reference](docs/api.md)
- [Testing & Verification](docs/testing.md)

## Verification

```bash
go vet ./...
go test -race -count=1 ./...
GOEXPERIMENT=simd go test -count=1 ./...
go test -run=^$ -fuzz=FuzzValidateAndDecodeStripe -fuzztime=2s ./columnbatch
```

## License

[MIT](LICENSE)

### Compact stream scratch

`BenchmarkStructuralRejection` tests a new two-row string planner with
caller-provided row slots, FSST disabled and a warm trial pool. On Apple
M4 Max with four Go processors, the median of five 250 ms samples went
from 196,643 B and three allocations to 0 B and zero allocations per
rejected trial. A pool miss still constructs a workspace. See the
[API guide](docs/api.md#compact-encoder-lifetimes) for release points.

For 768 rows on Apple M4 Max (Go 1.27, two processors, eight 250 ms samples),
the cold dictionary benchmark with 32 spellings went from 39,648 bytes
in eight allocations to 38,912 in five. The two-integer-column shape went
from 24,656 bytes in six allocations to 18,432 in two. Repeated trials
with retained capacity report zero allocations per operation. See
[the benchmark commands](docs/testing.md#checkpoint-scratch).
