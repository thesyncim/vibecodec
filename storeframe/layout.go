package storeframe

import "fmt"

const (
	// MaterializationJournalSize preserves the fixed 4-KiB reserved slot size
	// in the mutable file prefix so DataStart stays compatible with existing
	// format-0 files.
	MaterializationJournalSize   = 4096
	materializationJournalCopies = 2
)

// MutableStoreFileLayout is the allocator-excluded prefix of a mutable Store
// page file. The two root copies each own a complete Store page, followed by
// two packed 4-KiB reserved journal slots; ordinary allocations start at the
// next Store-page boundary.
type MutableStoreFileLayout struct {
	RootOffsets                   [SuperblockCopies]uint64
	MaterializationJournalOffsets [materializationJournalCopies]uint64
	DataStart                     uint64
}

// MutableStoreLayout returns the authoritative fixed layout for a mutable
// Store page file. No PageRef or free extent may start below DataStart.
func MutableStoreLayout(pageSize uint32) (MutableStoreFileLayout, error) {
	if !ValidPhysicalPageSize(pageSize) {
		return MutableStoreFileLayout{}, fmt.Errorf(
			"%w: mutable Store page size=%d", ErrInvalidWrite, pageSize,
		)
	}
	quantum := uint64(pageSize)
	journalStart := uint64(SuperblockCopies) * quantum
	journalEnd := journalStart +
		uint64(materializationJournalCopies*MaterializationJournalSize)
	dataStart := (journalEnd + quantum - 1) &^ (quantum - 1)
	return MutableStoreFileLayout{
		RootOffsets: [SuperblockCopies]uint64{0, quantum},
		MaterializationJournalOffsets: [materializationJournalCopies]uint64{
			journalStart,
			journalStart + MaterializationJournalSize,
		},
		DataStart: dataStart,
	}, nil
}
