package compactprimary

import (
	"math"

	"github.com/thesyncim/vibecodec/compactstream"
	"github.com/thesyncim/vibecodec/tabledict"
)

// ChangedStream identifies one immutable column stream touched by a certified
// scalar replacement batch.
type ChangedStream struct {
	Shape   int
	Hole    int
	Rows    int
	Encoded int
}

// IsCompactIntegerStream is a codec proof that every row in stream is a
// canonical integer. Dictionary streams scan their unique dictionary entries;
// PrefixInt, Front, Alphabet, and Date streams are deliberately declined.
func IsCompactIntegerStream(stream compactstream.View) bool {
	switch stream.Kind() {
	case compactstream.KindRankAffine:
		return stream.RankAffineIsNumber()
	case compactstream.KindFOR, compactstream.KindDelta, compactstream.KindDeltaPack:
		return true
	case compactstream.KindDictionary:
		for id := 0; id < stream.DictCount(); id++ {
			value, ok := stream.DictionaryEntry(id)
			if !ok {
				return false
			}
			if _, integer := CanonicalInt64Value(value); !integer {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// ConservativeIntegerStreamBytes returns an upper bound on the encoded byte
// size of a rows-element canonical integer stream, including the encoder's 25%
// dictionary-retention slack factor.
func ConservativeIntegerStreamBytes(rows int) (int, bool) {
	if rows < 0 {
		return 0, false
	}
	base := uint64(compactstream.HeaderBytes) + 8
	if uint64(rows) > (^uint64(0)-base)/8 {
		return 0, false
	}
	base += uint64(rows) * 8
	if base > uint64(^uint(0)>>1) {
		return 0, false
	}
	bound := base + base/4
	if bound > uint64(^uint(0)>>1) {
		return 0, false
	}
	return int(bound), true
}

// ConservativeScalarReplacementPayload returns the conservative physical
// payload byte bound after rewriting the streams listed in changed. When
// summaries exist, the trailing section is charged at SummaryMaxBytes. When
// stamped is true, the stamp section is charged at its direct-mode ceiling.
func ConservativeScalarReplacementPayload(
	basePayloadLen int,
	changed []ChangedStream,
	summaryCount, summaryRawLen int,
	stamped bool,
	stampBytes, rows int,
) (int, bool) {
	if basePayloadLen < 0 {
		return 0, false
	}
	payload := basePayloadLen
	for _, cs := range changed {
		bound, boundOK := ConservativeIntegerStreamBytes(cs.Rows)
		if !boundOK || bound < cs.Encoded {
			return 0, false
		}
		delta := bound - cs.Encoded
		if payload > math.MaxInt-delta {
			return 0, false
		}
		payload += delta
	}
	if len(changed) != 0 && summaryCount != 0 {
		if summaryRawLen < 0 || summaryRawLen > SummaryMaxBytes {
			return 0, false
		}
		extra := SummaryMaxBytes - summaryRawLen
		if payload > math.MaxInt-extra {
			return 0, false
		}
		payload += extra
	}
	if stamped {
		if stampBytes < 0 {
			return 0, false
		}
		ceiling := StampSectionCeiling(rows)
		extra := max(0, ceiling-stampBytes)
		if payload > math.MaxInt-extra {
			return 0, false
		}
		payload += extra
	}
	return payload, true
}

// ValidateScalarReplacementHole verifies that hole is within entry's template
// bounds and admits the underlying stream view.
func ValidateScalarReplacementHole(
	entry ShapeView,
	dict *tabledict.TableDict,
	hole int,
) (compactstream.View, bool) {
	if hole < 0 || hole >= entry.Template.Holes {
		return compactstream.View{}, false
	}
	return StreamAtHole(entry.StreamRaw, dict, hole)
}
