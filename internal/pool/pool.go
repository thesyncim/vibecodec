// Package pool provides bounded, poison-aware typed sync.Pool wrappers and
// slice reuse helpers for internal codec scratch buffers.
package pool

import (
	"sync"

	"github.com/thesyncim/vibekit/bufpoison"
)

// Pool is a typed, bounded, zero-allocation wrapper around sync.Pool.
// Returning false from reset drops the item instead of returning oversized
// outliers or dirty state to the pool.
//
// Safe for concurrent use once constructed. Do not copy a Pool after first use.
type Pool[T any] struct {
	raw   sync.Pool
	init  func() *T
	reset func(*T) bool
}

// NewPool constructs a typed Pool. If init is nil, Get allocates new(T).
// If reset is nil, Put returns every non-nil value unchanged.
func NewPool[T any](init func() *T, reset func(*T) bool) Pool[T] {
	return Pool[T]{
		init:  init,
		reset: reset,
	}
}

// Get returns a pooled *T or allocates a fresh one via init (or new(T)).
func (p *Pool[T]) Get() *T {
	if v := p.raw.Get(); v != nil {
		return v.(*T)
	}
	if p.init != nil {
		return p.init()
	}
	return new(T)
}

// Put resets v and returns it to the pool. Nil values and values rejected by
// reset are dropped so oversized buffers cannot stay pinned in the pool.
func (p *Pool[T]) Put(v *T) {
	if v == nil {
		return
	}
	if p.reset != nil && !p.reset(v) {
		return
	}
	p.raw.Put(v)
}

// ReuseCap returns s[:0] without clearing elements for scalar/pointer-free
// slices, or nil if cap(s) exceeds maxCap.
func ReuseCap[S ~[]E, E any](s S, maxCap int) S {
	if maxCap >= 0 && cap(s) > maxCap {
		return nil
	}
	return s[:0]
}

// ReuseBytes poisons b up to its capacity in race/bufpoison builds and returns
// b[:0], or nil if cap(b) exceeds maxCap.
func ReuseBytes(b []byte, maxCap int) []byte {
	if maxCap >= 0 && cap(b) > maxCap {
		return nil
	}
	bufpoison.Fill(b)
	return b[:0]
}
