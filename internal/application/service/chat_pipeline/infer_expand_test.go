package chatpipeline

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

// The embedded interfaces are never called beyond the overridden methods, so
// only the read paths used by the plugin need a stub.
type stubExpandWiki struct {
	interfaces.WikiPageService
	pagesByRef map[string][]*types.WikiPage
	bySlug     map[string]*types.WikiPage
}

func (s *stubExpandWiki) ListPagesBySourceRef(
	_ context.Context, _, ref string,
) ([]*types.WikiPage, error) {
	return s.pagesByRef[ref], nil
}

func (s *stubExpandWiki) GetPageBySlug(
	_ context.Context, _, slug string,
) (*types.WikiPage, error) {
	return s.bySlug[slug], nil
}

type stubExpandRepo struct {
	interfaces.InferenceRepository
	links []*types.WikiInferredLink
}

func (s *stubExpandRepo) ListAppliedForSlugs(
	context.Context, string, []string,
) ([]*types.WikiInferredLink, error) {
	return s.links, nil
}

func newExpandPlugin(enabled bool, expandEnabled *bool) *PluginInferExpand {
	return &PluginInferExpand{
		cfg: &config.Config{MCTS: &config.MCTSConfig{
			Enabled:       enabled,
			ExpandEnabled: expandEnabled,
		}},
		wiki: &stubExpandWiki{
			pagesByRef: map[string][]*types.WikiPage{
				"doc-1": {{Slug: "concept/rag"}},
			},
			bySlug: map[string]*types.WikiPage{
				"concept/embedding": {
					Slug:       "concept/embedding",
					Title:      "Embedding",
					Content:    "Embeddings power retrieval.",
					SourceRefs: []string{"doc-2"},
				},
			},
		},
		repo: &stubExpandRepo{links: []*types.WikiInferredLink{{
			RunID:        "run-1",
			SourceSlug:   "concept/rag",
			TargetSlug:   "concept/embedding",
			RelationType: "depends_on",
			Status:       types.WikiInferredLinkApplied,
		}}},
	}
}

func newExpandChatManage() *types.ChatManage {
	// ChatManage embeds PipelineRequest/State/Context, so promoted fields are
	// assigned rather than set in a composite literal.
	chatManage := &types.ChatManage{}
	chatManage.TenantID = 7
	chatManage.KnowledgeBaseIDs = []string{"kb-1"}
	chatManage.SearchResult = []*types.SearchResult{{
		ID:          "chunk-1",
		KnowledgeID: "doc-1",
		Score:       0.8,
	}}
	return chatManage
}

func TestInferExpandAddsAppliedTargetOnce(t *testing.T) {
	enabled := true
	plugin := newExpandPlugin(true, &enabled)
	chatManage := newExpandChatManage()

	plugin.OnEvent(context.Background(), types.INFER_EXPAND, chatManage, func() *PluginError { return nil })

	if len(chatManage.SearchResult) != 2 {
		t.Fatalf("results = %d, want 2", len(chatManage.SearchResult))
	}
	expanded := chatManage.SearchResult[1]
	if expanded.ID != "infer:kb-1:concept/embedding" {
		t.Fatalf("id = %q", expanded.ID)
	}
	if expanded.MatchType != types.MatchTypeInferExpand {
		t.Fatalf("match type = %v", expanded.MatchType)
	}
	if expanded.Content != "Embeddings power retrieval." || expanded.KnowledgeTitle != "Embedding" {
		t.Fatalf("content/title = %q / %q", expanded.Content, expanded.KnowledgeTitle)
	}
	if expanded.Score != 0.4 {
		t.Fatalf("score = %v, want 0.4", expanded.Score)
	}
	if expanded.Metadata["inferred"] != "true" ||
		expanded.Metadata["inferred_target"] != "concept/embedding" ||
		expanded.Metadata["wiki_slug"] != "concept/embedding" {
		t.Fatalf("metadata = %+v", expanded.Metadata)
	}

	// A second pass must not duplicate the same target page.
	plugin.OnEvent(context.Background(), types.INFER_EXPAND, chatManage, func() *PluginError { return nil })
	if len(chatManage.SearchResult) != 2 {
		t.Fatalf("second pass duplicated results: %d", len(chatManage.SearchResult))
	}
}

func TestInferExpandStaysOffUnlessExplicitlyEnabled(t *testing.T) {
	enabled := true
	for name, plugin := range map[string]*PluginInferExpand{
		"expand flag unset": newExpandPlugin(true, nil),
		"mcts disabled":     newExpandPlugin(false, &enabled),
	} {
		t.Run(name, func(t *testing.T) {
			chatManage := newExpandChatManage()
			plugin.OnEvent(context.Background(), types.INFER_EXPAND, chatManage, func() *PluginError { return nil })
			if len(chatManage.SearchResult) != 1 {
				t.Fatalf("results = %d, want 1", len(chatManage.SearchResult))
			}
		})
	}
}
