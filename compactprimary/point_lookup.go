package compactprimary

import (
	"bytes"
	"encoding/binary"
	"math/bits"

	"github.com/thesyncim/vibecodec/compactstream"
	"github.com/thesyncim/vibecodec/vkl1"
)

// KeyIndex wraps a validated compact primary key stream and its logical row count.
type KeyIndex struct {
	Key  compactstream.View
	Rows int
}

// PointLookupScratch retains an ephemeral pointer-free VKL1 restart-block
// locator and a cached strictly-ascending alphabet lookup table across point
// lookups so repeated queries run with zero heap allocations.
type PointLookupScratch struct {
	vkl1           vkl1.LeafModel
	lastAlphaValid bool
	lastAlphaBytes [256]byte
	lastAlphaLen   int
	alphaCode      [256]uint8
}

// VKL1 returns the cached ephemeral VKL1 restart-block locator model so
// callers can inspect its state or disable it for benchmarking.
func (sc *PointLookupScratch) VKL1() *vkl1.LeafModel {
	if sc == nil {
		return nil
	}
	return &sc.vkl1
}

// Reset clears all cached lookup state.
func (sc *PointLookupScratch) Reset() {
	if sc == nil {
		return
	}
	sc.vkl1 = vkl1.LeafModel{}
	sc.lastAlphaValid = false
	sc.lastAlphaLen = 0
}

// BinarySearchKey searches for key across [minRank, k.Rows).
func (k *KeyIndex) BinarySearchKey(key []byte, minRank int, requireExact bool) (int, bool) {
	var scratch [MaxKeyBytes]byte
	lo, hi := minRank, k.Rows
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		candidate, ok := k.Key.AppendValue(scratch[:0], mid)
		if !ok {
			if requireExact {
				return 0, false
			}
			hi = mid
			continue
		}
		if bytes.Compare(candidate, key) < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if !requireExact {
		return lo, false
	}
	if lo == k.Rows {
		return 0, false
	}
	candidate, ok := k.Key.AppendValue(scratch[:0], lo)
	return lo, ok && bytes.Equal(candidate, key)
}

// FirstRankFrom returns the lower-bound rank for key.
func (k *KeyIndex) FirstRankFrom(key []byte) int {
	if k == nil {
		return 0
	}
	if k.Key.Kind() == compactstream.KindFront {
		rank, _ := k.FrontLowerBoundFast(key, nil)
		return max(0, rank)
	}
	lo, _ := k.BinarySearchKey(key, 0, false)
	return lo
}

// SeekKey returns the rank key has (or would have) and whether it exists.
func (k *KeyIndex) SeekKey(key []byte) (rank int, found bool) {
	if k != nil && k.Key.Kind() == compactstream.KindFront {
		rank, found = k.FrontLowerBoundFast(key, nil)
		return max(0, rank), found
	}
	if rank, found = k.FindKey(key); !found {
		rank = k.FirstRankFrom(key)
	}
	return rank, found
}

// FindKey returns the exact rank of key, or (0, false) if absent.
func (k *KeyIndex) FindKey(key []byte) (int, bool) {
	if k == nil || len(key) == 0 || k.Rows == 0 {
		return 0, false
	}
	switch k.Key.Kind() {
	case compactstream.KindPrefixInt:
		return k.Key.FindPrefixInteger(key)
	case compactstream.KindFront:
		rank, exact := k.FrontLowerBoundFast(key, nil)
		return max(0, rank), exact
	case compactstream.KindAlphabet:
		if rank, found, handled := k.FindAlphabetKeyFast(key, nil); handled {
			return rank, found
		}
		return k.FindRestartKey(key)
	case compactstream.KindDelta, compactstream.KindDeltaPack:
		return k.FindRestartKey(key)
	}
	return k.BinarySearchKey(key, 0, true)
}

// FindKeyPointScratch looks up key using VKL1-accelerated front/alphabet fast
// paths when sc is non-nil and falls back to FindKey otherwise.
func (k *KeyIndex) FindKeyPointScratch(key []byte, sc *PointLookupScratch) (int, bool) {
	if k == nil || k.Rows == 0 {
		return 0, false
	}
	switch k.Key.Kind() {
	case compactstream.KindAlphabet:
		if rank, found, handled := k.FindAlphabetKeyFast(key, sc); handled {
			return rank, found
		}
	case compactstream.KindFront:
		if rank, found := k.FrontLowerBoundFast(key, sc); rank >= 0 {
			return rank, found
		}
	}
	return k.FindKey(key)
}

// FindRestartKey locates key by binary searching restart anchors followed by a
// bounded sequential scan within a single restart block.
func (k *KeyIndex) FindRestartKey(key []byte) (int, bool) {
	numBlocks := (k.Rows + compactstream.RestartRows - 1) / compactstream.RestartRows
	var scratch [MaxKeyBytes]byte
	loBlock, hiBlock := 0, numBlocks
	for loBlock < hiBlock {
		midBlock := int(uint(loBlock+hiBlock) >> 1)
		row := midBlock * compactstream.RestartRows
		candidate, ok := k.Key.AppendValue(scratch[:0], row)
		if !ok {
			return 0, false
		}
		cmp := bytes.Compare(candidate, key)
		if cmp == 0 {
			return row, true
		}
		if cmp < 0 {
			loBlock = midBlock + 1
		} else {
			hiBlock = midBlock
		}
	}
	if loBlock == 0 {
		return 0, false
	}
	rowStart := (loBlock - 1) * compactstream.RestartRows
	rowEnd := min(rowStart+compactstream.RestartRows, k.Rows)
	if rowStart+1 >= rowEnd {
		return 0, false
	}
	var state compactstream.SeqState
	state.Seek(&k.Key, rowStart+1)
	for row := rowStart + 1; row < rowEnd; row++ {
		candidate, ok := state.AppendValue(scratch[:0], &k.Key, row)
		if !ok {
			return 0, false
		}
		cmp := bytes.Compare(candidate, key)
		if cmp == 0 {
			return row, true
		}
		if cmp > 0 {
			return 0, false
		}
	}
	return 0, false
}

// ReadFrontBlockHeadChecked reads the restart-anchor key string at block.
func ReadFrontBlockHeadChecked(data []byte, block, minCursor, maxLen int) (head []byte, cursor int, ok bool) {
	cursor = int(binary.LittleEndian.Uint32(data[block*4:]))
	if cursor < minCursor || cursor >= len(data) {
		return nil, 0, false
	}
	var length int
	if b := data[cursor]; b < 0x80 {
		length = int(b)
		cursor++
	} else {
		l, n, ok := compactstream.ReadUvarint(data[cursor:])
		if !ok || l > uint64(len(data)-cursor-n) {
			return nil, 0, false
		}
		length = int(l)
		cursor += n
	}
	if (maxLen > 0 && length > maxLen) || length > len(data)-cursor {
		return nil, 0, false
	}
	return data[cursor : cursor+length], cursor + length, true
}

func seekFrontBlock(data []byte, loBlock, hiBlock, minCursor, maxLen int, key []byte) (outBlock int, exact bool, ok bool) {
	for loBlock < hiBlock {
		midBlock := int(uint(loBlock+hiBlock) >> 1)
		head, _, ok := ReadFrontBlockHeadChecked(data, midBlock, minCursor, maxLen)
		if !ok {
			return 0, false, false
		}
		cmp := bytes.Compare(head, key)
		if cmp == 0 {
			return midBlock, true, true
		}
		if cmp < 0 {
			loBlock = midBlock + 1
		} else {
			hiBlock = midBlock
		}
	}
	return loBlock, false, true
}

// FrontLowerBoundFast is a zero-allocation, inline-first lower bound search
// for front-coded key streams with optional VKL1 restart-block prediction.
func (k *KeyIndex) FrontLowerBoundFast(key []byte, sc *PointLookupScratch) (int, bool) {
	data := k.Key.Data()
	rows := k.Rows
	numBlocks := (rows + compactstream.RestartRows - 1) / compactstream.RestartRows
	if numBlocks*4 > len(data) {
		return -1, false
	}
	keyLen := len(key)
	loBlock, hiBlock := 0, numBlocks
	if sc != nil && numBlocks >= vkl1.MinBlocks {
		firstOff := binary.LittleEndian.Uint32(data[0:])
		lastOff := binary.LittleEndian.Uint32(data[(numBlocks-1)*4:])
		if !sc.vkl1.Matches(len(data), rows, firstOff, lastOff, compactstream.KindFront) {
			sc.vkl1.FitFront(data, rows, numBlocks, firstOff, lastOff)
		}
		if sc.vkl1.State == vkl1.StateActive {
			if pos, exact, ok := vkl1.LocateFrontBlock(data, numBlocks, key, &sc.vkl1); ok {
				if exact {
					return pos, true
				}
				loBlock = pos
				hiBlock = pos
			}
		}
	}
	loBlock, exact, ok := seekFrontBlock(data, loBlock, hiBlock, 0, 0, key)
	if !ok {
		return -1, false
	}
	if exact {
		return loBlock * compactstream.RestartRows, true
	}
	if loBlock == 0 {
		return 0, false
	}
	block := loBlock - 1
	rowStart := block * compactstream.RestartRows
	rowEnd := min(rowStart+compactstream.RestartRows, rows)
	if rowStart+1 >= rowEnd {
		return rowEnd, false
	}
	head, cursor, ok := ReadFrontBlockHeadChecked(data, block, 0, 0)
	if !ok {
		return -1, false
	}
	previousLen := len(head)
	matched := 0
	minHead := min(len(head), keyLen)
	for matched+8 <= minHead {
		diff := binary.LittleEndian.Uint64(head[matched:]) ^ binary.LittleEndian.Uint64(key[matched:])
		if diff != 0 {
			matched += bits.TrailingZeros64(diff) >> 3
			goto headMatchedDone
		}
		matched += 8
	}
	if matched+4 <= minHead {
		diff := binary.LittleEndian.Uint32(head[matched:]) ^ binary.LittleEndian.Uint32(key[matched:])
		if diff != 0 {
			matched += bits.TrailingZeros32(diff) >> 3
			goto headMatchedDone
		}
		matched += 4
	}
	for matched < minHead && head[matched] == key[matched] {
		matched++
	}
headMatchedDone:
	if matched == keyLen {
		return rowEnd, false
	}
	limit := len(data) - 16
	keyAtMatched := key[matched]
	for row := rowStart + 1; row < rowEnd; row++ {
		if matched < 15 && cursor <= limit {
			basePack := byte(matched << 4)
			want1Pattern := uint64(basePack+1) * 0x0001000100010001
			want2Pattern := uint64(basePack+2) * 0x0001000001000001
			for row < rowEnd && cursor <= limit {
				w := binary.LittleEndian.Uint64(data[cursor:])
				sub := byte(w) - basePack - 1
				if sub >= 15 {
					break
				}
				if sub == 0 && row+4 <= rowEnd && w&0x00ff00ff00ff00ff == want1Pattern && byte(w>>56) < keyAtMatched {
					previousLen = matched + 1
					cursor += 8
					row += 4
					continue
				}
				if sub == 1 && row+3 <= rowEnd && w&0x00ff0000ff0000ff == want2Pattern && byte(w>>56) < keyAtMatched {
					previousLen = matched + 2
					cursor += 9
					row += 3
					continue
				}
				if byte(w>>8) < keyAtMatched {
					suffix := int(sub) + 1
					previousLen = matched + suffix
					cursor += 1 + suffix
					row++
					continue
				}
				break
			}
			if row >= rowEnd {
				return rowEnd, false
			}
		}
		var prefix, suffix, tailStart int
		var tc byte
		havePair := false
		if cursor <= limit {
			pair := binary.LittleEndian.Uint16(data[cursor:])
			if packed := byte(pair); packed != 0xff {
				prefix, suffix = int(packed>>4), int(packed&15)
				if prefix > previousLen {
					return -1, false
				}
				tailStart = cursor + 1
				tc = byte(pair >> 8)
				havePair = true
			}
		}
		if !havePair {
			rem := len(data) - cursor
			if rem <= 0 {
				return -1, false
			}
			packed := data[cursor]
			cursor++
			rem--
			if packed != 0xff {
				prefix, suffix = int(packed>>4), int(packed&15)
			} else {
				p, pn, ok := compactstream.ReadUvarint(data[cursor:])
				if !ok {
					return -1, false
				}
				cursor += pn
				rem -= pn
				s, sn, ok := compactstream.ReadUvarint(data[cursor:])
				if !ok || p > uint64(^uint(0)>>1) || s > uint64(^uint(0)>>1) {
					return -1, false
				}
				cursor += sn
				rem -= sn
				prefix, suffix = int(p), int(s)
			}
			if prefix > previousLen || suffix > rem {
				return -1, false
			}
			tailStart = cursor
			if suffix > 0 {
				tc = data[tailStart]
			}
		}
		previousLen = prefix + suffix
		cursor = tailStart + suffix
		if prefix > matched {
			continue
		}
		if suffix == 0 {
			if !havePair && prefix == keyLen {
				return row, true
			}
			if prefix < matched {
				matched = prefix
				keyAtMatched = key[matched]
			}
			continue
		}
		if !havePair && prefix == keyLen {
			return row, false
		}
		kc := keyAtMatched
		if prefix < matched {
			kc = key[prefix]
		}
		if tc > kc {
			return row, false
		}
		if tc < kc {
			if prefix < matched {
				matched = prefix
				keyAtMatched = kc
			}
			continue
		}
		if suffix == 1 {
			matched = prefix + 1
			if matched == keyLen {
				return row, true
			}
			keyAtMatched = key[matched]
			continue
		}
		restLen := keyLen - prefix
		cmpLen := min(suffix, restLen)
		same := 1
		for same+8 <= cmpLen {
			diff := binary.LittleEndian.Uint64(data[tailStart+same:]) ^ binary.LittleEndian.Uint64(key[prefix+same:])
			if diff != 0 {
				same += bits.TrailingZeros64(diff) >> 3
				goto tailSameDone
			}
			same += 8
		}
		for same < cmpLen && data[tailStart+same] == key[prefix+same] {
			same++
		}
	tailSameDone:
		if same == restLen {
			return row, same == suffix
		}
		if same < suffix && data[tailStart+same] > key[prefix+same] {
			return row, false
		}
		matched = prefix + same
		keyAtMatched = key[matched]
	}
	return rowEnd, false
}

func decodeAlphabetBlockHeader(data []byte, block, rows int) (base uint64, lengthWidth, headerEnd, dataBit int, ok bool) {
	cursor := int(binary.LittleEndian.Uint32(data[block*4:]))
	if cursor < 0 || cursor >= len(data) {
		return 0, 0, 0, 0, false
	}
	var n int
	if b := data[cursor]; b < 0x80 {
		base, n = uint64(b), 1
	} else {
		base, n, ok = compactstream.ReadUvarint(data[cursor:])
		if !ok {
			return 0, 0, 0, 0, false
		}
	}
	if cursor+n >= len(data) {
		return 0, 0, 0, 0, false
	}
	lengthWidth = int(data[cursor+n])
	rowsInBlock := min(compactstream.RestartRows, rows-block*compactstream.RestartRows)
	lengthBytes := (rowsInBlock*lengthWidth + 7) / 8
	headerEnd = cursor + n + 1
	if lengthBytes > len(data)-headerEnd {
		return 0, 0, 0, 0, false
	}
	return base, lengthWidth, headerEnd, (headerEnd + lengthBytes) * 8, true
}

func cmpAlphabetWord(data []byte, dataBits, bitPos, targetLen, symWidth int, uSymWidth uint, symMask, alphaLen, wordMask, targetWord uint64, codes []byte) (cmp int, valid bool) {
	if (bitPos&7)+targetLen*symWidth <= 64 && (bitPos>>3)+8 <= len(data) && bitPos+targetLen*symWidth <= dataBits {
		word := (binary.LittleEndian.Uint64(data[bitPos>>3:]) >> uint(bitPos&7)) & wordMask
		if word == targetWord {
			return 0, true
		}
		shift := uint(bits.TrailingZeros64(word^targetWord)) / uSymWidth * uSymWidth
		candCode := (word >> shift) & symMask
		if candCode >= alphaLen {
			return 0, false
		}
		if candCode < (targetWord>>shift)&symMask {
			return -1, true
		}
		return 1, true
	}
	return cmpAlphabetCodes(data, dataBits, bitPos, targetLen, symWidth, symMask, alphaLen, codes)
}

func cmpAlphabetCodes(data []byte, dataBits, bitPos, candLen, symWidth int, mask, alphaLen uint64, targetCodes []byte) (int, bool) {
	if bitPos+candLen*symWidth > dataBits {
		return 0, false
	}
	targetLen := len(targetCodes)
	cmpLen := min(candLen, targetLen)
	i := 0
	for i < cmpLen {
		byteOff := bitPos >> 3
		bitOff := uint(bitPos & 7)
		if byteOff+8 <= len(data) {
			word := binary.LittleEndian.Uint64(data[byteOff:]) >> bitOff
			avail := (64 - int(bitOff)) / symWidth
			if avail > cmpLen-i {
				avail = cmpLen - i
			}
			for j := 0; j < avail; j++ {
				code := word & mask
				if code >= alphaLen {
					return 0, false
				}
				want := uint64(targetCodes[i])
				if code != want {
					if code < want {
						return -1, true
					}
					return 1, true
				}
				word >>= uint(symWidth)
				bitPos += symWidth
				i++
			}
			continue
		}
		code := compactstream.ReadBits(data, bitPos, symWidth)
		if code >= alphaLen {
			return 0, false
		}
		want := uint64(targetCodes[i])
		if code != want {
			if code < want {
				return -1, true
			}
			return 1, true
		}
		bitPos += symWidth
		i++
	}
	if candLen < targetLen {
		return -1, true
	}
	if candLen > targetLen {
		return 1, true
	}
	return 0, true
}

// FindAlphabetKeyFast searches an ascending alphabet-packed key stream using
// pre-encoded target symbol codes and optional VKL1 restart-block prediction.
func (k *KeyIndex) FindAlphabetKeyFast(key []byte, sc *PointLookupScratch) (rank int, found, handled bool) {
	kv := &k.Key
	symWidth := int(kv.Width())
	if symWidth <= 0 || symWidth > 8 {
		return 0, false, false
	}
	dictDir := kv.DictDir()
	dictData := kv.DictData()
	dictCount := kv.DictCount()
	if len(dictDir) < 2 || dictCount < 2 || dictCount > 3 {
		return 0, false, false
	}
	alphabetEnd := int(binary.LittleEndian.Uint16(dictDir))
	prefixEnd := alphabetEnd
	if dictCount == 3 {
		if len(dictDir) < 4 {
			return 0, false, false
		}
		prefixEnd = int(binary.LittleEndian.Uint16(dictDir[2:]))
	}
	if alphabetEnd <= 0 || prefixEnd < alphabetEnd || prefixEnd > len(dictData) {
		return 0, false, false
	}
	alphabet := dictData[:alphabetEnd]
	prefix := dictData[alphabetEnd:prefixEnd]
	suffix := dictData[prefixEnd:]

	var alphaTable *[256]uint8
	if sc != nil && alphabetEnd <= len(sc.lastAlphaBytes) {
		if sc.lastAlphaValid && sc.lastAlphaLen == alphabetEnd && bytes.Equal(sc.lastAlphaBytes[:alphabetEnd], alphabet) {
			alphaTable = &sc.alphaCode
		} else {
			for i := 1; i < alphabetEnd; i++ {
				if alphabet[i] <= alphabet[i-1] {
					return 0, false, false
				}
			}
			for i := range sc.alphaCode {
				sc.alphaCode[i] = 0xff
			}
			for i := range alphabetEnd {
				sc.alphaCode[alphabet[i]] = uint8(i)
			}
			copy(sc.lastAlphaBytes[:alphabetEnd], alphabet)
			sc.lastAlphaLen = alphabetEnd
			sc.lastAlphaValid = true
			alphaTable = &sc.alphaCode
		}
	} else {
		for i := 1; i < alphabetEnd; i++ {
			if alphabet[i] <= alphabet[i-1] {
				return 0, false, false
			}
		}
	}

	if len(key) < len(prefix)+len(suffix) {
		return 0, false, true
	}
	if len(prefix) > 0 && !bytes.Equal(prefix, key[:len(prefix)]) {
		return 0, false, true
	}
	keyAfterPrefix := key[len(prefix):]
	if len(suffix) > 0 && !bytes.HasSuffix(keyAfterPrefix, suffix) {
		return 0, false, true
	}
	targetMid := keyAfterPrefix[:len(keyAfterPrefix)-len(suffix)]
	if len(targetMid) > 32 {
		return 0, false, false
	}
	targetLen := len(targetMid)
	var targetCodes [32]byte
	var targetWord, wordMask uint64
	useWord := targetLen*symWidth <= 64 && targetLen > 0
	if alphaTable != nil {
		for i := range targetLen {
			c := alphaTable[targetMid[i]]
			if c == 0xff {
				return 0, false, true
			}
			targetCodes[i] = c
			if useWord {
				targetWord |= uint64(c) << uint(i*symWidth)
			}
		}
	} else {
		for i := range targetLen {
			b := targetMid[i]
			lo, hi := 0, alphabetEnd
			for lo < hi {
				mid := int(uint(lo+hi) >> 1)
				if alphabet[mid] < b {
					lo = mid + 1
				} else {
					hi = mid
				}
			}
			if lo >= alphabetEnd || alphabet[lo] != b {
				return 0, false, true
			}
			targetCodes[i] = byte(lo)
			if useWord {
				targetWord |= uint64(lo) << uint(i*symWidth)
			}
		}
	}
	if useWord {
		if targetLen*symWidth == 64 {
			wordMask = ^uint64(0)
		} else {
			wordMask = (uint64(1) << uint(targetLen*symWidth)) - 1
		}
	}
	codes := targetCodes[:targetLen]

	data := kv.Data()
	numBlocks := (k.Rows + compactstream.RestartRows - 1) / compactstream.RestartRows
	if numBlocks*4 > len(data) {
		return 0, false, false
	}
	dataBits := len(data) * 8
	symMask := uint64(1<<uint(symWidth)) - 1
	alphaLen := uint64(alphabetEnd)
	uSymWidth := uint(symWidth)

	loBlock, hiBlock := 0, numBlocks
	if sc != nil && numBlocks >= vkl1.MinBlocks && useWord {
		firstOff := binary.LittleEndian.Uint32(data[0:])
		lastOff := binary.LittleEndian.Uint32(data[(numBlocks-1)*4:])
		if !sc.vkl1.Matches(len(data), k.Rows, firstOff, lastOff, compactstream.KindAlphabet) {
			sc.vkl1.FitAlpha(data, dataBits, k.Rows, numBlocks, symWidth, symMask, alphaLen, firstOff, lastOff)
		}
		if sc.vkl1.State == vkl1.StateActive && targetLen == int(sc.vkl1.DigitLen) && alphaLen == sc.vkl1.AlphaN {
			if targetVal, ok := vkl1.EncodeAlphabetKey(codes, alphaLen); ok {
				if pos, exact, ok := vkl1.LocateAlphaBlock(data, dataBits, k.Rows, numBlocks, targetLen, symWidth, symMask, alphaLen, useWord, targetWord, wordMask, codes, targetVal, &sc.vkl1); ok {
					if exact {
						return pos, true, true
					}
					loBlock = pos
					hiBlock = pos
				}
			}
		}
	}
	suffixMayReorder := len(suffix) != 0 && (suffix[0] > alphabet[0] || (suffix[0] == alphabet[0] && len(suffix) > 1))
	cmpAt := func(bitPos, candLen int) (int, bool) {
		if candLen != targetLen && suffixMayReorder {
			return 0, false
		}
		if useWord && candLen == targetLen {
			return cmpAlphabetWord(data, dataBits, bitPos, targetLen, symWidth, uSymWidth, symMask, alphaLen, wordMask, targetWord, codes)
		}
		return cmpAlphabetCodes(data, dataBits, bitPos, candLen, symWidth, symMask, alphaLen, codes)
	}
	for loBlock < hiBlock {
		midBlock := int(uint(loBlock+hiBlock) >> 1)
		base, lengthWidth, headerEnd, bitPos, ok := decodeAlphabetBlockHeader(data, midBlock, k.Rows)
		if !ok {
			return 0, false, false
		}
		length := base
		if lengthWidth != 0 {
			length += compactstream.ReadBits(data, headerEnd*8, lengthWidth)
		}
		if length > DefaultMaxExtentBytes {
			return 0, false, false
		}
		cmp, valid := cmpAt(bitPos, int(length))
		if !valid {
			return 0, false, false
		}
		if cmp == 0 {
			return midBlock * compactstream.RestartRows, true, true
		}
		if cmp < 0 {
			loBlock = midBlock + 1
		} else {
			hiBlock = midBlock
		}
	}
	if loBlock == 0 {
		return 0, false, true
	}
	block := loBlock - 1
	rowStart := block * compactstream.RestartRows
	rowEnd := min(rowStart+compactstream.RestartRows, k.Rows)
	if rowStart+1 >= rowEnd {
		return 0, false, true
	}
	base, lengthWidth, headerEnd, dataBit, ok := decodeAlphabetBlockHeader(data, block, k.Rows)
	if !ok {
		return 0, false, false
	}
	rowsInBlock := rowEnd - rowStart
	if lengthWidth == 0 {
		if base > DefaultMaxExtentBytes {
			return 0, false, false
		}
		middleLen := int(base)
		if middleLen != targetLen {
			return 0, false, true
		}
		strideBits := middleLen * symWidth
		for lo, hi := 1, rowsInBlock; lo < hi; {
			mid := int(uint(lo+hi) >> 1)
			cmp, valid := cmpAt(dataBit+mid*strideBits, middleLen)
			if !valid {
				return 0, false, false
			}
			if cmp == 0 {
				return rowStart + mid, true, true
			}
			if cmp < 0 {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		return 0, false, true
	}
	lengthBit := headerEnd * 8
	bitPos := dataBit
	var lenWord uint64
	lenMask := (uint64(1) << uint(lengthWidth)) - 1
	uLenWidth := uint(lengthWidth)
	bitsLeft := 0
	useLenWord := lengthWidth <= 16
	for r := range rowsInBlock {
		var l int
		if useLenWord {
			if bitsLeft < lengthWidth {
				nextByte := lengthBit >> 3
				if nextByte+8 <= len(data) {
					lenWord = binary.LittleEndian.Uint64(data[nextByte:]) >> uint(lengthBit&7)
					bitsLeft = 64 - (lengthBit & 7)
				} else {
					l = int(base) + int(compactstream.ReadBits(data, lengthBit, lengthWidth))
					lengthBit += lengthWidth
					bitsLeft = 0
					goto gotLen
				}
			}
			l = int(base) + int(lenWord&lenMask)
			lenWord >>= uLenWidth
			bitsLeft -= lengthWidth
			lengthBit += lengthWidth
		} else {
			l = int(base) + int(compactstream.ReadBits(data, lengthBit, lengthWidth))
			lengthBit += lengthWidth
		}
	gotLen:
		if r > 0 && l != targetLen && suffixMayReorder {
			return 0, false, false
		}
		if r > 0 && l == targetLen {
			cmp, valid := cmpAt(bitPos, l)
			if !valid {
				return 0, false, false
			}
			if cmp == 0 {
				return rowStart + r, true, true
			}
			if cmp > 0 {
				return 0, false, true
			}
		}
		bitPos += l * symWidth
	}
	return 0, false, true
}
