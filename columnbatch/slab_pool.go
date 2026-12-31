package columnbatch

import (
	"sync"

	"github.com/thesyncim/vibemem"
)

const (
	// stripeSlabTier0Bytes and stripeSlabTier0Slots bound the 64 KiB stripe
	// buffer tier at 2 MiB.
	stripeSlabTier0Bytes = 64 << 10
	stripeSlabTier0Slots = 32
	// stripeSlabTier1Bytes and stripeSlabTier1Slots bound the 256 KiB stripe
	// buffer tier at 2 MiB. Larger requests spill through vibemem's anonymous
	// mmap fallback (or Go heap when unavailable).
	stripeSlabTier1Bytes = 256 << 10
	stripeSlabTier1Slots = 8
)

var (
	stripeSlabOnce sync.Once
	stripeSlabPool *vibemem.TieredSlab
)

func sharedStripeSlab() *vibemem.TieredSlab {
	stripeSlabOnce.Do(func() {
		s, err := vibemem.NewTieredSlab(
			[]vibemem.SlabTier{
				{Size: stripeSlabTier0Bytes, Capacity: stripeSlabTier0Slots},
				{Size: stripeSlabTier1Bytes, Capacity: stripeSlabTier1Slots},
			},
			true,
		)
		if err == nil {
			stripeSlabPool = s
		}
	})
	return stripeSlabPool
}

// StripeBufLease holds a reusable byte buffer leased from the package's
// shared vibemem.TieredSlab (with automatic spill/heap fallback).
// Always call Release when finished; Release is idempotent.
type StripeBufLease struct {
	lease vibemem.SlabLease
	heap  []byte
}

// Bytes returns the leased backing slice. Valid only until Release is called.
func (l StripeBufLease) Bytes() []byte {
	if b := l.lease.Bytes(); b != nil {
		return b
	}
	return l.heap
}

// IsOffHeap reports whether the backing buffer resides in an off-heap slab or
// spill mapping managed by vibemem.
func (l StripeBufLease) IsOffHeap() bool {
	return l.lease.IsOffHeap()
}

// Release returns the backing buffer to the tiered slab. Idempotent.
func (l *StripeBufLease) Release() {
	if l == nil {
		return
	}
	l.lease.Release()
	l.heap = nil
}

// AcquireStripeBuf leases a buffer with at least minBytes capacity from the
// shared vibemem.TieredSlab, falling back to a heap slice if slab creation is
// unavailable. Callers must call Release on the returned lease.
func AcquireStripeBuf(minBytes int) StripeBufLease {
	if minBytes <= 0 {
		return StripeBufLease{}
	}
	if pool := sharedStripeSlab(); pool != nil {
		lease := pool.Acquire(minBytes)
		if lease.Bytes() != nil {
			return StripeBufLease{lease: lease}
		}
	}
	return StripeBufLease{heap: make([]byte, minBytes)}
}

// EncodeBatchSlab encodes b into a VCSB stripe backed by a vibemem.TieredSlab
// lease. The returned slice is a subslice of the lease buffer; callers must
// call Release on the returned StripeBufLease after consuming the bytes.
func EncodeBatchSlab(b *Batch) ([]byte, StripeBufLease, error) {
	enc := stripeEncoderPool.Get()
	defer stripeEncoderPool.Put(enc)
	est := estimateStripeCap(b)
	lease := AcquireStripeBuf(est)
	buf := lease.Bytes()[:0]
	out, err := enc.EncodeBatch(buf, b)
	if err != nil {
		lease.Release()
		return nil, StripeBufLease{}, err
	}
	// If EncodeBatch grew past the initial slab capacity, release the unused
	// lease and return the heap-allocated output with an empty lease.
	if cap(out) != cap(buf) && len(buf) == 0 && lease.Bytes() != nil {
		if len(out) == 0 || &out[0] != &lease.Bytes()[0] {
			lease.Release()
			return out, StripeBufLease{}, nil
		}
	}
	return out, lease, nil
}

func estimateStripeCap(b *Batch) int {
	if b == nil {
		return stripeSlabTier0Bytes
	}
	total := StripeHeaderSize
	for i := range b.Cols {
		c := &b.Cols[i]
		total += 64 + len(c.Name) + len(c.Arena)
		total += 8 * (len(c.I64) + len(c.F64) + len(c.Nulls) + len(c.Words))
		total += len(c.Bools) + len(c.Kinds) + 4*len(c.DictCodes)
	}
	if total < stripeSlabTier0Bytes {
		return stripeSlabTier0Bytes
	}
	return total
}
