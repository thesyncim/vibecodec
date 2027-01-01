# Testing & Verification

## Local Checks

```bash
go vet ./...
go test -race -count=1 ./...
GOEXPERIMENT=simd go test -count=1 ./...
go test -run=^$ -fuzz=FuzzValidateAndDecodeStripe -fuzztime=2s ./columnbatch
```

## Example Tests

Runnable `Example*` doc tests live in:

- `columnbatch/example_test.go` — `ExampleEncodeBatch`, `ExampleEncodeBatchSlab`
- `colview/example_test.go` — `ExampleTableView`
- `pipe/example_test.go` — `ExampleBuildDictColumn`, `ExampleEvalFORDeltaRangeSumInto`, `ExampleHashJoinCountInto`
- `backupimage/example_test.go` — `ExampleCodec_EncodeAllInto`, `ExampleStreamWriter`
- `templatepage/example_test.go` — `Example`

## Fuzzing

- `columnbatch/fuzz_test.go` — `FuzzValidateAndDecodeStripe` validates and decodes arbitrary byte streams into a pooled `Batch`, asserting no panics and that every successfully decoded non-empty batch round-trips through `EncodeBatch`.
- `backupimage/stream_test.go` — `FuzzBackupImageStream` validates that arbitrary byte streams decode identically through `Codec.DecodeAllInto` and `StreamReader`.

## Benchmarks

```bash
GOEXPERIMENT=simd go test -bench=. -benchmem -benchtime=500ms ./columnbatch ./colview ./pipe ./backupimage
```

Key benchmark suites include:

- `columnbatch/columnbatch_bench_test.go` — `FilterInt64_4096`, `SumInt64_4096`, `MinMaxInt64_4096`, `SumFloat64_4096`, `HashColumn64_Int64_4096`, `StripeEncode_4096`, `StripeDecodeInto_Warm_4096`, `StripeEncode_HighCard_4096`, `FilterBytesEQ_Dict_4096`, `FilterBytesPrefix_Dict_4096`, `UnpackFORInt64_4096`, `UnpackDeltaInt64_4096`, `UnpackUint32_4096`
- `columnbatch/swar_filter_bitset_test.go` — `BenchmarkSWARFilterPackedBitset_4096`
- `columnbatch/stripe_row_decode_test.go` — `BenchmarkDecodeRowProjectedVsFull4096`
- `columnbatch/compressed_ops_test.go` — `BenchmarkNewCodecsVsLZ4`, `BenchmarkMatchEncodedTextLikeLongPattern`
- `columnbatch/template_workspace_test.go` checks the aggregate workspace limit and measures `BenchmarkWideTemplateReuse` over four chunks of one 16,384-row text column. The allocation check covers two full warm scans in a single measurement.
- `columnbatch/stripe_encoder_reuse_test.go` — `BenchmarkWideEncoderReuse` measures 128 long template rows, oversized input rejection and WSK1 construction. The tests cover borrowed columns, malformed vectors and filter window boundaries.
- `columnbatch/codec_text_compressed_test.go` — `BenchmarkFSSTColumnDecode` decodes 4,096 UUID strings into a reusable column. The tail test checks all symbol widths and tight arena capacities.
- `columnbatch/codec_turbo_test.go` — `BenchmarkCodecTurbo`
- `colview/view_test.go` — `BenchmarkColViewInt64Scan`
- `pipe/compressed_domain_exec_test.go`, `pipe/compressed_exec_test.go`, `pipe/radix_hash_test.go`, `pipe/radix_hash_fast_test.go` — compressed-domain and radix SWAR benchmarks
- `backupimage/stream_test.go` — `BenchmarkBackupImage1MiB`
- `rans/rans_column_codec_test.go`, `alp/alp_test.go`, `alp/accessors_test.go`, `bwv1/bwv1_byteslice_test.go`, `structuralfsst/structural_fsst_cache_test.go`, `structuralfsst/structural_fsst_noscan_test.go`, `structuralfsst/accessors_test.go` — entropy, ALP float/decimal, BWV1 ByteSlice, and structural FSST unit/race/zero-alloc/fuzz/benchmark suites
- `vcd1/vcd1_test.go`, `vdf1/vdf1_test.go`, `bloom/bloom_test.go`, `swar/swar_test.go` — cross-column delta (`VCD1`), functional-dependency folding (`VDF1`), split-block Bloom / dense domain / join key filters, and branchless SWAR packed-lane scanner unit/SIMD-parity/corruption/zero-alloc/fuzz/benchmark suites
- `codec/*_test.go` — `AFM1`, `XCR1`, `GSH1`, `CTR1`, `UCT1`, and conditional MDL round-trip, corruption, zero-alloc, and comparative benchmarks
- `structural/structural_test.go`, `structural/exports_test.go`, `structuralfsst/next_escape_test.go`, `tabledict/table_dict_test.go`, `vcs1/vcs1_stats_test.go`, `vli1/vli1_router_test.go`, `vkl1/vkl1_leaf_locator_test.go`, `vjw1/vjw1_test.go` — unit, round-trip, SIMD/scalar parity, corruption fail-closed, fuzz-smoke, `Example*`, and warm `0 allocs/run` suites
- `vrs1/vrs1_test.go`, `termposting/termposting_test.go`, `bp128/bp128_test.go`, `crc32cpatch/crc32cpatch_test.go` — unit, round-trip, corruption/padding rejection, SIMD/scalar parity, `Example*`, fuzz smoke (`FuzzOpenStripe`, `FuzzOpen`, `FuzzUnpackRoundTrip`, `FuzzPatchBytes`), zero-alloc warm checks, and benchmarks for all v0.5.0 packages
- `compactstream/compactstream_test.go`, `compactstream/example_test.go`, `compactleaf/compactleaf_test.go`, `vsb1/vsb1_test.go`, `vsb1/example_test.go` — unit, round-trip, VCC1 cross-delta/cross-FD, late-materialization filter/agg/group-by, atomic write + mmap + `memlife` leak checks, fail-closed corruption checks, `Example*`, fuzz smoke (`FuzzOpenStream`, `FuzzOpenUnionKV`, `FuzzOpen`), warm `0 allocs/run` checks, and benchmarks for all v0.6.0 packages
- `templatepage/*_test.go` — 2,160-column corpus across 12 string families × 6 page sizes × 30 variants size-gated against `raw`, `structuralfsst`, `compactstream`, and `columnbatch`; 24,000 differential filter queries (`0` false negatives); 26,817 fail-closed corruption/mutation checks (raw and CRC-recomputed); `FuzzTemplateOpenAndDecode`; partial update tests (1/8/100 rows, multi-pattern, 75%-savings `NeedsReencode` threshold); `Example`; warm `0 allocs/run` checks (`EncodeIntoWithScratch`, `EncodeIfSmallerWithScratch`, `UpdateRowsInto` in-place and rewrite, `OpenInto`, `DecodeAllInto`, `EvalPredicate`, `EvalPredicateRows`); and ARM64 benchmarks
- `structural/structural_template_test.go` & `compactstream/structural_template_test.go` — `StructuralTemplate` round-trip (URLs, hosts, logs, paths, ARNs, SKUs, JSON escapes/UTF-8/empty/leading-zeros), >4,096-row `DecodeAllInto`, size-gate & free-text bailout, fail-closed validation (trailing bytes, truncation, row-count mismatch, CRC bit flip, null-bearing VTP1 rejection), `UpdateTemplateColumnInto` (in-place + rewrite + `NeedsReencode`), `TableDict` `DictFSST` / `skipFSST` competition, and warm `0 allocs/run` checks (`TryEncodeTemplate`, `DecodeStructuralColumnInto`, `DecodeStructuralColumnAdmittedInto`, `DecodeRow`/`RowLen`, `DecodeAllInto`, `TemplatePage().EvalPredicate`, `UpdateTemplateColumnInto`, `compactstream.Open`, `View.AppendValue`, `tryEncodeStructuralString`)

## CI Matrix (`.github/workflows/ci.yml`)

Every push and pull request runs:

1. `go vet ./...`
2. `go test -race -count=1 ./...`
3. `GOEXPERIMENT=simd go test -count=1 ./...`
4. `go test -run=^$ -fuzz=FuzzValidateAndDecodeStripe -fuzztime=2s ./columnbatch`
5. 5-target cross-build:
   - `GOOS=linux GOARCH=amd64 GOEXPERIMENT=simd go build ./...`
   - `GOOS=linux GOARCH=arm64 go build ./...`
   - `GOOS=linux GOARCH=386 go build ./...`
   - `GOOS=windows GOARCH=386 go build ./...`
   - `GOOS=windows GOARCH=amd64 go build ./...`

Run `go test ./compactstream ./compactprimary -run 'TestStructuralLeaseLifetime|TestUnionClearBorrowed' -bench StructuralRejection -benchmem`
to check output stability across lease reuse, rejected encodes, retired
row references and variable-length tuple tails.

## Checkpoint scratch

```sh
go test ./compactstream -run 'Test(DictionaryPackedCensus|Checkpoint|Shape)' -count=10
go test ./compactstream -run '^$' -bench '^BenchmarkCheckpoint' -benchmem -cpu=2 -benchtime=250ms -count=8
```

The dictionary tests compare packed bytes and decoded spellings across
width changes, short scans and hash epoch wrap. The shape tests exercise
mixed types, a moved base, truncated data and a full reference directory.
Cold benchmarks include workspace growth. Warm tests assert that the same
shapes fit after reset.
