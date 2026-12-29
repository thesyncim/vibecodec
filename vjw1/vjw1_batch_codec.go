package vjw1

import (
	"bytes"
	"encoding/binary"
	"errors"
	"sync/atomic"

	"github.com/pierrec/lz4/v4"
	"github.com/thesyncim/vibekit/crc32c"
)

const (
	// BatchMagic identifies a canonical VJW1 front-coded LZ4 batch payload.
	BatchMagic = vjwBatchMagic
	// BatchHeaderSize is magic(4) + rawLen(4) + arenaLen(4) + flags(4).
	BatchHeaderSize = 16
	// DefaultMaxBytes bounds encoded/decoded batch buffers (64 MiB default ceiling).
	DefaultMaxBytes uint64 = 64 << 20
	// MinCompressBytes skips front-coding and LZ4 probing on small payloads (< 2 KiB).
	MinCompressBytes = 2048

	compressorCacheCap = 4
)

var (
	// ErrCorrupt is returned when a VJW1 batch body fails framing, bounds, or LZ4 validation.
	ErrCorrupt = errors.New("vjw1: corrupt batch body")
	// ErrNotSmaller is returned by EncodeBatchBodyInto when compression does not reduce size.
	ErrNotSmaller = errors.New("vjw1: compressed body is not smaller than raw")
)

// Entry represents a single keyed record inside a VJW1 batch body.
type Entry struct {
	Kind  uint16
	Key   []byte
	Value []byte
}

// Scratch owns reusable encode/decode buffers for zero-steady-state-allocation calls.
type Scratch struct {
	Raw   []byte
	Comp  []byte
	Arena []byte
}

var compressorSlots [compressorCacheCap]atomic.Pointer[lz4.Compressor]

func getCompressor() *lz4.Compressor {
	for i := range compressorSlots {
		if c := compressorSlots[i].Swap(nil); c != nil {
			return c
		}
	}
	return new(lz4.Compressor)
}

func putCompressor(c *lz4.Compressor) {
	if c == nil {
		return
	}
	for i := range compressorSlots {
		if compressorSlots[i].CompareAndSwap(nil, c) {
			return
		}
	}
}

// DrainCompressorCache drops all cached *lz4.Compressor instances explicitly.
func DrainCompressorCache() {
	for i := range compressorSlots {
		compressorSlots[i].Store(nil)
	}
}

// PageChecksum provides the Castagnoli CRC-32C checksum shared by VJW framing.
func PageChecksum(b []byte) uint32 {
	return crc32c.Checksum(b)
}

// Checksum returns the Castagnoli CRC-32C checksum of b.
func Checksum(b []byte) uint32 {
	return crc32c.Checksum(b)
}

// CommonPrefix returns the longest common byte prefix length of a and b.
func CommonPrefix(a, b []byte) int {
	return vjwCommonPrefix(a, b)
}

// AppendVarint appends an unsigned base-128 varint to dst.
func AppendVarint(dst []byte, v uint64) []byte {
	return appendVJWVarint(dst, v)
}

// ReadVarint decodes an unsigned base-128 varint from buf.
func ReadVarint(buf []byte) (uint64, int) {
	return readVJWVarint(buf)
}

func checkedAdd(total, add, limit uint64) (uint64, bool) {
	if add > limit || total > limit-add {
		return 0, false
	}
	return total + add, true
}

// EncodeBatchBodyInto front-codes entries using prefix compression and compresses
// the stream with a bounded pooled *lz4.Compressor. Wire format is byte-for-byte
// compatible with storeio's VJW1 batch payload:
//
//	magic("VJW1",4) | rawLen(4) | arenaLen(4) | flags(4=0) | lz4Block(...)
//
// If maxBytes == 0, DefaultMaxBytes is used.
func EncodeBatchBodyInto(entries []Entry, maxBytes uint64, sc *Scratch) (payload []byte, ok bool) {
	if len(entries) == 0 {
		return nil, false
	}
	if maxBytes == 0 {
		maxBytes = DefaultMaxBytes
	}
	if sc == nil {
		sc = &Scratch{}
	}
	raw := sc.Raw[:0]
	var prevKey []byte
	var arenaLen uint64
	for i := range entries {
		e := entries[i]
		if len(e.Key) == 0 || e.Kind > 255 {
			return nil, false
		}
		shared := 0
		if i > 0 {
			shared = vjwCommonPrefix(prevKey, e.Key)
		}
		suffix := e.Key[shared:]
		if shared > 0 {
			nextArena, addOK := checkedAdd(arenaLen, uint64(len(e.Key)), maxBytes)
			if !addOK {
				return nil, false
			}
			arenaLen = nextArena
		}
		raw = append(raw, byte(e.Kind))
		raw = appendVJWVarint(raw, uint64(shared))
		raw = appendVJWVarint(raw, uint64(len(suffix)))
		raw = appendVJWVarint(raw, uint64(len(e.Value)))
		raw = append(raw, suffix...)
		raw = append(raw, e.Value...)
		if uint64(len(raw)) > maxBytes {
			return nil, false
		}
		prevKey = e.Key
	}
	sc.Raw = raw
	rawLen := len(raw)
	if rawLen <= BatchHeaderSize {
		return nil, false
	}
	bound := lz4.CompressBlockBound(rawLen)
	if bound <= 0 {
		return nil, false
	}
	needComp := BatchHeaderSize + bound
	if cap(sc.Comp) < needComp {
		sc.Comp = make([]byte, needComp)
	}
	comp := sc.Comp[:needComp]
	compressor := getCompressor()
	n, err := compressor.CompressBlock(raw, comp[BatchHeaderSize:])
	putCompressor(compressor)
	if err != nil || n <= 0 || n >= rawLen {
		return nil, false
	}
	binary.LittleEndian.PutUint32(comp[0:4], vjwBatchMagic)
	binary.LittleEndian.PutUint32(comp[4:8], uint32(rawLen))
	binary.LittleEndian.PutUint32(comp[8:12], uint32(arenaLen))
	binary.LittleEndian.PutUint32(comp[12:16], 0)
	return comp[:BatchHeaderSize+n], true
}

// DecodeBatchBodyInto validates and decodes a VJW1 batch body into dst, reusing
// sc buffers. When requireCanonicalOrder is true, decoded keys must be strictly
// ascending. Returned Key/Value slices alias sc.Raw / sc.Arena until the next call.
func DecodeBatchBodyInto(
	body []byte,
	entryCount uint32,
	maxBytes uint64,
	requireCanonicalOrder bool,
	dst []Entry,
	sc *Scratch,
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
	if rawLen == 0 || rawLen > maxBytes || arenaLen > maxBytes || uint64(len(compData)) >= rawLen {
		return nil, ErrCorrupt
	}
	if uint64(entryCount) > rawLen/5 {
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
	decompressed, err := lz4.UncompressBlock(compData, rawBuf)
	if err != nil || uint64(decompressed) != rawLen {
		return nil, ErrCorrupt
	}
	entries := dst[:0]
	if uint64(cap(entries)) < uint64(entryCount) {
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
		entries = append(entries, Entry{Kind: kind, Key: key, Value: val})
	}
	if cursor != len(rawBuf) || uint64(len(arenaBuf)) != arenaLen {
		return nil, ErrCorrupt
	}
	return entries, nil
}
