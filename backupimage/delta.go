package backupimage

import (
	"encoding/binary"
	"errors"
	"slices"
	"sync"

	"github.com/pierrec/lz4/v4"
)

const (
	// EntryHeaderLen is the fixed byte length of an image delta entry header:
	// nameLen(1) + offset(8) + size(8) + payloadLen(4).
	EntryHeaderLen = 21
	// MaxNameLen is the maximum entry name length in bytes.
	MaxNameLen = 255
	// PackedOffsetBit marks an entry offset as LZ4 block-packed payload.
	PackedOffsetBit uint64 = 1 << 63
	// BlockSize is the fixed 64 KiB transfer and compression block size.
	BlockSize = 64 << 10
)

var (
	// ErrGap indicates a corrupt, truncated, or out-of-bounds image delta entry.
	ErrGap = errors.New("backupimage: image delta gap or corrupt entry")
	// ErrOverflow indicates an image delta exceeds its configured frame limit.
	ErrOverflow = errors.New("backupimage: image delta exceeds frame limit")
)

// Delta is a bounded sequence of framed physical appends from one cut.
type Delta []byte

// EncodeEntryHeader writes an EntryHeaderLen-byte entry header into dst[:21+len(name)].
func EncodeEntryHeader(dst []byte, name string, off, size uint64, length uint32) {
	dst[0] = byte(len(name))
	binary.LittleEndian.PutUint64(dst[1:], off)
	binary.LittleEndian.PutUint64(dst[9:], size)
	binary.LittleEndian.PutUint32(dst[17:], length)
	copy(dst[EntryHeaderLen:], name)
}

// Reserve appends an entry header and returns the writable n-byte payload slice.
// When the frame would exceed maxBytes, it compacts eligible existing entries
// using skipName exclusion (for example, keeping "txn.vtm" mutable) before
// returning ErrOverflow (when off == 0 && size != 0) or ErrGap.
func (d *Delta) Reserve(name string, off, size, n uint64, maxBytes int, skipName string) ([]byte, error) {
	if len(name) > MaxNameLen || n == 0 || n > uint64(maxBytes) {
		return nil, ErrGap
	}
	k := EntryHeaderLen + len(name) + int(n)
	if len(*d)+k > maxBytes {
		if err := d.Compact(skipName); err != nil {
			return nil, err
		}
		if len(*d)+k > maxBytes {
			if off == 0 && size != 0 {
				return nil, ErrOverflow
			}
			return nil, ErrGap
		}
	}
	start := len(*d)
	*d = slices.Grow(*d, k)[:start+k]
	b := (*d)[start:]
	EncodeEntryHeader(b, name, off, size, uint32(n))
	return b[EntryHeaderLen+len(name):], nil
}

// Take decodes and consumes the next framed entry from d.
func (d *Delta) Take() (name []byte, off, size uint64, data []byte, err error) {
	b := *d
	if len(b) < EntryHeaderLen {
		return nil, 0, 0, nil, ErrGap
	}
	start := EntryHeaderLen + int(b[0])
	if start > len(b) {
		return nil, 0, 0, nil, ErrGap
	}
	n := binary.LittleEndian.Uint32(b[17:])
	if n == 0 || uint64(n)+uint64(start) > uint64(len(b)) {
		return nil, 0, 0, nil, ErrGap
	}
	end := start + int(n)
	*d = b[end:]
	return b[EntryHeaderLen:start], binary.LittleEndian.Uint64(b[1:]), binary.LittleEndian.Uint64(b[9:]), b[start:end], nil
}

// Finish compacts remaining eligible entries if any entry in d is already packed.
func (d *Delta) Finish(skipName string) error {
	if len(*d) < BlockSize {
		return nil
	}
	for rest := *d; len(rest) > 0; {
		_, off, _, _, err := rest.Take()
		if err != nil {
			return err
		}
		if off&PackedOffsetBit != 0 {
			return d.Compact(skipName)
		}
	}
	return nil
}

// Compact packs eligible unpacked entries (>= BlockSize, off != 0, size == 0,
// name != skipName) in place using 64 KiB LZ4 blocks.
func (d *Delta) Compact(skipName string) error {
	var packer *BlockPacker
	defer func() {
		if packer != nil {
			packer.Release()
		}
	}()
	rest := *d
	out := rest[:0]
	for len(rest) > 0 {
		entry := rest
		name, off, size, data, err := rest.Take()
		if err != nil {
			return err
		}
		head := entry[:EntryHeaderLen+len(name)]
		if off != 0 && size == 0 && off&PackedOffsetBit == 0 &&
			(skipName == "" || string(name) != skipName) && len(data) >= BlockSize {
			if packer == nil {
				packer = BorrowBlockPacker()
			}
			if packed := packer.PackInPlace(data); len(packed) < len(data) {
				binary.LittleEndian.PutUint64(head[1:], off|PackedOffsetBit)
				binary.LittleEndian.PutUint64(head[9:], uint64(len(data)))
				binary.LittleEndian.PutUint32(head[17:], uint32(len(packed)))
				data = packed
			}
		}
		out = append(out, head...)
		out = append(out, data...)
	}
	*d = out
	return nil
}

// BlockPacker holds a reusable LZ4 compressor and 64 KiB scratch buffer.
type BlockPacker struct {
	compressor lz4.Compressor
	scratch    [BlockSize]byte
}

var blockPackerPool = sync.Pool{
	New: func() any { return new(BlockPacker) },
}

// BorrowBlockPacker retrieves a pooled BlockPacker. Call Release when done.
func BorrowBlockPacker() *BlockPacker {
	return blockPackerPool.Get().(*BlockPacker)
}

// Release returns p to the pool. Safe on nil receiver.
func (p *BlockPacker) Release() {
	if p != nil {
		blockPackerPool.Put(p)
	}
}

// CompressBlock returns the LZ4-compressed block if strictly smaller than block,
// otherwise returns block unchanged. The returned slice aliases p's scratch.
func (p *BlockPacker) CompressBlock(block []byte) []byte {
	limit := min(len(block), len(p.scratch))
	n, err := p.compressor.CompressBlock(block, p.scratch[:limit])
	if err == nil && n > 0 && n < len(block) {
		return p.scratch[:n]
	}
	return block
}

// PackInPlace compresses data into length-prefixed 64 KiB blocks in place when
// the packed form is strictly smaller than data. Otherwise returns data unchanged.
func (p *BlockPacker) PackInPlace(data []byte) []byte {
	overhead := 4 * ((len(data) + BlockSize - 1) / BlockSize)
	out := data[:0]
	for at := 0; at < len(data); at += BlockSize {
		block := data[at:min(at+BlockSize, len(data))]
		stored := p.CompressBlock(block)
		if len(out) == 0 {
			if len(stored)+overhead >= len(block) {
				continue
			}
			for i := at/BlockSize - 1; i >= 0; i-- {
				pos := i * (BlockSize + 4)
				copy(data[pos+4:], data[i*BlockSize:(i+1)*BlockSize])
				binary.LittleEndian.PutUint32(data[pos:], BlockSize)
			}
			out = data[:at+4*(at/BlockSize)]
		}
		out = binary.LittleEndian.AppendUint32(out, uint32(len(stored)))
		out = append(out, stored...)
	}
	if len(out) == 0 {
		return data
	}
	return out
}

// SplitOutput counts emitted bytes during sizing and forwards them during replay.
// Write must consume its argument before returning.
type SplitOutput struct {
	Write func([]byte) error
	Size  uint64
}

// Emit accounts for raw and invokes Write when non-nil.
func (o *SplitOutput) Emit(raw []byte) error {
	o.Size += uint64(len(raw))
	if o.Write != nil {
		return o.Write(raw)
	}
	return nil
}

// PackedAppender streams or packs a length-bounded sequence of records into a
// framed Delta entry using caller-supplied BlockSize buffers.
type PackedAppender struct {
	name     string
	encoded  int
	packer   *BlockPacker
	rawBuf   []byte
	readBuf  []byte
	out      Delta
	start    int
	payload  int
	buf      []byte
	left     uint64
	maxDelta int
}

// Begin initializes a packed in-memory Delta entry append.
func (a *PackedAppender) Begin(d Delta, name string, off, length uint64, maxDelta, maxEntry int, rawBuf, readBuf []byte) error {
	if len(name) > MaxNameLen || length > uint64(maxEntry) {
		return ErrGap
	}
	if length < BlockSize || len(d)+EntryHeaderLen+len(name) >= maxDelta {
		return ErrOverflow
	}
	a.name = name
	a.encoded = 0
	a.rawBuf = rawBuf
	a.readBuf = readBuf
	a.packer = BorrowBlockPacker()
	a.left = length
	a.maxDelta = maxDelta
	a.buf = a.rawBuf[:0]
	a.start = len(d)
	a.payload = len(d) + EntryHeaderLen + len(name)
	a.out = slices.Grow(d, EntryHeaderLen+len(name))[:a.payload]
	EncodeEntryHeader(a.out[a.start:], name, off|PackedOffsetBit, length, 0)
	return nil
}

// Release returns any borrowed BlockPacker.
func (a *PackedAppender) Release() {
	if a.packer != nil {
		a.packer.Release()
		a.packer = nil
	}
}

// Encoded returns the total compressed bytes emitted through WriteTo.
func (a *PackedAppender) Encoded() int { return a.encoded }

// Write appends raw into the in-memory packed Delta entry.
func (a *PackedAppender) Write(raw []byte) error { return a.WriteTo(raw, nil) }

// WriteTo packs raw into 64 KiB LZ4 blocks, emitting via emit when non-nil or
// appending to the internal Delta buffer otherwise.
func (a *PackedAppender) WriteTo(raw []byte, emit func([]byte) error) error {
	if uint64(len(raw)) > a.left {
		return ErrGap
	}
	a.left -= uint64(len(raw))
	for len(raw) > 0 {
		k := min(len(raw), BlockSize-len(a.buf))
		a.buf = append(a.buf, raw[:k]...)
		raw = raw[k:]
		if len(a.buf) == BlockSize || a.left == 0 && len(raw) == 0 {
			stored := a.packer.CompressBlock(a.buf)
			if emit != nil {
				a.encoded += 4 + len(stored)
				if err := emit(binary.LittleEndian.AppendUint32(a.readBuf[:0], uint32(len(stored)))); err != nil {
					return err
				}
				if err := emit(stored); err != nil {
					return err
				}
			} else {
				if len(a.out)+4+len(stored) > a.maxDelta {
					return ErrOverflow
				}
				a.out = binary.LittleEndian.AppendUint32(a.out, uint32(len(stored)))
				a.out = append(a.out, stored...)
			}
			a.buf = a.buf[:0]
		}
	}
	return nil
}

// Finish finalizes the entry length header and updates d.
func (a *PackedAppender) Finish(d *Delta) error {
	size := len(a.out) - a.payload
	if a.left != 0 {
		return ErrGap
	}
	if uint64(size) >= binary.LittleEndian.Uint64(a.out[a.start+9:]) {
		return ErrOverflow
	}
	binary.LittleEndian.PutUint32(a.out[a.start+17:], uint32(size))
	*d = a.out
	return nil
}

// StartEntry initializes a framed unpacked entry header in buf for streaming records.
func (a *PackedAppender) StartEntry(name string, buf []byte, off uint64) []byte {
	a.name = name
	a.buf = buf[:EntryHeaderLen+len(name)]
	EncodeEntryHeader(a.buf, name, off, 0, 0)
	return a.buf
}

// FlushRecords finalizes the current buffered entry length and emits it to out.
func (a *PackedAppender) FlushRecords(out *SplitOutput) error {
	binary.LittleEndian.PutUint32(a.buf[17:], uint32(len(a.buf)-EntryHeaderLen-len(a.name)))
	err := out.Emit(a.buf)
	a.buf = a.buf[:0]
	return err
}

// StreamRecord coalesces raw records into a.buf and emits oversized single
// records as a header followed immediately by raw.
func (a *PackedAppender) StreamRecord(out *SplitOutput, name string, rawBuf, raw []byte, off uint64) error {
	if len(a.buf) > 0 && len(raw) > cap(a.buf)-len(a.buf) {
		if err := a.FlushRecords(out); err != nil {
			return err
		}
	}
	if len(a.buf) == 0 {
		a.StartEntry(name, rawBuf, off)
		if len(raw) > cap(a.buf)-len(a.buf) {
			binary.LittleEndian.PutUint32(a.buf[17:], uint32(len(raw)))
			if err := out.Emit(a.buf); err != nil {
				return err
			}
			a.buf = a.buf[:0]
			return out.Emit(raw)
		}
	}
	a.buf = append(a.buf, raw...)
	return nil
}

// Inflater reuses at most one entry's worth of decoded bytes when unpacking
// LZ4 block-packed Delta entries. Unpacked entries borrow d directly.
type Inflater struct {
	raw []byte
}

// Take decodes the next entry from d, decompressing if PackedOffsetBit is set.
func (z *Inflater) Take(d *Delta, minOff, maxEnd, maxSize uint64, skipName string) (name []byte, off, size uint64, data []byte, err error) {
	return z.take(d, minOff, maxEnd, maxSize, skipName, nil)
}

// Apply streams the next entry from d into patch without allocating the full
// decoded entry for packed payloads.
func (z *Inflater) Apply(d *Delta, minOff, maxEnd, maxSize uint64, skipName string, patch func(string, int64, uint64, []byte) error) error {
	name, off, size, data, err := z.take(d, minOff, maxEnd, maxSize, skipName, patch)
	if err != nil || data == nil {
		return err
	}
	return patch(string(name), int64(off), size, data)
}

func (z *Inflater) take(
	d *Delta,
	minOff, maxEnd, maxSize uint64,
	skipName string,
	patch func(string, int64, uint64, []byte) error,
) (name []byte, off, size uint64, data []byte, err error) {
	name, off, size, data, err = d.Take()
	if err != nil || off&PackedOffsetBit == 0 {
		return
	}
	off &^= PackedOffsetBit
	if off < minOff || (skipName != "" && string(name) == skipName) ||
		size > maxSize || uint64(len(data)) >= size || off > maxEnd-size {
		return nil, 0, 0, nil, ErrGap
	}
	need := int(size)
	var target string
	if patch != nil {
		need = min(need, BlockSize)
		target = string(name)
	}
	if cap(z.raw) < need {
		z.raw = make([]byte, need)
	}
	z.raw = z.raw[:need]
	dst := z.raw
	for left := int(size); left > 0; {
		if len(data) < 4 {
			return nil, 0, 0, nil, ErrGap
		}
		n := binary.LittleEndian.Uint32(data)
		data = data[4:]
		block := dst[:min(left, BlockSize)]
		if n == 0 || n > uint32(len(block)) || int(n) > len(data) {
			return nil, 0, 0, nil, ErrGap
		}
		if int(n) == len(block) {
			copy(block, data[:n])
		} else if got, e := lz4.UncompressBlock(data[:n], block); e != nil || got != len(block) {
			return nil, 0, 0, nil, ErrGap
		}
		data = data[n:]
		left -= len(block)
		if patch != nil {
			if err := patch(target, int64(off), 0, block); err != nil {
				return nil, 0, 0, nil, err
			}
			off += uint64(len(block))
		} else {
			dst = dst[len(block):]
		}
	}
	if len(data) != 0 {
		return nil, 0, 0, nil, ErrGap
	}
	if patch != nil {
		return nil, 0, 0, nil, nil
	}
	return name, off, 0, z.raw, nil
}
