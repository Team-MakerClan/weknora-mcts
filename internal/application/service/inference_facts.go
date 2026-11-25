package service

import (
	"context"
	"strings"
	"sync"

	"github.com/Tencent/WeKnora/internal/application/service/mcts"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

// inferenceFactStore is the production read-only FactStore adapter. It only
// reads through the wiki page service and the existing lint scanner; it never
// touches Neo4j directly (graph neighbors are derived from in_links/out_links).
type inferenceFactStore struct {
	wiki interfaces.WikiPageService
	lint *WikiLintService

	mu       sync.Mutex
	pageBySl map[string]*mcts.PageFact
	lintOnc  sync.Once
	lintIss  []mcts.LintIssue
	lintErr  error
}

func newInferenceFactStore(wiki interfaces.WikiPageService, lint *WikiLintService) *inferenceFactStore {
	return &inferenceFactStore{
		wiki:     wiki,
		lint:     lint,
		pageBySl: map[string]*mcts.PageFact{},
	}
}

func (s *inferenceFactStore) Page(ctx context.Context, kbID, slug string) (*mcts.PageFact, error) {
	key := kbID + "|" + slug
	s.mu.Lock()
	if fact, ok := s.pageBySl[key]; ok {
		s.mu.Unlock()
		return fact, nil
	}
	s.mu.Unlock()

	page, err := s.wiki.GetPageBySlug(ctx, kbID, slug)
	if err != nil || page == nil {
		return nil, err
	}
	fact := factFromPage(page)
	s.mu.Lock()
	s.pageBySl[key] = fact
	s.mu.Unlock()
	return fact, nil
}

func (s *inferenceFactStore) Pages(ctx context.Context, kbID string, slugs []string) ([]*mcts.PageFact, error) {
	out := make([]*mcts.PageFact, 0, len(slugs))
	for _, slug := range slugs {
		if fact, err := s.Page(ctx, kbID, slug); err != nil {
			continue
		} else if fact != nil {
			out = append(out, fact)
		}
	}
	return out, nil
}

func (s *inferenceFactStore) PagesByTitles(
	ctx context.Context, kbID string, titles []string,
) ([]*mcts.PageFact, error) {
	identities := make([]string, 0, len(titles))
	for _, title := range titles {
		if id := normalizeWikiIdentity(title); id != "" {
			identities = append(identities, id)
		}
	}
	if len(identities) == 0 {
		return nil, nil
	}
	seen := map[string]bool{}
	out := make([]*mcts.PageFact, 0, len(identities))
	for _, pageType := range []string{types.WikiPageTypeEntity, types.WikiPageTypeConcept} {
		lites, err := s.wiki.FindPagesByNormalizedTitles(ctx, kbID, pageType, identities)
		if err != nil {
			continue
		}
		for _, lite := range lites {
			if lite == nil || seen[lite.Slug] {
				continue
			}
			seen[lite.Slug] = true
			out = append(out, factFromLite(lite))
		}
	}
	return out, nil
}

func (s *inferenceFactStore) LintIssues(ctx context.Context, kbID string) ([]mcts.LintIssue, error) {
	if s.lint == nil {
		return nil, nil
	}
	s.lintOnc.Do(func() {
		report, err := s.lint.RunLint(ctx, kbID)
		if err != nil {
			s.lintErr = err
			return
		}
		for _, issue := range report.Issues {
			switch issue.Type {
			case LintIssueOrphanPage:
				s.lintIss = append(s.lintIss, mcts.LintIssue{
					Type:        string(issue.Type),
					PageSlug:    issue.PageSlug,
					Description: issue.Description,
				})
			case LintIssueMissingCrossRef:
				s.lintIss = append(s.lintIss, mcts.LintIssue{
					Type:        string(issue.Type),
					PageSlug:    issue.PageSlug,
					TargetSlug:  issue.TargetSlug,
					Description: issue.Description,
				})
			}
		}
	})
	return s.lintIss, s.lintErr
}

func (s *inferenceFactStore) SimilarTitles(
	ctx context.Context, kbID, title string, limit int,
) ([]*mcts.PageFact, error) {
	lites, err := s.wiki.FindSimilarPages(ctx, kbID, title, nil, limit)
	if err != nil {
		return nil, err
	}
	out := make([]*mcts.PageFact, 0, len(lites))
	for _, lite := range lites {
		if lite == nil {
			continue
		}
		out = append(out, factFromLite(lite))
	}
	return out, nil
}

func (s *inferenceFactStore) GraphNeighbors(
	ctx context.Context, kbID string, names []string,
) (map[string][]string, error) {
	out := make(map[string][]string, len(names))
	for _, name := range names {
		fact, err := s.Page(ctx, kbID, name)
		if err != nil || fact == nil {
			continue
		}
		neighbors := make([]string, 0, len(fact.OutLinks)+len(fact.InLinks))
		neighbors = append(neighbors, fact.OutLinks...)
		neighbors = append(neighbors, fact.InLinks...)
		out[name] = dedupeStrings(neighbors)
	}
	return out, nil
}

func (s *inferenceFactStore) ChunkCooccur(
	_ context.Context, _ string, _ []string,
) (map[[2]string][]string, error) {
	// Chunk-level co-occurrence lives in Postgres and is enabled by a later
	// phase; returning an empty map keeps this source inert instead of dead.
	return map[[2]string][]string{}, nil
}

func (s *inferenceFactStore) PagesBySourceRefs(
	ctx context.Context, kbID string, refs []string,
) ([]*mcts.PageFact, error) {
	seen := map[string]bool{}
	out := make([]*mcts.PageFact, 0, len(refs))
	for _, ref := range refs {
		pages, err := s.wiki.ListPagesBySourceRef(ctx, kbID, ref)
		if err != nil {
			continue
		}
		for _, page := range pages {
			if page == nil || seen[page.Slug] {
				continue
			}
			seen[page.Slug] = true
			out = append(out, factFromPage(page))
		}
	}
	return out, nil
}

func (s *inferenceFactStore) Siblings(
	ctx context.Context, kbID, parentSlug string,
) ([]*mcts.PageFact, error) {
	if strings.TrimSpace(parentSlug) == "" {
		return nil, nil
	}
	pages, err := s.wiki.ListAllPages(ctx, kbID)
	if err != nil {
		return nil, err
	}
	out := make([]*mcts.PageFact, 0)
	for _, page := range pages {
		if page == nil || page.ParentSlug != parentSlug {
			continue
		}
		out = append(out, factFromPage(page))
	}
	return out, nil
}

func factFromPage(page *types.WikiPage) *mcts.PageFact {
	if page == nil {
		return nil
	}
	return &mcts.PageFact{
		Slug:         page.Slug,
		Title:        page.Title,
		Summary:      page.Summary,
		PageType:     page.PageType,
		Status:       page.Status,
		ParentSlug:   page.ParentSlug,
		Aliases:      []string(page.Aliases),
		CategoryPath: []string(page.CategoryPath),
		InLinks:      []string(page.InLinks),
		OutLinks:     []string(page.OutLinks),
		SourceRefs:   []string(page.SourceRefs),
		ChunkRefs:    []string(page.ChunkRefs),
	}
}

func factFromLite(lite *types.WikiPageLite) *mcts.PageFact {
	if lite == nil {
		return nil
	}
	return &mcts.PageFact{
		Slug:     lite.Slug,
		Title:    lite.Title,
		PageType: lite.PageType,
		Status:   lite.Status,
		Aliases:  []string(lite.Aliases),
		OutLinks: []string(lite.OutLinks),
	}
}

func normalizeWikiIdentity(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return ""
	}
	return strings.Join(strings.Fields(value), "")
}

func dedupeStrings(values []string) []string {
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out
}
