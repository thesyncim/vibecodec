# Architecture

`vibecodec` is a pure-Go, zero-CGO, zero-`unsafe` (in its own packages) columnar batch execution and compression codec library built on [`github.com/thesyncim/vibekit`](https://github.com/thesyncim/vibekit) and [`github.com/thesyncim/vibemem`](https://github.com/thesyncim/vibemem).

## Package Layout

- `columnbatch` — GC-invisible vectorized batches (`Batch`, `WideBatch`, `Column`), the `VCSB` typed columnar stripe codec, 11 physical encodings, direct compressed-domain filter/aggregate/join/text operators, Go 1.27 `GOEXPERIMENT=simd` kernels (`arm64` NEON, `amd64` AVX2 runtime-gated) with bit-identical scalar fallbacks, and tiered off-heap slab stripe buffers (`vibemem.TieredSlab`).
- `colview` — pure stdlib, zero-allocation typed slice view contract (`ColView`, `TableView`, `TableReader`) for non-owning columnar inspection with bounds checks and 32-bit-safe null bitmap helpers.
- `internal/pool` — bounded, poison-aware typed `sync.Pool` wrapper (`Pool[T]`) and slice reuse helpers (`ReuseCap`, `ReuseBytes`) backed by `github.com/thesyncim/vibekit/bufpoison`.

## GC-Invisible Columnar Memory Model

Every `Column` stores values in flat scalar slices (`[]int64`, `[]float64`, `[]uint64`, `[]uint8`, `[]uint32`, `[]byte`) with zero Go pointers per row or cell:

- Standard `Batch` holds up to `MaxBatchRows = 4096` rows so row indices fit in `uint16` selection vectors (`Sel []uint16`) and hot columns stay L1/L2 cache-resident.
- `WideBatch` holds up to `MaxWideStripeRows = 65536` rows for cold stripe encoding (`EncodeWideStripe`, `ValidateWideStripe`, `DecodeWideStripeChunkInto`).
- `MaxBatchCols = 4096` caps column count accepted by the codec.
- Variable-length byte/string/JSON cells (`TypeBytes`, `TypeDynamic`) are packed into a single flat `Arena []byte` addressed by `uint64` packed refs: `(off << 24) | len` (`MaxCellLen = (1 << 24) - 1`).
- Null bitmaps use packed `uint64` words where bit `(row & 63)` of `nulls[row>>6]` is `1` for NULL and `0` for non-NULL. An empty bitmap means no NULLs.
- Column types (`ColType`): `TypeInt64`, `TypeFloat64`, `TypeBool`, `TypeBytes`, `TypeDecimal`, `TypeDynamic`.

## VCSB Stripe Wire Format

`VCSB` (version `StripeVersion = 1`) uses a 16-byte header (`stripeHeaderSize = 16`):

- Bytes `0..3`: magic `VCSB` (`StripeMagic`)
- Bytes `4..11`: version, flags, column count, row count
- Bytes `12..15`: Castagnoli CRC-32C checksum computed via `github.com/thesyncim/vibekit/crc32c` over bytes `0..11` concatenated with bytes `16..end`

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
| `EncFSST` | 10 | Pure-Go, bounds-safe Fast Static Symbol Table string compression |
| `EncTemplate` | 11 | Structural template extraction (up to 16 templates, 16 typed slots) for semi-structured text/logs |

## Compressed-Domain Execution

`columnbatch` supports executing predicates, aggregations, projections, and dictionary joins directly on verified `VCSB` stripes without full batch materialization:

- `OpenVerifiedStripe` parses and verifies header/CRC/column bounds once into a reusable `VerifiedStripe`.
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

## Concurrency Rules

- `StripeEncoder`, `Batch`, `WideBatch`, `Column`, `CompressedOpScratch`, and `StripeBufLease` are **not** safe for concurrent use by multiple goroutines. Acquire one per goroutine or protect externally.
- Package-level pools (`GetBatch`/`PutBatch`, `stripeEncoderPool`, `tplDecodeScratchPool`, `sharedStripeSlab`) are safe for concurrent use.
- `colview.ColView` and `colview.TableView` are immutable value wrappers and safe for concurrent reads as long as callers do not mutate backing slices.
- `vibecodec` spawns zero background goroutines.
