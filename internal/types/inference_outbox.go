package types

import (
	"fmt"
	"time"
)

// mcts_inference_outbox statuses. pending/processing are "active" and covered by
// the partial unique index on dedupe_key; done/skipped/failed are terminal for
// the current intent and allow a later re-enqueue with the same key.
const (
	InferenceOutboxPending    = "pending"
	InferenceOutboxProcessing = "processing"
	InferenceOutboxDone       = "done"
	InferenceOutboxSkipped    = "skipped"
	InferenceOutboxFailed     = "failed"
)

// Reasons recorded on the outbox row. migrate/migrate_source are written by KB
// transfer; soft_deleted is written by the KB soft-delete path as a terminal
// row so the trigger is not silently lost.
const (
	InferenceReasonMigrate       = "migrate"
	InferenceReasonMigrateSource = "migrate_source"
	InferenceReasonSoftDeleted   = "soft_deleted"
)

// Skip reasons explain why an intent never produced a run.
const (
	InferenceSkipSoftDeleted  = "soft_deleted"
	InferenceSkipArchived     = "archived"
	InferenceSkipMCTSDisabled = "mcts_disabled"
)

// MCTSInferenceOutbox is the durable intent log for inference triggers that
// must survive archive/transfer/delete paths. It carries intent only, never
// inferred edges.
type MCTSInferenceOutbox struct {
	ID              int64      `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID        uint64     `gorm:"column:tenant_id" json:"tenant_id"`
	KnowledgeBaseID string     `gorm:"column:knowledge_base_id;type:varchar(36);index" json:"knowledge_base_id"`
	Reason          string     `gorm:"column:reason;type:varchar(32)" json:"reason"`
	Status          string     `gorm:"column:status;type:varchar(16);index" json:"status"`
	SkipReason      string     `gorm:"column:skip_reason;type:varchar(64)" json:"skip_reason"`
	DedupeKey       string     `gorm:"column:dedupe_key;type:varchar(200)" json:"dedupe_key"`
	Attempts        int        `gorm:"column:attempts" json:"attempts"`
	NextAttemptAt   *time.Time `gorm:"column:next_attempt_at" json:"next_attempt_at,omitempty"`
	LeaseUntil      *time.Time `gorm:"column:lease_until" json:"lease_until,omitempty"`
	LastError       string     `gorm:"column:last_error;type:text" json:"last_error,omitempty"`
	RunID           string     `gorm:"column:run_id;type:varchar(36)" json:"run_id,omitempty"`
	RequestedAt     time.Time  `gorm:"column:requested_at" json:"requested_at"`
	CompletedAt     *time.Time `gorm:"column:completed_at" json:"completed_at,omitempty"`
	CreatedAt       time.Time  `gorm:"column:created_at" json:"created_at"`
	UpdatedAt       time.Time  `gorm:"column:updated_at" json:"updated_at"`
}

// TableName implements gorm.
func (MCTSInferenceOutbox) TableName() string { return "mcts_inference_outbox" }

// OutboxDedupeKey buckets an intent so the same KB/reason cannot enqueue twice
// in a short window while still allowing a later retry after the bucketed row
// becomes terminal.
func OutboxDedupeKey(kbID, reason string, at time.Time, bucket time.Duration) string {
	if bucket <= 0 {
		bucket = 10 * time.Minute
	}
	return fmt.Sprintf("%s|%s|%d", kbID, reason, at.Unix()/int64(bucket/time.Second))
}

// InferenceOutboxStats is the admin view of backlog and outcomes.
type InferenceOutboxStats struct {
	Pending    int64            `json:"pending"`
	Processing int64            `json:"processing"`
	Failed     int64            `json:"failed"`
	Skipped    int64            `json:"skipped"`
	Done       int64            `json:"done"`
	BySkip     map[string]int64 `json:"by_skip_reason"`
	ByReason   map[string]int64 `json:"by_reason"`
}
