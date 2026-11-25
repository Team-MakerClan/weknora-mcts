package mcts

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/types"
)

// Candidate source names. They are stable because they are persisted on the
// inferred edge and used to switch a source off in configuration.
const (
	SourceLintMissingRef = "lint_missing_ref"
	SourceLintOrphan     = "lint_orphan"
	SourceGraphNeighbor  = "graph_neighbor"
	SourceChunkCooccur   = "chunk_cooccur"
	SourceSameDocument   = "same_document"
	SourceSemanticTitle  = "semantic_title"
	SourceTaxonomy       = "taxonomy"
)

// Lint issue types used by the candidate sources. They mirror
// service.WikiLintIssueType without importing the service package (which would
// create an import cycle once the inference service wires this package).
const (
	lintIssueMissingCrossRef = "missing_cross_ref"
	lintIssueOrphanPage      = "orphan_page"
)

// PageFact is the read-only projection of a wiki page that candidate sources
// and pruning need. It deliberately excludes page content.
type PageFact struct {
	Slug         string
	Title        string
	Summary      string
	PageType     string
	Status       string
	ParentSlug   string
	Aliases      []string
	CategoryPath []string
	InLinks      []string
	OutLinks     []string
	SourceRefs   []string
	ChunkRefs    []string
}

// Archived reports whether the page is archived (pruning hard-excludes these).
func (p *PageFact) Archived() bool {
	return p != nil && p.Status == types.WikiPageStatusArchived
}

// TitleOrSlug returns the title, falling back to the slug.
func (p *PageFact) TitleOrSlug() string {
	if p == nil {
		return ""
	}
	if strings.TrimSpace(p.Title) != "" {
		return p.Title
	}
	return p.Slug
}

// LintIssue is the subset of a lint finding the candidate sources consume.
type LintIssue struct {
	Type        string
	PageSlug    string
	TargetSlug  string
	Description string
}

// FactStore is the read-only data port behind candidate generation. The search
// body never talks to Postgres or Neo4j directly; the production adapter lands
// with the inference service, and tests use an in-memory fake.
type FactStore interface {
	Page(ctx context.Context, kbID, slug string) (*PageFact, error)
	Pages(ctx context.Context, kbID string, slugs []string) ([]*PageFact, error)
	PagesByTitles(ctx context.Context, kbID string, titles []string) ([]*PageFact, error)
	LintIssues(ctx context.Context, kbID string) ([]LintIssue, error)
	SimilarTitles(ctx context.Context, kbID, title string, limit int) ([]*PageFact, error)
	GraphNeighbors(ctx context.Context, kbID string, names []string) (map[string][]string, error)
	ChunkCooccur(ctx context.Context, kbID string, names []string) (map[[2]string][]string, error)
	PagesBySourceRefs(ctx context.Context, kbID string, refs []string) ([]*PageFact, error)
	Siblings(ctx context.Context, kbID, parentSlug string) ([]*PageFact, error)
}

// Candidate is one proposed edge before pruning. Prior is 0..1 and only used
// for ordering/pruning; it is not a quality score.
type Candidate struct {
	SourceSlug   string
	TargetSlug   string
	RelationType string
	Direction    string // out | in (rendering only)
	Source       string // candidate source name
	Prior        float64
	Evidence     []types.Evidence
	Reason       string
	// OriginSlug is the state endpoint this candidate was collected from. It
	// is used for the per-endpoint Top-K and is never persisted.
	OriginSlug string
}

// Key is the normalized edge identity inside one knowledge base.
func (c Candidate) Key(kbID string) string {
	return types.EdgeKey(kbID, c.SourceSlug, c.TargetSlug, c.RelationType)
}

// CandidateRequest is one per-endpoint candidate collection call.
type CandidateRequest struct {
	KnowledgeBaseID string
	AnchorSlug      string
	EndpointSlug    string
	Limit           int
}

// CandidateSource produces candidate edges for one endpoint. Implementations
// must be deterministic: the same store state yields the same candidates.
type CandidateSource interface {
	Name() string
	Collect(ctx context.Context, req CandidateRequest) ([]Candidate, error)
}

// BuildSources returns the enabled candidate sources. A nil config leaves every
// source on.
func BuildSources(facts FactStore, cfg *config.MCTSSourcesConfig) []CandidateSource {
	all := []CandidateSource{
		&lintMissingRefSource{facts: facts},
		&lintOrphanSource{facts: facts},
		&graphNeighborSource{facts: facts},
		&chunkCooccurSource{facts: facts},
		&sameDocumentSource{facts: facts},
		&semanticTitleSource{facts: facts},
		&taxonomySource{facts: facts},
	}
	out := make([]CandidateSource, 0, len(all))
	for _, source := range all {
		if cfg.SourceEnabled(source.Name()) {
			out = append(out, source)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// lint sources (no new scanning: they reuse existing lint findings)
// ---------------------------------------------------------------------------

type lintMissingRefSource struct{ facts FactStore }

func (s *lintMissingRefSource) Name() string { return SourceLintMissingRef }

func (s *lintMissingRefSource) Collect(ctx context.Context, req CandidateRequest) ([]Candidate, error) {
	issues, err := s.facts.LintIssues(ctx, req.KnowledgeBaseID)
	if err != nil {
		return nil, err
	}
	var out []Candidate
	for _, issue := range issues {
		if issue.Type != lintIssueMissingCrossRef || issue.TargetSlug == "" || issue.PageSlug == "" {
			continue
		}
		cand := Candidate{
			SourceSlug:   issue.PageSlug,
			TargetSlug:   issue.TargetSlug,
			RelationType: "related_to",
			Direction:    "out",
			Source:       s.Name(),
			Prior:        0.95,
			Reason:       "body mentions the target title without a link",
			Evidence: []types.Evidence{{
				Kind:   types.EvidenceKindPageSnippet,
				RefID:  issue.PageSlug,
				Text:   truncateRunes(issue.Description, 300),
				Weight: 1,
			}},
		}
		switch req.EndpointSlug {
		case issue.PageSlug:
		case issue.TargetSlug:
			cand.Direction = "in"
		default:
			continue
		}
		out = append(out, cand)
	}
	return out, nil
}

type lintOrphanSource struct{ facts FactStore }

func (s *lintOrphanSource) Name() string { return SourceLintOrphan }

func (s *lintOrphanSource) Collect(ctx context.Context, req CandidateRequest) ([]Candidate, error) {
	issues, err := s.facts.LintIssues(ctx, req.KnowledgeBaseID)
	if err != nil {
		return nil, err
	}
	orphaned := false
	for _, issue := range issues {
		if issue.Type == lintIssueOrphanPage && issue.PageSlug == req.EndpointSlug {
			orphaned = true
			break
		}
	}
	if !orphaned {
		return nil, nil
	}
	page, err := s.facts.Page(ctx, req.KnowledgeBaseID, req.EndpointSlug)
	if err != nil || page == nil {
		return nil, err
	}
	var out []Candidate
	for _, ref := range page.SourceRefs {
		knowledgeID := ref
		if idx := strings.IndexByte(ref, '|'); idx >= 0 {
			knowledgeID = ref[:idx]
		}
		if knowledgeID == "" {
			continue
		}
		summarySlug := "summary/" + knowledgeID
		if summarySlug == page.Slug {
			continue
		}
		summary, err := s.facts.Page(ctx, req.KnowledgeBaseID, summarySlug)
		if err != nil || summary == nil {
			continue
		}
		out = append(out, candidateWithEvidence(page.Slug, summary, s.Name(), 0.70, "orphan page reachable through its source document",
			types.EvidenceKindPageSnippet, summarySlug, truncateRunes(summary.Summary, 300)))
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// graph sources (Neo4j, same-kg namespace only)
// ---------------------------------------------------------------------------

type graphNeighborSource struct{ facts FactStore }

func (s *graphNeighborSource) Name() string { return SourceGraphNeighbor }

func (s *graphNeighborSource) Collect(ctx context.Context, req CandidateRequest) ([]Candidate, error) {
	page, err := s.facts.Page(ctx, req.KnowledgeBaseID, req.EndpointSlug)
	if err != nil || page == nil {
		return nil, err
	}
	names := entityNames(page)
	if len(names) == 0 {
		return nil, nil
	}
	neighbors, err := s.facts.GraphNeighbors(ctx, req.KnowledgeBaseID, names)
	if err != nil {
		return nil, err
	}
	targetNames := make([]string, 0, len(neighbors))
	seen := map[string]bool{}
	for _, name := range names {
		for _, neighbor := range neighbors[name] {
			if neighbor == "" || seen[neighbor] || containsFold(names, neighbor) {
				continue
			}
			seen[neighbor] = true
			targetNames = append(targetNames, neighbor)
		}
	}
	if len(targetNames) == 0 {
		return nil, nil
	}
	pages, err := s.facts.PagesByTitles(ctx, req.KnowledgeBaseID, targetNames)
	if err != nil {
		return nil, err
	}
	var out []Candidate
	for _, target := range pages {
		if target == nil || target.Slug == page.Slug {
			continue
		}
		out = append(out, candidateWithEvidence(page.Slug, target, s.Name(), 0.60, "same knowledge graph namespace",
			types.EvidenceKindGraphPath, target.TitleOrSlug(), "graph neighbor of "+page.TitleOrSlug()))
	}
	return out, nil
}

type chunkCooccurSource struct{ facts FactStore }

func (s *chunkCooccurSource) Name() string { return SourceChunkCooccur }

func (s *chunkCooccurSource) Collect(ctx context.Context, req CandidateRequest) ([]Candidate, error) {
	page, err := s.facts.Page(ctx, req.KnowledgeBaseID, req.EndpointSlug)
	if err != nil || page == nil {
		return nil, err
	}
	names := entityNames(page)
	if len(names) == 0 {
		return nil, nil
	}
	cooccur, err := s.facts.ChunkCooccur(ctx, req.KnowledgeBaseID, names)
	if err != nil {
		return nil, err
	}
	byName := map[string][]string{}
	for pair, chunks := range cooccur {
		if len(chunks) == 0 {
			continue
		}
		for _, name := range pair {
			if containsFold(names, name) {
				continue
			}
			byName[name] = append(byName[name], chunks...)
		}
	}
	if len(byName) == 0 {
		return nil, nil
	}
	targetNames := make([]string, 0, len(byName))
	for name := range byName {
		targetNames = append(targetNames, name)
	}
	sort.Strings(targetNames)
	pages, err := s.facts.PagesByTitles(ctx, req.KnowledgeBaseID, targetNames)
	if err != nil {
		return nil, err
	}
	var out []Candidate
	for _, target := range pages {
		if target == nil || target.Slug == page.Slug {
			continue
		}
		chunks := byName[target.Title]
		if len(chunks) == 0 {
			chunks = byName[target.Slug]
		}
		ref := target.TitleOrSlug()
		if len(chunks) > 0 {
			ref = chunks[0]
		}
		out = append(out, candidateWithEvidence(page.Slug, target, s.Name(), 0.50, "co-occurs in the same source chunk",
			types.EvidenceKindChunk, ref, fmt.Sprintf("co-occurs with %s in %d chunk(s)", target.TitleOrSlug(), len(chunks))))
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Postgres-only sources
// ---------------------------------------------------------------------------

type sameDocumentSource struct{ facts FactStore }

func (s *sameDocumentSource) Name() string { return SourceSameDocument }

func (s *sameDocumentSource) Collect(ctx context.Context, req CandidateRequest) ([]Candidate, error) {
	page, err := s.facts.Page(ctx, req.KnowledgeBaseID, req.EndpointSlug)
	if err != nil || page == nil || len(page.SourceRefs) == 0 {
		return nil, err
	}
	pages, err := s.facts.PagesBySourceRefs(ctx, req.KnowledgeBaseID, page.SourceRefs)
	if err != nil {
		return nil, err
	}
	// "Most cited first" keeps the choice deterministic and matches the
	// orphan source's heuristic.
	sort.SliceStable(pages, func(i, j int) bool {
		if len(pages[i].InLinks) != len(pages[j].InLinks) {
			return len(pages[i].InLinks) > len(pages[j].InLinks)
		}
		return pages[i].Slug < pages[j].Slug
	})
	var out []Candidate
	for _, other := range pages {
		if other == nil || other.Slug == page.Slug {
			continue
		}
		if len(out) >= 3 {
			break
		}
		if other.PageType == types.WikiPageTypeSummary {
			continue
		}
		out = append(out, candidateWithEvidence(page.Slug, other, s.Name(), 0.55, "shares a source document",
			types.EvidenceKindPageSnippet, other.Slug, truncateRunes(other.Summary, 300)))
	}
	return out, nil
}

type semanticTitleSource struct{ facts FactStore }

func (s *semanticTitleSource) Name() string { return SourceSemanticTitle }

func (s *semanticTitleSource) Collect(ctx context.Context, req CandidateRequest) ([]Candidate, error) {
	page, err := s.facts.Page(ctx, req.KnowledgeBaseID, req.EndpointSlug)
	if err != nil || page == nil {
		return nil, err
	}
	similar, err := s.facts.SimilarTitles(ctx, req.KnowledgeBaseID, page.TitleOrSlug(), 10)
	if err != nil {
		return nil, err
	}
	var out []Candidate
	for _, target := range similar {
		if target == nil || target.Slug == page.Slug {
			continue
		}
		out = append(out, candidateWithEvidence(page.Slug, target, s.Name(), 0.35, "similar title",
			types.EvidenceKindPageSnippet, target.Slug, truncateRunes(target.Summary, 300)))
	}
	return out, nil
}

type taxonomySource struct{ facts FactStore }

func (s *taxonomySource) Name() string { return SourceTaxonomy }

// Collect proposes siblings under the same parent. The design doc treats
// taxonomy as a prior booster; it is kept as a low-prior source so it can be
// switched off independently without losing the type prior in the reward.
func (s *taxonomySource) Collect(ctx context.Context, req CandidateRequest) ([]Candidate, error) {
	page, err := s.facts.Page(ctx, req.KnowledgeBaseID, req.EndpointSlug)
	if err != nil || page == nil || strings.TrimSpace(page.ParentSlug) == "" {
		return nil, err
	}
	siblings, err := s.facts.Siblings(ctx, req.KnowledgeBaseID, page.ParentSlug)
	if err != nil {
		return nil, err
	}
	var out []Candidate
	for _, target := range siblings {
		if target == nil || target.Slug == page.Slug || target.PageType != page.PageType {
			continue
		}
		out = append(out, candidateWithEvidence(page.Slug, target, s.Name(), 0.20, "same parent and page type",
			types.EvidenceKindPageSnippet, page.ParentSlug, "same category as "+target.TitleOrSlug()))
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func candidateWithEvidence(
	sourceSlug string, target *PageFact, source string, prior float64, reason string,
	kind, refID, text string,
) Candidate {
	return Candidate{
		SourceSlug:   sourceSlug,
		TargetSlug:   target.Slug,
		RelationType: "related_to",
		Direction:    "out",
		Source:       source,
		Prior:        prior,
		Reason:       reason,
		Evidence: []types.Evidence{{
			Kind:   kind,
			RefID:  refID,
			Text:   truncateRunes(text, 300),
			Weight: prior,
		}},
	}
}

// entityNames returns the names an entity page is addressable by in the graph.
func entityNames(page *PageFact) []string {
	if page == nil || (page.PageType != types.WikiPageTypeEntity && page.PageType != types.WikiPageTypeConcept) {
		return nil
	}
	names := make([]string, 0, 1+len(page.Aliases))
	if title := page.TitleOrSlug(); title != "" {
		names = append(names, title)
	}
	for _, alias := range page.Aliases {
		if alias = strings.TrimSpace(alias); alias != "" {
			names = append(names, alias)
		}
	}
	return names
}

func containsFold(values []string, target string) bool {
	for _, value := range values {
		if strings.EqualFold(value, target) {
			return true
		}
	}
	return false
}

// truncateRunes cuts text to n runes so evidence stays within the documented
// 300-character budget.
func truncateRunes(text string, n int) string {
	if n <= 0 {
		return ""
	}
	runes := []rune(strings.TrimSpace(text))
	if len(runes) <= n {
		return string(runes)
	}
	return string(runes[:n])
}
