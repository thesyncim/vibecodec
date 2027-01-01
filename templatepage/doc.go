// Package templatepage implements the VTP1 pattern-template page format for
// semi-structured text columns.
//
// Repeating literal templates are separated from variable part streams
// (bit-packed unsigned/signed integers with optional exact zero-padded decimal
// width, sorted short dictionaries, nibble-packed fixed-length uniform-case
// hex strings, and raw inline byte slots). Each page stores up to 16 templates
// (4-bit template ID per non-null row; omitted when a single template exists)
// and enforces canonical single-way splitting on both encode and load.
//
// Guarantees:
//   - Pure Go, zero CGO, zero unsafe.
//   - Fail-closed Open/Validate verification covering framing, CRC-32C,
//     canonical padding, bounds, overflow, dictionary ordering, and
//     unambiguous template splitting.
//   - Direct part-level filter pushdown (=, IN, LIKE, <, <=, >, >=, AND, OR)
//     without reconstructing full strings, with zero steady-state allocations
//     and a sound (exact / conservative-superset) contract.
//   - Partial in-place row updates touching only changed part streams, with
//     GF(2) CRC-32C patching via crc32cpatch for fixed-size edits and an
//     explicit NeedsReencode signal once growth exceeds 75% of original savings.
package templatepage
