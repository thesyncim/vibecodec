// Package vjw1 implements the canonical VJW1 front-coded LZ4 batch codec and
// VJOURNAL/VRED sector-padded CRC-32C recovery-journal framing codecs.
//
// All codecs are pure Go with zero CGO, zero unsafe, and byte-for-byte wire
// compatibility with VJOURNAL headers, VRED standalone/batch/delta/conditional
// records, stamped puts, compact field deltas, and VJW1 compressed batch bodies.
package vjw1
