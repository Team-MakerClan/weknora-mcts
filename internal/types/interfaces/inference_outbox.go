package interfaces

import (
	"context"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
)

// InferenceOutboxRepository is the durable intent log consumed by the outbox
// worker. Insert is also used by the KB soft-delete transaction (terminal
// skipped row), so it must not depend on the worker being enabled.
type InferenceOutboxRepository interface {
	Insert(ctx context.Context, rows []*types.MCTSInferenceOutbox) error
	// ClaimDue leases up to limit due pending rows (or failed rows whose backoff
	// elapsed) by flipping them to processing.
	ClaimDue(ctx context.Context, now time.Time, limit int, lease time.Duration) ([]*types.MCTSInferenceOutbox, error)
	MarkDone(ctx context.Context, id int64, runID string) error
	MarkSkipped(ctx context.Context, id int64, skipReason string) error
	MarkFailed(ctx context.Context, id int64, message string, nextAttemptAt time.Time) error
	// RecoverStale returns processing rows whose lease expired to pending.
	RecoverStale(ctx context.Context, now time.Time) (int64, error)
	// Replay resets a skipped/failed row to pending so it is consumed again.
	Replay(ctx context.Context, id int64) error
	List(ctx context.Context, status string, limit int) ([]*types.MCTSInferenceOutbox, error)
	Stats(ctx context.Context) (types.InferenceOutboxStats, error)
}
