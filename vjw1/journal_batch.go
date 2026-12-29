package vjw1

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
)

// WireKindFor maps a logical batch kind (Batch or DeltaBatch) to its VJW1
// compressed wire kind.
func WireKindFor(logicalKind uint16) (uint16, bool) {
	switch logicalKind {
	case RecordKindBatch:
		return RecordKindCompressedBatch, true
	case RecordKindDeltaBatch:
		return RecordKindCompressedDeltaBatch, true
	default:
		return 0, false
	}
}

// LogicalKindFor maps a VJW1 compressed wire kind back to its logical batch kind.
func LogicalKindFor(wireKind uint16) (uint16, bool) {
	switch wireKind {
	case RecordKindCompressedBatch:
		return RecordKindBatch, true
	case RecordKindCompressedDeltaBatch:
		return RecordKindDeltaBatch, true
	default:
		return 0, false
	}
}

// BatchEntryKindAllowed reports whether entryKind is permitted inside recordKind.
func BatchEntryKindAllowed(recordKind, entryKind uint16) bool {
	if recordKind != RecordKindBatch && recordKind != RecordKindDeltaBatch && recordKind != RecordKindConditionalBatch {
		return false
	}
	return entryKind == RecordKindPut ||
		entryKind == RecordKindDelete ||
		entryKind == RecordKindStampedPut ||
		(recordKind != RecordKindConditionalBatch && entryKind == RecordKindFieldDelta)
}

// BatchEntryWellFormed checks the value grammar required by kind.
func BatchEntryWellFormed(kind uint16, value []byte) bool {
	switch kind {
	case RecordKindStampedPut:
		_, _, ok := DecodeStampedValue(value)
		return ok
	case RecordKindFieldDelta:
		_, _, _, ok := DecodeFieldDeltaValue(value)
		return ok
	default:
		return true
	}
}

func batchEntryArenaFits(entryCount uint64) bool {
	_, ok := checkedMul(entryCount, batchEntrySizeBytes, uint64(math.MaxInt))
	return ok
}

func checkedBatchBodyAdd(body, keyLen, valueLen uint64) (uint64, bool) {
	const wireLimit = uint64(^uint32(0))
	if keyLen == 0 || keyLen > wireLimit || valueLen > wireLimit {
		return 0, false
	}
	next, ok := checkedAdd(body, BatchEntryHeaderSize, wireLimit)
	if ok {
		next, ok = checkedAdd(next, keyLen, wireLimit)
	}
	if ok {
		next, ok = checkedAdd(next, valueLen, wireLimit)
	}
	return next, ok
}

func checkedBatchEntriesAndBodyLen(recordKind uint16, entries []BatchEntry) (uint64, bool) {
	if len(entries) == 0 || uint64(len(entries)) > uint64(^uint32(0)) ||
		(recordKind != RecordKindBatch && recordKind != RecordKindDeltaBatch && recordKind != RecordKindConditionalBatch) {
		return 0, false
	}
	var body uint64
	var prevKey []byte
	for i := range entries {
		e := entries[i]
		if !BatchEntryKindAllowed(recordKind, e.Kind) || !BatchEntryWellFormed(e.Kind, e.Value) ||
			(recordKind != RecordKindDeltaBatch && i != 0 && bytes.Compare(prevKey, e.Key) >= 0) {
			return 0, false
		}
		prevKey = e.Key
		var ok bool
		if body, ok = checkedBatchBodyAdd(body, uint64(len(e.Key)), uint64(len(e.Value))); !ok {
			return 0, false
		}
	}
	return body, true
}

func checkedBatchPaddedForBody(sectorSize uint32, body uint64) (int, bool) {
	raw, ok := checkedAdd(RecordPrefixSize+RecordTrailerSize, body, uint64(math.MaxInt))
	if !ok {
		return 0, false
	}
	return CheckedPadRaw(sectorSize, raw)
}

// BatchPlan is an opaque, allocation-free validated sizing layout for one batch record.
type BatchPlan struct {
	recordKind uint16
	sectorSize uint32
	entryCount int
	bodyLen    uint64
	padded     int
}

// PaddedSize returns the exact sector-padded byte cost of the prepared batch.
func (p BatchPlan) PaddedSize() int { return p.padded }

// BodyLen returns the unpadded framed body byte length (excluding prefix/trailer).
func (p BatchPlan) BodyLen() uint64 { return p.bodyLen }

// ValidFor reports whether p matches sectorSize and entryCount.
func (p BatchPlan) ValidFor(sectorSize uint32, entryCount int) bool {
	if (p.recordKind != RecordKindBatch && p.recordKind != RecordKindDeltaBatch && p.recordKind != RecordKindConditionalBatch) ||
		p.sectorSize != sectorSize || p.entryCount != entryCount || p.entryCount <= 0 ||
		p.bodyLen > uint64(^uint32(0)) || p.padded <= 0 {
		return false
	}
	padded, ok := checkedBatchPaddedForBody(p.sectorSize, p.bodyLen)
	return ok && padded == p.padded
}

// ValidForKind reports whether p matches recordKind, sectorSize, and entryCount.
func (p BatchPlan) ValidForKind(recordKind uint16, sectorSize uint32, entryCount int) bool {
	return p.recordKind == recordKind && p.ValidFor(sectorSize, entryCount)
}

// PrepareBatch validates and sizes one atomic batch without allocating.
func PrepareBatch(sectorSize uint32, entries []BatchEntry) (BatchPlan, bool) {
	return PrepareBatchForKind(RecordKindBatch, sectorSize, entries)
}

// PrepareDeltaBatch validates and sizes one delta batch without allocating.
func PrepareDeltaBatch(sectorSize uint32, entries []BatchEntry) (BatchPlan, bool) {
	return PrepareBatchForKind(RecordKindDeltaBatch, sectorSize, entries)
}

// PrepareConditionalBatch validates and sizes one conditional batch without allocating.
func PrepareConditionalBatch(sectorSize uint32, entries []BatchEntry) (BatchPlan, bool) {
	return PrepareBatchForKind(RecordKindConditionalBatch, sectorSize, entries)
}

// PrepareBatchForKind validates and sizes a batch for recordKind without allocating.
func PrepareBatchForKind(recordKind uint16, sectorSize uint32, entries []BatchEntry) (BatchPlan, bool) {
	body, ok := checkedBatchEntriesAndBodyLen(recordKind, entries)
	if !ok {
		return BatchPlan{}, false
	}
	if recordKind == RecordKindConditionalBatch {
		if body, ok = checkedAdd(ConditionalHeaderSize, body, uint64(^uint32(0))); !ok {
			return BatchPlan{}, false
		}
	}
	padded, ok := checkedBatchPaddedForBody(sectorSize, body)
	if !ok {
		return BatchPlan{}, false
	}
	return BatchPlan{recordKind: recordKind, sectorSize: sectorSize, entryCount: len(entries), bodyLen: body, padded: padded}, true
}

// BatchRecordPaddedSize returns the padded size of an atomic batch, or math.MaxInt on invalid input.
func BatchRecordPaddedSize(sectorSize uint32, entries []BatchEntry) int {
	plan, ok := PrepareBatch(sectorSize, entries)
	if !ok {
		return math.MaxInt
	}
	return plan.padded
}

// ConditionalBatchRecordPaddedSize returns the padded size of a conditional batch, or math.MaxInt.
func ConditionalBatchRecordPaddedSize(sectorSize uint32, entries []BatchEntry) int {
	plan, ok := PrepareConditionalBatch(sectorSize, entries)
	if !ok {
		return math.MaxInt
	}
	return plan.padded
}

// BatchRecordPaddedSizeForPayload returns the exact padded size for entryCount
// entries whose combined key and value bytes equal totalPayloadBytes.
func BatchRecordPaddedSizeForPayload(sectorSize uint32, entryCount, totalPayloadBytes int) int {
	if entryCount <= 0 || totalPayloadBytes < 0 || uint64(entryCount) > uint64(^uint32(0)) {
		return math.MaxInt
	}
	const wireLimit = uint64(^uint32(0))
	body, ok := checkedMul(uint64(entryCount), BatchEntryHeaderSize, wireLimit)
	if ok {
		body, ok = checkedAdd(body, uint64(totalPayloadBytes), wireLimit)
	}
	if !ok {
		return math.MaxInt
	}
	padded, ok := checkedBatchPaddedForBody(sectorSize, body)
	if !ok {
		return math.MaxInt
	}
	return padded
}

// EncodeBatchEntries encodes entries into buf[cursor:bodyEnd], re-validating invariants.
func EncodeBatchEntries(buf []byte, cursor, bodyEnd uint64, recordKind uint16, entries []BatchEntry) (uint64, error) {
	var prevKey []byte
	for i := range entries {
		entry := entries[i]
		if !BatchEntryKindAllowed(recordKind, entry.Kind) || !BatchEntryWellFormed(entry.Kind, entry.Value) {
			return 0, fmt.Errorf("%w: batch plan", ErrInvalidWrite)
		}
		if len(entry.Key) == 0 || uint64(len(entry.Key)) > uint64(^uint32(0)) || uint64(len(entry.Value)) > uint64(^uint32(0)) {
			return 0, fmt.Errorf("%w: batch entry key or value length", ErrInvalidWrite)
		}
		if recordKind != RecordKindDeltaBatch && i != 0 && bytes.Compare(prevKey, entry.Key) >= 0 {
			return 0, fmt.Errorf("%w: batch plan", ErrInvalidWrite)
		}
		prevKey = entry.Key
		if cursor+BatchEntryHeaderSize+uint64(len(entry.Key))+uint64(len(entry.Value)) > bodyEnd {
			return 0, fmt.Errorf("%w: batch plan no longer matches entries", ErrInvalidWrite)
		}
		eh := buf[cursor : cursor+BatchEntryHeaderSize]
		_ = eh[11]
		binary.LittleEndian.PutUint16(eh[0:2], entry.Kind)
		eh[2], eh[3] = 0, 0
		binary.LittleEndian.PutUint32(eh[4:8], uint32(len(entry.Key)))
		binary.LittleEndian.PutUint32(eh[8:12], uint32(len(entry.Value)))
		cursor += BatchEntryHeaderSize
		cursor += uint64(copy(buf[cursor:], entry.Key))
		cursor += uint64(copy(buf[cursor:], entry.Value))
	}
	if cursor != bodyEnd {
		return 0, fmt.Errorf("%w: batch plan no longer matches entries", ErrInvalidWrite)
	}
	return cursor, nil
}

// EncodeBatchFrame writes a sector-padded batch, delta-batch, or conditional-batch
// VRED record into dst according to plan.
func EncodeBatchFrame(dst []byte, sectorSize uint32, rec Record, plan BatchPlan, withConditional bool) (int, error) {
	if rec.Sequence == 0 || rec.Generation == 0 {
		return 0, fmt.Errorf("%w: zero sequence or generation", ErrInvalidWrite)
	}
	if withConditional && !rec.Conditional.Valid() {
		return 0, fmt.Errorf("%w: conditional header", ErrInvalidWrite)
	}
	if !withConditional && rec.Kind == RecordKindDeltaBatch && rec.Generation < uint64(len(rec.Entries)) {
		return 0, fmt.Errorf("%w: delta batch generation range", ErrInvalidWrite)
	}
	if !plan.ValidForKind(rec.Kind, sectorSize, len(rec.Entries)) {
		return 0, fmt.Errorf("%w: batch plan", ErrInvalidWrite)
	}
	if len(dst) < plan.padded {
		return 0, fmt.Errorf("%w: batch record buffer has %d bytes, need %d", ErrInvalidWrite, len(dst), plan.padded)
	}
	buf := dst[:plan.padded]
	WriteRecordPrefix(buf, rec.Kind, rec.Sequence, rec.Generation, uint32(len(rec.Entries)), uint32(plan.bodyLen))
	cursor := uint64(RecordPrefixSize)
	bodyEnd := cursor + plan.bodyLen
	if withConditional {
		headerEnd := cursor + ConditionalHeaderSize
		if headerEnd > bodyEnd {
			return 0, fmt.Errorf("%w: conditional batch plan", ErrInvalidWrite)
		}
		EncodeConditionalHeader(buf[cursor:headerEnd], rec.Conditional)
		cursor = headerEnd
	}
	cursor, err := EncodeBatchEntries(buf, cursor, bodyEnd, rec.Kind, rec.Entries)
	if err != nil {
		return 0, err
	}
	WriteRecordTrailer(buf, int(cursor), rec.Generation, Checksum(buf[:cursor]))
	return plan.padded, nil
}

// ScanBatchEntries validates and optionally materializes entryCount batch entries
// inside src[cursor:bodyEnd].
func ScanBatchEntries(src []byte, cursor, bodyEnd uint64, entryCount uint32, recordKind uint16, scratch []BatchEntry, discard bool) ([]BatchEntry, error) {
	entries := scratch[:0]
	if !discard && uint64(cap(entries)) < uint64(entryCount) {
		entries = make([]BatchEntry, 0, entryCount)
	}
	var previous []byte
	for i := uint32(0); i < entryCount; i++ {
		if cursor+BatchEntryHeaderSize > bodyEnd {
			return nil, semanticError("checksum-valid batch entry header overruns")
		}
		eh := src[cursor : cursor+BatchEntryHeaderSize]
		_ = eh[11]
		entryKind := binary.LittleEndian.Uint16(eh[0:2])
		if binary.LittleEndian.Uint16(eh[2:4]) != 0 || !BatchEntryKindAllowed(recordKind, entryKind) {
			return nil, semanticError("checksum-valid batch entry kind or reserved")
		}
		keyLen, valueLen := uint64(binary.LittleEndian.Uint32(eh[4:8])), uint64(binary.LittleEndian.Uint32(eh[8:12]))
		if keyLen == 0 {
			return nil, semanticError("checksum-valid batch entry key length")
		}
		keyStart := cursor + BatchEntryHeaderSize
		valueStart := keyStart + keyLen
		entryEnd := valueStart + valueLen
		if entryEnd > bodyEnd {
			return nil, semanticError("checksum-valid batch entry overruns body")
		}
		if !BatchEntryWellFormed(entryKind, src[valueStart:entryEnd]) {
			return nil, semanticError("checksum-valid stamped batch entry value")
		}
		key := src[keyStart:valueStart]
		if recordKind != RecordKindDeltaBatch && i > 0 && bytes.Compare(previous, key) >= 0 {
			return nil, semanticError("batch entries are not in canonical unique-key order")
		}
		previous = key
		if !discard {
			entries = append(entries, BatchEntry{Kind: entryKind, Key: key, Value: src[valueStart:entryEnd]})
		}
		cursor = entryEnd
	}
	if cursor != bodyEnd {
		return nil, semanticError("checksum-valid batch body length mismatch")
	}
	return entries, nil
}

// DecodeBatchFrame validates and decodes a VRED batch, delta-batch, or conditional-batch frame.
func DecodeBatchFrame(src []byte, sectorSize uint32, expectedSequence uint64, recordKind uint16, scratch []BatchEntry, discard, withConditional bool) (Record, int, error) {
	label := "batch"
	if withConditional {
		label = "conditional batch"
	}
	sequence := binary.LittleEndian.Uint64(src[8:16])
	generation := binary.LittleEndian.Uint64(src[16:24])
	entryCount := binary.LittleEndian.Uint32(src[24:28])
	bodyLen := binary.LittleEndian.Uint32(src[28:32])
	if sequence != expectedSequence && sequence != 0 {
		return Record{}, 0, tailError(label + " sequence")
	}
	bodyEnd := uint64(RecordPrefixSize) + uint64(bodyLen)
	if bodyEnd+RecordTrailerSize > uint64(len(src)) {
		return Record{}, 0, tailError(label + " length overruns region")
	}
	if !CRC32CTrailerValidAt(src, bodyEnd) {
		if StandaloneLayoutAuthenticated(src) {
			return Record{}, 0, semanticError(label + " kind authenticates standalone layout")
		}
		return Record{}, 0, tailError(label + " checksum")
	}
	if sequence == 0 || generation == 0 || entryCount == 0 || binary.LittleEndian.Uint16(src[6:8]) != 0 ||
		(withConditional && uint64(bodyLen) < ConditionalHeaderSize) {
		return Record{}, 0, semanticError("checksum-valid " + label + " framing")
	}
	var conditional ConditionalHeader
	entryStart, entriesBody := uint64(RecordPrefixSize), uint64(bodyLen)
	if withConditional {
		var ok bool
		if conditional, ok = DecodeConditionalHeader(src[entryStart : entryStart+ConditionalHeaderSize]); !ok {
			return Record{}, 0, semanticError("checksum-valid conditional header")
		}
		entryStart += ConditionalHeaderSize
		entriesBody -= ConditionalHeaderSize
	}
	if uint64(entryCount) > entriesBody/(BatchEntryHeaderSize+1) || uint64(entryCount) > uint64(math.MaxInt) {
		return Record{}, 0, semanticError("checksum-valid " + label + " entry count overruns body")
	}
	if !batchEntryArenaFits(uint64(entryCount)) {
		return Record{}, 0, semanticError("checksum-valid " + label + " entry arena overflows address space")
	}
	entries, err := ScanBatchEntries(src, entryStart, bodyEnd, entryCount, recordKind, scratch, discard)
	if err != nil {
		return Record{}, 0, err
	}
	if recordKind == RecordKindDeltaBatch && generation < uint64(entryCount) {
		return Record{}, 0, semanticError("checksum-valid delta batch generation range")
	}
	padded, ok := CheckedPadRaw(sectorSize, bodyEnd+RecordTrailerSize)
	if !ok {
		return Record{}, 0, semanticError("checksum-valid padded " + label + " length")
	}
	return Record{Sequence: sequence, Generation: generation, Kind: recordKind, Entries: entries, Conditional: conditional}, padded, nil
}

// EncodeCompressedBatchRecordInto validates, front-codes, LZ4-compresses, frames,
// and CRC-32C-seals a VJW1 batch or delta-batch VRED record directly into dst.
// Returns ok=false when compression does not strictly reduce the padded size
// below uncompressedPadded or when any entry fails validation.
func EncodeCompressedBatchRecordInto(
	dst []byte,
	sectorSize uint32,
	wireKind uint16,
	sequence, generation uint64,
	entries []BatchEntry,
	uncompressedPadded int,
	sc *Scratch,
) (compressedPadded int, ok bool) {
	logicalKind, kindOK := LogicalKindFor(wireKind)
	if !kindOK || len(entries) == 0 ||
		uncompressedPadded <= int(sectorSize) ||
		uncompressedPadded < MinCompressBytes ||
		len(dst) < uncompressedPadded {
		return 0, false
	}
	maxUsefulComp := uncompressedPadded - int(sectorSize) - RecordPrefixSize - RecordTrailerSize - BatchHeaderSize
	if maxUsefulComp <= 0 {
		return 0, false
	}
	if sc == nil {
		sc = &Scratch{}
	}
	var prevKey []byte
	for i := range entries {
		e := entries[i]
		if len(e.Key) == 0 || e.Kind > 255 ||
			!BatchEntryKindAllowed(logicalKind, e.Kind) ||
			!BatchEntryWellFormed(e.Kind, e.Value) {
			return 0, false
		}
		if logicalKind != RecordKindDeltaBatch && i > 0 && bytes.Compare(prevKey, e.Key) >= 0 {
			return 0, false
		}
		prevKey = e.Key
	}
	// Convert BatchEntry slice to Entry slice in-place without extra allocs by encoding directly.
	raw := sc.Raw[:0]
	var arenaLen uint64
	prevKey = nil
	for i := range entries {
		e := entries[i]
		shared := 0
		if i > 0 {
			shared = vjwCommonPrefix(prevKey, e.Key)
		}
		suffix := e.Key[shared:]
		if shared > 0 {
			var addOK bool
			if arenaLen, addOK = checkedAdd(arenaLen, uint64(len(e.Key)), MaxCapacityBytes); !addOK {
				return 0, false
			}
		}
		raw = append(raw, byte(e.Kind))
		raw = appendVJWVarint(raw, uint64(shared))
		raw = appendVJWVarint(raw, uint64(len(suffix)))
		raw = appendVJWVarint(raw, uint64(len(e.Value)))
		raw = append(raw, suffix...)
		raw = append(raw, e.Value...)
		if uint64(len(raw)) > MaxCapacityBytes {
			return 0, false
		}
		prevKey = e.Key
	}
	sc.Raw = raw
	rawLen := len(raw)
	if rawLen <= BatchHeaderSize {
		return 0, false
	}
	compStart := RecordPrefixSize + BatchHeaderSize
	compressor := getCompressor()
	n, err := compressor.CompressBlock(raw, dst[compStart:compStart+maxUsefulComp])
	putCompressor(compressor)
	if err != nil || n <= 0 || n >= rawLen || n > maxUsefulComp {
		return 0, false
	}
	bodyLen := BatchHeaderSize + n
	bodyEnd := RecordPrefixSize + bodyLen
	padded, padOK := CheckedPadRaw(sectorSize, uint64(bodyEnd)+uint64(RecordTrailerSize))
	if !padOK || padded >= uncompressedPadded {
		return 0, false
	}
	buf := dst[:padded]
	WriteRecordPrefix(buf, wireKind, sequence, generation, uint32(len(entries)), uint32(bodyLen))
	vh := buf[RecordPrefixSize : RecordPrefixSize+BatchHeaderSize]
	_ = vh[15]
	binary.LittleEndian.PutUint32(vh[0:4], vjwBatchMagic)
	binary.LittleEndian.PutUint32(vh[4:8], uint32(rawLen))
	binary.LittleEndian.PutUint32(vh[8:12], uint32(arenaLen))
	binary.LittleEndian.PutUint32(vh[12:16], 0)
	WriteRecordTrailer(buf, bodyEnd, generation, Checksum(buf[:bodyEnd]))
	return padded, true
}

// DecodeCompressedBatchRecord validates and decodes one VJW1 compressed batch
// or delta-batch VRED record at the start of src. On success the returned
// Record.Kind is the logical kind (RecordKindBatch or RecordKindDeltaBatch).
func DecodeCompressedBatchRecord(
	src []byte,
	sectorSize uint32,
	expectedSequence uint64,
	wireKind uint16,
	scratch []BatchEntry,
	vjwSc *Scratch,
	discard bool,
) (Record, int, error) {
	logicalKind, kindOK := LogicalKindFor(wireKind)
	if !kindOK {
		return Record{}, 0, semanticError("unsupported compressed batch record kind")
	}
	sequence := binary.LittleEndian.Uint64(src[8:16])
	generation := binary.LittleEndian.Uint64(src[16:24])
	entryCount := binary.LittleEndian.Uint32(src[24:28])
	bodyLen := binary.LittleEndian.Uint32(src[28:32])
	if sequence != expectedSequence && sequence != 0 {
		return Record{}, 0, tailError("compressed batch sequence")
	}
	bodyEnd := uint64(RecordPrefixSize) + uint64(bodyLen)
	if bodyEnd+RecordTrailerSize > uint64(len(src)) {
		return Record{}, 0, tailError("compressed batch length overruns region")
	}
	if !CRC32CTrailerValidAt(src, bodyEnd) {
		if StandaloneLayoutAuthenticated(src) {
			return Record{}, 0, semanticError("compressed batch kind authenticates standalone layout")
		}
		return Record{}, 0, tailError("compressed batch checksum")
	}
	if sequence == 0 || generation == 0 || entryCount == 0 || binary.LittleEndian.Uint16(src[6:8]) != 0 {
		return Record{}, 0, semanticError("checksum-valid compressed batch framing")
	}
	if uint64(entryCount) > uint64(math.MaxInt) || !batchEntryArenaFits(uint64(entryCount)) {
		return Record{}, 0, semanticError("checksum-valid compressed batch entry count")
	}
	if logicalKind == RecordKindDeltaBatch && generation < uint64(entryCount) {
		return Record{}, 0, semanticError("checksum-valid compressed delta batch generation range")
	}
	if bodyLen <= BatchHeaderSize {
		return Record{}, 0, semanticError("checksum-valid VJW batch header truncated")
	}
	padded, ok := CheckedPadRaw(sectorSize, bodyEnd+RecordTrailerSize)
	if !ok {
		return Record{}, 0, semanticError("checksum-valid padded compressed batch length")
	}
	body := src[RecordPrefixSize:bodyEnd]
	entries, err := decodeBatchBody(body, entryCount, MaxCapacityBytes, logicalKind != RecordKindDeltaBatch, scratch, vjwSc, discard, logicalKind)
	if err != nil {
		return Record{}, 0, semanticError("checksum-valid VJW batch body decode failed")
	}
	return Record{Sequence: sequence, Generation: generation, Kind: logicalKind, Entries: entries}, padded, nil
}

func decodeBatchBody(
	body []byte,
	entryCount uint32,
	maxBytes uint64,
	requireCanonicalOrder bool,
	dst []Entry,
	sc *Scratch,
	discard bool,
	logicalKind uint16,
) ([]Entry, error) {
	if entryCount == 0 || len(body) <= BatchHeaderSize {
		return nil, ErrCorrupt
	}
	if maxBytes == 0 {
		maxBytes = DefaultMaxBytes
	}
	if binary.LittleEndian.Uint32(body[0:4]) != vjwBatchMagic ||
		binary.LittleEndian.Uint32(body[12:16]) != 0 {
		return nil, ErrCorrupt
	}
	rawLen := uint64(binary.LittleEndian.Uint32(body[4:8]))
	arenaLen := uint64(binary.LittleEndian.Uint32(body[8:12]))
	compData := body[BatchHeaderSize:]
	if rawLen == 0 || rawLen > maxBytes || arenaLen > maxBytes || uint64(len(compData)) >= rawLen || uint64(entryCount) > rawLen/5 {
		return nil, ErrCorrupt
	}
	if sc == nil {
		sc = &Scratch{}
	}
	if uint64(cap(sc.Raw)) < rawLen {
		sc.Raw = make([]byte, int(rawLen))
	}
	rawBuf := sc.Raw[:int(rawLen)]
	var arenaBuf []byte
	if arenaLen > 0 {
		if uint64(cap(sc.Arena)) < arenaLen {
			sc.Arena = make([]byte, int(arenaLen))
		}
		arenaBuf = sc.Arena[:0]
	}
	decompressed, err := uncompressVJWBlock(compData, rawBuf)
	if err != nil || uint64(decompressed) != rawLen {
		return nil, ErrCorrupt
	}
	entries := dst[:0]
	if !discard && uint64(cap(entries)) < uint64(entryCount) {
		entries = make([]Entry, 0, entryCount)
	}
	cursor := 0
	var prevKey []byte
	for i := uint32(0); i < entryCount; i++ {
		if cursor >= len(rawBuf) {
			return nil, ErrCorrupt
		}
		kind := uint16(rawBuf[cursor])
		cursor++
		if logicalKind != 0 && !BatchEntryKindAllowed(logicalKind, kind) {
			return nil, ErrCorrupt
		}
		sharedU, n := readVJWVarint(rawBuf[cursor:])
		if n <= 0 {
			return nil, ErrCorrupt
		}
		cursor += n
		suffixU, n := readVJWVarint(rawBuf[cursor:])
		if n <= 0 {
			return nil, ErrCorrupt
		}
		cursor += n
		valU, n := readVJWVarint(rawBuf[cursor:])
		if n <= 0 {
			return nil, ErrCorrupt
		}
		cursor += n
		if (i == 0 && sharedU != 0) || sharedU > uint64(len(prevKey)) {
			return nil, ErrCorrupt
		}
		keyLenU := sharedU + suffixU
		if keyLenU == 0 || keyLenU < sharedU || keyLenU > uint64(^uint32(0)) || valU > uint64(^uint32(0)) {
			return nil, ErrCorrupt
		}
		rem := uint64(len(rawBuf) - cursor)
		if suffixU > rem || valU > rem-suffixU {
			return nil, ErrCorrupt
		}
		suffix := rawBuf[cursor : cursor+int(suffixU)]
		cursor += int(suffixU)
		val := rawBuf[cursor : cursor+int(valU)]
		cursor += int(valU)
		if logicalKind != 0 && !BatchEntryWellFormed(kind, val) {
			return nil, ErrCorrupt
		}
		var key []byte
		if sharedU == 0 {
			key = suffix
		} else {
			if uint64(len(arenaBuf))+keyLenU > arenaLen {
				return nil, ErrCorrupt
			}
			start := len(arenaBuf)
			arenaBuf = append(arenaBuf, prevKey[:int(sharedU)]...)
			arenaBuf = append(arenaBuf, suffix...)
			key = arenaBuf[start:]
		}
		if requireCanonicalOrder && i > 0 && bytes.Compare(prevKey, key) >= 0 {
			return nil, ErrCorrupt
		}
		prevKey = key
		if !discard {
			entries = append(entries, Entry{Kind: kind, Key: key, Value: val})
		}
	}
	if cursor != len(rawBuf) || uint64(len(arenaBuf)) != arenaLen {
		return nil, ErrCorrupt
	}
	return entries, nil
}
