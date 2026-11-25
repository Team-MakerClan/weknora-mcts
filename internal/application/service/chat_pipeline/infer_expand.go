package chatpipeline

import (
	"context"
	"fmt"
	"strings"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

const (
	inferExpandMaxSourceRefs = 20
	inferExpandMaxPerKB      = 5
	inferExpandMaxRunes      = 1200
	inferExpandScoreFactor   = 0.5
)

// PluginInferExpand expands retrieved chunks with one hop of applied MCTS
// inferred links. It sits between CHUNK_SEARCH_PARALLEL and CHUNK_RERANK so the
// reranker can still discard low-value expansions. It is a no-op unless
// mcts.enabled and mcts.expand_enabled are both true.
type PluginInferExpand struct {
	cfg  *config.Config
	wiki interfaces.WikiPageService
	repo interfaces.InferenceRepository
}

// NewPluginInferExpand creates the plugin and registers it with the pipeline.
func NewPluginInferExpand(
	eventManager *EventManager,
	cfg *config.Config,
	wiki interfaces.WikiPageService,
	repo interfaces.InferenceRepository,
) *PluginInferExpand {
	plugin := &PluginInferExpand{cfg: cfg, wiki: wiki, repo: repo}
	eventManager.Register(plugin)
	return plugin
}

// ActivationEvents implements ChatPipelinePlugin.
func (p *PluginInferExpand) ActivationEvents() []types.EventType {
	return []types.EventType{types.INFER_EXPAND}
}

// OnEvent implements ChatPipelinePlugin.
func (p *PluginInferExpand) OnEvent(
	ctx context.Context,
	eventType types.EventType,
	chatManage *types.ChatManage,
	next func() *PluginError,
) *PluginError {
	if eventType != types.INFER_EXPAND {
		return next()
	}
	if p.cfg == nil || p.cfg.MCTS == nil || !p.cfg.MCTS.ExpandEnabledOrDefault() {
		return next()
	}
	if chatManage == nil || len(chatManage.SearchResult) == 0 {
		return next()
	}
	p.expand(ctx, chatManage)
	return next()
}

func (p *PluginInferExpand) expand(ctx context.Context, chatManage *types.ChatManage) {
	targets := chatManage.SearchTargets
	if len(targets) == 0 {
		for _, kbID := range chatManage.KnowledgeBaseIDs {
			targets = append(targets, &types.SearchTarget{
				KnowledgeBaseID: kbID,
				TenantID:        chatManage.TenantID,
			})
		}
	}

	existingIDs := make(map[string]bool, len(chatManage.SearchResult))
	existingSlugs := map[string]bool{}
	bestScore := 0.0
	for _, result := range chatManage.SearchResult {
		if result == nil {
			continue
		}
		existingIDs[result.ID] = true
		if result.Score > bestScore {
			bestScore = result.Score
		}
		if slug := result.Metadata["wiki_slug"]; slug != "" {
			existingSlugs[slug] = true
		}
	}
	if bestScore <= 0 {
		bestScore = 0.5
	}

	for _, target := range targets {
		if target == nil || target.KnowledgeBaseID == "" {
			continue
		}
		p.expandKB(ctx, chatManage, target.KnowledgeBaseID, existingIDs, existingSlugs, bestScore)
	}
}

func (p *PluginInferExpand) expandKB(
	ctx context.Context,
	chatManage *types.ChatManage,
	kbID string,
	existingIDs map[string]bool,
	existingSlugs map[string]bool,
	bestScore float64,
) {
	refs := make([]string, 0, inferExpandMaxSourceRefs)
	seenRefs := map[string]bool{}
	for _, result := range chatManage.SearchResult {
		if result == nil || result.KnowledgeID == "" || seenRefs[result.KnowledgeID] {
			continue
		}
		seenRefs[result.KnowledgeID] = true
		refs = append(refs, result.KnowledgeID)
		if len(refs) >= inferExpandMaxSourceRefs {
			break
		}
	}
	if len(refs) == 0 {
		return
	}

	sourceSlugs := make([]string, 0, len(refs))
	for _, ref := range refs {
		pages, err := p.wiki.ListPagesBySourceRef(ctx, kbID, ref)
		if err != nil {
			continue
		}
		for _, page := range pages {
			if page == nil || page.Slug == "" || existingSlugs[page.Slug] {
				continue
			}
			existingSlugs[page.Slug] = true
			sourceSlugs = append(sourceSlugs, page.Slug)
		}
	}
	if len(sourceSlugs) == 0 {
		return
	}

	links, err := p.repo.ListAppliedForSlugs(ctx, kbID, sourceSlugs)
	if err != nil {
		return
	}

	added := 0
	for _, link := range links {
		if added >= inferExpandMaxPerKB {
			break
		}
		if link == nil || !inferExpandContains(sourceSlugs, link.SourceSlug) {
			continue
		}
		if inferExpandContains(sourceSlugs, link.TargetSlug) {
			// Both endpoints are already in context; a second copy adds noise.
			continue
		}
		page, err := p.wiki.GetPageBySlug(ctx, kbID, link.TargetSlug)
		if err != nil || page == nil || page.Status == types.WikiPageStatusArchived {
			continue
		}
		id := fmt.Sprintf("infer:%s:%s", kbID, page.Slug)
		if existingIDs[id] {
			continue
		}
		existingIDs[id] = true
		existingSlugs[page.Slug] = true
		chatManage.SearchResult = append(chatManage.SearchResult, &types.SearchResult{
			ID:             id,
			Content:        truncateRunes(page.Content, inferExpandMaxRunes),
			KnowledgeID:    firstSourceRef(page),
			KnowledgeTitle: page.Title,
			Score:          bestScore * inferExpandScoreFactor,
			MatchType:      types.MatchTypeInferExpand,
			ChunkType:      string(types.ChunkTypeWikiPage),
			Metadata: map[string]string{
				"inferred":         "true",
				"inferred_run_id":  link.RunID,
				"inferred_source":  link.SourceSlug,
				"inferred_target":  link.TargetSlug,
				"inferred_relation": link.RelationType,
				"wiki_slug":        page.Slug,
			},
		})
		added++
	}
}

func inferExpandContains(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func firstSourceRef(page *types.WikiPage) string {
	if len(page.SourceRefs) > 0 {
		return page.SourceRefs[0]
	}
	return page.Slug
}

func truncateRunes(value string, max int) string {
	if max <= 0 {
		return value
	}
	runes := []rune(value)
	if len(runes) <= max {
		return value
	}
	return strings.TrimSpace(string(runes[:max]))
}
