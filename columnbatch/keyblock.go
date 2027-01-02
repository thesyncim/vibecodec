package columnbatch

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

const (
	// LeafMagic identifies a framed VCLF primary-leaf payload.
	LeafMagic = "VCLF"
	// LeafHeaderBytes is the fixed byte length of a VCLF primary-leaf header:
	// magic(4) + flags(2) + colCount(2) + rowCount(4) + keySecLen(4) +
	// stripeSecLen(4) + skipLen(4).
	LeafHeaderBytes = 24
	// KeyRestartInterval is the number of sorted keys between restart anchors.
	KeyRestartInterval = 16
	// MaxLeafKeyBytes caps the byte length of any single primary key in a key block.
	MaxLeafKeyBytes = 256
	// MaxWideStripeBytes caps an uncompressed VCSD wide stripe payload.
	MaxWideStripeBytes = 4 << 20

	// VCLF primary-leaf flags in header bytes 4 and 5.
	LeafFlagWideSkip       uint16 = 1 << 0
	LeafFlagStripeOverflow uint16 = 1 << 1
	LeafFlagKeysOverflow   uint16 = 1 << 2
	LeafFlagOrdinalKeys    uint16 = 1 << 3
	LeafFlagKnown                 = LeafFlagWideSkip | LeafFlagStripeOverflow | LeafFlagKeysOverflow | LeafFlagOrdinalKeys
)

var (
	// ErrKeyBlockCorrupt reports a malformed, unsorted, or truncated VCLF key block.
	ErrKeyBlockCorrupt = errors.New("columnbatch: corrupt VCLF key block")
	// ErrLeafCorrupt reports a malformed VCLF primary-leaf payload header.
	ErrLeafCorrupt = errors.New("columnbatch: corrupt VCLF leaf header")
)

// ValidLeafFlags checks the supported primary-leaf section combinations.
func ValidLeafFlags(flags uint16) bool {
	return flags == 0 || flags&^LeafFlagKnown == 0 && flags&LeafFlagWideSkip != 0 &&
		flags&(LeafFlagOrdinalKeys|LeafFlagKeysOverflow) != LeafFlagOrdinalKeys|LeafFlagKeysOverflow
}

// LeafHeader holds the decoded 24-byte VCLF primary-leaf payload header.
type LeafHeader struct {
	Flags        uint16
	ColCount     uint16
	RowCount     uint32
	KeySecLen    uint32
	StripeSecLen uint32
	SkipLen      uint32
}

// EncodeLeafHeader writes h into dst[:LeafHeaderBytes].
func EncodeLeafHeader(dst []byte, h LeafHeader) error {
	if len(dst) < LeafHeaderBytes || !ValidLeafFlags(h.Flags) {
		return ErrLeafCorrupt
	}
	copy(dst[0:4], LeafMagic)
	binary.LittleEndian.PutUint16(dst[4:6], h.Flags)
	binary.LittleEndian.PutUint16(dst[6:8], h.ColCount)
	binary.LittleEndian.PutUint32(dst[8:12], h.RowCount)
	binary.LittleEndian.PutUint32(dst[12:16], h.KeySecLen)
	binary.LittleEndian.PutUint32(dst[16:20], h.StripeSecLen)
	binary.LittleEndian.PutUint32(dst[20:24], h.SkipLen)
	return nil
}

// ParseLeafHeader strictly validates and decodes the 24-byte VCLF primary-leaf header.
func ParseLeafHeader(src []byte) (LeafHeader, error) {
	if len(src) < LeafHeaderBytes {
		return LeafHeader{}, fmt.Errorf("%w: short header", ErrLeafCorrupt)
	}
	if string(src[0:4]) != LeafMagic || !ValidLeafFlags(binary.LittleEndian.Uint16(src[4:6])) {
		return LeafHeader{}, fmt.Errorf("%w: magic/flags", ErrLeafCorrupt)
	}
	return LeafHeader{
		Flags:        binary.LittleEndian.Uint16(src[4:6]),
		ColCount:     binary.LittleEndian.Uint16(src[6:8]),
		RowCount:     binary.LittleEndian.Uint32(src[8:12]),
		KeySecLen:    binary.LittleEndian.Uint32(src[12:16]),
		StripeSecLen: binary.LittleEndian.Uint32(src[16:20]),
		SkipLen:      binary.LittleEndian.Uint32(src[20:24]),
	}, nil
}

// EncodeKeyBlockInto validates that keys are non-empty, bounded by
// MaxLeafKeyBytes, and strictly sorted, then encodes them into dst.
func EncodeKeyBlockInto(dst []byte, keys [][]byte) ([]byte, error) {
	for i, k := range keys {
		if len(k) == 0 || len(k) > MaxLeafKeyBytes {
			return dst, fmt.Errorf("%w: key %d length %d", ErrKeyBlockCorrupt, i, len(k))
		}
		if i > 0 && bytes.Compare(keys[i-1], k) >= 0 {
			return dst, fmt.Errorf("%w: keys not strictly sorted at %d", ErrKeyBlockCorrupt, i)
		}
	}
	return EncodeKeyBlock(dst, keys), nil
}

// Compact monotonic keyBlock format ("\xffMK1"):
//   - width 8: magic(4) + width(1)=8 + baseBE(8) + rowsLE(4) = 17 bytes
//   - width 9: magic(4) + width(1)=9 + tag(1) + baseBE(8) + rowsLE(4) = 18 bytes
//
// The magic uint32 little-endian (0x314B4DFF) cannot collide with any valid
// front-coded restart table length (max 16384 for MaxWideStripeRows).
const (
	monotonicKeyBlockMagic   = "\xffMK1"
	monotonicKeyBlockLen8    = 17
	monotonicKeyBlockLen9    = 18
	monotonicKeyBlockMinRows = 4 // strictly smaller than front-coded for rows >= 4
)

func isMonotonicKeyBlockMagic(data []byte) bool {
	return len(data) >= 4 &&
		data[0] == monotonicKeyBlockMagic[0] &&
		data[1] == monotonicKeyBlockMagic[1] &&
		data[2] == monotonicKeyBlockMagic[2] &&
		data[3] == monotonicKeyBlockMagic[3]
}

func parseMonotonicKeyBlock(data []byte, rows int) (width int, tag byte, base uint64, ok bool) {
	if rows <= 0 || len(data) < 5 || !isMonotonicKeyBlockMagic(data) {
		return 0, 0, 0, false
	}
	w := int(data[4])
	var storedRows uint32
	switch w {
	case 8:
		if len(data) != monotonicKeyBlockLen8 {
			return 0, 0, 0, false
		}
		base = binary.BigEndian.Uint64(data[5:13])
		storedRows = binary.LittleEndian.Uint32(data[13:17])
	case 9:
		if len(data) != monotonicKeyBlockLen9 {
			return 0, 0, 0, false
		}
		tag = data[5]
		base = binary.BigEndian.Uint64(data[6:14])
		storedRows = binary.LittleEndian.Uint32(data[14:18])
	default:
		return 0, 0, 0, false
	}
	if storedRows != uint32(rows) || uint64(rows-1) > math.MaxUint64-base {
		return 0, 0, 0, false
	}
	return w, tag, base, true
}

func detectMonotonicKeys(keys [][]byte) (width int, tag byte, base uint64, ok bool) {
	rows := len(keys)
	if rows < monotonicKeyBlockMinRows || uint64(rows) > math.MaxUint32 {
		return 0, 0, 0, false
	}
	k0 := keys[0]
	w := len(k0)
	if w != 8 && w != 9 {
		return 0, 0, 0, false
	}
	if w == 9 {
		tag = k0[0]
		base = binary.BigEndian.Uint64(k0[1:9])
	} else {
		base = binary.BigEndian.Uint64(k0[0:8])
	}
	if uint64(rows-1) > math.MaxUint64-base {
		return 0, 0, 0, false
	}
	for i := 1; i < rows; i++ {
		k := keys[i]
		if len(k) != w {
			return 0, 0, 0, false
		}
		var v uint64
		if w == 9 {
			if k[0] != tag {
				return 0, 0, 0, false
			}
			v = binary.BigEndian.Uint64(k[1:9])
		} else {
			v = binary.BigEndian.Uint64(k[0:8])
		}
		if v != base+uint64(i) {
			return 0, 0, 0, false
		}
	}
	return w, tag, base, true
}

func encodeMonotonicKeyBlock(dst []byte, width int, tag byte, base uint64, rows int) []byte {
	need := monotonicKeyBlockLen8
	if width == 9 {
		need = monotonicKeyBlockLen9
	}
	if cap(dst) < need {
		dst = make([]byte, need)
	} else {
		dst = dst[:need]
	}
	copy(dst[0:4], monotonicKeyBlockMagic)
	dst[4] = byte(width)
	if width == 8 {
		binary.BigEndian.PutUint64(dst[5:13], base)
		binary.LittleEndian.PutUint32(dst[13:17], uint32(rows))
	} else {
		dst[5] = tag
		binary.BigEndian.PutUint64(dst[6:14], base)
		binary.LittleEndian.PutUint32(dst[14:18], uint32(rows))
	}
	return dst
}

// EncodeKeyBlock encodes strictly sorted keys into a compact monotonic header
// (for strictly +1 incrementing fixed-width 8- or 9-byte keys with rows >= 4)
// or a restart-anchor front-coded block.
func EncodeKeyBlock(dst []byte, keys [][]byte) []byte {
	rows := len(keys)
	if rows == 0 {
		return dst[:0]
	}
	if w, tag, base, ok := detectMonotonicKeys(keys); ok {
		return encodeMonotonicKeyBlock(dst, w, tag, base, rows)
	}
	numRestarts := (rows + KeyRestartInterval - 1) / KeyRestartInterval
	tableBytes := numRestarts * 4
	if cap(dst) < tableBytes {
		dst = make([]byte, tableBytes)
	} else {
		dst = dst[:tableBytes]
		clear(dst)
	}
	var prev []byte
	for i, key := range keys {
		dst = AppendKeyBlockEntry(dst, i, prev, key)
		prev = key
	}
	return dst
}

// CheckKeyBlockHeader performs an O(1) framing check suitable for already
// CRC-admitted key blocks (supporting both compact monotonic and front-coded forms).
func CheckKeyBlockHeader(data []byte, rows int) error {
	if rows < 0 {
		return fmt.Errorf("%w: negative rows", ErrKeyBlockCorrupt)
	}
	if rows == 0 {
		if len(data) != 0 {
			return fmt.Errorf("%w: trailing key bytes", ErrKeyBlockCorrupt)
		}
		return nil
	}
	if isMonotonicKeyBlockMagic(data) {
		if _, _, _, ok := parseMonotonicKeyBlock(data, rows); !ok {
			return fmt.Errorf("%w: monotonic header invalid", ErrKeyBlockCorrupt)
		}
		return nil
	}
	numRestarts := (rows + KeyRestartInterval - 1) / KeyRestartInterval
	if uint64(numRestarts)*4 > uint64(len(data)) {
		return fmt.Errorf("%w: restart table bounds", ErrKeyBlockCorrupt)
	}
	return nil
}

// AppendKeyToBlock appends key (row == rows) after an existing valid key block
// oldBlock (containing rows keys ending in prev), writing the result to dst.
// Keeps the compact monotonic representation when key continues the exact +1 run;
// otherwise materializes a restart-anchor front-coded block.
func AppendKeyToBlock(dst, oldBlock []byte, rows int, prev, key []byte) []byte {
	if rows <= 0 {
		return EncodeKeyBlock(dst, [][]byte{key})
	}
	if isMonotonicKeyBlockMagic(oldBlock) {
		w, tag, base, ok := parseMonotonicKeyBlock(oldBlock, rows)
		if ok && len(key) == w && uint64(rows) <= math.MaxUint64-base {
			if w == 8 && binary.BigEndian.Uint64(key) == base+uint64(rows) {
				return encodeMonotonicKeyBlock(dst, 8, 0, base, rows+1)
			}
			if w == 9 && key[0] == tag && binary.BigEndian.Uint64(key[1:9]) == base+uint64(rows) {
				return encodeMonotonicKeyBlock(dst, 9, tag, base, rows+1)
			}
		}
		// Materialize existing monotonic keys into a front-coded block and append key.
		numRestarts := ((rows + 1) + KeyRestartInterval - 1) / KeyRestartInterval
		tableBytes := numRestarts * 4
		dst = dst[:0]
		if cap(dst) < tableBytes {
			dst = make([]byte, tableBytes)
		} else {
			dst = dst[:tableBytes]
			clear(dst)
		}
		var kb [9]byte
		var pk []byte
		for i := range rows {
			var cur []byte
			if w == 8 {
				binary.BigEndian.PutUint64(kb[:8], base+uint64(i))
				cur = kb[:8]
			} else {
				kb[0] = tag
				binary.BigEndian.PutUint64(kb[1:9], base+uint64(i))
				cur = kb[:9]
			}
			dst = AppendKeyBlockEntry(dst, i, pk, cur)
			pk = append([]byte(nil), cur...)
		}
		return AppendKeyBlockEntry(dst, rows, pk, key)
	}
	dst = dst[:0]
	if rows%KeyRestartInterval == 0 {
		table := rows / KeyRestartInterval * 4
		for off := 0; off < table; off += 4 {
			dst = binary.LittleEndian.AppendUint32(dst, binary.LittleEndian.Uint32(oldBlock[off:])+4)
		}
		dst = binary.LittleEndian.AppendUint32(dst, 0)
		dst = append(dst, oldBlock[table:]...)
	} else {
		dst = append(dst, oldBlock...)
	}
	return AppendKeyBlockEntry(dst, rows, prev, key)
}

// AppendKeyBlockEntry appends key i into a front-coded key block whose restart
// offset table occupies dst[:numRestarts*4].
func AppendKeyBlockEntry(dst []byte, i int, prev, cur []byte) []byte {
	if i%KeyRestartInterval == 0 {
		binary.LittleEndian.PutUint32(dst[i/KeyRestartInterval*4:], uint32(len(dst)))
		dst = binary.AppendUvarint(dst, uint64(len(cur)))
		return append(dst, cur...)
	}
	shared := 0
	for shared < min(len(prev), len(cur)) && prev[shared] == cur[shared] {
		shared++
	}
	suffix := cur[shared:]
	if shared < 15 && len(suffix) < 15 {
		dst = append(dst, byte(shared<<4|len(suffix)))
	} else {
		dst = append(dst, 0xff)
		dst = binary.AppendUvarint(dst, uint64(shared))
		dst = binary.AppendUvarint(dst, uint64(len(suffix)))
	}
	return append(dst, suffix...)
}

// DecodeFrontKeyDelta decodes one non-restart front-coded (shared, suffixLen) entry.
func DecodeFrontKeyDelta(data []byte, cursor, prevLen int) (shared, suffixLen, next int, ok bool) {
	if cursor >= len(data) {
		return 0, 0, 0, false
	}
	tag := data[cursor]
	cursor++
	if tag != 0xff {
		shared = int(tag >> 4)
		suffixLen = int(tag & 0x0f)
	} else {
		s, sn := binary.Uvarint(data[cursor:])
		if sn <= 0 || s > MaxLeafKeyBytes {
			return 0, 0, 0, false
		}
		cursor += sn
		l, ln := binary.Uvarint(data[cursor:])
		if ln <= 0 || l > MaxLeafKeyBytes {
			return 0, 0, 0, false
		}
		cursor += ln
		shared, suffixLen = int(s), int(l)
	}
	if shared > prevLen || suffixLen > len(data)-cursor || shared+suffixLen > MaxLeafKeyBytes {
		return 0, 0, 0, false
	}
	return shared, suffixLen, cursor, true
}

func readRestartKey(data []byte, block, minOff int) (head []byte, next int, ok bool) {
	if block < 0 || (block+1)*4 > len(data) {
		return nil, 0, false
	}
	off := int(binary.LittleEndian.Uint32(data[block*4:]))
	if off < minOff || off >= len(data) || block > 0 && off <= int(binary.LittleEndian.Uint32(data[(block-1)*4:])) {
		return nil, 0, false
	}
	klen, n := binary.Uvarint(data[off:])
	if n <= 0 || klen == 0 || klen > MaxLeafKeyBytes || uint64(len(data)-off-n) < klen {
		return nil, 0, false
	}
	start := off + n
	end := start + int(klen)
	return data[start:end:end], end, true
}

// ValidateKeyBlock strictly verifies framing, restart offsets, key bounds, and
// strict ascending lexicographic ordering for rows keys.
func ValidateKeyBlock(data []byte, rows int) error {
	if rows < 0 {
		return fmt.Errorf("%w: negative rows", ErrKeyBlockCorrupt)
	}
	if rows == 0 {
		if len(data) != 0 {
			return fmt.Errorf("%w: trailing key bytes", ErrKeyBlockCorrupt)
		}
		return nil
	}
	if isMonotonicKeyBlockMagic(data) {
		if _, _, _, ok := parseMonotonicKeyBlock(data, rows); !ok {
			return fmt.Errorf("%w: monotonic header invalid", ErrKeyBlockCorrupt)
		}
		return nil
	}
	numRestarts := (rows + KeyRestartInterval - 1) / KeyRestartInterval
	tableBytes := numRestarts * 4
	if tableBytes > len(data) {
		return fmt.Errorf("%w: restart table truncated", ErrKeyBlockCorrupt)
	}
	var prevBuf [MaxLeafKeyBytes]byte
	var curBuf [MaxLeafKeyBytes]byte
	prev := prevBuf[:0]
	cursor := tableBytes
	for i := range rows {
		if i%KeyRestartInterval == 0 {
			block := i / KeyRestartInterval
			off := int(binary.LittleEndian.Uint32(data[block*4:]))
			if off != cursor || off < tableBytes || off >= len(data) {
				return fmt.Errorf("%w: restart offset mismatch", ErrKeyBlockCorrupt)
			}
			head, next, ok := readRestartKey(data, block, tableBytes)
			if !ok {
				return fmt.Errorf("%w: restart key bounds", ErrKeyBlockCorrupt)
			}
			cursor = next
			if i > 0 && bytes.Compare(prev, head) >= 0 {
				return fmt.Errorf("%w: keys not strictly sorted", ErrKeyBlockCorrupt)
			}
			prev = append(prevBuf[:0], head...)
			continue
		}
		shared, suffixLen, next, ok := DecodeFrontKeyDelta(data, cursor, len(prev))
		if !ok || shared+suffixLen == 0 {
			return fmt.Errorf("%w: key prefix/suffix bounds", ErrKeyBlockCorrupt)
		}
		cursor = next
		cur := append(curBuf[:0], prev[:shared]...)
		cur = append(cur, data[cursor:cursor+suffixLen]...)
		cursor += suffixLen
		if bytes.Compare(prev, cur) >= 0 {
			return fmt.Errorf("%w: keys not strictly sorted", ErrKeyBlockCorrupt)
		}
		prev = append(prevBuf[:0], cur...)
	}
	if cursor != len(data) {
		return fmt.Errorf("%w: trailing key bytes", ErrKeyBlockCorrupt)
	}
	return nil
}

// FirstKeyInBlock returns a zero-copy slice of row 0's key.
func FirstKeyInBlock(data []byte, rows int) ([]byte, bool) {
	if rows <= 0 || len(data) < 4 {
		return nil, false
	}
	if isMonotonicKeyBlockMagic(data) {
		w, _, _, ok := parseMonotonicKeyBlock(data, rows)
		if !ok {
			return nil, false
		}
		if w == 8 {
			return data[5:13:13], true
		}
		return data[5:14:14], true
	}
	numRestarts := (rows + KeyRestartInterval - 1) / KeyRestartInterval
	head, _, ok := readRestartKey(data, 0, numRestarts*4)
	return head, ok
}

func seekMonotonicKeyBlock(w int, tag byte, base uint64, rows int, key []byte) (rank int, found, ok bool) {
	tail := key
	if w == 9 {
		if len(key) == 0 || key[0] < tag {
			return 0, false, true
		}
		if key[0] > tag {
			return rows, false, true
		}
		tail = key[1:]
	}
	last := base + uint64(rows-1)
	if len(tail) == 8 {
		v := binary.BigEndian.Uint64(tail)
		if v < base {
			return 0, false, true
		}
		if v > last {
			return rows, false, true
		}
		return int(v - base), true, true
	}
	if len(tail) < 8 {
		var padded [8]byte
		copy(padded[:], tail)
		lo := binary.BigEndian.Uint64(padded[:])
		if lo < base {
			return 0, false, true
		}
		if lo > last {
			return rows, false, true
		}
		return int(lo - base), false, true
	}
	p := binary.BigEndian.Uint64(tail[:8])
	if p == math.MaxUint64 {
		return rows, false, true
	}
	target := p + 1
	if target < base {
		return 0, false, true
	}
	if target > last {
		return rows, false, true
	}
	return int(target - base), false, true
}

// SeekKeyBlock returns the lower bound of key and whether it is an exact
// match. ok is false on malformed framing encountered along the search path.
// Use ValidateKeyBlock for full admission before repeated lookups.
func SeekKeyBlock(data []byte, rows int, key []byte) (rank int, found, ok bool) {
	if rows == 0 {
		return 0, false, len(data) == 0
	}
	if rows < 0 || rows > MaxWideStripeRows {
		return 0, false, false
	}
	if isMonotonicKeyBlockMagic(data) {
		w, tag, base, valid := parseMonotonicKeyBlock(data, rows)
		if !valid {
			return 0, false, false
		}
		return seekMonotonicKeyBlock(w, tag, base, rows, key)
	}
	blocks := (rows + KeyRestartInterval - 1) / KeyRestartInterval
	table := blocks * 4
	if table > len(data) || int(binary.LittleEndian.Uint32(data)) != table {
		return 0, false, false
	}
	lo, hi := 0, blocks
	for lo < hi {
		mid := (lo + hi) / 2
		anchor, _, valid := readRestartKey(data, mid, table)
		if !valid {
			return 0, false, false
		}
		cmp := bytes.Compare(anchor, key)
		if cmp == 0 {
			return mid * KeyRestartInterval, true, true
		}
		if cmp < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo == 0 {
		return 0, false, true
	}
	block := lo - 1
	end := len(data)
	if lo < blocks {
		end = int(binary.LittleEndian.Uint32(data[lo*4:]))
		if end <= table || end >= len(data) {
			return 0, false, false
		}
	}
	head, cursor, valid := readRestartKey(data[:end], block, table)
	if !valid {
		return 0, false, false
	}
	var scratch [MaxLeafKeyBytes]byte
	candidate := append(scratch[:0], head...)
	limit := min(lo*KeyRestartInterval, rows)
	for row := block*KeyRestartInterval + 1; row < limit; row++ {
		shared, n, pos, valid := DecodeFrontKeyDelta(data[:end], cursor, len(candidate))
		if !valid || n == 0 {
			return 0, false, false
		}
		suffix := data[pos : pos+n]
		candidate = append(candidate[:shared], suffix...)
		cursor = pos + n
		if cmp := bytes.Compare(candidate, key); cmp >= 0 {
			return row, cmp == 0, true
		}
	}
	if cursor != end {
		return 0, false, false
	}
	return limit, false, true
}

// AppendKeyFromBlock appends the key at row to dst.
func AppendKeyFromBlock(dst, data []byte, rows, row int) ([]byte, bool) {
	if row < 0 || row >= rows {
		return dst, false
	}
	if isMonotonicKeyBlockMagic(data) {
		w, tag, base, ok := parseMonotonicKeyBlock(data, rows)
		if !ok {
			return dst, false
		}
		if w == 9 {
			dst = append(dst, tag)
		}
		return binary.BigEndian.AppendUint64(dst, base+uint64(row)), true
	}
	numBlocks := (rows + KeyRestartInterval - 1) / KeyRestartInterval
	tableBytes := numBlocks * 4
	if tableBytes > len(data) {
		return dst, false
	}
	block := row / KeyRestartInterval
	head, cursor, ok := readRestartKey(data, block, tableBytes)
	if !ok {
		return dst, false
	}
	if row%KeyRestartInterval == 0 {
		return append(dst, head...), true
	}
	var scratch [MaxLeafKeyBytes]byte
	candidate := append(scratch[:0], head...)
	rowStart := block * KeyRestartInterval
	for r := rowStart + 1; r <= row; r++ {
		shared, suffixLen, next, ok := DecodeFrontKeyDelta(data, cursor, len(candidate))
		if !ok {
			return dst, false
		}
		cursor = next
		candidate = append(candidate[:shared], data[cursor:cursor+suffixLen]...)
		cursor += suffixLen
	}
	return append(dst, candidate...), true
}

// DecodeKeyBlockInto decodes all rows keys into reusable dst/arena slices.
func DecodeKeyBlockInto(data []byte, rows int, dst [][]byte, arena []byte) ([][]byte, []byte, bool) {
	dst = dst[:0]
	arena = arena[:0]
	if rows < 0 {
		return dst, arena, false
	}
	if rows == 0 {
		return dst, arena, true
	}
	if isMonotonicKeyBlockMagic(data) {
		w, tag, base, ok := parseMonotonicKeyBlock(data, rows)
		if !ok {
			return dst, arena, false
		}
		need := rows * w
		if cap(arena) < need {
			arena = make([]byte, need)
		} else {
			arena = arena[:need]
		}
		if cap(dst) < rows {
			dst = make([][]byte, rows)
		} else {
			dst = dst[:rows]
		}
		if w == 8 {
			for i := range rows {
				s := arena[i*8 : i*8+8 : i*8+8]
				binary.BigEndian.PutUint64(s, base+uint64(i))
				dst[i] = s
			}
		} else {
			for i := range rows {
				s := arena[i*9 : i*9+9 : i*9+9]
				s[0] = tag
				binary.BigEndian.PutUint64(s[1:9], base+uint64(i))
				dst[i] = s
			}
		}
		return dst, arena, true
	}
	numBlocks := (rows + KeyRestartInterval - 1) / KeyRestartInterval
	tableBytes := numBlocks * 4
	if tableBytes > len(data) {
		return dst, arena, false
	}
	initCap := cap(arena)
	cursor := tableBytes
	var prevStart, prevEnd int
	for row := range rows {
		if row%KeyRestartInterval == 0 {
			klen, n := binary.Uvarint(data[cursor:])
			if n <= 0 || klen == 0 || klen > MaxLeafKeyBytes || uint64(len(data)-cursor-n) < klen {
				return dst, arena, false
			}
			cursor += n
			start := len(arena)
			arena = append(arena, data[cursor:cursor+int(klen)]...)
			cursor += int(klen)
			prevStart, prevEnd = start, len(arena)
			dst = append(dst, arena[prevStart:prevEnd])
			continue
		}
		shared, suffixLen, next, ok := DecodeFrontKeyDelta(data, cursor, prevEnd-prevStart)
		if !ok {
			return dst, arena, false
		}
		cursor = next
		start := len(arena)
		arena = append(arena, arena[prevStart:prevStart+shared]...)
		arena = append(arena, data[cursor:cursor+suffixLen]...)
		cursor += suffixLen
		prevStart, prevEnd = start, len(arena)
		dst = append(dst, arena[prevStart:prevEnd])
	}
	if cap(arena) != initCap {
		off := 0
		for i := range dst {
			n := len(dst[i])
			dst[i] = arena[off : off+n : off+n]
			off += n
		}
	}
	return dst, arena, true
}
