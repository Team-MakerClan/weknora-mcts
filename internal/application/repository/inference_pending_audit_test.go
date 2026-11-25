package repository

import (
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func pendingAuditLink(next time.Time) *types.WikiInferredLink {
	return &types.WikiInferredLink{
		RunID:           "run-1",
		TenantID:        1,
		KnowledgeBaseID: "kb-1",
		SourceSlug:      "concept/a",
		TargetSlug:      "concept/b",
		RelationType:    "related_to",
		GateScore:       0.7,
		EvidenceHash:    "hash-1",
		Evidence:        types.JSON("[]"),
		NeedsAudit:      true,
		AuditStatus:     types.WikiInferenceAuditStatusPending,
		Status:          types.WikiInferredLinkPendingReview,
		RetryCount:      0,
		NextRetryAt:     &next,
	}
}

func TestUpsertPendingAuditsKeepsOneRowPerEdge(t *testing.T) {
	ctx := context.Background()
	repo := newInferenceRepo(t)
	next := time.Now().Add(time.Minute)

	first, err := repo.UpsertPendingAudits(ctx, []*types.WikiInferredLink{pendingAuditLink(next)})
	require.NoError(t, err)
	require.Len(t, first, 1)
	require.Equal(t, types.WikiInferenceAuditStatusPending, first[0].AuditStatus)
	require.True(t, first[0].NeedsAudit)
	require.Equal(t, types.WikiInferredLinkPendingReview, first[0].Status)

	// The same edge failing again must reuse the row instead of adding another.
	second, err := repo.UpsertPendingAudits(ctx, []*types.WikiInferredLink{pendingAuditLink(next)})
	require.NoError(t, err)
	require.Len(t, second, 1)
	require.Equal(t, first[0].ID, second[0].ID)

	require.NoError(t, repo.LinkRunEdges(ctx, "run-1", []int64{first[0].ID}))

	all, err := repo.ListLinksByRun(ctx, "kb-1", "run-1")
	require.NoError(t, err)
	require.Len(t, all, 1, "one row per KB-scoped edge")
}

func TestUpsertPendingAuditsNeverDowngradesApplied(t *testing.T) {
	ctx := context.Background()
	repo := newInferenceRepo(t)
	next := time.Now().Add(time.Minute)

	applied, err := repo.UpsertLinks(ctx, []*types.WikiInferredLink{
		inferenceLink("run-1", 0.9, types.WikiInferredLinkApplied),
	})
	require.NoError(t, err)
	require.Len(t, applied, 1)

	pending, err := repo.UpsertPendingAudits(ctx, []*types.WikiInferredLink{pendingAuditLink(next)})
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, types.WikiInferredLinkApplied, pending[0].Status,
		"a failed re-judge must not take an effective edge out of the wiki")
	require.Empty(t, pending[0].AuditStatus)
	require.InDelta(t, 0.9, pending[0].Confidence, 1e-9)
}

func TestListPendingAuditsRespectsBackoffAndRetryCap(t *testing.T) {
	ctx := context.Background()
	repo := newInferenceRepo(t)
	now := time.Now()

	due := pendingAuditLink(now.Add(-time.Minute))
	due.TargetSlug = "concept/due"
	future := pendingAuditLink(now.Add(time.Hour))
	future.TargetSlug = "concept/future"
	exhausted := pendingAuditLink(now.Add(-time.Minute))
	exhausted.TargetSlug = "concept/exhausted"
	exhausted.RetryCount = 2

	stored, err := repo.UpsertPendingAudits(ctx, []*types.WikiInferredLink{due, future, exhausted})
	require.NoError(t, err)
	require.Len(t, stored, 3)

	links, err := repo.ListPendingAudits(ctx, "kb-1", 2, 10, now)
	require.NoError(t, err)
	require.Len(t, links, 1, "only the due, non-exhausted edge is retried")
	require.Equal(t, "concept/due", links[0].TargetSlug)
}

func TestUpdateLinkAuditPersistsRetryOutcome(t *testing.T) {
	ctx := context.Background()
	repo := newInferenceRepo(t)
	next := time.Now().Add(time.Minute)

	stored, err := repo.UpsertPendingAudits(ctx, []*types.WikiInferredLink{pendingAuditLink(next)})
	require.NoError(t, err)
	require.Len(t, stored, 1)
	link := stored[0]
	link.Status = types.WikiInferredLinkApplied
	link.Confidence = 0.8
	link.NeedsAudit = false
	link.AuditStatus = types.WikiInferenceAuditStatusNone
	link.RetryCount = 1
	link.NextRetryAt = nil

	require.NoError(t, repo.UpdateLinkAudit(ctx, "kb-1", link))
	require.NoError(t, repo.LinkRunEdges(ctx, "run-1", []int64{link.ID}))

	reloaded, err := repo.ListLinksByRun(ctx, "kb-1", "run-1")
	require.NoError(t, err)
	require.Len(t, reloaded, 1)
	require.Equal(t, types.WikiInferredLinkApplied, reloaded[0].Status)
	require.InDelta(t, 0.8, reloaded[0].Confidence, 1e-9)
	require.False(t, reloaded[0].NeedsAudit)
	require.Empty(t, reloaded[0].AuditStatus)
	require.Equal(t, 1, reloaded[0].RetryCount)
	require.Nil(t, reloaded[0].NextRetryAt)
}
