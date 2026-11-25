package interfaces

import (
	"context"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
)

// InferenceRepository persists MCTS inference runs and their candidate edges.
// It never writes wiki_links directly: the write layer goes through the wiki
// page service so in_links/out_links stay consistent.
type InferenceRepository interface {
	CreateRun(ctx context.Context, run *types.WikiInferenceRun) error
	GetRun(ctx context.Context, kbID, runID string) (*types.WikiInferenceRun, error)
	ListRuns(ctx context.Context, kbID string, limit, offset int) ([]*types.WikiInferenceRun, int64, error)
	UpdateRun(ctx context.Context, run *types.WikiInferenceRun) error

	// UpsertLinks inserts candidate edges under the KB-scoped unique key
	// (knowledge_base_id, source_slug, target_slug, relation_type) and returns
	// the persisted rows (with ids and current status/sha) in input order.
	UpsertLinks(ctx context.Context, links []*types.WikiInferredLink) ([]*types.WikiInferredLink, error)
	// UpsertPendingAudits records edges whose judge/audit call failed as
	// audit_status=pending under the same KB-scoped unique key. An existing
	// applied row is never downgraded (the conflict update is skipped), so a
	// failed re-judge cannot take an effective edge out of the wiki.
	UpsertPendingAudits(ctx context.Context, links []*types.WikiInferredLink) ([]*types.WikiInferredLink, error)
	// ListPendingAudits returns pending edges due for a retry, oldest first.
	ListPendingAudits(ctx context.Context, kbID string, maxRetry, limit int, now time.Time) ([]*types.WikiInferredLink, error)
	// UpdateLinkAudit persists the retry outcome (status, audit fields, retry
	// counter) of one pending edge.
	UpdateLinkAudit(ctx context.Context, kbID string, link *types.WikiInferredLink) error
	// LinkRunEdges records that runID produced the given KB-scoped edges.
	// Duplicate associations are ignored, so a retried run is idempotent.
	LinkRunEdges(ctx context.Context, runID string, linkIDs []int64) error
	ListLinksByRun(ctx context.Context, kbID, runID string) ([]*types.WikiInferredLink, error)
	// ListAppliedByRunSource returns effective edges of one run for one source
	// page; used to rebuild the "mcts:inferred" content block.
	ListAppliedByRunSource(ctx context.Context, kbID, runID, sourceSlug string) ([]*types.WikiInferredLink, error)
	// ListAppliedForSlugs returns effective edges touching any of the slugs.
	ListAppliedForSlugs(ctx context.Context, kbID string, slugs []string) ([]*types.WikiInferredLink, error)
	// MarkLinksStatus updates status (and applied_at / reverted_at) for the given
	// KB-scoped edge ids.
	MarkLinksStatus(ctx context.Context, kbID string, edgeIDs []int64, status string) (int64, error)
	// DeleteRunLinks removes runID's associations with the given edges (all of
	// the run's associations when edgeIDs is empty) and reports how many were
	// deleted.
	DeleteRunLinks(ctx context.Context, runID string, edgeIDs []int64) (int64, error)
	// DeleteOrphanLinks deletes the given edges that no longer have any run
	// association, returning how many rows were removed.
	DeleteOrphanLinks(ctx context.Context, kbID string, edgeIDs []int64) (int64, error)
	// UpdateContentBlockSHA records the hash of the rendered "mcts:inferred"
	// section on every edge of one source page. The section is page scoped, so
	// all edges rendered into the page share one hash.
	UpdateContentBlockSHA(ctx context.Context, kbID, sourceSlug, sha string) error
	// MarkContentConflict flags every edge rendered into one source page as
	// needing a human review because the block was edited outside the writer.
	MarkContentConflict(ctx context.Context, kbID, sourceSlug string) (int64, error)
}

// WikiInferenceService orchestrates MCTS inference runs and the write-back of
// accepted edges into wiki pages.
type WikiInferenceService interface {
	Run(ctx context.Context, req *types.WikiInferenceRequest) (*types.WikiInferenceRun, error)
	// ExecuteRun is the asynq worker entry point; it is idempotent for runs that
	// already succeeded or were reverted.
	ExecuteRun(ctx context.Context, tenantID uint64, kbID, runID string) error
	Revert(ctx context.Context, req *types.WikiInferenceRevertRequest) (int64, error)
	ListRuns(ctx context.Context, kbID string, limit, offset int) ([]*types.WikiInferenceRun, int64, error)
	GetRun(ctx context.Context, kbID, runID string) (*types.WikiInferenceRunView, error)
	// TriggerInference starts a KB-scoped async run when the configured reason
	// allows it, deduplicating against runs already pending or running.
	TriggerInference(ctx context.Context, tenantID uint64, kbID, reason string) (*types.WikiInferenceRun, error)
}
