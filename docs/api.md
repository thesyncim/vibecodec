# API Reference

## Package `columnbatch`

Import path: `github.com/thesyncim/vibecodec/columnbatch`

### Constants & Sentinel Errors

- `MaxBatchRows = 4096`, `MaxWideStripeRows = 65536`, `MaxBatchCols = 4096`, `NullWordsPerBatch = 64`, `MaxCellLen = (1 << 24) - 1`
- `StripeMagic = "VCSD"`
- Errors: `ErrCorruptStream`, `ErrBadMagic`, `ErrBadFlags`, `ErrBadCRC`, `ErrInvalidBatch`, `ErrInvalidColumn`, `ErrInvalidEncoding`, `ErrBoundsExceeded`

### Core Types

- `ColType`: `TypeInt64`, `TypeFloat64`, `TypeBool`, `TypeBytes`, `TypeDecimal`, `TypeDynamic`
- `DynamicKind`: tagged kind for `TypeDynamic` cells
- `Encoding`: `EncRaw`, `EncDeltaFOR`, `EncDict`, `EncRLE`, `EncConst`, `EncAllNull`, `EncLZ4`, `EncDoD`, `EncALP`, `EncFSST`, `EncTemplate` (with `String() string`)
- `CompareOp`: `OpEQ`, `OpNE`, `OpLT`, `OpLE`, `OpGT`, `OpGE`
- `ColSpec`: column descriptor (`Name`, `Type`, `Scale`)
- `Column`: flat scalar slices + `Arena []byte` + `Refs []uint64` + null bitmap; append/read/view/dict helpers (`AppendInt64`, `AppendFloat64`, `AppendBool`, `AppendBytes`, `AppendString`, `AppendDecimal`, `AppendNull`, `AppendDynamic*`, `Int64`, `Float64`, `Bool`, `Bytes`, `Dynamic*`, `ViewInt64`, `ViewFloat64`, `View*Wide`, `HasNulls`, `IsNull`, `SetNull`, `ClearNull`, `NullCount`, `HasDict`, `DictBytes`, `Reset`, `Init`)
- `Batch`: up to `MaxBatchRows` rows with optional `Sel []uint16` (`GetBatch`, `PutBatch`, `Reset`, `ResetWorkspace`, `ResetSchema`, `ResetSchemaFrom`, `ActiveSel`, `SetSel`, `ClearSel`, `NumActiveRows`, `AppendRowFrom`, `AppendRowForEncoding`, `ExtractRowInto`, `SliceRowsInto`)
- `WideBatch`: up to `MaxWideStripeRows` rows (`Validate`, `Reset`, `ResetSchema`)
- `StripeEncoder`: reusable stripe encoder (`EncodeBatch`, `EncodeWideStripe`, `ResetScratch`)
- `StripeBufLease`: `vibemem.TieredSlab`-backed buffer lease (`Bytes`, `IsOffHeap`, `Release`)
- A caller with a known column count can reserve `StripeHeaderSize + columns * StripeEntrySize` bytes for the directory. Validate the actual header before reading the entries.
- `StripeDirectorySize` accepts a `StripeHeaderSize` prefix. Pass the resulting prefix and total stripe length to `OpenStripeDirectory`. Keep that prefix immutable. `StripeDirectory.DecodeChunkInto` checks each requested span and permits reusing the read buffer between calls.
- `OpenVerifiedStripe` binds a checked, immutable stripe without allocating. The caller owns the source until all handles, slices and views are finished. A failed bind empties the destination. `VerifiedStripe.Clear` drops one handle. Dictionary views also borrow offsets until the next use of their `CompressedOpScratch`.
- `CompressedOpScratch`: reusable scratch for compressed-domain ops
- `EncodedDictCodeMap`, `DictAggOp`, `DictGroupAgg`, `TimeBucketCount`, `TimeBucketAggOp`, `TimeBucketAggSpec`, `TimeBucketAggState`, `TimeBucketDictKey`, `TimeBucketDictResult`, `JoinMode`, `JoinPair`

### Stripe Encoding, Validation & Slab Leasing

- `EncodeBatch(dst []byte, b *Batch) ([]byte, error)`
- `EncodeWideStripe(dst []byte, wb *WideBatch) ([]byte, error)`
- `EncodeBatchSlab(b *Batch) ([]byte, StripeBufLease, error)`
- `AcquireStripeBuf(minBytes int) StripeBufLease`
- `ValidateStripe(src []byte) (numCols, numRows int, err error)`
- `ValidateWideStripe(src []byte) (numCols, numRows int, err error)`
- `MatchesStripeSchema(src []byte, b *Batch) bool`
- `StripeColEncodings(src []byte, colIdxs []int, dst []Encoding) error`
- `DecodeBatchInto(dst *Batch, src []byte) error`
- `DecodeBatchProjectedInto(dst *Batch, src []byte, cols []int) error`
- `DecodeBatchProjectedTrustedCRCInto(dst *Batch, src []byte, cols []int) error`
- `DecodeRowProjectedInto(dst *Batch, src []byte, rowIdx int, cols []int) error`
- `DecodeRowProjectedTrustedCRCInto(dst *Batch, src []byte, rowIdx int, cols []int) error`
- `DecodeWideStripeChunkInto(dst *Batch, src []byte, rowStart, rowCount int, cols []int) error`
- `DecodeWideStripeChunkWithScratchInto(...)`
- `DecodeSelectedRowsInto(...)`

### Vectorized Kernels & Bit-Packing

- Filtering: `FilterInt64`, `FilterFloat64`, `FilterDictCodes`, `FilterBytesEQ`, `FilterBytesPrefix`, `FilterIsNull`, `FilterNotNull`
- Aggregates: `SumInt64`, `MinMaxInt64`, `SumFloat64`, `CountNonNull`
- Hashing: `HashColumn64`, `MixHash64`, `CanonicalHash64`, `CanonicalHash64Int64`
- Refs & null words: `PackRef`, `UnpackRef`, `NullWords`
- FOR/Delta bit-packing: `PackedByteLen`, `PackFORInt64`, `UnpackFORInt64`, `PackDeltaInt64`, `UnpackDeltaInt64`

### Compressed-Domain Operators

- `FilterEncodedInt64Range`, `FilterEncodedFloat64Range`
- `BuildEncodedDictCodeMap`, `FilterEncodedDictEq`, `FilterEncodedDictRange`, `FilterEncodedDictLike`
- `MatchEncodedTextEq`, `MatchEncodedTextLike`, `MatchEncodedTextLikeRange`
- `AggregateEncodedTimeBuckets`, `AggregateEncodedTimeBucketDict`, `GroupByEncodedDict`
- `JoinEncodedDictStripes`, `ProbeEncodedDictSelected`, `JoinSmallDimBytesToEncodedFact`, `JoinSmallDimInt64ToEncodedFact`

### VCLF Leaf Header, Key Block & WSK1 Skip Metadata

- Leaf header: `LeafMagic` (`"VCLF"`), `LeafHeaderBytes` (`24`), `KeyRestartInterval` (`16`), `MaxLeafKeyBytes` (`256`), `MaxWideStripeBytes` (`4 MiB`), `LeafFlagWideSkip`, `LeafFlagStripeOverflow`, `LeafFlagKeysOverflow`, `LeafFlagOrdinalKeys`, `ValidLeafFlags`, `LeafFlagKnown`, `ErrLeafCorrupt`, `ErrKeyBlockCorrupt`, `LeafHeader`, `EncodeLeafHeader`, `ParseLeafHeader`
- Key block: `EncodeKeyBlockInto`, `EncodeKeyBlock`, `AppendKeyBlockEntry`, `DecodeFrontKeyDelta`, `ValidateKeyBlock`, `FirstKeyInBlock`, `SeekKeyBlock`, `AppendKeyFromBlock`, `DecodeKeyBlockInto`
- WSK1 skip & embedded VTT1: `WideSkipMagic` (`"WSK1"`), `WideSkipVersion` (`1`), `WideSkipHeaderBytes` (`12`), `WideSkipMaxBoundBytes` (`64`), `WideSkipMaxInlineVTT1BytesPerCol` (`8 KiB`), `WideSkipMaxTotalBytes` (`56 KiB`), `WideSkipFlag*`, `ErrWideSkipCorrupt`, `WideSkipBuilder` (`BuildMetaInto`, `Reset`), `StripWideSkipVTT1Into`, `WideSkipView` (`OpenWideSkipView`, `AdmittedWideSkipView`, `Raw`, `Valid`, `ColCount`, `Int64Bounds`, `CanSkipInt64Range`, `CanSkipFloat64Range`, `CanSkipBoolEq`, `BytesMinMax`, `CanSkipBytesRange`, `CanSkipBytesEq`, `CanSkipLike`, `CanSkipTokens`, `HasVTT1`)

---

## Package `colview`

Import path: `github.com/thesyncim/vibecodec/colview`

### Constants & Errors

- `ColKind`: `ColInvalid`, `ColInt64`, `ColFloat64`, `ColBool`, `ColDictText` (with `String() string`)
- Errors: `ErrInvalidShape`, `ErrInvalidNullBitmap`, `ErrInvalidKind`

### Helpers & Types

- `NullBitmapWords(rows int) int`, `IsNullBit(nulls []uint64, row int) bool`, `HasAnyNull(nulls []uint64, rows int) bool`
- `TableReader`: read-only interface implemented by `TableView`
- `ColView`: non-owning single-column view (`Name`, `Kind`, `RowCount`, `Ints`, `Floats`, `Bools`, `DictCodes`, `Dict`, `Nulls`; methods `Len`, `NullBitmap`, `IsNull`, `Int64`, `Float64`, `Bool`, `DictBytes`, `Validate`)
- `TableView`: non-owning multi-column view (`NewTableView`, `Len`, `NumCols`, `Kind`, `Col`, `ColName`, `FindCol`, `NullBitmap`, `IsNull`, `Int64`, `Float64`, `Bool`, `DictBytes`, `Int64Slice`, `Float64Slice`, `BoolSlice`, `Validate`)

---

## Package `pipe`

Import path: `github.com/thesyncim/vibecodec/pipe`

### Constants & Sentinel Errors

- `FDNullCode uint32 = math.MaxUint32`
- Errors: `ErrInvalidFORBlock`, `ErrInvalidFDMapping`

### Core Types & Scratch Buffers

- `GroupAgg` (`Key`, `Count`, `Sum`, `Min`, `Max`), `JoinPair` (`BuildRow`, `ProbeRow`)
- `RLEValRun`, `RLEGroupRun`, `RLEAggResult`, `RLEGroupScratch`
- `FORDeltaBlock`, `FORDeltaResult`, `FORRangeResult`
- `DictColumn` (`BuildDictColumn`, `Card`, `Entry`), `DictBitset` (`Reset`), `DictGroupScratch`, `DictJoinScratch`
- `FDMapping`, `FDFilterScratch`
- `RadixGroupScratch`, `RadixJoinScratch`, `FastRadixScratch`, `FastRadixPartScratch`

### Compressed-Domain & Radix Operators

- RLE: `EvalRLEAgg`, `EvalRLEFilterSum`, `RLESumCountMinMaxInto`, `RLEGroupSumCountMinMaxInto`
- FOR-delta: `PackFORDeltaBlock`, `UnpackFORDeltaBlocks`, `EvalFORDeltaRangeSumInto`, `FORRangeSumCountU16Into`, `FORRangeSumCountU32Into`
- Dictionary & FD: `EvalDictEqFilter`, `EvalDictInFilter`, `EvalDictPrefixFilter`, `EvalDictGroupSumInto`, `DictDomainEquiJoinInto`, `DictDomainEquiJoinCountInto`, `EvalFDFilterInto`
- Radix SWAR: `RadixGroupSumInto`, `HashJoinInto`, `HashJoinCountInto`, `FastRadixGroupSumInto`

---

## Package `backupimage`

Import path: `github.com/thesyncim/vibecodec/backupimage`

### Constants & Sentinel Errors

- `DefaultChunkBytes` (64 KiB), `MinChunkBytes` (4 KiB), `MaxChunkBytes` (4 MiB)
- Delta framing: `EntryHeaderLen` (`21`), `MaxNameLen` (`255`), `PackedOffsetBit` (`1<<63`), `BlockSize` (64 KiB)
- VSP1 archive framing: `ArchiveMagic` (`"VSP1"`), `ArchiveHeaderLen` (`120`), `ArchiveWindowBytes` (`48`), `ArchiveTrailerLen` (`32`), `SplitAckOffsetBits` (`22`)
- Errors: `ErrCorrupt`, `ErrTruncated`, `ErrInvalidConfig`, `ErrTooLarge`, `ErrGap`, `ErrOverflow`

### Types & Methods

- `Options` (`ChunkBytes`, `DisableCompression`)
- `StreamStats` (`Chunks`, `CompressedChunks`, `RawBytes`, `StoredBytes`, `Ratio() float64`)
- `Codec`: `NewCodec`, `ChunkSize`, `EncodeChunkInto`, `DecodeChunkInto`, `EncodeAllInto`, `DecodeAllInto`
- `StreamWriter`: `NewStreamWriter`, `Write`, `Close`, `Reset`, `Stats`
- `StreamReader`: `NewStreamReader`, `Read`, `Reset`, `Stats`
- `Delta`: `EncodeEntryHeader`, `Reserve`, `Take`, `Finish`, `Compact`
- `BlockPacker`: `BorrowBlockPacker`, `Release`, `CompressBlock`, `PackInPlace`
- `SplitOutput`: `Emit`
- `PackedAppender`: `Begin`, `Release`, `Encoded`, `Write`, `WriteTo`, `Finish`, `StartEntry`, `FlushRecords`, `StreamRecord`
- `Inflater`: `Take`, `Apply`
- `SplitWindow` (`BaseSequence`, `NewSplitWindow`), `SplitAck` (`MakeSplitAck`, `Position`), `ArchiveIdentity`
- VSP1 archive helpers: `AppendArchiveHeader`, `AppendArchiveWindows`, `AppendArchivePrefix`, `AppendArchiveSeal`, `AppendSplitArchive`, `DecodeArchiveWindow`, `ParseArchiveHeader`, `MatchesArchiveIdentity`, `ArchiveBaseAt`, `SingleArchiveBase`, `ScanArchiveChain`, `ExtendCRC32C`

---

## Package `rans`

Import path: `github.com/thesyncim/vibecodec/rans`

- Errors: `ErrRANSCorrupt`, `ErrRANSInputLimit`
- Types: `RANSMode` (`RANSModeRaw`, `RANSModeConst`, `RANSModeRANS`, `RANSModeDeltaRANS`, `RANSModeXorRANS`), `RANSScratch`
- Functions: `EncodeRANSInto`, `EncodeRANSModeInto`, `DecodeRANSInto`

---

## Package `alp`

Import path: `github.com/thesyncim/vibecodec/alp`

- Constants: `HeaderLen` (`16`)
- Errors: `ErrALPCorrupt`, `ErrALPWrongMode`
- Types: `ALPMode`, `ALPDecimal`, `ALPScratch`, `ALPView`, `ColumnSpan`
- Functions & methods: `OpenALP`, `EncodeALPFloat64Into`, `EncodeALPDecimalStringsInto`, `FormatCanonicalDecimal`, `CountRangeInt64`, `ALPScratch.RetainedBytes`, `ALPView.Mode`, `ALPView.Rows`, `ALPView.Exceptions`, `ALPView.Scale`, `ALPView.Width`, `ALPView.Base`, `ALPView.DeltaBase`, `ALPView.MinVal`, `ALPView.MaxVal`, `ALPView.Packed`, `ALPView.ExcPosAt`, `ALPView.ExcLenAt`, `ALPView.FindExcIndex`, `ALPView.DecodeALPFloat64Into`, `ALPView.DecodeALPDecimalStringInto`, `ALPView.DecodeAllALPDecimalStringsInto`, `ALPView.CountALPFloat64Range`, `ALPView.FilterALPFloat64RangeInto`, `ALPView.CountALPDecimalRange`, `ALPView.FilterALPDecimalRangeInto`

---

## Package `bwv1`

Import path: `github.com/thesyncim/vibecodec/bwv1`

- Errors: `ErrBWV1Corrupt`, `ErrBWV1Op`
- Types: `BWV1Op` (`BWV1OpEq`, `BWV1OpGT`, `BWV1OpGE`, `BWV1OpLT`, `BWV1OpLE`, `BWV1OpBetween`), `BWV1Column`
- Functions & methods: `EncodeBWV1Int64`, `EncodeBWV1Uint64`, `OpenBWV1View`, `BWV1Column.Count`, `BWV1Column.Signed`, `BWV1Column.FirstDiffBank`, `BWV1Column.StoredBanks`, `BWV1Column.DataBytes`, `BWV1Column.MinMaxKeys`, `BWV1Column.DecodeInt64At`, `BWV1Column.DecodeUint64At`, `BWV1Column.CountInt64`, `BWV1Column.CountUint64`, `BWV1Column.FilterInt64Into`, `BWV1Column.FilterUint64Into`

---

## Package `structuralfsst`

Import path: `github.com/thesyncim/vibecodec/structuralfsst`

- Constants: `HeaderLen` (`8`), `OffsetBlockRows` (`16`), `MaxRows` (`1 << 24`), `EscapeCode` (`255`), `MaxSymbols` (`255`), `MaxSymLen` (`8`)
- Errors: `ErrStructuralCorrupt`, `ErrStructuralRowOutOfRange`, `ErrStructuralWrongKind`
- Types: `StructuralKind` (`StructuralRaw`, `StructuralFSST`, reserved `StructuralTimestamp`/`StructuralUUID`/`StructuralIP`), `Scratch`, `Column`, `OffsetIndex`, `Table`, `Decoder`, `CachedDecoder`
- Frame & helper functions: `EncodeInto`, `TryEncodeInto`, `EncodeBoundedInto`, `Open`, `OpenInto`, `AppendQuotedAdmitted`, `HasHeader`, `AppendHeader`, `SymbolHeaderSize`, `SerializedHeader`, `Mask`, `LoadUpTo8`, `NextEscape`, `DecodeWithTables`, `BuildSampleInto`, `EncodeOffsets`, `EncodeOffsetsFromLens`, `ParseOffsets`, `ParseDecoderHeader`, `LookupOrCacheDecoderInto`
- `Column` methods: `Kind`, `Rows`, `DecodeRow`, `DecodeAll`
- `Scratch` methods: `SetHintBody`, `ClearBorrowed`, `RetainedBytes`, `Table`, `TrainTable`, `CompBuf`, `SetCompBuf`, `GrowCompLens`
- `OffsetIndex` methods: `LenWidth`, `Rows`, `Bases`, `Lens`, `RowLen`, `RowBounds`, `RowSpan`, `TotalBytes`, `Validate`, `ValidateFSST`
- `Table` methods: `Reset`, `Count`, `Len`, `Val`, `HeaderBytes`, `Add`, `Contains`, `ParseFromBody`, `FindLongest`, `EncodeRow`, `AppendCanonicalHeader`
- `Decoder` methods: `Reset`, `SymCount`, `Syms`, `Lens`, `Offsets`, `Data`, `DecodedLen`, `Decode`, `DecodeAll`, `ParseMode`, `ParseTable`
- `CachedDecoder` methods: `SymCount`, `Syms`, `Lens`

---

## Package `vcd1`

Import path: `github.com/thesyncim/vibecodec/vcd1`

- Constants: `Version` (`1`), `HeaderLen` (`32`), `TrailerLen` (`4`), `FlagHasNullB` (`1 << 0`), `MaxCols` (`64`), `EncIntConst`, `EncIntFOR`, `EncIntAffine`, `EncStrRaw`, `EncStrDict`, `EncStrFDFromDict`
- Errors: `ErrCorrupt`, `ErrNoBenefit`, `ErrLengthMismatch`, `ErrNullPayloadRequired`
- Types: `Scratch` (`RetainedBytes`), `View` (`Rows`, `BitWidth`, `MinDelta`, `ExceptionCount`, `Bytes`, `HasNulls`, `NullBytes`, `ExceptionAt`, `DecodeInto`)
- Functions: `CollectNullIDs`, `BuildInto`, `OpenInto`, `AddConst`, `AddDelta`

---

## Package `vdf1`

Import path: `github.com/thesyncim/vibecodec/vdf1`

- Constants: `Version` (`1`), `HeaderLen` (`28`), `TrailerLen` (`4`), `NullCode` (`0xFFFFFFFF`), `DefaultMaxExcPct` (`5`)
- Errors: `ErrCorrupt`, `ErrNoBenefit`
- Types: `View` (`Rows`, `CardA`, `CardB`, `ExceptionCount`, `Bytes`, `MappedCode`, `EntryB`, `ExceptionAt`, `LookupB`, `LookupRowCode`, `DecodeCodesInto`)
- Functions: `BuildInto`, `OpenInto`

---

## Package `bloom`

Import path: `github.com/thesyncim/vibecodec/bloom`

- Constants: `DenseDomainFilterMax` (`1 << 16`)
- Functions: `SplitBlockHashUint64`, `SplitBlockHashBytes`
- Types & methods:
  - `SplitBlockBloom64Block` (`[8]uint64`)
  - `SplitBlockBloom64`: `Reset`, `ResetWithMaxBytes`, `Disable`, `Active`, `LenBlocks`, `ByteSize`, `InsertHash`, `InsertUint64`, `InsertBytes`, `MayContainHash`, `MayContainHashesMask`, `MayContainUint64`, `MayContainBytes`
  - `DenseDomainFilter`: `Reset`, `Disable`, `Active`, `InsertInt64`, `MayContainInt64`, `MayContainUint64`, `OverlapsRange`
  - `JoinKeyFilter`: `Reset`, `Active`, `BuildInt64`, `BeginBytes`, `AddBytes`, `BuildBytes`, `BuildJSONStrings`, `MayContainInt64`, `MayContainBytes`, `MayOverlapInt64Range`

---

## Package `swar`

Import path: `github.com/thesyncim/vibecodec/swar`

- Types: `CmpOp` (`CmpEqual`, `CmpLess`, `CmpBetween`), `Spec` (`Spec7`, `Spec8`, `Spec10`, `Spec16`)
- Functions: `ReadBits`, `CountEqual`, `CountLess`, `CountBetween`, `CountEqual7`/`8`/`10`/`16`, `CountLess7`/`8`/`10`/`16`, `CountBetween7`/`8`/`10`/`16`, `CountTail`, `GuardSIMD`

---

## Package `codec`

Import path: `github.com/thesyncim/vibecodec/codec`

- Magics: `ALPMagic` (`AFM1`), `XCR1Magic` (`XCR1`), `HexPackMagic` (`HXP1`), `ShredMagic` (`GSH1`), `TreeMagic` (`CTR1`), `UnifiedTableMagic` (`UCT1`)
- Errors: `ErrALPCorrupt`, `ErrCondCorrupt`, `ErrXCR1Corrupt`, `ErrShredCorrupt`, `ErrUnifiedTableCorrupt`, `ErrHexPackCorrupt`, `ErrTreeCorrupt`
- `AFM1`: `ALPMode`, `ALPFrame`, `ALPDecodeScratch`, `MarshalALPInto`, `OpenALPFrame`
- Conditional MDL: `CondColumn`, `CondEdge`, `CondLearnOptions`, `CondModel`, `CondPatch`, `LearnCondModel`, `OpenCondModel`, `OpenCondColumn`, `SelectOptimalBitWidth`
- `XCR1`: `XCR1Kind`, `XCR1Mode`, `XCR1Column`, `XCR1ColumnMeta`, `XCR1Decoded`, `XCR1Scratch`, `ParseXCR1Header`, `EncodeXCR1Into`, `DecodeXCR1Into`, `DecodeXCR1RowAt`
- `HXP1`: `HexPackFrame`, `TryEncodeHexPackInto`, `OpenHexPack`
- `GSH1`: `ShredEncodeScratch`, `ShredFrame`, `MarshalShredInto`, `MarshalShredWithScratchInto`, `OpenShredFrame`
- `CTR1`: `TreeColKind`, `TreeColStats`, `TreeColumn`, `TreeDecodeScratch`, `TreeEncodeScratch`, `TreeFrame`, `TreeStats`, `TreeStrategy`, `EncodeTreeInto`, `EncodeTreeWithScratchInto`, `OpenTree`
- `UCT1`: `UnifiedBackend`, `UnifiedColKind`, `UnifiedColumn`, `UnifiedDecoded`, `UnifiedTableScratch`, `UnifiedTableStats`, `EncodeUnifiedTableInto`, `DecodeUnifiedTableInto`

---

## Package `structural`

Import path: `github.com/thesyncim/vibecodec/structural`

- Types: `StructuralKind` (`StructuralRaw`, `StructuralTimestamp`, `StructuralUUID`, `StructuralIP`, `StructuralFSST`, `StructuralALP`, `StructuralVRT1`, `StructuralTemplate`), `StructuralColumn`, `StructuralScratch`, `RawOffsetIndex`
- Constants & errors: `OffsetBlockRows`, `ErrStructuralCorrupt`, `ErrStructuralRowOutOfRange`, `ErrStructuralWrongKind`
- Functions: `EncodeStructuralStrings`, `EncodeStructuralStringsInto`, `DecodeStructuralColumn`, `DecodeStructuralColumnInto`, `DecodeStructuralColumnAdmittedInto`, `TryEncodeVRT1`, `TryEncodeTemplate`, `UpdateTemplateColumnInto`, `EncodeRawOffsetsFromLens`, `ParseRawOffsets`, `CountRangeU32`
- `StructuralColumn` template accessor: `TemplatePage() (*templatepage.Page, bool)`
- `StructuralScratch` methods: `Template() *templatepage.EncodeScratch`, `ClearBorrowed`, `RetainedBytes`

---

## Package `tabledict`

Import path: `github.com/thesyncim/vibecodec/tabledict`

- Types: `TableDict`, `TableDictBuilder`, `TableDictScratch`, `TableDictFSSTColumn`, `FSSTDecoder`, `FSSTFilterScratch`
- Constants & errors: `ShapeDictTpl`, `ShapeUnionDictTpl`, `UnionFlagHasKV`, `OffsetBlockRows`, `ErrTableDictCorrupt`, `ErrTableDictFull`, `ErrTableDictID`
- Functions: `DecodeTableDict`, `PageChecksum`

---

## Package `vcs1`

Import path: `github.com/thesyncim/vibecodec/vcs1`

- Types: `VCS1Kind`, `VCS1Bucket`, `VCS1MCV`, `VCS1CorrEntry`, `VCS1StatsView`, `VCS1ColumnView`, `VCS1HLL`, `VCS1ColSpec`, `VCS1Builder`
- Errors: `ErrVCS1Corrupt`
- Functions: `OpenVCS1Into`, `VCS1OrderKeyInt64`, `VCS1OrderKeyFloat64`, `VCS1OrderKeyBool`, `VCS1OrderKeyString`, `VCS1PrefixBounds`, `VCS1HashString`

---

## Package `vli1`

Import path: `github.com/thesyncim/vibecodec/vli1`

- Types: `Model`
- Functions: `ParseASCIIDecimal`, `ParseASCIIDecimal8SWAR`, `SearchFloor`

---

## Package `vkl1`

Import path: `github.com/thesyncim/vibecodec/vkl1`

- Constants: `CompactStreamRestart` (`64`), `CommonPrimaryLeafMaxExtentBytes` (`65536`), `CompactStreamFront` (`1`), `CompactStreamAlphabet` (`7`), `MinBlocks` (`16`), `MaxMidErr` (`2`), `MaxPrefixBytes` (`16`), `MaxDecimalDigits` (`18`), `StateEmpty`, `StateActive`, `StateDisabled`, `ModeRaw`, `ModeDecimal`, `ModeAlphabet`
- Types: `LeafModel` (pointer-free/noscan; exported fields `State`, `Mode`, `Skip`, `DigitLen`, `Base`, `Slope`, `AlphaN`; methods `Matches`, `SetTag`, `FitThreePoint`, `FitFront`, `FitAlpha`, `Predict`, `MapFrontKey`)
- Functions: `LocateFrontBlock`, `LocateAlphaBlock`, `EncodeAlphabetKey`, `EncodeAlphabetPacked`, `ReadAlphaRestartMeta`, `CompareAlphaRestart`, `ReadRestartUvarint`, `ReadFrontRestartKey`, `CompareFrontRestartKey`, `GallopLowerBound`, `ParseDecimal`, `PackWindow`, `ReadCompactUvarint`, `CmpAlphabetWord`, `CmpAlphabetCodes`

---

## Package `vjw1`

Import path: `github.com/thesyncim/vibecodec/vjw1`

- Constants & errors: `BatchMagic`, `BatchHeaderSize`, `DefaultMaxBytes`, `MinCompressBytes`, `ErrCorrupt`, `ErrNotSmaller`; journal/record framing constants `JournalMagic`, `JournalFormat`, `JournalHeaderSize`, `JournalHeaderSlots`, `JournalRegionStart`, `RecordMagic`, `RecordPrefixSize`, `RecordTrailerSize`, `MinSectorSize`, `PackedAlignment`, `MaxCapacityBytes`, `ReplicaJournalMaxBytes`, `AdaptiveInitialCapacityBytes`, `AdaptiveGrowthFactor`, `MinPhysicalPageSize`, `MaxPhysicalPageSize`, `JournalFlag*`, `RecordKind*`, `FieldDeltaOp*`, `StampBytes`, `BatchEntryHeaderSize`, `ConditionalHeaderSize`; errors `ErrJournalCorrupt`, `ErrInvalidWrite`, `ErrRecordInvalid`, `ErrTruncatableTail`
- Types: `Entry` (alias `BatchEntry`, method `StampedValue`), `Scratch`, `RowStamp`, `JournalHeader`, `ConditionalHeader`, `Record`, `RecordFamily`, `ConditionalChain`, `BatchPlan`
- Functions: `EncodeBatchBodyInto`, `DecodeBatchBodyInto`, `DrainCompressorCache`, `Checksum`, `PageChecksum`, `CommonPrefix`, `AppendVarint`, `ReadVarint`, `ValidPhysicalPageSize`, `EncodeConditionalHeader`, `DecodeConditionalHeader`, `CRC32CTrailerValidAt`, `WriteCRC32CTrailer`, `SectorHeaderAuthenticated`, `CheckedPadRaw`, `CheckedRecordPadded`, `RecordPaddedSize`, `AppendStampedValue`, `DecodeStampedValue`, `AppendFieldDeltaValue`, `DecodeFieldDeltaValue`, `ValidateJournalGeometry`, `ValidateJournalHeader`, `EncodeJournalHeader`, `DecodeJournalHeader`, `SealRecordTail`, `WriteRecordPrefix`, `WriteRecordTrailer`, `EncodeRecord`, `DecodeRecord`, `RecordHasAuthenticatedCurrentLayout`, `StandaloneLayoutAuthenticated`, `BatchLayoutAuthenticated`, `ValidateRecord`, `RecordFamilyForKind`, `RecordBuildsAfterBase`, `NextRecordFamily`, `ValidateRecordInWindow`, `WireKindFor`, `LogicalKindFor`, `BatchEntryKindAllowed`, `BatchEntryWellFormed`, `PrepareBatch`, `PrepareDeltaBatch`, `PrepareConditionalBatch`, `PrepareBatchForKind`, `BatchRecordPaddedSize`, `ConditionalBatchRecordPaddedSize`, `BatchRecordPaddedSizeForPayload`, `EncodeBatchEntries`, `EncodeBatchFrame`, `ScanBatchEntries`, `DecodeBatchFrame`, `EncodeCompressedBatchRecordInto`, `DecodeCompressedBatchRecord`

---

## Package `vrs1`

Import path: `github.com/thesyncim/vibecodec/vrs1`

- Constants: `MaxStripeColumns` (`1024`), `MaxStripeRows` (`1 << 20`)
- Errors: `ErrCorrupt`, `ErrSchema`, `ErrType`
- Types: `ColumnKind` (`ColInvalid`, `ColInt64`, `ColFloat64`, `ColBool`, `ColText`, `ColTimestamp`, `ColUUID`), `ColumnSpec`, `ColumnCodec`, `ColumnInput`, `Schema` (`CompileSchema`, `ColumnCount`, `ColumnKind`), `Scratch` (`ClearBorrowed`, `RetainedBytes`), `Stripe` (`RowCount`, `ReadRowInt64`, `ReadRowText`, `ProjectInt64ColumnInto`, `ProjectFloat64ColumnInto`, `ProjectBoolColumnInto`, `ProjectUUIDColumnInto`, `ProjectTextColumnInto`)
- Functions: `CompileSchema`, `EncodeInto`, `Open`

---

## Package `termposting`

Import path: `github.com/thesyncim/vibecodec/termposting`

- Constants: `TileChunks` (`64`), `TileRows` (`4096`), `InlineBytes` (`24`), `DenseBytes` (`512`), `MaxPayloadBytes` (`512`), `InlineHeaderBytes` (`8`), `ManifestEntryBytes` (`28`)
- Errors: `ErrInvalidPosting`, `ErrCorrupt`
- Types: `Codec` (`Empty`, `AllLive`, `Dense`, `Runs`, `SparseMasks`, `SparseRows`, `String`), `Placement` (`Inline`, `Manifest`), `ComponentID` (`[16]byte`), `Posting`, `Mask`, `View` (`Iterator`, `MasksInto`), `Iterator` (`Next`)
- Functions: `Build`, `Open`, `NewTrustedIterator`

---

## Package `vxp1`

Import path: `github.com/thesyncim/vibecodec/vxp1`

- Constants: `PageHeaderSize` (`64`), `PageTrailerSize` (`8`), `EnvelopeBytes` (`72`), `MaxDecodedBytes` (`65536`), `HeaderBytes` (`32`), `MemberBytes` (`8`), `MaxPayloadBytes` (`65464`), `MaxMembers` (`7270`), `Magic` (`"VXP1"`), `Version` (`1`), `CodecRaw` (`0`), `CodecLZ4` (`1`)
- Errors: `ErrBounds`, `ErrCorrupt`, `ErrIndex`
- Types: `Member`, `Encoder` (`Prepare`, `Reset`, `Append`, `Encode`, `EncodeRaw`), `Decoder` (`Prepare`, `Reset`, `Open`, `MemberCount`, `MemberIndexID`, `Member`, `Codec`)
- Functions: `Checksum`, `HasRoom`, `RoundUp`, `ValidFraming`

---

## Package `fielddelta`

Import path: `github.com/thesyncim/vibecodec/fielddelta`

- Constants: `OpAddInt64` (`0`), `OpSetInt64` (`1`), `BitsShift` (`1`)
- Functions: `OpWithin`, `FieldNameFromKeyToken`, `ApplyInt64`, `SkipJSONWS`, `ScanJSONString`, `SkipJSONValue`, `FindCanonicalJSONIntFieldSpan`, `ParseCanonicalJSONIntFieldValue`, `SpliceCanonicalJSONIntField`, `ParseStrictInt64ASCII`

---

## Package `storeframe`

Import path: `github.com/thesyncim/vibecodec/storeframe`

- Common page & ref framing (`SJPAGE00`): `PageHeaderSize` (`64`), `PageTrailerSize` (`8`), `PageRefSize` (`32`), `DevelopmentFormatVersion` (`0`), `PhysicalPageQuantum` (`4096`), `MaxPhysicalPageSize` (`64 MiB`), `MaxFileOffset`, `PageKind`, `PageRef` (`FitsIn`), `PageHeader` (`MatchesRef`, `Matches`), `ErrPageCorrupt`, `ErrInvalidWrite`, `PageChecksum`, `ValidPhysicalPageSize`, `AllZero`, `EncodePageRef`, `DecodePageRef`, `PageRefReservedZero`, `InitPage`, `SealPage`, `OpenPage`
- Inline superblock framing (`SJINL000`): `SuperblockCopies` (`2`), `InlineSuperblockSize` (`4096`), `InlineSuperblockMagic`, `InlineSuperblockStateOffset` (`96`), `InlineSuperblockStateSize` (`512`), `InlineSuperblockChecksumFrom` (`4088`), `InlineFreeDeltaRecordSize` (`32`), `InlineFreeDeltaCapacity`, `ErrSuperblockCorrupt`, `SuperblockHeader`, `InlineFreeDeltaRecord`, `SuperblockSlotOffset`, `EncodeInlineEnvelope`, `DecodeInlineEnvelope`, `EncodeInlineFreeDeltaRecord`, `DecodeInlineFreeDeltaRecord`
- Packed posting page framing (`PageIndexPosting`): `PostingPagePayloadHeaderSize` (`32`), `PostingSegmentHeaderSize` (`48`), `PostingPageVersion` (`0`), `PostingSegmentCollision`, `ErrPostingPageCorrupt`, `PostingEntry`, `PostingLink`, `PostingSegment`, `PostingPageHeader`, `PostingSegmentHeader`, `PostingPageView` (`Header`, `Len`, `SegmentAt`, `Lookup`), `PostingSegmentView` (`Header`, `Len`, `Certificate`, `Iterator`), `PostingIterator` (`Next`), `EncodePostingPage`, `OpenPostingPage`, `OpenPostingPayload`, `PostingEntriesEncodedSize`, `PostingPagePrefix`, `PostingEntryEncodedSize`, `DecodePostingEntry`
- Canonical page catalog & segment chain (`SJCATC00`): `PageCatalogMax*`, `PageCatalogDigestSize` (`16`), `PageCatalogCanonicalHeaderSize` (`64`), `PageCatalogSegmentPageSize` (`4096`), `PageCatalogSegmentPayloadHeaderSize` (`64`), `PageCatalogSegmentDataCapacity`, `PageCatalogSchema*`, `ErrPageCatalogDefinition`, `ErrPageCatalogCorrupt`, `PageCatalogIndex`, `PageCatalogSchemaField`, `PageCatalogSchema`, `PageCatalogTinIndex`, `PageCatalogDefinition`, `CanonicalPageCatalog` (`CanonicalSize`, `Digest`, `AppendCanonical`, `Equal`, `Definition`, `PhysicalIndexCount`, `PhysicalIndexes`, `SegmentCount`, `SegmentCountFor`), `BuildCanonicalPageCatalog`, `OpenCanonicalPageCatalog`, `PageCatalogBounds`, `PageCatalogSegmentHeader`, `PageCatalogSegmentView`, `PageCatalogChainPage`, `EncodePageCatalogSegment`, `OpenPageCatalogSegment`, `OpenPageCatalogChainAt`, `OpenPageCatalogChain`

---

## Package `bp128`

Import path: `github.com/thesyncim/vibecodec/bp128`

- Functions: `PackedBytes`, `BitWidth`, `Pack`, `ValidatePadding`, `UnpackSlice`, `UnpackDeltaChunk`

---

## Package `crc32cpatch`

Import path: `github.com/thesyncim/vibecodec/crc32cpatch`

- Functions: `PatchBytes`

---

## Package `compactstream`

Import path: `github.com/thesyncim/vibecodec/compactstream`

- Constants: `MaxStripeRows` (`4096`), `RestartRows` (`64`), `HeaderBytes` (`12`), `CanonicalDecimalPairs`, `KindDictionary`, `KindFront`, `KindFOR`, `KindDelta`, `KindDate`, `KindPrefixInt`, `KindDeltaPack`, `KindAlphabet`, `KindRankAffine`, `KindStructural`, `KindDictFSST`, `KindCrossDelta`, `KindCrossFD`, `KindLimit`, `VCCCrossDeltaHeaderBytes`, `VCCCrossDeltaExcBytes`, `VCCStreamFlagDate`, `VCCCrossFDHeaderBytes`, `VCCMaxRefHoles`, `VCCMinShapeRows`, `UnifiedIntegerLess`, `UnifiedIntegerLessEqual`, `UnifiedIntegerGreater`, `UnifiedIntegerGreaterEqual`
- Errors: `ErrCorrupt`, `ErrFull`, `ErrInvalidEncoding`
- Types: `Encoding`, `Scratch`, `View`, `SeqState`, `VCCShapeScratch`, `RankLayout`, `RankContext`, `PrefixIntOrder`, `UnifiedIntegerOrder`, `UnifiedIntegerInterval`, `PointValue`, `PointValueKind`
- Functions: `Bounds`, `EncodedLen`, `Open`, `OpenWithDict`, `Admitted`, `AdmittedWithDict`, `NewView`, `NewEncoding`, `NewRankContext`, `NewPrefixIntOrder`, `Encode`, `AppendStreamHoleVCC1`, `ParsePointScalar`, `CanonicalIntValue`, `AppendCanonicalInt`, `AppendCanonicalUint6`, `AppendFixedUint8`, `ExactDecimalInt64Value`, `VCCAppendCanonicalInt`, `VCCCanonicalIntLen`, `AppendCompactDate`, `AppendCompactDateArithmetic`, `DaysBeforeYear`, `DateOrdinal`, `ReadBits`, `ReadUvarint`, `CompactCommonPrefix`, `CompactPutBits`, `CompactUvarintLen`, `PutCompactUvarint`, `DecodePackedDeltaSteps`, `CompactDecimalDigits`, `RankAffineShapeSpelling`, `DecodeStreamDictIDsInto`, `DecodeStreamIntValuesInto`, `CountCompactPackedExtrema`, `ScanAlphabetSIMD`, `SpreadAlphabet5`, `ValidUnifiedIntegerOrder`, `ReadCrossFDMapID`, `IsVCCIntBaseKind`, `VCCPackedBytes`, `ReduceUint8x32MaxAVX2` (`amd64`+`simd`), packed 7/10-bit SIMD lookup tables (`Packed7AVX2*`/`Packed10AVX2*`, `Packed7NEON*`/`Packed10NEON*`)
- `SeqState` methods: `AppendAlphabet`, `AppendArithmeticPrefixKey`, `AppendDictionary`, `AppendFrontKey`, `AppendRankAffine`, `AppendValue`, `Next`, `PreviousLen`, `Seek`, `SetNext`, `SkipAlphabet`
- `Scratch` methods: `ClearBorrowed`, `EncodeInto`, `EncodeKeysInto`, `EncodeShapeInto`, `EncodeShapeWithRankContext`, `EncodeAlphabet`, `EncodeDate`, `EncodeDelta`, `EncodeDeltaPack`, `EncodeFOR`, `EncodeFront`, `EncodePrefixIntShape`, `FinishDictionary`, `MeasureDictionary`, `MeasureDictionaryWithLimit`, `TryEncodeStructural`
- `View` methods: `Encoding`, `AlphabetBlock`, `AlphabetParts`, `AppendPrefixInteger`, `FindPrefixInteger`, `ValidateCrossDeltaSyntax`, `ValidateCrossFDSyntax`, `CountDictionaryEqual`, `RankAffineFindInteger`, `RankAffineFindSpelling`, `RankAffineParams`, `RankAffineOrderedRange`

---

## Package `compactleaf`

Import path: `github.com/thesyncim/vibecodec/compactleaf`

- Types: `StripeView` (`ExecuteLateMat`, `ExecuteLateMatAgg`, `ExecuteLateMatGroupBy`, `ExecuteLateMatGroupByWithJoinFilter`, `LeafMayHaveKey`, `WithTableDict`), `TemplateView`, `ShapeView`, `UnionView`, `LeafPredicateOp`, `LeafPredicate`, `LeafQuery`, `LateMatScratch`, `LeafAggOp`, `LeafAggSpec`, `LeafAggAcc`, `LeafGroupKey`, `LeafGroupRow`, `GroupByScratch`, `SplitBlockBloom64`, `DenseDomainFilter`, `JoinKeyFilter`

---

## Package `compactprimary`

Import path: `github.com/thesyncim/vibecodec/compactprimary`

- Constants: `StripeMaxRows` (`4096`), `StripeHeaderBytes` (`40`), `ShapeHeaderBytes` (`16`), `StripeMagic` (`"VCS1"`), `MaxKeyBytes` (`1024`), `DefaultPageHeaderBytes`, `DefaultPageTrailerBytes`, `DefaultMaxExtentBytes`, `FlagHasOverflow`, `FlagHasStamps`, `FlagHasUnion`, `FlagHasStructural`, `FlagHasTableDict`, `FlagHasVCC1`, `ShapeStandard`, `ShapeUnion`, `ShapeDictTpl`, `ShapeUnionDictTpl`, `UnionMaskRaw`, `UnionMaskDict`, `UnionMaskAllPresent`, `UnionFlagHasKV`, `UnionKVThreshold`, `UnionMaxCols`, `StampHeaderBytes`, `StampModeDirect`, `StampModeDictionary`, `MaxPointCols`, `MaxMaskSubfields`, `MaxMaskProjectMembers`, `MaskSubNone`, `MaskSubMissing`, `MaskSubConst`, `MaskSubDirectHole`, `SummaryMaxKeyBytes`, `SummaryMaxBytes`, `SummaryHeaderBytes`, `SummaryValidFlag`, `SummaryMaxSourceBytes`, `SummaryProbeBytes`, `KeptCodecSlack`, `KeptCodecSearchShift`, `KeptCodecMinRows`, `InplaceLongDictEntry`, `HoleAbsent`, `HoleContainer`
- Errors: `ErrCorrupt`, `ErrFull`, `ErrInvalidWrite`
- Types: `TemplateView`, `ShapeView`, `StripeShapeGeometry` (`HasOverflowRows`, `IsOverflow`, `RowShape`, `ShapeOrdinal`), `PointKind`, `PointValue`, `IntegerStreamFastDecoder` (`Prepare`, `DecodeBatch`), `IntegerGroupShapeWorkspace` (`Rows`), `IntegerGroupBatch`, `SummaryTermCodec`, `SummaryState` (`Resize`, `Reset`, `Invalidate`, `UpdateTerm`, `AddRow`), `ChangedStream`, `TokenSpan`, `ColumnSpan`, `UnionColumnLocator`, `UnionProjectionFieldSpec`, `ScanExtDeltaState` (`DecodeRestartStep`), `RowStamp` (`IsZero`, `Valid`), `StampView` (`Entries`, `At`, `ValidateEntries`), `UnionMember`, `UnionView` (`RowMask`, `ColAlways`, `BitAt`, `NextKey`, `DenseOrdinal`, `AppendValue`, `ValueLength`), `UnionKVView` (`CountAt`, `RowRange`), `UnionScratch` (`EncodeUnionObjects`, `ClearBorrowed`), `TypedIngestColKind`, `TypedIngestColumn` (`IsNull`), `TypedIngestEncoder` (`SetEnvelope`, `SetFloatFormatter`, `Reset`, `EncodeLeaf`, `FitLeaf`), `KeyIndex` (`BinarySearchKey`, `FirstRankFrom`, `SeekKey`, `FindKey`, `FindKeyPointScratch`, `FindRestartKey`, `FrontLowerBoundFast`, `FindAlphabetKeyFast`), `PointLookupScratch` (`Reset`, `VKL1`), `MaskSubfieldSpec`, `MaskProjectMember`, `MaskShapeTemplate` (`Parse`)
- Functions: `ValidOrderedIntegerFOR`, `IntegerFORValue`, `CanonicalInt64Value`, `CheckedIntegerAdd`, `ZigzagDecode`, `DeltaValue`, `ExactDeltaKind`, `IntegerStreamValue`, `Packed4MaxBelow`, `UnpackPacked4x32`, `UnpackPacked7x16`, `UnpackPacked10x32`, `UnpackFOR4x32`, `UnpackFOR8x32`, `UnpackFOR10x32`, `UnpackFOR16x32`, `PackedMaxBelow`, `ExactFront`, `ExactDict`, `Exact`, `AllZero`, `ValidateTemplateEnds`, `OpenShapeEntry`, `StreamAtHole`, `CountTwoBitShapePrefix`, `IntegerGroupScratchBytes`, `IntegerStreamRawAt`, `IntegerStreamAt`, `PrepareSingleShapeIntegerGroups`, `ResolveMultiShapeIntegerStreams`, `SupportsSingleShapeIntegerGroups`, `VisitSingleShapeIntegerGroups`, `VisitSingleShapeIntegerGroupsBatch`, `NextMultiShapeIntegerRow`, `VisitMultiShapeIntegerGroups`, `VisitMultiShapeIntegerGroupsBatch`, `IsSummaryScalarKind`, `WriteSummaryEntry`, `AppendPreparedSummaries`, `ValidateSummaries`, `SummaryAt`, `SummaryEntryAt`, `PrepareSummaryWiden`, `RewriteSummaries`, `IsCompactIntegerStream`, `ConservativeIntegerStreamBytes`, `ConservativeScalarReplacementPayload`, `ValidateScalarReplacementHole`, `MergeScratchCapacityBytes`, `ShouldKeepCodecs`, `HasSparseSingletons`, `KeptCodecSuits`, `KeepsColumn`, `OverwriteBits`, `FindDictionaryID`, `DecodeMergeColumn`, `DecodeMergeColumnVCC1`, `KeepIntegers`, `KeepDates`, `KeepDictionary`, `SpellDictionary`, `KeepFSST`, `EncodeStreamAs`, `FindCanonicalObjectMember`, `LocateUnionColumn`, `ProjectUnionColumnDense`, `ProjectUnionKVColumn`, `PrepareUnionProjectionColumns`, `ProjectCanonicalObjectField`, `ContiguousAlphabetBase`, `WriteCompactDate1900`, `WriteCompactDate12Fast`, `WriteCompactDate12Slow`, `WriteCanonicalUint6Fast`, `WriteCanonicalUint9Fast`, `WriteCanonicalIntFast`, `WriteCanonicalIntSlow`, `WriteFixedUint8Fast`, `WriteFixedUint9Fast`, `CompactBitMask`, `AffineNoPad`, `SafeBitOrdinalLimit`, `ScanBinarySearchExc16`, `ScanAppendPaddedUint`, `ScanReadBitsWord`, `PackCrossFDTable`, `DecodeAlphabet8`, `ReadAlphabetCode`, `CompareRowStamps`, `StampSectionCeiling`, `AppendStampSection`, `StampLayout`, `OpenStamps`, `StampSectionBytes`, `ScanAlphabetSIMD`, `ScanBlitSmall`, `ScanBlitLarge`, `ScanBlitBytes`, `ScanWriteFixedUint8`, `ScanWriteCanonicalUint6`, `ScanWriteCanonicalInt`, `ScanWriteCompactDate12`, `ScanReadBitsAt`, `ParseASCIIUint`, `UnescapeJSONStringInto`, `UnquoteUnionKey`, `SkipJSONWS`, `ScanJSONString`, `SkipJSONValue`, `ScanCanonicalObjectMembers`, `OpenUnionShape`, `ValidUnionStreamFlags`, `OpenUnionKVWithDict`, `ValidateUnionShape`, `AppendValueOrdinalVCC1`, `VCC1HoleLength`, `AppendStreamHoleWithOldRefs`, `AppendStreamHoleWithCoords`, `DecodeVCC1PointCell`, `AppendFastShortFloat`, `BuildTypedTemplate`, `AppendOrderedInt64Key`, `ReadFrontBlockHeadChecked`, `LookupMaskTemplateCache`, `ResolveTemplateSubfield`

---

## Package `vsb1`

Import path: `github.com/thesyncim/vibecodec/vsb1`

- Constants: `HeaderLen` (`128`), `TrailerLen` (`4`)
- Errors: `ErrCorrupt`
- Types: `PageRef`, `Identity`, `Sections`, `View` (`OpenVCS1Stats`), `MmapFile` (`Close`)
- Functions: `AppendInto`, `OpenInto`, `WriteFileAtomic`, `WriteFileAtomicVSB1`, `OpenMmap`

---

## Package `tablet`

Import path: `github.com/thesyncim/vibecodec/tablet`

- Common framing & identity:
  - Constants: `PageHeaderSize` (`64`), `PageTrailerSize` (`8`), `PageRefSize` (`32`), `DevelopmentFormatVersion` (`0`), `PhysicalPageQuantum` (`4096`), `MaxPhysicalPageSize` (`64 MiB`), `CommonPrimaryLeafNarrowBytes`, `CommonPrimaryLeafWideBytes`, `CommonPrimaryLeafMaxExtentBytes`, `CommonPrimaryLeafMaxKeyBytes`, `TabletLocalIdentityTabletBits` (`18`), `TabletLocalIdentityLocalBits` (`12`), `PrimaryBucketIDLimit`, and `Primary*LogicalID*` namespace bounds
  - Types: `PageKind`, `PageHeader`, `PageRef` (`FitsIn`), `BucketID`, `BucketZone`, `FrameHint`, `PageFetcher`
  - Functions: `InitPage`, `SealPage`, `OpenPage`, `CopyPageWithGeneration`, `DecodePageHeader`, `EncodePageRef`, `DecodePageRef`, `PageChecksum`, `KeyHashBytes`, `MakeTabletLocalIdentityBucket`, `SplitTabletLocalIdentityBucket`, `CommonPrimaryLeafLogicalID`
- `TabletAnchorMap` (`AMLAB000`):
  - Errors: `ErrTabletAnchorMapCorrupt`, `ErrTabletAnchorMapScratch`
  - Types: `TabletAnchorMapHeader`, `TabletAnchorMapAnchor`, `TabletAnchorMapEditOperation`, `TabletAnchorMapEdit`, `TabletAnchorMapRoute`, `TabletAnchorMapView` (`Header`, `FenceCount`, `BucketCount`, `PersistentBytes`, `BytesPerAnchor`, `Route`, `RouteHashed`, `LowerBound`, `FenceAt`, `ApplyBatch`), `TabletAnchorMapCursor` (`Bucket`, `Ordinal`, `Next`)
  - Functions: `EncodeTabletAnchorMap`, `OpenTabletAnchorMap`, `AdmittedTabletAnchorMap`, `ShortestTabletAnchorMapFence`, `ComposeTabletAnchorBucketID`, `SplitTabletAnchorBucketID`
- `SegmentedTabletRouter` (`STRROOT0` + `PagePrimaryAnchor`):
  - Errors: `ErrSegmentedTabletRouterCorrupt`, `ErrSegmentedTabletRouterNoSpace`, `ErrSegmentedTabletRouterNotFound`
  - Types: `SegmentedTabletRouterHeader`, `SegmentedTabletRouterLeaf`, `SegmentedTabletRouterRoute`, `SegmentedTabletRouterView` (`Route`, `RouteHashed`, `ResolveBucketID`, `LowerBound`, `RewriteHandle`, `SplitAnchorPage`), `SegmentedTabletRouterCursor`, `TabletLayout` (`PageCount`, `Encode`), `TabletFencePages` (`Plan`, `Add`, `Fits`), `*Result`
  - Functions: `PlanTabletLayout`, `PlanSegmentedTabletRouterAnchors`, `TabletFitsCuts`, `EncodeSegmentedTabletRouter`, `OpenSegmentedTabletRouter`, `SegmentedTabletRouterLeafLogicalID`, `SegmentedTabletRouterAnchorLogicalID`, `SegmentedTabletRouterIsDynamicLogicalID`
- `GlobalTabletCatalog`:
  - Errors: `ErrGlobalTabletCatalogCorrupt`, `ErrGlobalTabletCatalogNoSpace`
  - Types: `GlobalTabletCatalogNodeLevel`, `GlobalTabletCatalogNodeHeader`, `GlobalTabletCatalogNodeEntry`, `GlobalTabletCatalogNodeView` (`Level`, `ChildLevel`, `PageID`, `Header`, `Count`, `Route`, `RouteAt`, `LowerBound`, `RewriteHandle`, `RewriteHandleSameGeneration`, `RewriteHandles`, `InsertChild`, `InsertChildReplacing`, `SplitInsertChildReplacing`, `PromoteRootInsertChildReplacing`), `GlobalTabletCatalogNodeCursor`, `GlobalTabletCatalogNodeRoute`, `GlobalTabletCatalogNodeHandleRewrite`, `GlobalTabletCatalogNodeSplitResult`, `GlobalTabletCatalogRootPromotion`, `GlobalTabletCatalogLocatorState`, `GlobalTabletCatalogLocatorEntry`, `GlobalTabletCatalogLocatorView` (`Resolve`), `GlobalTabletCatalogTabletRootView` (`LocatorRef`, `TabletID`, `AnchorCount`, `AnchorAt`, `RouteAnchor`, `RewriteHandle`, `RewriteHandleSameGeneration`, `RewriteAnchorHandles`, `RewriteAnchorRefs`, `PlanLeafSplit`, `InsertSplitLeaf`, `PlanLeafPartition`, `InsertLeafPartition`, `RemoveLeaf`), `GlobalTabletCatalogAnchorRoute`, `GlobalTabletCatalogAnchorHandleRewrite`, `GlobalTabletCatalogAnchorRefRewrite`, `GlobalTabletCatalogAnchorView` (`RouteHashed`, `LowerBound`, `Count`, `RouteAt`, `AppendFenceAt`, `FenceAt`, `ResolveBucket`), `GlobalTabletCatalogLeafSplitPlan`, `GlobalTabletCatalogLeafPartitionPlan`, `GlobalTabletCatalogCatalogBounds`, `GlobalTabletCatalogBounds` (`Valid`, `Contains`, `Extends`)
  - Functions: `GlobalTabletCatalogAnchorLogicalID`, `GlobalTabletCatalogTabletRootLogicalID`, `GlobalTabletCatalogLocatorLogicalID`, `GlobalTabletCatalogCatalogLeafLogicalID`, `GlobalTabletCatalogCatalogBranchLogicalID`, `GlobalTabletCatalogWorstCaseFanout`, `GlobalTabletCatalogCatalogGeometry`, `PrimaryCatalogRootExtent`, `BuildGlobalTabletCatalogLocatorEntries`, `BuildGlobalTabletCatalogLocatorEntriesInto`, `EncodeGlobalTabletCatalogLocator`, `EncodeGlobalTabletCatalogLocatorPage`, `OpenGlobalTabletCatalogLocator`, `ValidateGlobalTabletCatalogLocatorLoaded`, `EncodeGlobalTabletCatalogTabletRoot`, `OpenGlobalTabletCatalogTabletRoot`, `ValidateGlobalTabletCatalogTabletRootLoaded`, `AdmittedGlobalTabletCatalogTabletRoot`, `AdmittedCachedGlobalTabletCatalogTabletRoot`, `ValidateGlobalTabletCatalogAnchor`, `ValidateGlobalTabletCatalogAnchorLoaded`, `OpenGlobalTabletCatalogAnchor`, `AdmittedGlobalTabletCatalogAnchor`, `EncodeGlobalTabletCatalogNode`, `OpenGlobalTabletCatalogNode`, `ValidateGlobalTabletCatalogNodeLoaded`, `AdmittedGlobalTabletCatalogNode`, `AdmittedCachedGlobalTabletCatalogNode`, `GlobalTabletCatalogNextNodeIDs`
- `ResidentPrimaryRouter`:
  - Types: `ResidentPrimaryRouter` (`Route`, `RouteAtRank`, `ResolveBucketID`, `ResolveBucketFloor`, `CopyTabletLocalIDs`, `Floor`, `Generation`, `BoundsGeneration`, `TabletPrivateSince`, `PreviousTabletRouter`, `RotateTabletRouter`, `NextTabletID`, `AdvanceGeneration`, `MarkEmpty`, `ClearEmpty`, `Hint`, `Len`, `ResidentBytes`, `SplitLeafPartitionAllocationUpperBound`, `BuildDuration`, `BuildRankView`, `BuildRankViewInto`, `PrepareTabletUpdates`, `PrepareTabletRange`, `CanUpdateLeaf`, `UpdateLeaf`, `SplitLeaf`, `SplitLeaves`, `SplitLeafPartition`, `RemoveLeaf`, `ReplaceTablets`), `ResidentPrimaryRoute` (`Rank`, `FrameHint`), `ResidentPrimaryRankView` (`Len`, `RouteAtRank`), `ResidentPrimaryLeafSplit`, `ResidentPrimaryTabletReplacement`, `TabletUpdates` (`Publish`)
  - Functions: `BuildResidentPrimaryRouter`

---

## Package `columnarleaf`

Import path: `github.com/thesyncim/vibecodec/columnarleaf`

- Constants: `ColumnarPrimaryLeafMaxRows`, `ColumnarPrimaryLeafMaxPayload`, `ColumnarWideLeafMaxRows`, `ColumnarWideMaxStripeBytes`, `ColumnarWideSkipMagic` (`"WSK1"`), `ColumnarWideSkipVersion` (`1`), `ColumnarWideSkipMaxBoundBytes` (`64`), `ColumnarWideSkipMaxInlineVTT1BytesPerCol` (`8 << 10`), `ColumnarWideSkipMaxTotalBytes` (`56 << 10`), plus re-exported `tablet` framing constants (`PageHeaderSize`, `PageTrailerSize`, `PageRefSize`, `PhysicalPageQuantum`, `MaxPhysicalPageSize`, `CommonPrimaryLeafNarrowBytes`, `CommonPrimaryLeafMaxExtentBytes`, `CommonPrimaryLeafMaxKeyBytes`, `PrimaryFirstDynamicLogicalID`, `PagePrimaryLeaf`, `PageOverflow`)
- Errors: `ErrInvalidWrite`, `ErrCommonPrimaryLeafCorrupt`, `ErrCommonPrimaryLeafFull`
- Types: `PageHeader`, `PageRef`, `PageKind`, `BucketID` (re-exported from `tablet`), `CommonPrimaryLeafBounds`, `CommonPrimaryLeafHeader`, `ColumnarPrimaryLeafBuilder` (`Size`, `ResetScratch`), `ColumnarPrimaryLeafView` (`Header`, `Len`, `NumCols`, `IsWide`, `HasStripeOverflow`, `HasKeysOverflow`, `StripeOverflowHead`, `StripeTotalBytes`, `KeyOverflowHead`, `KeyBlockTotalBytes`, `ExtLastKey`, `InlineStripe`, `FirstKey`, `FindKey`, `AppendKey`, `DecodeKeysInto`, `DecodeProjectedInto`, `DecodeRowProjectedInto`, `DecodeInto`, `MatchesSchema`, `EncodeAppended`), `ColumnarWideLeafBuilder` (`Reset`), `ColumnarWideLeafView` (`Leaf`, `Rows`, `Cols`, `SkipMeta`, `LastKey`), `columnbatch.WideSkipView` returned by `SkipMeta`
- Functions: `CommonPrimaryLeafLogicalID`, `InitPage`, `SealPage`, `OpenPage`, `IsColumnarPrimaryLeafPage`, `ColumnarPrimaryLeafExtentClass`, `BuildColumnarPrimaryLeafPayload`, `EncodeBestColumnarPrimaryLeaf`, `OpenColumnarPrimaryLeaf`, `ValidateColumnarPrimaryLeafLoaded`, `AdmittedCachedColumnarPrimaryLeaf`, `WideKeys`, `ColumnarPrimaryLeafView.OrdinalBase`, `RestampColumnarPrimaryLeafPage`, `EncodeColumnarKeyBlockInto`, `BuildColumnarWideLeafInline`, `BuildColumnarWideLeafExternal`, `OpenColumnarWideLeafView`, `AdmittedCachedColumnarWideLeaf`, `BuildColumnarWideSkipMetaInto`, `StripColumnarWideSkipVTT1Into`, `OpenWideBlockSkipView`

---

## Package `topk`

Import path: `github.com/thesyncim/vibecodec/topk`

- Errors: `ErrTopKInvalidZoneMap`, `ErrTopKUnsupportedKind`, `ErrTopKInvalidPayload`
- Types: `OrderSpec` (`Desc`, `NullsLast`, `TieBreakAsc`), `BlockZoneMap`, `ZoneMapIndex`, `TopKStats` (`SkipRate`), `TopKResultRow`, `DynamicTopKScanner` (`Scan`, `ScanInt64`, `ScanFloat64`, `ScanDictText`, `ScanAndMaterialize`)
- Functions: `DefaultRecencyOrder`, `BuildZoneMapIndex`, `BuildZoneMapIndexInto`

### Compact encoder lifetimes

Keep one writer per scratch. Consume each winning encoding with
`AppendBinary` before the next trial or `compactstream.Scratch.ClearBorrowed`.
Call `compactprimary.UnionScratch.ClearBorrowed` after the last union encode,
including a failed attempt. Both detach input rows, hints and dictionaries
while retaining owned capacity. Bytes emitted into caller storage stay valid.

`Scratch.FinishDictionary` consumes one successful `MeasureDictionary`
or `MeasureDictionaryWithLimit` result. Pass the original, unmodified
values once. The result borrows the input spellings and the packed ID
prefix of the measurement storage. Emit it before the next measurement,
scratch reuse or release of the rows. Discard an unsuccessful measurement.

Reset `VCCShapeScratch` at each shape boundary. Visit holes in order and
emit each winning trial before starting the next. The workspace owns
decoded scalar values for independent bases. A dependent dictionary still
borrows the original spellings. Reset releases the bases and retains bounded
scalar capacity for the next shape.

## `templatepage` (`VTP1` Pattern-Template Page Format)

- Constants: `Magic` (`"VTP1"`), `FormatVersion` (`1`), `HeaderSize` (`24`), `TemplateEntrySize` (`8`), `PartDescSize` (`20`), `MaxTemplates` (`16`), `MaxParts` (`32`), `MaxPageRows` (`65536`), `MaxPageBytes` (`16 << 20`), `MaxDictEntries` (`2048`), `MaxDictBytes` (`65535`), `MaxLiteralLen` (`65535`), `MaxDigitWidth` (`20`), `DefaultProbeRows` (`24`).
- Part kinds (`PartKind`): `PartUint` (bit-packed unsigned integer; `Param > 0` fixed zero-padded width, `Param == 0` canonical decimal), `PartInt` (bit-packed signed canonical `int64`), `PartDict` (strictly sorted short dictionary + `bp128` codes), `PartHex` (fixed-length uniform-case nibble-packed hex; `UpperHex()`), `PartRaw` (fixed or variable inline raw bytes).
- Errors: `ErrCorrupt`, `ErrBounds`, `ErrNoTemplate`, `ErrInvalidPredicate`, `ErrInvalidUpdate`.
- Encoding: `Options{BaselineBytes, StreamSlackBytes}`, `EncodeScratch` (`Reset`, `ClearBorrowed`, `RetainedBytes`), `Encode(rows, nulls, opts)`, `EncodeInto(dst, rows, nulls, opts)`, `EncodeIntoWithScratch(dst, rows, nulls, opts, sc)` (0 B/op, 0 allocs/op warm), `EncodeIfSmaller(dst, rows, nulls, baselineBytes)`, `EncodeIfSmallerWithScratch(dst, rows, nulls, baselineBytes, sc)` (0 B/op, 0 allocs/op warm). Strictly size-gated against `BaselineBytes` (or uncompressed raw baseline). Returned pages never retain references into `sc` or `rows`.
- Validation & view: `Validate(src)`, `Open(src)`, `OpenInto(dst, src)` (0 B/op, 0 allocs/op, non-escaping `dst` via offset metadata), `Page` (`Bytes`, `RowCount`, `NonNullCount`, `NullCount`, `TemplateCount`, `IDBitWidth`, `OrigBaselineBytes`, `InitEncodedBytes`, `SavingsBytes`, `GrowthBytes`, `NeedsReencode`, `TemplateAt`, `IsNull`), `Template.Split(s, out)`.
- Decoding: `(*Page).RowLen(row)`, `(*Page).AppendRow(row, dst)`, `(*Page).DecodeRow(row, dst)`, `(*Page).DecodeAll(dst)`, `(*Page).DecodeAllInto(arena, dst)` (0 B/op, 0 allocs/op warm).
- Part-level filter pushdown: `BitsetWords(n)`, `PredOp` (`PredEq`, `PredIn`, `PredLike`, `PredLT`, `PredLE`, `PredGT`, `PredGE`, `PredAnd`, `PredOr`), `Predicate` constructors (`Eq`, `EqString`, `In`, `Like`, `LT`, `LE`, `GT`, `GE`, `And`, `Or`), `FilterScratch`, `(*Page).EvalPredicate(pred, dst, sc) (exact bool, err error)`, `(*Page).EvalPredicateRows(pred, dst, sc) ([]uint32, bool, error)`. When `exact == true`, matches are bit-identical to decoded string evaluation; when `exact == false`, matches form a conservative superset (0 false negatives).
- Partial in-place updates: `RowUpdate{Row, IsNull, Value}`, `UpdateResult{Page, NeedsReencode, ChangedParts, ReusedParts, InPlace}`, `UpdateScratch` (`Reset`), `UpdateRows(src, updates)`, `UpdateRowsInto(dst, src, updates, sc)` (0 B/op, 0 allocs/op warm). Reuses unchanged part streams verbatim, patches fixed-size edits via `crc32cpatch.PatchBytes`, and sets `NeedsReencode = true` once cumulative growth exceeds 75% of original savings (`growth*4 > saved*3`). `dst` must not overlap `src`, `src` is never mutated, and `UpdateResult.Page` never retains references into `sc` or `src`.
