package vli1

// Model is a lightweight linear piece model (slope/intercept/error band) over
// sorted uint64 keys.
type Model = vli1Model

// ParseASCIIDecimal parses a non-empty ASCII unsigned decimal integer without
// leading signs or whitespace. Returns (value, true) on success and rejects
// inputs exceeding uint64 range.
func ParseASCIIDecimal(s []byte) (uint64, bool) {
	return parseASCIIDecimal(s)
}

// ParseASCIIDecimal8SWAR parses an 8-byte little-endian ASCII digit word using
// branchless SWAR arithmetic.
func ParseASCIIDecimal8SWAR(v uint64) (uint64, bool) {
	return parseASCIIDecimal8SWAR(v)
}

// Build fits m over sorted keys starting at start.
func (m *Model) Build(keys []uint64, start int) {
	m.build(keys, start)
}

// BuildASCIIDecimal fits m over ASCII decimal suffixes of sorted keys.
func (m *Model) BuildASCIIDecimal(searchKeys []uint64, count, first, skip int, prefix []byte, keyAt func(int) []byte) bool {
	return m.buildASCIIDecimal(searchKeys, count, first, skip, prefix, keyAt)
}

// PredictSlot returns the clamped predicted slot index for window within [0, count-1].
func (m *Model) PredictSlot(count int, window uint64) int {
	return m.predictSlot(count, window)
}

// Bounds returns the guaranteed inclusive search window [lo, hi] for window.
func (m *Model) Bounds(count int, window uint64) (lo, hi int) {
	return m.bounds(count, window)
}

// SearchFloor returns the largest index in keys whose value is <= window.
func SearchFloor(keys []uint64, m *Model, window uint64) (int, bool) {
	return vli1SearchFloor(keys, m, window)
}

// Active reports whether the fitted linear model is active for prediction.
func (m *Model) Active() bool { return m.active != 0 }

// IsASCIIDecimal reports whether the model indexes fixed-width ASCII-decimal suffixes.
func (m *Model) IsASCIIDecimal() bool { return m.mode == vli1ModeASCIIDecimal }

// DigitLen returns the fixed ASCII-decimal suffix length when IsASCIIDecimal is true.
func (m *Model) DigitLen() uint8 { return m.digitLen }

// IsExactUnitStep reports whether keys[start:] form a gapless unit-step sequence
// (maxErr == 0 && slope == 0).
func (m *Model) IsExactUnitStep() bool { return m.maxErr == 0 && m.slope == 0 }

// Base returns the model's lower-bound key value.
func (m *Model) Base() uint64 { return m.base }

// Start returns the index of the first modeled key.
func (m *Model) Start() uint8 { return m.start }
