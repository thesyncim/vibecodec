package columnbatch

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// Columnar stripe format constants.
const (
	StripeMagic = "VCSD"

	// StripeHeaderSize is the fixed prefix required to read the directory size.
	StripeHeaderSize = 16
	// StripeEntrySize is the size of one VCSD directory entry, in bytes.
	StripeEntrySize         = 12
	stripeMaxColName        = 256
	stripeMaxArenaSize      = 64 << 20 // 64 MiB fail-closed cap per column
	maxDictEntries          = 2048
	maxScalarDictEntries    = 256
	stripeEncoderPoolMaxCap = 1 << 20 // 1 MiB per reusable encoder buffer

	colFlagAllValid uint8 = 1 << 0
	colFlagAllNull  uint8 = 1 << 1
	colFlagKnown    uint8 = colFlagAllValid | colFlagAllNull
)

// Encoding identifies the physical encoding of a column stripe.
type Encoding uint8

const (
	EncRaw Encoding = iota + 1
	EncDeltaFOR
	EncDict
	EncRLE
	EncConst
	EncAllNull
	EncLZ4
	EncDoD
	EncALP
	EncFSST
	EncTemplate
	EncUUID
)

func (e Encoding) valid() bool {
	return e >= EncRaw && e <= EncUUID
}

// String returns a human-readable encoding name.
func (e Encoding) String() string {
	switch e {
	case EncRaw:
		return "raw"
	case EncDeltaFOR:
		return "delta_for"
	case EncDict:
		return "dict"
	case EncRLE:
		return "rle"
	case EncConst:
		return "const"
	case EncAllNull:
		return "all_null"
	case EncLZ4:
		return "lz4"
	case EncDoD:
		return "dod"
	case EncALP:
		return "alp"
	case EncFSST:
		return "fsst"
	case EncTemplate:
		return "template"
	case EncUUID:
		return "uuid"
	default:
		return fmt.Sprintf("Encoding(%d)", uint8(e))
	}
}

// Codec sentinel errors.
var (
	ErrCorruptStream   = errors.New("columnbatch: corrupt stripe stream")
	ErrBadMagic        = errors.New("columnbatch: invalid stripe magic")
	ErrBadFlags        = errors.New("columnbatch: unsupported stripe flags")
	ErrBadCRC          = errors.New("columnbatch: stripe CRC32C mismatch")
	ErrInvalidBatch    = errors.New("columnbatch: invalid batch")
	ErrInvalidColumn   = errors.New("columnbatch: invalid column metadata")
	ErrInvalidEncoding = errors.New("columnbatch: invalid column encoding")
	ErrBoundsExceeded  = errors.New("columnbatch: stripe bounds exceeded")
	ErrColUnverified   = errors.New("columnbatch: column CRC not verified")
)

type stripeColSpan struct {
	nameStart    int
	nameEnd      int
	colType      ColType
	enc          Encoding
	colFlags     uint8
	scale        int8
	payloadStart int
	payloadEnd   int
}

// ValidateStripe checks the directory and all column checksums.
func ValidateStripe(src []byte) (numCols, numRows int, err error) {
	return parseStripeHeader(src, false, true)
}

// ValidateWideStripe also accepts up to MaxWideStripeRows rows.
func ValidateWideStripe(src []byte) (numCols, numRows int, err error) {
	return parseStripeHeader(src, true, true)
}

func stripeDimensions(src []byte, allowWide bool) (numCols, numRows int, err error) {
	if len(src) < StripeHeaderSize {
		return 0, 0, ErrCorruptStream
	}
	if string(src[:4]) != StripeMagic {
		return 0, 0, ErrBadMagic
	}
	colsU32 := binary.LittleEndian.Uint32(src[4:8])
	rowsU32 := binary.LittleEndian.Uint32(src[8:12])

	maxRows := uint32(MaxBatchRows)
	if allowWide {
		maxRows = MaxWideStripeRows
	}
	if colsU32 > MaxBatchCols || rowsU32 > maxRows {
		return 0, 0, ErrBoundsExceeded
	}
	return int(colsU32), int(rowsU32), nil
}

// MatchesStripeSchema compares the physical types and scales of an admitted stripe.
func MatchesStripeSchema(src []byte, b *Batch) bool {
	if b == nil {
		return false
	}
	n, _, err := parseStripeHeader(src, true, false)
	if err != nil || n != len(b.Cols) {
		return false
	}
	for i := range n {
		sp := stripeSpan(src, i)
		if sp.colType != b.Cols[i].Type || sp.scale != b.Cols[i].Scale {
			return false
		}
	}
	return true
}
