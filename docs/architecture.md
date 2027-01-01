# Architecture

`vibecodec` is a pure-Go, zero-CGO, zero-`unsafe` (in its own packages) columnar batch execution, compression codec, compressed-domain operator, and authenticated backup streaming library built on [`github.com/thesyncim/vibekit`](https://github.com/thesyncim/vibekit) and [`github.com/thesyncim/vibemem`](https://github.com/thesyncim/vibemem).

## Package Layout

- `columnbatch` — GC-invisible vectorized batches (`Batch`, `WideBatch`, `Column`), the `VCSD` typed columnar stripe codec, 11 physical encodings, direct compressed-domain filter/aggregate/join/text operators, Go 1.27 `GOEXPERIMENT=simd` kernels (`arm64` NEON, `amd64` AVX2 runtime-gated) with bit-identical scalar fallbacks, and tiered off-heap slab stripe buffers (`vibemem.TieredSlab`).
- `colview` — pure stdlib, zero-allocation typed slice view contract (`ColView`, `TableView`, `TableReader`) for non-owning columnar inspection with bounds checks and 32-bit-safe null bitmap helpers.
- `pipe` — pointer-free compressed-domain operators over FOR-delta blocks, RLE runs, flat string dictionaries, and functional-dependency mappings, plus 256-way cacheline write-combining radix-partitioned SWAR hash joins and group-by aggregations. Uses `github.com/thesyncim/vibekit/bytemap` for zero-alloc byte-slice lookups.
- `backupimage` — authenticated `BKI1` streaming backup image codec with chunked LZ4 compression (`github.com/pierrec/lz4/v4`) and Castagnoli CRC-32C integrity verification (`github.com/thesyncim/vibekit/crc32c`).
- `rans` — `VRA1` 8-lane interleaved rANS entropy codec supporting raw, constant, rANS, delta-rANS, and xor-rANS payloads with pooled scratch (`github.com/thesyncim/vibemem/memlife`) and Castagnoli CRC-32C framing (`github.com/thesyncim/vibekit/crc32c`).
- `alp` — `ALP1` Adaptive Lossless Floating-Point and exact JSON decimal spelling codec with SIMD decode kernels (`arm64` NEON, `amd64` AVX-512 runtime-gated) and compressed-domain range filtering.
- `bwv1` — `BWV1` MSB-first ByteSlice / BitWeaving-V columnar view with leading constant bank elision, sign-bit flipped order preservation, and SIMD (`arm64` NEON, `amd64` AVX2 runtime-gated) predicate evaluation.
- `structuralfsst` — standalone structural `VS` v1 FSST string-column codec with 16-row offset checkpoints, O(1) random access, SIMD escape scanning (`arm64` NEON, `amd64` AVX2), and a 2-hit admission lock-free decoder cache.
- `codec` — multi-frame columnar codecs layered on `rans`, `vibemem/memlife`, `vibekit/bytemap`, and `vibekit/crc32c`: `AFM1` (ALP+Markov float64), `XCR1` (cross-column FD quotient), `HXP1` (hex-pack), `GSH1` (shred), `CTR1` (tree), `UCT1` (unified table), and conditional MDL coding.
- `vrs1` — schema-compiled `VRS1` typed columnar stripe codec selecting among `Const`, `FOR`, `DeltaFOR`, `BoolPack`, `UUIDRaw`, `ALP`, `Structural`, and inline `TextDict` (`<= 256` entries), framed with Castagnoli CRC-32C (`vibekit/crc32c`) and zero-allocation warm encode/decode/projection.
- `termposting` — pure-stdlib canonical 4,096-row tile posting-list codec (`Empty`, `AllLive`, `Dense`, `Runs`, `SparseMasks`, `SparseRows`) with deterministic SHA-256 `ComponentID` verification and zero-allocation streaming iteration.
- `bp128` — pure-stdlib LSB-first bit-packed `uint32` codec with fail-closed canonical padding validation, specialized 3-bit and 4-bit aligned unpackers, and Go 1.27 SIMD (`arm64` NEON, `amd64` AVX2 runtime-gated) 8-/16-/32-bit unpack kernels.
- `crc32cpatch` — GF(2)-linear Castagnoli CRC-32C span patching using a 4 KiB L1-resident shift matrix table (`vibekit/crc32c`) for `O(len(diff) + log(tail))` updates with 0 B/op, 0 allocs/op.
- `templatepage` — standalone `VTP1` pattern-template page codec built on `bp128`, `crc32cpatch`, and `vibekit/crc32c`: up to 16 templates per page (4-bit IDs omitted when single-template), five canonical part encodings (`PartUint` with optional exact zero-padded decimal width, `PartInt`, sorted `PartDict`, nibble-packed uniform-case `PartHex`, and `PartRaw`), fail-closed non-escaping `OpenInto`/`Validate`, zero-alloc warm part-level predicate evaluation (`=`, `IN`, `LIKE`, `<`, `<=`, `>`, `>=`, `AND`, `OR`) with exact/conservative soundness, and partial in-place updates with a 75%-savings `NeedsReencode` threshold. Integrated into `structural` (`StructuralTemplate`) and competed strictly by byte size against every other structural string encoder in `compactstream`.
- `compactstream` — schema-free, self-delimiting columnar stream codec supporting 13 reversible encodings (`Dictionary`, `Front`, `FOR`, `Delta`, `Date`, `PrefixInt`, `DeltaPack`, `Alphabet`, `RankAffine`, `Structural`, `DictFSST`, `CrossDelta`, `CrossFD`) with bounded 64-row restart points, Go 1.27 SIMD (`arm64` NEON / `amd64` AVX2) equality/interval/extrema/prefix/alphabet scanners, and zero-copy validated views layered on `swar`, `structural`, `structuralfsst`, `tabledict`, `alp`, `vcd1`, `vibedb-corpus/zonemap`, and `vibejson/x/jsoncmp`.
- `compactleaf` — storage-independent compressed-domain predicate evaluation, late-materialization projection (`ExecuteLateMat`), streaming aggregations (`ExecuteLateMatAgg`), zero-alloc flat-array group-by (`ExecuteLateMatGroupBy`), and VCC1 cross-column execution over read-only `StripeView` payloads (no `PageRef`, `BucketID`, or `storeID`), layered on `compactstream`, `bloom`, `columnbatch`, `alp`, `structural`, `tabledict`, `vibejson`, `vibejson/document`, and `vibekit/bytemap`.
- `vsb1` — snapshot-pinned, Castagnoli CRC-32C-verified `VSB1` v2 sidecar bundle wire codec (`VZM1`, `TBI1`, `TDI1`, `TVC1`, `VST1`) with exact contiguous section checks, atomic temp-file + fsync + rename writer (`vibekit/pageio`), and read-only mmap loader tracked via `vibemem/memlife` (with `ReadFull` fallback on non-unix targets).
- `internal/pool` — bounded, poison-aware typed `sync.Pool` wrapper (`Pool[T]`) and slice reuse helpers (`ReuseCap`, `ReuseBytes`) backed by `github.com/thesyncim/vibekit/bufpoison`.

## GC-Invisible Columnar Memory Model

Every `Column` stores values in flat scalar slices (`[]int64`, `[]float64`, `[]uint64`, `[]uint8`, `[]uint32`, `[]byte`) with zero Go pointers per row or cell:

- Standard `Batch` holds up to `MaxBatchRows = 4096` rows so row indices fit in `uint16` selection vectors (`Sel []uint16`) and hot columns stay L1/L2 cache-resident.
- `WideBatch` holds up to `MaxWideStripeRows = 65536` rows for cold stripe encoding (`EncodeWideStripe`, `ValidateWideStripe`, `DecodeWideStripeChunkInto`).
- `MaxBatchCols = 4096` caps column count accepted by the codec.
- Variable-length byte/string/JSON cells (`TypeBytes`, `TypeDynamic`) are packed into a single flat `Arena []byte` addressed by `uint64` packed refs: `(off << 24) | len` (`MaxCellLen = (1 << 24) - 1`).
- Null bitmaps use packed `uint64` words where bit `(row & 63)` of `nulls[row>>6]` is `1` for NULL and `0` for non-NULL. An empty bitmap means no NULLs.
- Column types (`ColType`): `TypeInt64`, `TypeFloat64`, `TypeBool`, `TypeBytes`, `TypeDecimal`, `TypeDynamic`.

## VCSD Stripe Wire Format

The 16-byte stripe header contains the magic `VCSD`,
a little-endian uint32 column count, a uint32 row count and a uint32 CRC32C.
The checksum covers bytes 0 through 11 followed by the directory.

Each 12-byte little-endian entry holds the absolute exclusive end offset
(uint32), CRC32C of name plus payload (uint32), packed metadata (uint16),
encoding (uint8) and scale (int8). Metadata bits 0–8 store name length,
9–10 store validity flags, 11–13 store type and 14–15 must be zero.
Column spans begin immediately after the directory. Each span starts at
the preceding end and the last end must equal the stripe length.

A `VCLF` primary leaf uses a 24-byte header with uint16 flags at offset 4. Bit 3 denotes a
dense key run in a wide leaf. Its entire key section is the eight-byte
big-endian base. Row i has key base + i. Runs must be nonempty and cannot
wrap or use external keys. Other keys use sorted restart blocks.

Bounds enforced on decode/validate (`ErrBoundsExceeded` / `ErrCorruptStream`):

- `stripeMaxColName = 256` bytes per column name
- `stripeMaxArenaSize = 64 << 20` (64 MiB) fail-closed cap per column
- `maxDictEntries = 2048` dictionary entries (`maxScalarDictEntries = 256` for scalar dicts)
- `stripeEncoderPoolMaxCap = 1 << 20` (1 MiB) per reusable encoder buffer
- `batchPoolMaxBytes = 4 << 20` (4 MiB) retained payload cap across pooled `Batch` instances (up to 64 columns)

## Physical Encodings

Each column stripe selects among 11 encodings (`Encoding`):

| Encoding | ID | Description |
| :--- | :---: | :--- |
| `EncRaw` | 1 | Uncompressed typed values and packed null bitmap |
| `EncDeltaFOR` | 2 | Delta / Frame-of-Reference bit-packed integers |
| `EncDict` | 3 | Dictionary encoding (`<= 2048` entries, inline head/tail matching for `<= 16 B` cells, canonical 64-bit hashes) |
| `EncRLE` | 4 | Run-length encoding for repeated values |
| `EncConst` | 5 | Single constant value across all non-null rows |
| `EncAllNull` | 6 | All rows NULL (zero value payload) |
| `EncLZ4` | 7 | LZ4 block compression via `github.com/pierrec/lz4/v4` |
| `EncDoD` | 8 | Delta-of-Delta encoding for regular integer/timestamp series |
| `EncALP` | 9 | Adaptive Lossless Floating-Point encoding with exception patching |
| `EncFSST` | 10 | Fast Static Symbol Table string compression. Full-column decoding uses padded eight-byte symbols in stack scratch and exact-length copies at the destination boundary. |
| `EncTemplate` | 11 | Structural template extraction (up to 16 templates, 16 typed slots) for semi-structured text/logs |

## Compressed-Domain Execution

`columnbatch` supports executing predicates, aggregations, projections, and dictionary joins directly on verified `VCSD` stripes without full batch materialization:

- Template row and column decoders borrow one exclusive workspace until the last byte is copied into the destination. The memory library keeps up to eight idle workspaces, each with at most 4 MiB of owned payload across visible and hidden slots, residuals and decode buffers. A larger input can grow a workspace for the duration of a call. Returning it discards excess capacity.
- `OpenVerifiedStripe` checks framing and checksums once. Each read indexes the original 12-byte directory entry directly. Independent handles share only immutable stripe bytes. Packed integer and dictionary range filters use a bounded 512-row window when scratch lacks a full vector.
- Range filters: `FilterInt64Range`, `FilterFloat64Range` (also standalone `FilterEncodedInt64Range`, `FilterEncodedFloat64Range`).
- Dictionary & text filters: `FilterDictEq`, `FilterDictRange`, `FilterEncodedDictLike`, `MatchTextEq`, `MatchTextLike`, `MatchTextLikeRange` (uses `github.com/thesyncim/vibejson/x/byteview` for zero-alloc string-to-byte views).
- Aggregations & joins: `AggregateEncodedTimeBuckets`, `AggregateEncodedTimeBucketDict`, `GroupByEncodedDict`, `BuildEncodedDictCodeMap`, `JoinEncodedDictStripes`, `ProbeEncodedDictSelected`, `JoinSmallDimBytesToEncodedFact`, `JoinSmallDimInt64ToEncodedFact`.
- Selective decoding: `DecodeSelectedRowsInto`, `DecodeBatchProjectedInto`, `DecodeBatchProjectedTrustedCRCInto`, `DecodeRowProjectedInto`, `DecodeRowProjectedTrustedCRCInto`, `DecodeWideStripeChunkInto`, `DecodeWideStripeChunkWithScratchInto`.

## Hardware SIMD & SWAR Kernels

SIMD kernels are gated on Go 1.27 `GOEXPERIMENT=simd` (`go1.27 && !go1.28 && goexperiment.simd`):

- **`arm64` NEON** (`kernels_simd_arm64.go`, `kernels_reduce_simd_arm64.go`, `kernels_unpack_simd_arm64.go`): dense `int64`/`float64` filtering, bitset filtering, sequence filling, single/dual/range/in-4 dictionary code filtering, `sumInt64`/`minMaxInt64`/`sumFloat64` reductions, `hashInt64DenseSIMD`, `analyzeInt64StatsDense`, `sumInt64ByDictBitsetDense`, and shuffled/fixed-width (`BW4`, `BW8`, `BW10`, `BW12`, `BW16`, `BW32`) FOR and `uint32` unpacking.
- **`amd64` AVX2** (`kernels_simd_amd64.go`, `kernels_unpack_simd_amd64.go`): matching filter, reduction, hashing, stats, and FOR/`uint32` unpack kernels, each runtime-gated on `archsimd.X86.AVX2()` with scalar fallbacks for pre-AVX2 CPUs.
- **Fallback** (`kernels_nosimd.go`): active whenever `!goexperiment.simd`, non-`go1.27`, or non-`amd64`/`arm64`, preserving bit-identical semantics.
- **SWAR** (`swar_filter.go`): pure-Go 64-bit word-parallel packed bitset filtering with zero `unsafe`.

## Memory & Pooling (`vibemem` & `vibekit/bufpoison`)

- `StripeEncoder` and `Batch` instances are pooled via `internal/pool.Pool[T]`, which poisons reused byte slices via `github.com/thesyncim/vibekit/bufpoison` under `-race` or `-tags bufpoison` and drops oversized buffers exceeding `stripeEncoderPoolMaxCap` (1 MiB) or `batchPoolMaxBytes` (4 MiB).
- `AcquireStripeBuf` and `EncodeBatchSlab` lease stripe output buffers from a shared `vibemem.TieredSlab` configured with two off-heap tiers:
  - Tier 0: 32 slots × 64 KiB (2 MiB)
  - Tier 1: 8 slots × 256 KiB (2 MiB)
  - Larger requests spill through `vibemem`'s anonymous `mmap` fallback or the Go heap when unavailable.

## Compressed-Domain Operators & Radix SWAR Execution (`pipe`)

Package `pipe` provides standalone, GC-invisible execution kernels that operate directly on compressed representations or cache-resident radix partitions with warm 0 B/op, 0 allocs/op scratch reuse:

- **FOR-delta blocks**: `PackFORDeltaBlock`, `UnpackFORDeltaBlocks`, `EvalFORDeltaRangeSumInto`, `FORRangeSumCountU16Into`, and `FORRangeSumCountU32Into` evaluate range predicates and 128-bit overflow-exact sums directly in shifted code space with O(1) disjoint-block skips.
- **RLE runs**: `EvalRLEAgg`, `EvalRLEFilterSum`, `RLESumCountMinMaxInto`, and `RLEGroupSumCountMinMaxInto` aggregate directly in O(runs) time with exact 128-bit signed accumulation where needed.
- **Dictionary & FD execution**: `BuildDictColumn`, `EvalDictEqFilter`, `EvalDictInFilter`, `EvalDictPrefixFilter`, `EvalDictGroupSumInto`, `DictDomainEquiJoinInto`, `DictDomainEquiJoinCountInto`, and `EvalFDFilterInto` execute in `uint32` code space using `vibekit/bytemap` (zero `string()` casts and zero Go maps).
- **256-way radix SWAR joins & group-by**: `RadixGroupSumInto`, `HashJoinInto`, `HashJoinCountInto`, and `FastRadixGroupSumInto` partition keys via 8-bit L1-friendly write-combining buffers (`256 × 8 × 8 B` cacheline bursts) into L2-resident 7-bit Swiss-tag SWAR tables. `FastRadixScratch` also exposes disjoint per-partition execution with caller-owned `FastRadixPartScratch` instances.

## BKI1 Backup Stream Wire Format (`backupimage`)

`backupimage` frames arbitrary byte streams into self-verifying `BKI1` v1 streams using O(chunkSize) memory and Castagnoli CRC-32C (`github.com/thesyncim/vibekit/crc32c`):

- **Stream header (24 bytes)**: magic `BKI1`, version `1`, reserved byte `0`, little-endian `uint16` chunk shift (`12..22`, corresponding to `MinChunkBytes = 4 KiB` through `MaxChunkBytes = 4 MiB`, default `64 KiB`), `uint64` optional total raw bytes, reserved `uint32(0)`, and CRC-32C over bytes `0..19`.
- **Chunk frame**: 12-byte header (`rawLen`, `storedLen`, `flags` with bit 0 = LZ4, 3 zero pad bytes), payload (raw or LZ4 block when strictly smaller), and 4-byte CRC-32C over header + payload. `MaxChunkBytes` caps decompression sizes to prevent decompression bombs.
- **EOF trailer (36 bytes)**: 12-byte zero sentinel chunk header followed by `chunkCount` (`uint64`), `totalRawBytes` (`uint64`), `totalRawCRC` (`uint32`), and trailer CRC-32C (`uint32`).

## Encoding ownership

`WideBatch.Validate` checks row and vector lengths, null bitmaps and live packed references before sorting. The producer keeps these inputs stable through the call. A writer reuses one `StripeEncoder` and independent destination buffers. The writer owns the returned bytes until it overwrites the destination. Scratch and output may grow on first use or larger inputs. `ResetScratch` bounds retained scratch at pool return.

`columnbatch` owns the WSK1 codec used by `columnarleaf`. Text filters hash long cells in bounded windows with whole tokens and two bytes of trigram overlap. `OpenWideSkipView` validates the entire trailer. `AdmittedWideSkipView` is restricted to previously validated immutable bytes. Views and byte bounds expire when the containing page lease ends.

## Concurrency Rules

- `StripeEncoder`, `Batch`, `WideBatch`, `Column`, `CompressedOpScratch`, and `StripeBufLease` are **not** safe for concurrent use by multiple goroutines. Acquire one per goroutine or protect externally.
- All `pipe` scratch types (`RLEGroupScratch`, `DictGroupScratch`, `DictJoinScratch`, `FDFilterScratch`, `DictBitset`, `RadixGroupScratch`, `RadixJoinScratch`, `FastRadixScratch`, `FastRadixPartScratch`) and `backupimage` instances (`Codec`, `StreamWriter`, `StreamReader`) are **not** safe for concurrent use; give each goroutine its own instance or synchronize externally.
- Package-level pools (`GetBatch`/`PutBatch`, `stripeEncoderPool`, `tplDecodeScratchPool`, `sharedStripeSlab`) are safe for concurrent use.
- `colview.ColView` and `colview.TableView` are immutable value wrappers and safe for concurrent reads as long as callers do not mutate backing slices.
- `vibecodec` spawns zero background goroutines.

### Structural trial storage

A compact stream owns its result bytes. Each structural trial exclusively
borrows a VibeMem workspace and releases it after writing the candidate,
including on rejection. Up to eight idle workspaces can retain the fixed
tables and about 256 KiB each of dynamic buffers. A miss constructs one
workspace. Oversize entries leave the pool after use. Release drops FSST
sample views and the borrowed hint. Tuple tails reuse the training sample,
compressed bytes and lengths across calls.

## Compact checkpoint columns

The dictionary census assigns IDs in first-occurrence order. Once the
census closes, the hash slots hold the row permutation and its inverse.
Short dictionaries use fixed local storage. The next census advances
the hash epoch before probing again. Packing reads a four-byte ID before
writing at most four bytes into the consumed prefix. The emitted order
and bit layout are unchanged.

Each of the 16 cross-column reference slots stores a type, offset, row
count and dictionary size. Dates and integers share a scalar buffer with
distinct type checks. Dictionary IDs use a second buffer. Offsets survive
growth. Only independent columns commit a prefix. A failed trial or a
winning cross-reference leaves the tail free for the next hole. Each
buffer holds at most 16 × 4,096 values and belongs to one encoder.
