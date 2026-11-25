package interfaces

import (
	"context"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
)

// DeciderCacheRepository is the L2 cache used only when
// mcts.gate.translate_cache_version=v2. It is generic enough for a future
// rerank score cache but only translation rows are written today.
type DeciderCacheRepository interface {
	// GetMany returns cache_key -> payload for keys that have not expired.
	// Missing keys are simply absent from the map.
	GetMany(ctx context.Context, kind string, keys []string, now time.Time) (map[string]string, error)
	// PutMany inserts rows and refreshes payload/expires_at on conflict.
	PutMany(ctx context.Context, entries []*types.DeciderCacheEntry) error
	// DeleteExpired removes at most limit rows whose expires_at is at or before
	// before, returning how many were deleted.
	DeleteExpired(ctx context.Context, before time.Time, limit int) (int64, error)
}
