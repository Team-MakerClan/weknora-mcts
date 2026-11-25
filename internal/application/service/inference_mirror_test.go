package service

import (
	"context"
	"errors"
	"testing"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mirrorCall struct {
	kbID  string
	edges []types.InferredGraphEdge
}

type stubMirror struct {
	upserts     []mirrorCall
	deletes     []mirrorCall
	pageDeletes []string
	err         error
}

func (m *stubMirror) UpsertInferredEdges(
	_ context.Context, kbID string, edges []types.InferredGraphEdge,
) error {
	m.upserts = append(m.upserts, mirrorCall{kbID: kbID, edges: edges})
	return m.err
}

func (m *stubMirror) DeleteInferredEdges(
	_ context.Context, kbID string, edges []types.InferredGraphEdge,
) error {
	m.deletes = append(m.deletes, mirrorCall{kbID: kbID, edges: edges})
	return m.err
}

func (m *stubMirror) DeleteInferredEdgesForPage(_ context.Context, _ string, slug string) error {
	m.pageDeletes = append(m.pageDeletes, slug)
	return m.err
}

func enabledMirrorConfig() *config.MCTSConfig {
	on := true
	return &config.MCTSConfig{Enabled: true, Neo4jMirrorEnabled: &on}
}

func mirrorService(t *testing.T, cfg *config.MCTSConfig) (
	*inferenceService, *stubConflictRepo, *stubConflictWiki, *stubMirror,
) {
	t.Helper()
	svc, repo, wiki := newConflictService("", []*types.WikiInferredLink{appliedLink("run-1")})
	wiki.page.Title = "RAG"
	wiki.page.ChunkRefs = types.StringArray{"chunk-1", "chunk-2"}
	svc.cfg = &config.Config{MCTS: cfg}
	mirror := &stubMirror{}
	svc.mirror = mirror
	return svc, repo, wiki, mirror
}

func TestApplyDoesNotMirrorWhenDisabled(t *testing.T) {
	for name, cfg := range map[string]*config.MCTSConfig{
		"switch off": {Enabled: true},
		"mcts off":   {Enabled: false, Neo4jMirrorEnabled: boolPtr(true)},
	} {
		t.Run(name, func(t *testing.T) {
			svc, _, _, mirror := mirrorService(t, cfg)
			require.NoError(t, svc.ApplyInferredLink(
				context.Background(), "kb-1", "run-1", appliedLink("run-1"),
			))
			assert.Empty(t, mirror.upserts)
			assert.Empty(t, mirror.deletes)
		})
	}
}

func TestApplyMirrorsOnlyTheAppliedEdge(t *testing.T) {
	svc, _, _, mirror := mirrorService(t, enabledMirrorConfig())
	link := appliedLink("run-1")

	require.NoError(t, svc.ApplyInferredLink(context.Background(), "kb-1", "run-1", link))
	require.Len(t, mirror.upserts, 1)
	call := mirror.upserts[0]
	assert.Equal(t, "kb-1", call.kbID)
	require.Len(t, call.edges, 1)
	assert.Equal(t, "concept/rag", call.edges[0].Source.Slug)
	assert.Equal(t, "concept/embedding", call.edges[0].Target.Slug)
	assert.Equal(t, "related_to", call.edges[0].RelationType)
	assert.Equal(t, "run-1", call.edges[0].RunID)
	assert.Equal(t, 0.9, call.edges[0].Confidence)
	// The mirror node carries the page title and its cited chunks, which is
	// what makes a mirrored hit return evidence.
	assert.Equal(t, "RAG", call.edges[0].Source.Name)
	assert.Equal(t, []string{"chunk-1", "chunk-2"}, call.edges[0].Source.Chunks)

	pending := appliedLink("run-2")
	pending.Status = types.WikiInferredLinkPendingReview
	svc.mirrorApplied(context.Background(), "kb-1", []*types.WikiInferredLink{pending})
	assert.Len(t, mirror.upserts, 1, "non-applied edges must not be mirrored")
}

// Re-applying the same edge must produce the same identity payload twice; the
// graph layer's MERGE then keeps the write idempotent.
func TestApplyMirrorsAreReplayable(t *testing.T) {
	svc, _, _, mirror := mirrorService(t, enabledMirrorConfig())
	link := appliedLink("run-1")

	require.NoError(t, svc.ApplyInferredLink(context.Background(), "kb-1", "run-1", link))
	require.NoError(t, svc.ApplyInferredLink(context.Background(), "kb-1", "run-1", link))

	require.Len(t, mirror.upserts, 2)
	assert.Equal(t, mirror.upserts[0], mirror.upserts[1])
}

func TestRevertDeletesTheMirrorEdge(t *testing.T) {
	svc, _, _, mirror := mirrorService(t, enabledMirrorConfig())

	affected, err := svc.RevertInferredLink(context.Background(), "kb-1", "run-1", nil)
	require.NoError(t, err)
	assert.Equal(t, int64(1), affected)
	require.Len(t, mirror.deletes, 1)
	require.Len(t, mirror.deletes[0].edges, 1)
	assert.Equal(t, "concept/rag", mirror.deletes[0].edges[0].Source.Slug)
	assert.Equal(t, "concept/embedding", mirror.deletes[0].edges[0].Target.Slug)
	assert.Equal(t, "related_to", mirror.deletes[0].edges[0].RelationType)
}

func TestRevertKeepsAnEdgeAnotherRunStillApplies(t *testing.T) {
	svc, repo, _, mirror := mirrorService(t, enabledMirrorConfig())
	shared := appliedLink("run-2")
	shared.ID = 2
	repo.links = append(repo.links, shared)
	repo.assoc["run-2"] = map[int64]bool{2: true}

	// The shared edge keeps status applied, so run-1's revert must not remove
	// it from the graph.
	_, err := svc.RevertInferredLink(context.Background(), "kb-1", "run-1", []int64{1})
	require.NoError(t, err)
	assert.Empty(t, mirror.deletes)
}

func TestMirrorFailureDoesNotFailRevert(t *testing.T) {
	svc, _, _, mirror := mirrorService(t, enabledMirrorConfig())
	mirror.err = errors.New("neo4j down")

	affected, err := svc.RevertInferredLink(context.Background(), "kb-1", "run-1", nil)
	require.NoError(t, err)
	assert.Equal(t, int64(1), affected)
	assert.Len(t, mirror.deletes, 1)
}
