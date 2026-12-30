package primaryexact

import (
	"fmt"

	"github.com/thesyncim/vibecodec/storeframe"
	"github.com/thesyncim/vibecodec/vxp1"
)

// VisitRefs authenticates and streams every page reachable from root. The
// caller-supplied withPage callback pins the page for ref for the duration of
// read and releases it afterwards, keeping at most the root and catalog depth
// leased simultaneously. Shared pack references are deduplicated before visit
// is invoked.
func VisitRefs(
	root storeframe.PageRef,
	bounds Bounds,
	withPage func(ref storeframe.PageRef, read func(page []byte) error) error,
	visit func(storeframe.PageRef) error,
) error {
	if root == (storeframe.PageRef{}) || withPage == nil || visit == nil {
		return fmt.Errorf("%w: exact-index graph visitor", ErrInvalidWrite)
	}
	var rootView RootView
	if err := withPage(root, func(page []byte) error {
		var err error
		rootView, err = OpenRootPage(page, root, bounds)
		return err
	}); err != nil {
		return err
	}
	if err := visit(root); err != nil {
		return err
	}
	walker := refWalker{
		withPage:  withPage,
		bounds:    bounds,
		visit:     visit,
		seenPacks: make(map[storeframe.PageRef]struct{}),
	}
	for index := uint32(0); index < uint32(rootView.Len()); index++ {
		entry, ok := rootView.Entry(index)
		if !ok {
			return ErrCorrupt
		}
		if entry.Catalog == (storeframe.PageRef{}) {
			continue
		}
		seen, err := walker.catalog(entry.Catalog, index)
		if err != nil {
			return err
		}
		if seen != uint64(entry.LeafCount) {
			return corrupt("catalog leaf count")
		}
	}
	return nil
}

type refWalker struct {
	withPage    func(storeframe.PageRef, func([]byte) error) error
	bounds      Bounds
	visit       func(storeframe.PageRef) error
	seenPacks   map[storeframe.PageRef]struct{}
	packDecoder vxp1.Decoder
	packReady   bool
}

func (w *refWalker) ensurePackDecoder() error {
	if w.packReady {
		return nil
	}
	if err := w.packDecoder.Prepare(vxp1.MaxPayloadBytes - vxp1.HeaderBytes); err != nil {
		return err
	}
	w.packReady = true
	return nil
}

func (w *refWalker) catalog(ref storeframe.PageRef, indexID uint32) (uint64, error) {
	var count uint64
	err := w.withPage(ref, func(page []byte) error {
		view, err := OpenCatalogPage(page, ref, w.bounds)
		if err != nil {
			return err
		}
		if err := w.visit(ref); err != nil {
			return err
		}
		if view.Level() == 1 {
			for index := uint32(0); index < uint32(view.Len()); index++ {
				child, ok := view.Child(index)
				if !ok {
					return ErrCorrupt
				}
				childCount, err := w.catalog(child, indexID)
				if err != nil {
					return err
				}
				if count > ^uint64(0)-childCount {
					return corrupt("catalog leaf count")
				}
				count += childCount
			}
			return nil
		}
		return view.ForEachEntry(func(entry CatalogEntry) error {
			if err := w.withPage(entry.Leaf, func(leafPage []byte) error {
				switch entry.Leaf.Kind {
				case storeframe.PagePrimaryExactPack:
					if err := w.ensurePackDecoder(); err != nil {
						return err
					}
					if err := OpenPackPage(leafPage, entry.Leaf, w.bounds, &w.packDecoder); err != nil {
						return err
					}
					_, err := w.packDecoder.Member(int(entry.Member), indexID)
					return err
				default:
					_, err := OpenLeafPage(leafPage, entry.Leaf, w.bounds)
					return err
				}
			}); err != nil {
				return err
			}
			if _, seen := w.seenPacks[entry.Leaf]; !seen {
				w.seenPacks[entry.Leaf] = struct{}{}
				if err := w.visit(entry.Leaf); err != nil {
					return err
				}
			}
			count++
			return nil
		})
	})
	return count, err
}
