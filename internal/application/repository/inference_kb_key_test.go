package repository

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func newInferenceRepo(t *testing.T) interfaces.InferenceRepository {
	t.Helper()
	db, err := gorm.Open(
		sqlite.Open("file:"+uuid.NewString()+"?mode=memory&cache=shared"),
		&gorm.Config{},
	)
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(
		&types.WikiInferenceRun{},
		&types.WikiInferredLink{},
		&types.WikiInferenceRunLink{},
	))
	return NewInferenceRepository(db)
}

func inferenceLink(runID string, confidence float64, status string) *types.WikiInferredLink {
	return &types.WikiInferredLink{
		RunID:           runID,
		TenantID:        1,
		KnowledgeBaseID: "kb-1",
		SourceSlug:      "concept/a",
		TargetSlug:      "concept/b",
		RelationType:    "related_to",
		Confidence:      confidence,
		Evidence:        types.JSON("[]"),
		Status:          status,
	}
}

func TestUpsertLinksKeepsOneRowPerKBEdge(t *testing.T) {
	ctx := context.Background()
	repo := newInferenceRepo(t)

	first, err := repo.UpsertLinks(ctx, []*types.WikiInferredLink{
		inferenceLink("run-1", 0.5, types.WikiInferredLinkPendingReview),
	})
	require.NoError(t, err)
	require.Len(t, first, 1)
	require.NoError(t, repo.LinkRunEdges(ctx, "run-1", []int64{first[0].ID}))

	second, err := repo.UpsertLinks(ctx, []*types.WikiInferredLink{
		inferenceLink("run-2", 0.9, types.WikiInferredLinkApplied),
	})
	require.NoError(t, err)
	require.Len(t, second, 1)
	require.Equal(t, first[0].ID, second[0].ID, "cross-run upsert must reuse the row")
	require.InDelta(t, 0.9, second[0].Confidence, 1e-9)
	require.Equal(t, types.WikiInferredLinkApplied, second[0].Status)
	require.Equal(t, "run-1", second[0].RunID, "run_id keeps the first producer")

	// A retried run must not duplicate the association.
	require.NoError(t, repo.LinkRunEdges(ctx, "run-1", []int64{first[0].ID}))
	require.NoError(t, repo.LinkRunEdges(ctx, "run-2", []int64{first[0].ID}))

	for _, runID := range []string{"run-1", "run-2"} {
		links, err := repo.ListLinksByRun(ctx, "kb-1", runID)
		require.NoError(t, err)
		require.Len(t, links, 1)
		require.Equal(t, first[0].ID, links[0].ID)
	}
	applied, err := repo.ListAppliedByRunSource(ctx, "kb-1", "run-2", "concept/a")
	require.NoError(t, err)
	require.Len(t, applied, 1)
}

func TestRevertOneRunKeepsSharedEdge(t *testing.T) {
	ctx := context.Background()
	repo := newInferenceRepo(t)

	links, err := repo.UpsertLinks(ctx, []*types.WikiInferredLink{
		inferenceLink("run-1", 0.9, types.WikiInferredLinkApplied),
	})
	require.NoError(t, err)
	id := links[0].ID
	require.NoError(t, repo.LinkRunEdges(ctx, "run-1", []int64{id}))
	require.NoError(t, repo.LinkRunEdges(ctx, "run-2", []int64{id}))

	deleted, err := repo.DeleteRunLinks(ctx, "run-1", []int64{id})
	require.NoError(t, err)
	require.EqualValues(t, 1, deleted)
	orphans, err := repo.DeleteOrphanLinks(ctx, "kb-1", []int64{id})
	require.NoError(t, err)
	require.Zero(t, orphans, "the edge is still held by run-2")

	remaining, err := repo.ListLinksByRun(ctx, "kb-1", "run-2")
	require.NoError(t, err)
	require.Len(t, remaining, 1)

	deleted, err = repo.DeleteRunLinks(ctx, "run-2", []int64{id})
	require.NoError(t, err)
	require.EqualValues(t, 1, deleted)
	orphans, err = repo.DeleteOrphanLinks(ctx, "kb-1", []int64{id})
	require.NoError(t, err)
	require.EqualValues(t, 1, orphans, "the last association deletes the edge")

	left, err := repo.ListAppliedForSlugs(ctx, "kb-1", []string{"concept/a"})
	require.NoError(t, err)
	require.Empty(t, left)
}

func TestContentBlockSHASpansEveryEdgeOfTheSource(t *testing.T) {
	ctx := context.Background()
	repo := newInferenceRepo(t)

	other := inferenceLink("run-1", 0.9, types.WikiInferredLinkApplied)
	other.TargetSlug = "concept/c"
	links, err := repo.UpsertLinks(ctx, []*types.WikiInferredLink{
		inferenceLink("run-1", 0.9, types.WikiInferredLinkApplied),
		other,
	})
	require.NoError(t, err)
	require.Len(t, links, 2)
	require.NoError(t, repo.LinkRunEdges(ctx, "run-1", []int64{links[0].ID, links[1].ID}))

	require.NoError(t, repo.UpdateContentBlockSHA(ctx, "kb-1", "concept/a", "sha-1"))
	all, err := repo.ListLinksByRun(ctx, "kb-1", "run-1")
	require.NoError(t, err)
	require.Len(t, all, 2)
	for _, link := range all {
		require.Equal(t, "sha-1", link.ContentBlockSHA)
	}
}
