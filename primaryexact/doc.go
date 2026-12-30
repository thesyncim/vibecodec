// Package primaryexact implements storage-independent SJPAGE00 wire codecs,
// fail-closed admission validators, graph reference streaming, and posting-row
// visitors for ordered-primary exact indexes.
//
// All page kinds reuse github.com/thesyncim/vibecodec/storeframe for SJPAGE00
// envelopes and Castagnoli CRC-32C trailers, and
// github.com/thesyncim/vibecodec/vxp1 for 64 KiB raw/LZ4 exact-index packs.
//
// Supported page kinds:
//   - PagePrimaryExactRoot: physical-index-ID to catalog-reference table
//   - PagePrimaryExactCatalog: level-0 ordered leaf entries (including layout-1
//     repeated-pack reference elision) and level-1 child index pages
//   - PagePrimaryExactLeaf: opaque canonical term-leaf envelope
//   - PagePrimaryExactPack: VXP1 64 KiB multi-member raw/LZ4 pack envelope
//   - PagePrimaryExactInventory: sorted, non-overlapping physical pack inventory
//
// All code in this package is pure Go with zero CGO, zero unsafe, and zero
// vibedb imports.
package primaryexact
