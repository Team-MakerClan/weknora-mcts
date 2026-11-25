package repository

import (
	"context"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type inferenceRepository struct {
	db *gorm.DB
}

// NewInferenceRepository creates the MCTS inference repository.
func NewInferenceRepository(db *gorm.DB) interfaces.InferenceRepository {
	return &inferenceRepository{db: db}
}

func (r *inferenceRepository) CreateRun(ctx context.Context, run *types.WikiInferenceRun) error {
	return r.db.WithContext(ctx).Create(run).Error
}

func (r *inferenceRepository) GetRun(
	ctx context.Context, kbID, runID string,
) (*types.WikiInferenceRun, error) {
	var run types.WikiInferenceRun
	err := r.db.WithContext(ctx).
		Where("knowledge_base_id = ? AND id = ?", kbID, runID).
		First(&run).Error
	if err != nil {
		return nil, err
	}
	return &run, nil
}

func (r *inferenceRepository) ListRuns(
	ctx context.Context, kbID string, limit, offset int,
) ([]*types.WikiInferenceRun, int64, error) {
	if limit <= 0 {
		limit = 20
	}
	q := r.db.WithContext(ctx).Model(&types.WikiInferenceRun{}).
		Where("knowledge_base_id = ?", kbID)
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var runs []*types.WikiInferenceRun
	if err := q.Order("created_at DESC").Limit(limit).Offset(offset).Find(&runs).Error; err != nil {
		return nil, 0, err
	}
	return runs, total, nil
}

func (r *inferenceRepository) UpdateRun(ctx context.Context, run *types.WikiInferenceRun) error {
	return r.db.WithContext(ctx).Save(run).Error
}

// UpsertLinks writes the KB-scoped edges. run_id of an existing row is left
// alone (it records the run that first created the edge); every run that
// produced the edge is tracked in wiki_inference_run_links instead.
func (r *inferenceRepository) UpsertLinks(
	ctx context.Context, links []*types.WikiInferredLink,
) ([]*types.WikiInferredLink, error) {
	if len(links) == 0 {
		return nil, nil
	}
	if err := r.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{
			{Name: "knowledge_base_id"},
			{Name: "source_slug"},
			{Name: "target_slug"},
			{Name: "relation_type"},
		},
		DoUpdates: clause.AssignmentColumns([]string{
			"confidence",
			"gate_score",
			"evidence_hash",
			"evidence",
			"needs_audit",
			"rationale",
			"source",
			"judge_source",
			"status",
			"applied_at",
			"reverted_at",
			"updated_at",
		}),
	}).Create(links).Error; err != nil {
		return nil, err
	}
	return r.reloadLinks(ctx, links)
}

// UpsertPendingAudits records failed judge/audit candidates under the same
// KB-scoped unique key as UpsertLinks. The conflict update is guarded by
// status <> 'applied': a failed re-judge must not downgrade an edge that is
// already effective, and the guard also keeps this idempotent per edge.
func (r *inferenceRepository) UpsertPendingAudits(
	ctx context.Context, links []*types.WikiInferredLink,
) ([]*types.WikiInferredLink, error) {
	if len(links) == 0 {
		return nil, nil
	}
	if err := r.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{
			{Name: "knowledge_base_id"},
			{Name: "source_slug"},
			{Name: "target_slug"},
			{Name: "relation_type"},
		},
		DoUpdates: clause.AssignmentColumns([]string{
			"gate_score",
			"evidence_hash",
			"evidence",
			"needs_audit",
			"audit_status",
			"retry_count",
			"next_retry_at",
			"status",
			"updated_at",
		}),
		Where: clause.Where{Exprs: []clause.Expression{
			clause.Neq{Column: clause.Column{Name: "status"}, Value: types.WikiInferredLinkApplied},
		}},
	}).Create(links).Error; err != nil {
		return nil, err
	}
	return r.reloadLinks(ctx, links)
}

// ListPendingAudits returns pending edges whose backoff has elapsed and whose
// retry budget is not exhausted.
func (r *inferenceRepository) ListPendingAudits(
	ctx context.Context, kbID string, maxRetry, limit int, now time.Time,
) ([]*types.WikiInferredLink, error) {
	if maxRetry <= 0 {
		return nil, nil
	}
	if limit <= 0 {
		limit = 20
	}
	var links []*types.WikiInferredLink
	err := r.db.WithContext(ctx).
		Where("knowledge_base_id = ? AND audit_status = ?", kbID, types.WikiInferenceAuditStatusPending).
		Where("retry_count < ?", maxRetry).
		Where("(next_retry_at IS NULL OR next_retry_at <= ?)", now).
		Order("updated_at ASC").
		Limit(limit).
		Find(&links).Error
	if err != nil {
		return nil, err
	}
	return links, nil
}

// UpdateLinkAudit persists the retry outcome of one pending edge.
func (r *inferenceRepository) UpdateLinkAudit(
	ctx context.Context, kbID string, link *types.WikiInferredLink,
) error {
	if link == nil || link.ID <= 0 {
		return nil
	}
	return r.db.WithContext(ctx).Model(&types.WikiInferredLink{}).
		Where("knowledge_base_id = ? AND id = ?", kbID, link.ID).
		Updates(map[string]interface{}{
			"status":        link.Status,
			"confidence":    link.Confidence,
			"gate_score":    link.GateScore,
			"needs_audit":   link.NeedsAudit,
			"audit_status":  link.AuditStatus,
			"retry_count":   link.RetryCount,
			"next_retry_at": link.NextRetryAt,
			"rationale":     link.Rationale,
			"judge_source":  link.JudgeSource,
			"applied_at":    link.AppliedAt,
			"updated_at":    time.Now(),
		}).Error
}

// reloadLinks re-reads the persisted rows because an upsert may have kept the
// id, status and content_block_sha of an earlier run instead of the values just
// supplied.
func (r *inferenceRepository) reloadLinks(
	ctx context.Context, links []*types.WikiInferredLink,
) ([]*types.WikiInferredLink, error) {
	kbID := links[0].KnowledgeBaseID
	sources := make([]string, 0, len(links))
	seen := make(map[string]bool, len(links))
	for _, link := range links {
		if link == nil || seen[link.SourceSlug] {
			continue
		}
		seen[link.SourceSlug] = true
		sources = append(sources, link.SourceSlug)
	}

	var rows []*types.WikiInferredLink
	if err := r.db.WithContext(ctx).
		Where("knowledge_base_id = ? AND source_slug IN ?", kbID, sources).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	byKey := make(map[string]*types.WikiInferredLink, len(rows))
	for _, row := range rows {
		byKey[types.EdgeKey(
			row.KnowledgeBaseID, row.SourceSlug, row.TargetSlug, row.RelationType,
		)] = row
	}
	out := make([]*types.WikiInferredLink, 0, len(links))
	for _, link := range links {
		if link == nil {
			continue
		}
		row, ok := byKey[types.EdgeKey(
			link.KnowledgeBaseID, link.SourceSlug, link.TargetSlug, link.RelationType,
		)]
		if ok {
			out = append(out, row)
		}
	}
	return out, nil
}

func (r *inferenceRepository) LinkRunEdges(
	ctx context.Context, runID string, linkIDs []int64,
) error {
	if runID == "" || len(linkIDs) == 0 {
		return nil
	}
	seen := make(map[int64]bool, len(linkIDs))
	rows := make([]types.WikiInferenceRunLink, 0, len(linkIDs))
	for _, id := range linkIDs {
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		rows = append(rows, types.WikiInferenceRunLink{RunID: runID, LinkID: id})
	}
	if len(rows) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).
		Clauses(clause.OnConflict{DoNothing: true}).
		Create(&rows).Error
}

func (r *inferenceRepository) ListLinksByRun(
	ctx context.Context, kbID, runID string,
) ([]*types.WikiInferredLink, error) {
	var links []*types.WikiInferredLink
	err := r.db.WithContext(ctx).
		Model(&types.WikiInferredLink{}).
		Joins("JOIN wiki_inference_run_links AS rl ON rl.link_id = wiki_inferred_links.id").
		Where(
			"rl.run_id = ? AND wiki_inferred_links.knowledge_base_id = ?",
			runID, kbID,
		).
		Order("wiki_inferred_links.source_slug ASC, wiki_inferred_links.confidence DESC").
		Find(&links).Error
	if err != nil {
		return nil, err
	}
	return links, nil
}

func (r *inferenceRepository) ListAppliedByRunSource(
	ctx context.Context, kbID, runID, sourceSlug string,
) ([]*types.WikiInferredLink, error) {
	var links []*types.WikiInferredLink
	err := r.db.WithContext(ctx).
		Model(&types.WikiInferredLink{}).
		Joins("JOIN wiki_inference_run_links AS rl ON rl.link_id = wiki_inferred_links.id").
		Where(
			"rl.run_id = ? AND wiki_inferred_links.knowledge_base_id = ? "+
				"AND wiki_inferred_links.source_slug = ? AND wiki_inferred_links.status = ?",
			runID, kbID, sourceSlug, types.WikiInferredLinkApplied,
		).
		Order("wiki_inferred_links.confidence DESC").
		Find(&links).Error
	if err != nil {
		return nil, err
	}
	return links, nil
}

func (r *inferenceRepository) ListAppliedForSlugs(
	ctx context.Context, kbID string, slugs []string,
) ([]*types.WikiInferredLink, error) {
	if len(slugs) == 0 {
		return nil, nil
	}
	var links []*types.WikiInferredLink
	err := r.db.WithContext(ctx).
		Where("knowledge_base_id = ? AND status = ?", kbID, types.WikiInferredLinkApplied).
		Where("source_slug IN ? OR target_slug IN ?", slugs, slugs).
		Order("confidence DESC").
		Find(&links).Error
	if err != nil {
		return nil, err
	}
	return links, nil
}

func (r *inferenceRepository) MarkLinksStatus(
	ctx context.Context, kbID string, edgeIDs []int64, status string,
) (int64, error) {
	q := r.db.WithContext(ctx).Model(&types.WikiInferredLink{}).
		Where("knowledge_base_id = ?", kbID)
	if len(edgeIDs) > 0 {
		q = q.Where("id IN ?", edgeIDs)
	}
	updates := map[string]interface{}{
		"status":     status,
		"updated_at": time.Now(),
	}
	switch status {
	case types.WikiInferredLinkApplied:
		updates["applied_at"] = time.Now()
	case types.WikiInferredLinkReverted:
		updates["reverted_at"] = time.Now()
	}
	res := q.Updates(updates)
	return res.RowsAffected, res.Error
}

func (r *inferenceRepository) DeleteRunLinks(
	ctx context.Context, runID string, edgeIDs []int64,
) (int64, error) {
	if runID == "" {
		return 0, nil
	}
	q := r.db.WithContext(ctx).Where("run_id = ?", runID)
	if len(edgeIDs) > 0 {
		q = q.Where("link_id IN ?", edgeIDs)
	}
	res := q.Delete(&types.WikiInferenceRunLink{})
	return res.RowsAffected, res.Error
}

// DeleteOrphanLinks removes edges whose last run association is gone.
func (r *inferenceRepository) DeleteOrphanLinks(
	ctx context.Context, kbID string, edgeIDs []int64,
) (int64, error) {
	if len(edgeIDs) == 0 {
		return 0, nil
	}
	res := r.db.WithContext(ctx).
		Where("knowledge_base_id = ? AND id IN ?", kbID, edgeIDs).
		Where("NOT EXISTS (SELECT 1 FROM wiki_inference_run_links rl " +
			"WHERE rl.link_id = wiki_inferred_links.id)").
		Delete(&types.WikiInferredLink{})
	return res.RowsAffected, res.Error
}

// UpdateContentBlockSHA stores the hash of the rendered inferred section on
// every edge of one source page. The section is page scoped, so all runs that
// render into the page share the hash.
func (r *inferenceRepository) UpdateContentBlockSHA(
	ctx context.Context, kbID, sourceSlug, sha string,
) error {
	return r.db.WithContext(ctx).Model(&types.WikiInferredLink{}).
		Where("knowledge_base_id = ? AND source_slug = ?", kbID, sourceSlug).
		Updates(map[string]interface{}{
			"content_block_sha": sha,
			"updated_at":        time.Now(),
		}).Error
}

// MarkContentConflict flags one source page for manual review. The content
// block is intentionally left as-is: a human edited inside the markers.
func (r *inferenceRepository) MarkContentConflict(
	ctx context.Context, kbID, sourceSlug string,
) (int64, error) {
	res := r.db.WithContext(ctx).Model(&types.WikiInferredLink{}).
		Where("knowledge_base_id = ? AND source_slug = ?", kbID, sourceSlug).
		Updates(map[string]interface{}{
			"needs_audit":  true,
			"audit_status": types.WikiInferenceAuditStatusContentConflict,
			"updated_at":   time.Now(),
		})
	return res.RowsAffected, res.Error
}
