// Package vsb1 implements the snapshot-pinned, Castagnoli CRC-32C-verified,
// zero-copy VSB1 sidecar bundle wire codec.
//
// Layout (little-endian):
//
//	Header (88 B):
//	  magic("VSB1", 4B) | ver(u8=2) | flags(u8=0) | reserved(u16=0) |
//	  storeID(16B) | generation(u64) |
//	  primaryRoot.Offset(u64) | primaryRoot.LogicalID(u64) | primaryRoot.Generation(u64) |
//	  primaryRoot.Length(u32) | primaryRoot.Kind(u8) | pad(3B) |
//	  fileEnd(u64) | rowCount(u64)
//	Section table (40 B = 5 * {offset u32, length u32}):
//	  [0] VZM1, [1] TBI1, [2] TDI1, [3] TVC1, [4] VST1
//	Payloads: contiguous sections matching table exactly (no gaps, no trailing bytes).
//	Trailer: 4-byte Castagnoli CRC-32C over header + table + payloads.
package vsb1

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/thesyncim/vibecodec/vcs1"
	"github.com/thesyncim/vibekit/crc32c"
	"github.com/thesyncim/vibekit/pageio"
	"github.com/thesyncim/vibemem/memlife"
)

const (
	magic0     = 'V'
	magic1     = 'S'
	magic2     = 'B'
	magic3     = '1'
	version    = 2
	baseHdrLen = 88
	secCount   = 5
	secTblLen  = secCount * 8
	// HeaderLen is the fixed byte length of the VSB1 header and section table.
	HeaderLen = baseHdrLen + secTblLen // 128 B
	// TrailerLen is the byte length of the Castagnoli CRC-32C trailer.
	TrailerLen = 4

	maxFileBytes = (1 << 31) - 1 // fits in signed int32 on 32-bit targets
)

// ErrCorrupt is returned when a VSB1 bundle fails framing, CRC-32C, section
// bounds, or trailing-byte checks.
var ErrCorrupt = errors.New("vsb1: corrupt VSB1 sidecar bundle")

// PageRef describes the storage-independent root reference embedded in a VSB1
// header.
type PageRef struct {
	Offset     uint64
	LogicalID  uint64
	Generation uint64
	Length     uint32
	Kind       uint8
}

// Identity stamps a VSB1 bundle to an exact immutable durable snapshot cut.
type Identity struct {
	StoreID     [16]byte
	Generation  uint64
	PrimaryRoot PageRef
	FileEnd     uint64
	RowCount    uint64
}

// Sections holds the five optional encoded sub-sections of a VSB1 bundle.
type Sections struct {
	VZM1 []byte
	TBI1 []byte
	TDI1 []byte
	TVC1 []byte
	VCS1 []byte // VST1 statistics block
}

// View is a zero-copy validated view directly over VSB1 file or mmap bytes.
type View struct {
	Identity Identity
	Sections Sections
	Raw      []byte
	Verified bool
}

// OpenVCS1Stats validates and opens the embedded VST1 stats section, if present.
// Returns (false, nil) when the bundle carries no VST1 section.
func (v *View) OpenVCS1Stats(dst *vcs1.VCS1StatsView) (bool, error) {
	if v == nil || !v.Verified || len(v.Sections.VCS1) == 0 {
		return false, nil
	}
	if err := vcs1.OpenVCS1Into(v.Sections.VCS1, dst); err != nil {
		return false, err
	}
	return true, nil
}

// AppendInto encodes id and sec into a single Castagnoli CRC-32C-protected
// VSB1 block appended to dst.
func AppendInto(dst []byte, id Identity, sec Sections) ([]byte, error) {
	parts := [secCount][]byte{sec.VZM1, sec.TBI1, sec.TDI1, sec.TVC1, sec.VCS1}
	total := uint64(HeaderLen) + uint64(TrailerLen)
	for _, p := range parts {
		total += uint64(len(p))
	}
	if total > uint64(maxFileBytes) {
		return dst, fmt.Errorf("vsb1: bundle size %d exceeds limit %d", total, uint64(maxFileBytes))
	}

	start := len(dst)
	var hdr [HeaderLen]byte
	hdr[0], hdr[1], hdr[2], hdr[3] = magic0, magic1, magic2, magic3
	hdr[4] = version
	copy(hdr[8:24], id.StoreID[:])
	binary.LittleEndian.PutUint64(hdr[24:32], id.Generation)
	binary.LittleEndian.PutUint64(hdr[32:40], id.PrimaryRoot.Offset)
	binary.LittleEndian.PutUint64(hdr[40:48], id.PrimaryRoot.LogicalID)
	binary.LittleEndian.PutUint64(hdr[48:56], id.PrimaryRoot.Generation)
	binary.LittleEndian.PutUint32(hdr[56:60], id.PrimaryRoot.Length)
	hdr[60] = id.PrimaryRoot.Kind
	binary.LittleEndian.PutUint64(hdr[64:72], id.FileEnd)
	binary.LittleEndian.PutUint64(hdr[72:80], id.RowCount)
	// Bytes 80..87 reserved zero.

	off := uint32(HeaderLen)
	for i, p := range parts {
		tbl := baseHdrLen + i*8
		binary.LittleEndian.PutUint32(hdr[tbl:tbl+4], off)
		binary.LittleEndian.PutUint32(hdr[tbl+4:tbl+8], uint32(len(p)))
		off += uint32(len(p))
	}
	dst = append(dst, hdr[:]...)
	for _, p := range parts {
		dst = append(dst, p...)
	}
	crc := crc32c.Checksum(dst[start:])
	return binary.LittleEndian.AppendUint32(dst, crc), nil
}

// OpenInto validates raw fail-closed (magic, version, reserved bytes,
// Castagnoli CRC-32C, exact contiguous section offsets, no trailing bytes) and
// populates zero-copy sub-slices into dst.
func OpenInto(raw []byte, dst *View) error {
	if dst == nil || len(raw) < HeaderLen+TrailerLen || int64(len(raw)) > int64(maxFileBytes) {
		return ErrCorrupt
	}
	if raw[0] != magic0 || raw[1] != magic1 || raw[2] != magic2 || raw[3] != magic3 || raw[4] != version {
		return ErrCorrupt
	}
	if raw[5] != 0 || raw[6] != 0 || raw[7] != 0 || raw[61] != 0 || raw[62] != 0 || raw[63] != 0 {
		return ErrCorrupt
	}
	for i := 80; i < 88; i++ {
		if raw[i] != 0 {
			return ErrCorrupt
		}
	}
	end := len(raw) - TrailerLen
	if crc32c.Checksum(raw[:end]) != binary.LittleEndian.Uint32(raw[end:]) {
		return ErrCorrupt
	}

	var id Identity
	copy(id.StoreID[:], raw[8:24])
	id.Generation = binary.LittleEndian.Uint64(raw[24:32])
	id.PrimaryRoot = PageRef{
		Offset:     binary.LittleEndian.Uint64(raw[32:40]),
		LogicalID:  binary.LittleEndian.Uint64(raw[40:48]),
		Generation: binary.LittleEndian.Uint64(raw[48:56]),
		Length:     binary.LittleEndian.Uint32(raw[56:60]),
		Kind:       raw[60],
	}
	id.FileEnd = binary.LittleEndian.Uint64(raw[64:72])
	id.RowCount = binary.LittleEndian.Uint64(raw[72:80])

	var slices [secCount][]byte
	cur := uint64(HeaderLen)
	for i := range secCount {
		tbl := baseHdrLen + i*8
		sOff := uint64(binary.LittleEndian.Uint32(raw[tbl : tbl+4]))
		sLen := uint64(binary.LittleEndian.Uint32(raw[tbl+4 : tbl+8]))
		if sOff != cur || sOff+sLen > uint64(end) {
			return ErrCorrupt
		}
		if sLen > 0 {
			slices[i] = raw[sOff : sOff+sLen]
		}
		cur += sLen
	}
	if cur != uint64(end) {
		return ErrCorrupt
	}

	dst.Identity = id
	dst.Sections = Sections{
		VZM1: slices[0],
		TBI1: slices[1],
		TDI1: slices[2],
		TVC1: slices[3],
		VCS1: slices[4],
	}
	dst.Raw = raw
	dst.Verified = true
	return nil
}

// WriteFileAtomic writes data to a temporary file in path's parent directory,
// fsyncs it, and atomically renames it into place.
func WriteFileAtomic(path, pattern string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := pageio.DataSync(tmp); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// WriteFileAtomicVSB1 writes a validated VSB1 byte slice via temp file + fsync
// + atomic rename in path's parent directory.
func WriteFileAtomicVSB1(path string, data []byte) error {
	var check View
	if err := OpenInto(data, &check); err != nil {
		return err
	}
	return WriteFileAtomic(path, ".vsb1-*.tmp", data)
}

// MmapFile owns a read-only mapping (or fallback slice) backing a View.
type MmapFile struct {
	mu      sync.Mutex
	View    View
	mapped  []byte
	isMap   bool
	trackID uint64
}

// OpenMmap opens path read-only, maps it (falling back to ReadFull on non-unix
// targets), validates the entire VSB1 CRC-32C and section table, and returns a
// zero-copy MmapFile. Unmaps and cleans up on any error.
func OpenMmap(path string) (*MmapFile, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	sz := st.Size()
	if sz < int64(HeaderLen+TrailerLen) || sz > maxFileBytes {
		return nil, ErrCorrupt
	}
	data, isMap, err := mmapReadOnlyFile(f, int(sz))
	if err != nil {
		return nil, err
	}
	var trackID uint64
	if isMap && cap(data) > 0 {
		trackID = memlife.RecordAlloc(memlife.TagStoreIOArena, uint64(cap(data)))
	}
	mf := &MmapFile{mapped: data, isMap: isMap, trackID: trackID}
	if err := OpenInto(data, &mf.View); err != nil {
		_ = mf.Close()
		return nil, err
	}
	return mf, nil
}

// Close releases the underlying mmap (if mapped). Safe to call multiple times.
// If munmap fails, the mapping remains tracked in memlife so a caller can retry.
func (m *MmapFile) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.mapped == nil {
		return nil
	}
	data := m.mapped
	isMap := m.isMap
	trackID := m.trackID
	if isMap {
		if err := munmapReadOnly(data); err != nil {
			return err
		}
		if cap(data) > 0 {
			memlife.RecordFree(memlife.TagStoreIOArena, trackID, uint64(cap(data)))
		}
	}
	m.mapped = nil
	m.isMap = false
	m.trackID = 0
	m.View = View{}
	return nil
}
