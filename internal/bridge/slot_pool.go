// Author: xiaolicheng
package bridge

import (
	"context"
	"sync"
)

// DynamicSlotPool is a goroutine-safe, hot-resizable concurrency slot controller.
// Raising the limit immediately allows waiting tasks to start without restarting Bridge;
// lowering the limit is graceful (in-flight tasks are never killed; new acquisitions wait
// until inUse drops below the new limit).
type DynamicSlotPool struct {
	mu     sync.Mutex
	limit  int
	inUse  int
	notify chan struct{}
}

// NewDynamicSlotPool initializes a slot pool with limit clamped to [1, 16].
func NewDynamicSlotPool(limit int) *DynamicSlotPool {
	return &DynamicSlotPool{
		limit:  clampConcurrency(limit),
		notify: make(chan struct{}),
	}
}

func clampConcurrency(n int) int {
	if n < 1 {
		return 1
	}
	if n > 16 {
		return 16
	}
	return n
}

func (p *DynamicSlotPool) broadcastLocked() {
	close(p.notify)
	p.notify = make(chan struct{})
}

// Limit returns the current target concurrency limit.
func (p *DynamicSlotPool) Limit() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.limit
}

// InUse returns the number of slots currently held by running tasks.
func (p *DynamicSlotPool) InUse() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.inUse
}

// IsShrinking reports whether active tasks temporarily exceed the lowered target limit.
func (p *DynamicSlotPool) IsShrinking() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.inUse > p.limit
}

// SetLimit hot-updates the target concurrency limit in [1, 16].
// If the new limit is higher, blocked Acquire callers are woken immediately.
func (p *DynamicSlotPool) SetLimit(limit int) (oldLimit, newLimit int, changed bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	oldLimit = p.limit
	newLimit = clampConcurrency(limit)
	if newLimit == oldLimit {
		return oldLimit, newLimit, false
	}
	p.limit = newLimit
	if newLimit > oldLimit {
		p.broadcastLocked()
	}
	return oldLimit, newLimit, true
}

// TryAcquire claims a slot without blocking if inUse < limit.
func (p *DynamicSlotPool) TryAcquire() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.inUse >= p.limit {
		return false
	}
	p.inUse++
	return true
}

// ForceAcquire unconditionally increments inUse when an already-started task resumes from
// waiting (owner approval), avoiding deadlocks even if another task took its yielded slot.
func (p *DynamicSlotPool) ForceAcquire() {
	p.mu.Lock()
	p.inUse++
	p.mu.Unlock()
}

// Acquire blocks until a slot becomes available (inUse < limit) or ctx is cancelled.
func (p *DynamicSlotPool) Acquire(ctx context.Context) bool {
	for {
		p.mu.Lock()
		if p.inUse < p.limit {
			p.inUse++
			p.mu.Unlock()
			return true
		}
		ch := p.notify
		p.mu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			return false
		}
	}
}

// Release frees one slot and wakes any waiting acquirers.
func (p *DynamicSlotPool) Release() {
	p.mu.Lock()
	if p.inUse > 0 {
		p.inUse--
	}
	p.broadcastLocked()
	p.mu.Unlock()
}
