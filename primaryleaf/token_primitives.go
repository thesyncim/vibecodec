package primaryleaf

import "github.com/thesyncim/vibejson/x/canonical"

// UnifiedTokenSpan names one exact canonical JSON scalar spelling in a
// unified-leaf row. Spans are ordered, non-overlapping byte ranges. The bytes
// between them form the row's structural template; the spans themselves are
// encoded as typed, dictionary, or literal tokens.
type UnifiedTokenSpan = canonical.TokenSpan

// DictionaryCandidate is the unified leaf planner's transient dictionary
// census record.
type DictionaryCandidate struct {
	Value  string
	Count  int
	Saving int
}

// TokenUvarintLen returns the unsigned LEB128 byte length of value.
func TokenUvarintLen(value uint32) int {
	switch {
	case value < 1<<7:
		return 1
	case value < 1<<14:
		return 2
	case value < 1<<21:
		return 3
	case value < 1<<28:
		return 4
	default:
		return 5
	}
}
