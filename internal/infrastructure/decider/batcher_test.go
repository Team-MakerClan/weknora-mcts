package decider

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/config"
)

func TestBatcherChunks(t *testing.T) {
	b := newBatcher(&config.DeciderConfig{BatchSize: 2})
	got := b.chunks(5)
	want := [][2]int{{0, 2}, {2, 4}, {4, 5}}
	if len(got) != len(want) {
		t.Fatalf("chunks(5) = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("chunks(5) = %v, want %v", got, want)
		}
	}
	if c := b.chunks(0); c != nil {
		t.Fatalf("chunks(0) = %v, want nil", c)
	}
}

func TestBatcherMaxBatchStatesCapsBatchSize(t *testing.T) {
	b := newBatcher(&config.DeciderConfig{BatchSize: 64, MaxBatchStates: 8})
	if b.batchSize != 8 {
		t.Fatalf("batchSize = %d, want 8", b.batchSize)
	}
}

func TestBatcherOverload(t *testing.T) {
	b := newBatcher(&config.DeciderConfig{QueueCapacity: 10})
	if !b.reserve(8) {
		t.Fatal("reserve(8) should fit capacity 10 at the 80% threshold")
	}
	if b.reserve(1) {
		t.Fatal("reserve(1) should be rejected once above 80% occupancy")
	}
	if b.depth() != 8 {
		t.Fatalf("depth() = %d, want 8", b.depth())
	}
	b.release(8)
	if b.depth() != 0 {
		t.Fatalf("depth() after release = %d, want 0", b.depth())
	}
}

func TestBatcherAcquireHonoursContext(t *testing.T) {
	b := newBatcher(&config.DeciderConfig{MaxConcurrency: 1})
	if !b.acquire(context.Background()) {
		t.Fatal("first acquire should succeed")
	}
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if b.acquire(cancelCtx) {
		t.Fatal("acquire should fail when the semaphore is full and ctx is done")
	}
	b.releaseSlot()
	if !b.acquire(context.Background()) {
		t.Fatal("acquire should succeed after the slot is released")
	}
	b.releaseSlot()
}
