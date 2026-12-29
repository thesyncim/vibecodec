package storeframe

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
)

const (
	PageCatalogMaxIndexColumns          = 8
	PageCatalogMaxLogicalIndexes        = 4096
	PageCatalogMaxPhysicalIndexes       = 64
	PageCatalogMaxSkipIndexes           = 8
	PageCatalogMaxSchemaFields          = 4096
	PageCatalogMaxTinIndexes            = 64
	PageCatalogMaxUniqueStrings         = 8840
	PageCatalogMaxStringBytes           = 1<<16 - 1
	PageCatalogMaxCanonicalBytes        = 32 << 20
	PageCatalogDigestSize               = 16
	PageCatalogCanonicalHeaderSize      = 64
	PageCatalogSegmentPageSize          = uint32(4096)
	PageCatalogSegmentPayloadHeaderSize = 64
	PageCatalogSegmentDataCapacity      = int(PageCatalogSegmentPageSize) -
		PageHeaderSize - PageTrailerSize - PageCatalogSegmentPayloadHeaderSize

	pageCatalogCanonicalVersion = DevelopmentFormatVersion
	pageCatalogSegmentVersion   = DevelopmentFormatVersion
)

const (
	PageCatalogSchemaNull uint16 = 1 << iota
	PageCatalogSchemaBool
	PageCatalogSchemaNumber
	PageCatalogSchemaInteger
	PageCatalogSchemaString
	PageCatalogSchemaArray
	PageCatalogSchemaObject
	PageCatalogSchemaAny = PageCatalogSchemaNull | PageCatalogSchemaBool |
		PageCatalogSchemaNumber | PageCatalogSchemaString |
		PageCatalogSchemaArray | PageCatalogSchemaObject

	pageCatalogSchemaKnown = PageCatalogSchemaAny | PageCatalogSchemaInteger
)

const (
	pageCatalogCanonicalSchema     = uint16(1)
	pageCatalogCanonicalSkipPaths  = uint16(1 << 1)
	pageCatalogCanonicalTinIndexes = uint16(1 << 2)
	pageCatalogIndexUnique         = byte(1)
	pageCatalogTinEncodingVersion  = uint16(1)
	pageCatalogTinRecordSize       = 8
)

var (
	pageCatalogCanonicalMagic = [8]byte{'S', 'J', 'C', 'A', 'T', 'C', '0', '0'}

	// ErrPageCatalogDefinition reports caller input that cannot have one
	// unambiguous canonical representation.
	ErrPageCatalogDefinition = errors.New("storeframe: invalid page catalog definition")
	// ErrPageCatalogCorrupt reports a malformed, non-canonical, out-of-bounds,
	// or mismatched catalog image or segment chain.
	ErrPageCatalogCorrupt = errors.New("storeframe: corrupt page catalog")
)

// PageCatalogIndex is one logical alias and its ordered physical exact-index paths.
type PageCatalogIndex struct {
	Name   string
	Paths  []string
	Unique bool
}

// PageCatalogSchemaField is one canonical RFC 6901 schema constraint.
type PageCatalogSchemaField struct {
	Path     string
	Types    uint16
	Required bool
}

// PageCatalogSchema is an optional schema. A nil schema means no schema; a
// non-nil zero value denotes an explicit PageCatalogSchemaAny root.
type PageCatalogSchema struct {
	Root   uint16
	Fields []PageCatalogSchemaField
}

// PageCatalogTinIndex is one declared full-text definition (name + RFC 6901 path).
type PageCatalogTinIndex struct {
	Name string
	Path string
}

// PageCatalogDefinition is the complete declarative configuration encoded in a
// canonical SJCATC00 catalog.
type PageCatalogDefinition struct {
	Indexes    []PageCatalogIndex
	TinIndexes []PageCatalogTinIndex
	SkipPaths  []string
	Schema     *PageCatalogSchema
}

type pageCatalogPhysicalDefinition struct {
	paths []string
}

// CanonicalPageCatalog owns immutable canonical SJCATC00 bytes and the decoded model.
type CanonicalPageCatalog struct {
	canonical []byte
	digest    [PageCatalogDigestSize]byte
	indexes   []PageCatalogIndex
	tin       []PageCatalogTinIndex
	physical  []pageCatalogPhysicalDefinition
	skipPaths []string
	schema    *PageCatalogSchema
}

// CanonicalSize returns the exact number of canonical catalog bytes.
func (c *CanonicalPageCatalog) CanonicalSize() int {
	if c == nil {
		return 0
	}
	return len(c.canonical)
}

// Digest returns the truncated SHA-256 identity carried by every catalog segment.
func (c *CanonicalPageCatalog) Digest() [PageCatalogDigestSize]byte {
	if c == nil {
		return [PageCatalogDigestSize]byte{}
	}
	return c.digest
}

// AppendCanonical appends the canonical catalog bytes to dst without aliasing internal storage.
func (c *CanonicalPageCatalog) AppendCanonical(dst []byte) []byte {
	if c == nil {
		return dst
	}
	return append(dst, c.canonical...)
}

// Equal reports exact canonical-byte equality.
func (c *CanonicalPageCatalog) Equal(other *CanonicalPageCatalog) bool {
	if c == nil || other == nil {
		return c == other
	}
	return c.digest == other.digest && bytes.Equal(c.canonical, other.canonical)
}

// Definition returns an independent canonical declarative copy.
func (c *CanonicalPageCatalog) Definition() PageCatalogDefinition {
	if c == nil {
		return PageCatalogDefinition{}
	}
	out := PageCatalogDefinition{
		Indexes:    clonePageCatalogIndexes(c.indexes),
		TinIndexes: clonePageCatalogTinIndexes(c.tin),
		SkipPaths:  slices.Clone(c.skipPaths),
	}
	if c.schema != nil {
		out.Schema = &PageCatalogSchema{
			Root:   c.schema.Root,
			Fields: slices.Clone(c.schema.Fields),
		}
	}
	return out
}

// PhysicalIndexCount returns the number of deduplicated physical exact-index layouts.
func (c *CanonicalPageCatalog) PhysicalIndexCount() int {
	if c == nil {
		return 0
	}
	return len(c.physical)
}

// PhysicalIndexes returns independent ordered path vectors in canonical durable-ID order.
func (c *CanonicalPageCatalog) PhysicalIndexes() [][]string {
	if c == nil {
		return nil
	}
	out := make([][]string, len(c.physical))
	for i, definition := range c.physical {
		out[i] = slices.Clone(definition.paths)
	}
	return out
}

// SegmentCount returns the deterministic number of 4 KiB pages required for this catalog.
func (c *CanonicalPageCatalog) SegmentCount() int {
	count, _ := c.SegmentCountFor(PageCatalogSegmentPageSize)
	return count
}

// SegmentCountFor returns the deterministic number of allocation-quantum pages
// required for this catalog under pageSize.
func (c *CanonicalPageCatalog) SegmentCountFor(pageSize uint32) (int, bool) {
	capacity, ok := pageCatalogSegmentDataCapacity(pageSize)
	if !ok {
		return 0, false
	}
	if c == nil || len(c.canonical) == 0 {
		return 0, true
	}
	return (len(c.canonical) + capacity - 1) / capacity, true
}

// BuildCanonicalPageCatalog validates, normalizes, deduplicates, front-codes,
// and encodes definition into its unique canonical SJCATC00 byte image.
func BuildCanonicalPageCatalog(definition PageCatalogDefinition) (*CanonicalPageCatalog, error) {
	normalized, physical, normalizedTin, err := normalizePageCatalogDefinition(definition)
	if err != nil {
		return nil, err
	}
	if len(normalized.Indexes) == 0 && len(normalizedTin) == 0 &&
		len(normalized.SkipPaths) == 0 && normalized.Schema == nil {
		return &CanonicalPageCatalog{}, nil
	}
	stringsTable, stringIDs, err := pageCatalogStrings(normalized, physical)
	if err != nil {
		return nil, err
	}
	stringBytes := 0
	previous := ""
	for _, value := range stringsTable {
		prefix := pageCatalogCommonPrefix(previous, value)
		stringBytes += 4 + len(value) - prefix
		previous = value
	}
	physicalBytes := 0
	for _, def := range physical {
		physicalBytes += 2 + 2*len(def.paths)
	}
	total64 := uint64(PageCatalogCanonicalHeaderSize) +
		uint64(stringBytes) + uint64(physicalBytes) +
		uint64(len(normalized.Indexes))*4 +
		uint64(len(normalized.SkipPaths))*2 +
		uint64(len(normalizedTin))*pageCatalogTinRecordSize
	if normalized.Schema != nil {
		total64 += uint64(len(normalized.Schema.Fields)) * 6
	}
	if total64 > PageCatalogMaxCanonicalBytes {
		return nil, fmt.Errorf(
			"%w: canonical image has %d bytes, maximum is %d",
			ErrPageCatalogDefinition, total64, PageCatalogMaxCanonicalBytes,
		)
	}
	canonical := make([]byte, int(total64))
	copy(canonical[0:8], pageCatalogCanonicalMagic[:])
	binary.LittleEndian.PutUint32(canonical[8:12], pageCatalogCanonicalVersion)
	binary.LittleEndian.PutUint16(canonical[12:14], PageCatalogCanonicalHeaderSize)
	flags := uint16(0)
	schemaFields := 0
	schemaRoot := uint16(0)
	if normalized.Schema != nil {
		flags |= pageCatalogCanonicalSchema
		schemaFields = len(normalized.Schema.Fields)
		schemaRoot = normalized.Schema.Root
	}
	if len(normalized.SkipPaths) != 0 {
		flags |= pageCatalogCanonicalSkipPaths
	}
	if len(normalizedTin) != 0 {
		flags |= pageCatalogCanonicalTinIndexes
	}
	binary.LittleEndian.PutUint16(canonical[14:16], flags)
	binary.LittleEndian.PutUint32(canonical[16:20], uint32(len(canonical)))
	binary.LittleEndian.PutUint32(canonical[20:24], uint32(len(stringsTable)))
	binary.LittleEndian.PutUint32(canonical[24:28], uint32(len(physical)))
	binary.LittleEndian.PutUint32(canonical[28:32], uint32(len(normalized.Indexes)))
	binary.LittleEndian.PutUint32(canonical[32:36], uint32(schemaFields))
	binary.LittleEndian.PutUint32(canonical[36:40], uint32(stringBytes))
	binary.LittleEndian.PutUint32(canonical[40:44], uint32(physicalBytes))
	binary.LittleEndian.PutUint16(canonical[44:46], schemaRoot)
	binary.LittleEndian.PutUint32(canonical[46:50], uint32(len(normalized.SkipPaths)))
	binary.LittleEndian.PutUint32(canonical[50:54], uint32(len(normalizedTin)))
	if len(normalizedTin) != 0 {
		binary.LittleEndian.PutUint16(canonical[54:56], pageCatalogTinEncodingVersion)
	}

	cursor := PageCatalogCanonicalHeaderSize
	previous = ""
	for _, value := range stringsTable {
		prefix := pageCatalogCommonPrefix(previous, value)
		suffix := value[prefix:]
		binary.LittleEndian.PutUint16(canonical[cursor:cursor+2], uint16(prefix))
		binary.LittleEndian.PutUint16(canonical[cursor+2:cursor+4], uint16(len(suffix)))
		copy(canonical[cursor+4:], suffix)
		cursor += 4 + len(suffix)
		previous = value
	}
	lookup := func(s string) uint16 {
		id, _ := stringIDs.GetString(s)
		return id
	}
	for _, def := range physical {
		canonical[cursor] = byte(len(def.paths))
		cursor += 2
		for _, path := range def.paths {
			binary.LittleEndian.PutUint16(canonical[cursor:cursor+2], lookup(path))
			cursor += 2
		}
	}
	for _, index := range normalized.Indexes {
		physicalID := pageCatalogPhysicalIndex(physical, index.Paths)
		binary.LittleEndian.PutUint16(canonical[cursor:cursor+2], lookup(index.Name))
		canonical[cursor+2] = byte(physicalID)
		if index.Unique {
			canonical[cursor+3] = pageCatalogIndexUnique
		}
		cursor += 4
	}
	for _, path := range normalized.SkipPaths {
		binary.LittleEndian.PutUint16(canonical[cursor:cursor+2], lookup(path))
		cursor += 2
	}
	if normalized.Schema != nil {
		for _, field := range normalized.Schema.Fields {
			binary.LittleEndian.PutUint16(canonical[cursor:cursor+2], lookup(field.Path))
			binary.LittleEndian.PutUint16(canonical[cursor+2:cursor+4], field.Types)
			if field.Required {
				canonical[cursor+4] = 1
			}
			cursor += 6
		}
	}
	for _, tin := range normalizedTin {
		binary.LittleEndian.PutUint16(canonical[cursor:cursor+2], lookup(tin.Name))
		binary.LittleEndian.PutUint16(canonical[cursor+2:cursor+4], lookup(tin.Path))
		binary.LittleEndian.PutUint16(canonical[cursor+4:cursor+6], pageCatalogTinEncodingVersion)
		cursor += pageCatalogTinRecordSize
	}
	if cursor != len(canonical) {
		panic("page catalog size calculation disagrees with encoder")
	}
	return &CanonicalPageCatalog{
		canonical: canonical,
		digest:    pageCatalogDigest(canonical),
		indexes:   normalized.Indexes,
		tin:       normalizedTin,
		physical:  physical,
		skipPaths: normalized.SkipPaths,
		schema:    normalized.Schema,
	}, nil
}

// OpenCanonicalPageCatalog validates and clones src, rejecting any non-canonical encoding.
func OpenCanonicalPageCatalog(src []byte) (*CanonicalPageCatalog, error) {
	if len(src) == 0 {
		return &CanonicalPageCatalog{}, nil
	}
	return openOwnedCanonicalPageCatalog(slices.Clone(src))
}

func openOwnedCanonicalPageCatalog(canonical []byte) (*CanonicalPageCatalog, error) {
	if len(canonical) == 0 {
		return &CanonicalPageCatalog{}, nil
	}
	definition, physical, err := decodeCanonicalPageCatalogDefinition(canonical)
	if err != nil {
		return nil, err
	}
	return &CanonicalPageCatalog{
		canonical: canonical,
		digest:    pageCatalogDigest(canonical),
		indexes:   definition.Indexes,
		tin:       definition.TinIndexes,
		physical:  physical,
		skipPaths: definition.SkipPaths,
		schema:    definition.Schema,
	}, nil
}
