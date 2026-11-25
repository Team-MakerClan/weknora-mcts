package decider

import (
	"context"
	"sync/atomic"

	"github.com/Tencent/WeKnora/internal/config"
)

// overloadRatio is the queue occupancy above which new work is rejected
// immediately. Callers then bypass the gate instead of queuing (see 4.3.3).
const overloadRatio = 0.8

// batcher splits pointwise candidates into sidecar batches, bounds concurrent
// batch requests and enforces the internal queue capacity.
type batcher struct {
	batchSize      int
	maxBatchStates int
	queueCapacity  int
	sem            chan struct{}
	inflight       atomic.Int64
}

func newBatcher(cfg *config.DeciderConfig) *batcher {
	b := &batcher{
		batchSize:      cfg.BatchSizeOr(),
		maxBatchStates: cfg.MaxBatchStatesOr(),
		queueCapacity:  cfg.QueueCapacityOr(),
	}
	if b.maxBatchStates < b.batchSize {
		b.batchSize = b.maxBatchStates
	}
	if b.batchSize < 1 {
		b.batchSize = 1
	}
	b.sem = make(chan struct{}, cfg.MaxConcurrencyOr())
	return b
}

// chunks returns [start,end) index ranges of at most batchSize states.
func (b *batcher) chunks(n int) [][2]int {
	if n <= 0 {
		return nil
	}
	out := make([][2]int, 0, (n+b.batchSize-1)/b.batchSize)
	for start := 0; start < n; start += b.batchSize {
		end := start + b.batchSize
		if end > n {
			end = n
		}
		out = append(out, [2]int{start, end})
	}
	return out
}

// reserve accounts for n queued states. It returns false when the queue would
// exceed the overload threshold, in which case the caller bypasses the gate.
func (b *batcher) reserve(n int) bool {
	if n <= 0 {
		return true
	}
	limit := int64(b.queueCapacity)
	if limit <= 0 {
		limit = 1
	}
	if b.inflight.Add(int64(n)) > int64(float64(limit)*overloadRatio) {
		b.inflight.Add(-int64(n))
		return false
	}
	return true
}

// release drops n previously reserved states.
func (b *batcher) release(n int) {
	if n > 0 {
		b.inflight.Add(-int64(n))
	}
}

// acquire takes one concurrency slot, giving up when ctx is done.
func (b *batcher) acquire(ctx context.Context) bool {
	select {
	case b.sem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (b *batcher) releaseSlot() { <-b.sem }

// depth reports the number of states currently queued or in flight.
func (b *batcher) depth() int {
	d := b.inflight.Load()
	if d < 0 {
		return 0
	}
	return int(d)
}
