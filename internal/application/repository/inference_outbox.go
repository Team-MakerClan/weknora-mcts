package repository

import (
	"context"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	outboxTable = "mcts_inference_outbox"
	// outboxActiveStatuses are the statuses covered by the partial unique index.
	outboxActiveStatuses = "(status = 'pending' OR status = 'processing')"
	// maxOutboxAttempts caps automatic retries; beyond it only Replay revives a
	// failed row.
	maxOutboxAttempts = 5
)

type inferenceOutboxRepository struct {
	db *gorm.DB
}

// NewInferenceOutboxRepository creates the durable inference intent outbox.
func NewInferenceOutboxRepository(db *gorm.DB) interfaces.InferenceOutboxRepository {
	return &inferenceOutboxRepository{db: db}
}

func (r *inferenceOutboxRepository) Insert(
	ctx context.Context, rows []*types.MCTSInferenceOutbox,
) error {
	if len(rows) == 0 {
		return nil
	}
	// An active duplicate (same dedupe bucket) is ignored rather than failing the
	// caller; the existing row already represents the intent.
	return r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).
		Create(&rows).Error
}

func (r *inferenceOutboxRepository) ClaimDue(
	ctx context.Context, now time.Time, limit int, lease time.Duration,
) ([]*types.MCTSInferenceOutbox, error) {
	if limit <= 0 {
		limit = 20
	}
	if lease <= 0 {
		lease = 5 * time.Minute
	}
	var rows []*types.MCTSInferenceOutbox
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		q := tx.Where(
			"(status = ? OR (status = ? AND attempts < ? AND (next_attempt_at IS NULL OR next_attempt_at <= ?))) AND (lease_until IS NULL OR lease_until <= ?)",
			types.InferenceOutboxPending, types.InferenceOutboxFailed, maxOutboxAttempts, now, now,
		).Order("id").Limit(limit)
		if tx.Dialector.Name() == "postgres" {
			q = q.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := q.Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		ids := make([]int64, 0, len(rows))
		leased := now.Add(lease)
		for _, row := range rows {
			ids = append(ids, row.ID)
			row.Status = types.InferenceOutboxProcessing
			row.LeaseUntil = &leased
		}
		return tx.Model(&types.MCTSInferenceOutbox{}).
			Where("id IN ?", ids).
			Updates(map[string]interface{}{
				"status":      types.InferenceOutboxProcessing,
				"lease_until": leased,
				"updated_at":  now,
			}).Error
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

func (r *inferenceOutboxRepository) MarkDone(ctx context.Context, id int64, runID string) error {
	now := time.Now()
	return r.db.WithContext(ctx).Model(&types.MCTSInferenceOutbox{}).
		Where("id = ?", id).
		Updates(map[string]interface{}{
			"status":       types.InferenceOutboxDone,
			"run_id":       runID,
			"lease_until":  nil,
			"completed_at": now,
			"updated_at":   now,
		}).Error
}

func (r *inferenceOutboxRepository) MarkSkipped(ctx context.Context, id int64, skipReason string) error {
	now := time.Now()
	return r.db.WithContext(ctx).Model(&types.MCTSInferenceOutbox{}).
		Where("id = ?", id).
		Updates(map[string]interface{}{
			"status":       types.InferenceOutboxSkipped,
			"skip_reason":  skipReason,
			"lease_until":  nil,
			"completed_at": now,
			"updated_at":   now,
		}).Error
}

func (r *inferenceOutboxRepository) MarkFailed(
	ctx context.Context, id int64, message string, nextAttemptAt time.Time,
) error {
	now := time.Now()
	return r.db.WithContext(ctx).Model(&types.MCTSInferenceOutbox{}).
		Where("id = ?", id).
		Updates(map[string]interface{}{
			"status":          types.InferenceOutboxFailed,
			"last_error":      message,
			"next_attempt_at": nextAttemptAt,
			"lease_until":     nil,
			"attempts":        gorm.Expr("attempts + 1"),
			"updated_at":      now,
		}).Error
}

func (r *inferenceOutboxRepository) RecoverStale(ctx context.Context, now time.Time) (int64, error) {
	res := r.db.WithContext(ctx).Model(&types.MCTSInferenceOutbox{}).
		Where("status = ? AND lease_until IS NOT NULL AND lease_until <= ?",
			types.InferenceOutboxProcessing, now).
		Updates(map[string]interface{}{
			"status":      types.InferenceOutboxPending,
			"lease_until": nil,
			"updated_at":  now,
		})
	return res.RowsAffected, res.Error
}

func (r *inferenceOutboxRepository) Replay(ctx context.Context, id int64) error {
	now := time.Now()
	return r.db.WithContext(ctx).Model(&types.MCTSInferenceOutbox{}).
		Where("id = ? AND status IN ?", id,
			[]string{types.InferenceOutboxSkipped, types.InferenceOutboxFailed}).
		Updates(map[string]interface{}{
			"status":          types.InferenceOutboxPending,
			"skip_reason":     "",
			"attempts":        0,
			"last_error":      "",
			"next_attempt_at": nil,
			"lease_until":     nil,
			"completed_at":    nil,
			"updated_at":      now,
		}).Error
}

func (r *inferenceOutboxRepository) List(
	ctx context.Context, status string, limit int,
) ([]*types.MCTSInferenceOutbox, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	q := r.db.WithContext(ctx).Model(&types.MCTSInferenceOutbox{})
	if status != "" {
		q = q.Where("status = ?", status)
	}
	var rows []*types.MCTSInferenceOutbox
	if err := q.Order("requested_at DESC").Limit(limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

func (r *inferenceOutboxRepository) Stats(
	ctx context.Context,
) (types.InferenceOutboxStats, error) {
	out := types.InferenceOutboxStats{
		BySkip:   map[string]int64{},
		ByReason: map[string]int64{},
	}
	var statusRows []struct {
		Status string
		Count  int64
	}
	if err := r.db.WithContext(ctx).Table(outboxTable).
		Select("status, COUNT(*) AS count").
		Group("status").Scan(&statusRows).Error; err != nil {
		return out, err
	}
	for _, row := range statusRows {
		switch row.Status {
		case types.InferenceOutboxPending:
			out.Pending = row.Count
		case types.InferenceOutboxProcessing:
			out.Processing = row.Count
		case types.InferenceOutboxFailed:
			out.Failed = row.Count
		case types.InferenceOutboxSkipped:
			out.Skipped = row.Count
		case types.InferenceOutboxDone:
			out.Done = row.Count
		}
	}
	var skipRows []struct {
		SkipReason string
		Count      int64
	}
	if err := r.db.WithContext(ctx).Table(outboxTable).
		Select("skip_reason, COUNT(*) AS count").
		Where("status = ? AND skip_reason <> ''", types.InferenceOutboxSkipped).
		Group("skip_reason").Scan(&skipRows).Error; err != nil {
		return out, err
	}
	for _, row := range skipRows {
		out.BySkip[row.SkipReason] = row.Count
	}
	var reasonRows []struct {
		Reason string
		Count  int64
	}
	if err := r.db.WithContext(ctx).Table(outboxTable).
		Select("reason, COUNT(*) AS count").
		Group("reason").Scan(&reasonRows).Error; err != nil {
		return out, err
	}
	for _, row := range reasonRows {
		out.ByReason[row.Reason] = row.Count
	}
	return out, nil
}
