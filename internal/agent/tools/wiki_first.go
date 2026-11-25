package tools

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/searchutil"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

// Lanes reported in the <retrieval lane="..."> wrapper.
const (
	WikiLaneWiki          = "wiki"
	WikiLaneChunkFallback = "chunk_fallback"
)

// fallback_reason values (design doc section 6.5).
const (
	WikiFallbackNone     = "none"
	WikiFallbackFiltered = "filtered"
	WikiFallbackTimeout  = "timeout"
	WikiFallbackWeak     = "weak"
	WikiFallbackStrong   = "strong"
)

// Page quality labels carried into <related_pages> and structuredContent.
const (
	WikiQualityStrong = "strong"
	WikiQualityWeak   = "weak"
)

// wikiContentCoverageRunes bounds the body slice used by the content-only
// coverage fallback. A long page that merely mentions the terms in passing
// must not be promoted to strong.
const wikiContentCoverageRunes = 500

// WikiPageHit is one page the probe retained, with the quality verdict the
// scheduler derived from the query terms.
type WikiPageHit struct {
	Page     *types.WikiPage
	KBID     string
	Quality  string
	Coverage float64
	Inferred bool
}

// WikiFirstOutcome is what one probe concluded. Lane is either "wiki" (strong
// hit, chunk search skipped) or "chunk_fallback" (the caller runs the chunk
// search and wraps its output).
type WikiFirstOutcome struct {
	Lane           string
	FallbackReason string
	Pages          []WikiPageHit
	StrongHits     int
	FilteredHits   int
	ElapsedMS      int64
}

// WikiInferredEdge is one applied inferred link read from wiki_inferred_links.
type WikiInferredEdge struct {
	SourceSlug   string
	TargetSlug   string
	RelationType string
}

// WikiInferredEdgeFetcher loads the applied inferred out-edges of the seed
// pages. The wiki_inferred_links table is created by a parallel change, so the
// scheduler depends on this interface, not on the schema: NoopInferredEdgeFetcher
// is the default and a missing table simply means "no inferred edges".
type WikiInferredEdgeFetcher interface {
	AppliedOutEdges(ctx context.Context, kbID string, sourceSlugs []string) ([]WikiInferredEdge, error)
}

// NoopInferredEdgeFetcher never returns edges. Used until the table lands.
type NoopInferredEdgeFetcher struct{}

// AppliedOutEdges implements WikiInferredEdgeFetcher.
func (NoopInferredEdgeFetcher) AppliedOutEdges(context.Context, string, []string) ([]WikiInferredEdge, error) {
	return nil, nil
}

// WikiInferredLinkSource is the read-only slice of the inference repository
// the wiki lane needs. Declared here so this package does not import the
// repository layer.
type WikiInferredLinkSource interface {
	ListAppliedForSlugs(ctx context.Context, kbID string, slugs []string) ([]*types.WikiInferredLink, error)
}

// RepoInferredEdgeFetcher adapts the inference repository to the wiki lane. It
// only exposes applied out-edges of the seed pages; rows that matched because
// the seed is the target are dropped.
type RepoInferredEdgeFetcher struct {
	source WikiInferredLinkSource
}

// NewRepoInferredEdgeFetcher wraps an inference repository. A nil source keeps
// the no-op behaviour.
func NewRepoInferredEdgeFetcher(source WikiInferredLinkSource) *RepoInferredEdgeFetcher {
	return &RepoInferredEdgeFetcher{source: source}
}

// AppliedOutEdges implements WikiInferredEdgeFetcher.
func (f *RepoInferredEdgeFetcher) AppliedOutEdges(
	ctx context.Context, kbID string, sourceSlugs []string,
) ([]WikiInferredEdge, error) {
	if f == nil || f.source == nil || len(sourceSlugs) == 0 {
		return nil, nil
	}
	seeds := make(map[string]struct{}, len(sourceSlugs))
	for _, slug := range sourceSlugs {
		if slug = strings.TrimSpace(slug); slug != "" {
			seeds[slug] = struct{}{}
		}
	}
	links, err := f.source.ListAppliedForSlugs(ctx, kbID, sourceSlugs)
	if err != nil {
		return nil, err
	}
	out := make([]WikiInferredEdge, 0, len(links))
	for _, link := range links {
		if link == nil || link.Status != types.WikiInferredLinkApplied {
			continue
		}
		if _, ok := seeds[link.SourceSlug]; !ok {
			continue
		}
		out = append(out, WikiInferredEdge{
			SourceSlug:   link.SourceSlug,
			TargetSlug:   link.TargetSlug,
			RelationType: link.RelationType,
		})
	}
	return out, nil
}

// WikiFirstRetriever decorates a chunk retrieval with a bounded wiki probe.
// One instance belongs to one tool registration and remembers, via probed,
// whether the turn already paid for a probe (probe_policy=once_per_turn).
type WikiFirstRetriever struct {
	policy    WikiFirstPolicy
	scopes    []WikiScope
	search    func(ctx context.Context, kbID, query string, limit int) ([]*types.WikiPage, error)
	read      func(ctx context.Context, kbID, slug string) (*types.WikiPage, error)
	fetchTags knowledgeTagsFetcher
	edges     WikiInferredEdgeFetcher
	decider   interfaces.KnowledgeDecider
	probed    atomic.Bool
}

// NewWikiFirstRetriever builds a retriever from the wiki service. A nil
// service leaves the search/read hooks unset and Probe reports used=false.
func NewWikiFirstRetriever(
	policy WikiFirstPolicy,
	wikiService interfaces.WikiPageService,
	knowledgeService interfaces.KnowledgeService,
	scopes []WikiScope,
) *WikiFirstRetriever {
	r := &WikiFirstRetriever{
		policy: policy,
		scopes: scopes,
		edges:  NoopInferredEdgeFetcher{},
	}
	if wikiService != nil {
		r.search = wikiService.SearchPages
		r.read = wikiService.GetPageBySlug
	}
	if knowledgeService != nil {
		r.fetchTags = knowledgeService.GetKnowledgeTags
	}
	return r
}

// WithInferredEdgeFetcher swaps the inferred-edge source. Nil restores the
// no-op behaviour.
func (r *WikiFirstRetriever) WithInferredEdgeFetcher(fetcher WikiInferredEdgeFetcher) *WikiFirstRetriever {
	if fetcher == nil {
		fetcher = NoopInferredEdgeFetcher{}
	}
	r.edges = fetcher
	return r
}

// WithDecider attaches the coarse gate used by decider_verify. Nil keeps the
// pre-change behaviour: weak pages are carried without a verification call.
func (r *WikiFirstRetriever) WithDecider(decider interfaces.KnowledgeDecider) *WikiFirstRetriever {
	r.decider = decider
	return r
}

// RaceMode reports whether the scheduler should run the probe and the chunk
// search concurrently.
func (r *WikiFirstRetriever) RaceMode() bool {
	return r != nil && r.policy.Mode == WikiFirstModeRace
}

// Probe runs the wiki lane. used=false means the caller must not alter its
// behaviour at all: the scheduler is disabled, the service is missing, the
// turn already probed, or the requested knowledge bases select no wiki scope.
func (r *WikiFirstRetriever) Probe(
	ctx context.Context, query string, requestedKBs []string,
) (WikiFirstOutcome, bool) {
	if r == nil || !r.policy.Enabled || r.search == nil {
		return WikiFirstOutcome{}, false
	}
	scopes := r.effectiveScopes(requestedKBs)
	if len(scopes) == 0 {
		return WikiFirstOutcome{}, false
	}
	if r.policy.ProbeOncePerTurn && !r.probed.CompareAndSwap(false, true) {
		return WikiFirstOutcome{}, false
	}
	start := time.Now()
	outcome := r.probe(ctx, query, scopes)
	outcome.ElapsedMS = time.Since(start).Milliseconds()
	logger.Infof(ctx,
		"[Tool][WikiFirst] lane=%s fallback_reason=%s pages=%d strong=%d filtered=%d elapsed_ms=%d",
		outcome.Lane, outcome.FallbackReason, len(outcome.Pages), outcome.StrongHits,
		outcome.FilteredHits, outcome.ElapsedMS)
	return outcome, true
}

func (r *WikiFirstRetriever) effectiveScopes(requestedKBs []string) []WikiScope {
	if len(requestedKBs) == 0 {
		return r.scopes
	}
	wanted := make(map[string]struct{}, len(requestedKBs))
	for _, id := range requestedKBs {
		if id = strings.TrimSpace(id); id != "" {
			wanted[id] = struct{}{}
		}
	}
	if len(wanted) == 0 {
		return r.scopes
	}
	out := make([]WikiScope, 0, len(wanted))
	for _, scope := range r.scopes {
		if _, ok := wanted[scope.KnowledgeBaseID]; ok {
			out = append(out, scope)
		}
	}
	return out
}

func (r *WikiFirstRetriever) probe(
	ctx context.Context, query string, scopes []WikiScope,
) WikiFirstOutcome {
	terms := searchutil.KeyTerms(query)
	probeCtx, cancel := context.WithTimeout(ctx, r.policy.ProbeTimeout)
	defer cancel()

	seen := make(map[string]struct{})
	var hits []WikiPageHit
	filtered := 0
	for i, scope := range scopes {
		if i >= r.policy.MaxKBs {
			break
		}
		if scope.KnowledgeBaseID == "" {
			continue
		}
		pages, err := r.search(probeCtx, scope.KnowledgeBaseID, query, r.policy.ProbeLimit)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) || probeCtx.Err() != nil {
				return WikiFirstOutcome{
					Lane:           WikiLaneChunkFallback,
					FallbackReason: WikiFallbackTimeout,
					FilteredHits:   filtered,
				}
			}
			logger.Warnf(ctx, "[Tool][WikiFirst] probe failed for kb=%s: %v", scope.KnowledgeBaseID, err)
			continue
		}
		for _, page := range pages {
			if page == nil {
				continue
			}
			passes, err := pagePassesWikiScope(ctx, page, scope, r.fetchTags)
			if err != nil || !passes {
				filtered++
				continue
			}
			key := scope.KnowledgeBaseID + "\x00" + page.Slug
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			hits = append(hits, r.classify(page, terms, scope.KnowledgeBaseID))
		}
	}

	if len(hits) == 0 {
		reason := WikiFallbackNone
		if filtered > 0 {
			reason = WikiFallbackFiltered
		}
		return WikiFirstOutcome{
			Lane:           WikiLaneChunkFallback,
			FallbackReason: reason,
			FilteredHits:   filtered,
		}
	}

	sortHits(hits)
	strong := 0
	for _, hit := range hits {
		if hit.Quality == WikiQualityStrong {
			strong++
		}
	}
	if strong >= r.policy.MinStrongHits {
		seeds := make([]WikiPageHit, 0, r.policy.MaxPages)
		for _, hit := range hits {
			if hit.Quality != WikiQualityStrong {
				continue
			}
			seeds = append(seeds, hit)
			if len(seeds) >= r.policy.MaxPages {
				break
			}
		}
		seeds = r.expandInferred(ctx, seeds, WikiQualityStrong)
		return WikiFirstOutcome{
			Lane:           WikiLaneWiki,
			FallbackReason: WikiFallbackStrong,
			Pages:          seeds,
			StrongHits:     strong,
			FilteredHits:   filtered,
		}
	}

	// Weak fallback: carry the pages that matched, strongest first, but never
	// more than max_pages. include_weak_pages=false suppresses the section.
	var pages []WikiPageHit
	if r.policy.IncludeWeakPages {
		limit := r.policy.MaxPages
		if limit > len(hits) {
			limit = len(hits)
		}
		pages = append(pages, hits[:limit]...)
		pages = r.verifyWeakPages(ctx, query, pages)
		pages = r.expandInferred(ctx, pages, WikiQualityWeak)
	}
	return WikiFirstOutcome{
		Lane:           WikiLaneChunkFallback,
		FallbackReason: WikiFallbackWeak,
		Pages:          pages,
		StrongHits:     strong,
		FilteredHits:   filtered,
	}
}

func (r *WikiFirstRetriever) classify(
	page *types.WikiPage, terms []string, kbID string,
) WikiPageHit {
	rank, coverage := wikiPageRankAndCoverage(page, terms)
	quality := WikiQualityWeak
	switch {
	case rank >= 2 && coverage >= r.policy.CoverageThreshold:
		quality = WikiQualityStrong
	case rank == 1:
		// Content-only match: re-measure on a bounded body prefix so a long
		// page that mentions the terms in passing stays weak.
		coverage = termCoverage(terms, page.Title+"\n"+page.Summary+"\n"+
			firstRunes(page.Content, wikiContentCoverageRunes))
		if coverage >= r.policy.CoverageThreshold {
			quality = WikiQualityStrong
		}
	}
	return WikiPageHit{
		Page:     page,
		KBID:     kbID,
		Quality:  quality,
		Coverage: coverage,
	}
}

// verifyWeakPages asks the coarse gate whether each weak page is relevant.
// Only an explicit drop band removes a page: keep/borderline/bypass, degraded
// scores, missing scores, a gate error and gate unavailability all keep the
// page, so a broken gate never narrows the fallback. Strong-quality pages are
// left alone even when they ride along below min_strong_hits.
func (r *WikiFirstRetriever) verifyWeakPages(
	ctx context.Context, query string, pages []WikiPageHit,
) []WikiPageHit {
	if !r.policy.DeciderVerify || r.decider == nil || len(pages) == 0 {
		return pages
	}
	if r.decider.Health(ctx).Bypass {
		return pages
	}
	reqs := make([]types.DeciderRequest, 0, len(pages))
	positions := make([]int, 0, len(pages))
	for i, hit := range pages {
		if hit.Quality != WikiQualityWeak || hit.Page == nil {
			continue
		}
		candidate := strings.TrimSpace(hit.Page.Title + "\n" + hit.Page.Summary)
		reqs = append(reqs, types.DeciderRequest{
			ID:           strconv.Itoa(i),
			Query:        query,
			Candidate:    candidate,
			RelationType: "related_to",
			Lang:         deciderLang(query + " " + candidate),
		})
		positions = append(positions, i)
	}
	if len(reqs) == 0 {
		return pages
	}
	scores, err := r.decider.ScoreBatch(ctx, reqs)
	if err != nil {
		logger.Warnf(ctx, "[Tool][WikiFirst] decider verify failed, keeping weak pages: %v", err)
		return pages
	}
	byID := make(map[string]types.DeciderScore, len(scores))
	for _, score := range scores {
		byID[score.ID] = score
	}
	dropped := make(map[int]struct{}, len(positions))
	for _, pos := range positions {
		score, ok := byID[strconv.Itoa(pos)]
		if !ok || score.Degraded {
			continue
		}
		if score.Band == types.GateBandDrop {
			dropped[pos] = struct{}{}
		}
	}
	if len(dropped) == 0 {
		return pages
	}
	kept := make([]WikiPageHit, 0, len(pages)-len(dropped))
	for i, hit := range pages {
		if _, drop := dropped[i]; drop {
			continue
		}
		kept = append(kept, hit)
	}
	logger.Infof(ctx, "[Tool][WikiFirst] decider verify dropped %d/%d weak page(s)", len(dropped), len(positions))
	return kept
}

// deciderLang tags a candidate for the gate's Chinese handling. The gate is
// English-only, so a CJK candidate must be reported as zh and left to the
// configured zh_mode.
func deciderLang(text string) string {
	for _, r := range text {
		if unicode.Is(unicode.Han, r) {
			return "zh"
		}
	}
	return "en"
}

// wikiPageRankAndCoverage returns (matchRank, coverage). Rank mirrors the SQL
// ordering: title > slug > summary > content. Rank 0 means no key term appears
// in any field the scheduler can see, which happens when the SQL matched a
// regex fragment; such a page stays weak.
func wikiPageRankAndCoverage(page *types.WikiPage, terms []string) (int, float64) {
	if page == nil || len(terms) == 0 {
		return 0, 0
	}
	title := strings.ToLower(page.Title)
	slug := strings.ToLower(strings.ReplaceAll(page.Slug, "/", " "))
	summary := strings.ToLower(page.Summary)
	aliases := strings.ToLower(strings.Join(page.Aliases, " "))
	content := strings.ToLower(page.Content)

	fieldsHit := func(fields ...string) bool {
		for _, field := range fields {
			for _, term := range terms {
				if strings.Contains(field, term) {
					return true
				}
			}
		}
		return false
	}

	rank := 0
	switch {
	case fieldsHit(title):
		rank = 4
	case fieldsHit(slug):
		rank = 3
	case fieldsHit(summary):
		rank = 2
	case fieldsHit(content):
		rank = 1
	}
	coverage := termCoverage(terms, title+" "+slug+" "+aliases+" "+summary)
	return rank, coverage
}

func termCoverage(terms []string, text string) float64 {
	if len(terms) == 0 || strings.TrimSpace(text) == "" {
		return 0
	}
	text = strings.ToLower(text)
	hit := 0
	for _, term := range terms {
		if strings.Contains(text, term) {
			hit++
		}
	}
	return float64(hit) / float64(len(terms))
}

func sortHits(hits []WikiPageHit) {
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].Quality != hits[j].Quality {
			return hits[i].Quality == WikiQualityStrong
		}
		if hits[i].Coverage != hits[j].Coverage {
			return hits[i].Coverage > hits[j].Coverage
		}
		if hits[i].Page.Slug != hits[j].Page.Slug {
			return hits[i].Page.Slug < hits[j].Page.Slug
		}
		return hits[i].KBID < hits[j].KBID
	})
}

// expandInferred adds one applied inferred hop after the seed pages. Errors
// (including a missing wiki_inferred_links table) degrade to "no edges".
func (r *WikiFirstRetriever) expandInferred(
	ctx context.Context, seeds []WikiPageHit, quality string,
) []WikiPageHit {
	if len(seeds) == 0 || r.edges == nil || r.policy.MaxInferredHops <= 0 || r.read == nil {
		return seeds
	}
	byKB := make(map[string][]string)
	for _, seed := range seeds {
		if seed.Inferred || seed.KBID == "" || seed.Page == nil || seed.Page.Slug == "" {
			continue
		}
		byKB[seed.KBID] = append(byKB[seed.KBID], seed.Page.Slug)
	}
	if len(byKB) == 0 {
		return seeds
	}
	kbIDs := make([]string, 0, len(byKB))
	for kbID := range byKB {
		kbIDs = append(kbIDs, kbID)
	}
	sort.Strings(kbIDs)

	readCtx, cancel := context.WithTimeout(ctx, r.policy.ReadTimeout)
	defer cancel()

	seen := make(map[string]struct{}, len(seeds))
	seedRefs := make(map[string]types.StringArray, len(seeds))
	for _, seed := range seeds {
		if seed.Page != nil {
			seen[seed.KBID+"\x00"+seed.Page.Slug] = struct{}{}
			seedRefs[seed.KBID+"\x00"+seed.Page.Slug] = seed.Page.SourceRefs
		}
	}
	remaining := r.policy.MaxInferredHops
	var extra []WikiPageHit
	for _, kbID := range kbIDs {
		if remaining <= 0 {
			break
		}
		edges, err := r.edges.AppliedOutEdges(readCtx, kbID, byKB[kbID])
		if err != nil {
			logger.Warnf(ctx, "[Tool][WikiFirst] inferred edges unavailable for kb=%s: %v", kbID, err)
			continue
		}
		for _, edge := range edges {
			if remaining <= 0 {
				break
			}
			target := strings.TrimSpace(edge.TargetSlug)
			if target == "" {
				continue
			}
			key := kbID + "\x00" + target
			if _, dup := seen[key]; dup {
				continue
			}
			page, err := r.read(readCtx, kbID, target)
			if err != nil || page == nil {
				continue
			}
			// The design inherits the seed's source refs on an inferred page.
			// The table lands separately; mirror that here so a document-scoped
			// agent can still see a neighbour that has no refs of its own.
			if len(page.SourceRefs) == 0 {
				if refs := seedRefs[kbID+"\x00"+strings.TrimSpace(edge.SourceSlug)]; len(refs) > 0 {
					page.SourceRefs = append(types.StringArray(nil), refs...)
				}
			}
			passes, err := pagePassesWikiScope(ctx, page, WikiScope{KnowledgeBaseID: kbID}, r.fetchTags)
			if err != nil || !passes {
				continue
			}
			seen[key] = struct{}{}
			extra = append(extra, WikiPageHit{
				Page:     page,
				KBID:     kbID,
				Quality:  quality,
				Inferred: true,
			})
			remaining--
		}
	}
	return append(seeds, extra...)
}

// RenderWikiLane formats the strong-hit lane. No chunk section is emitted:
// the wiki pages were strong enough to answer without falling back.
func (r *WikiFirstRetriever) RenderWikiLane(
	ctx context.Context, outcome WikiFirstOutcome,
) *types.ToolResult {
	pages := outcome.Pages
	body, omitted := r.renderPages(pages, r.wikiBudget(ctx), true)
	output := fmt.Sprintf("<retrieval lane=\"%s\" fallback_reason=\"%s\">\n",
		WikiLaneWiki, xmlEscape(outcome.FallbackReason))
	output += fmt.Sprintf("<wiki_pages count=\"%d\" confidence=\"strong\">\n%s</wiki_pages>\n",
		len(pages), body)
	output += "</retrieval>"
	data := map[string]interface{}{
		"lane":            WikiLaneWiki,
		"fallback_reason": outcome.FallbackReason,
		"source_type":     "wiki_page",
		"wiki_pages":      wikiHitRows(pages, true),
		"results":         wikiHitRows(pages, true),
		"count":           len(pages),
		"display_type":    "wiki_first",
	}
	if len(omitted) > 0 {
		data["omitted_pages"] = omitted
	}
	return &types.ToolResult{Success: true, Output: output, Data: data}
}

// RenderChunkFallback wraps the original chunk output into the fallback
// envelope. The chunk payload is preserved verbatim inside <chunks>; limit,
// ordering and scores are untouched. Weak pages, when any, ride alongside as
// <related_pages> and share no score with the chunks.
func (r *WikiFirstRetriever) RenderChunkFallback(
	ctx context.Context, outcome WikiFirstOutcome, chunk *types.ToolResult,
) *types.ToolResult {
	if chunk == nil {
		chunk = &types.ToolResult{Success: true, Data: map[string]interface{}{}}
	}
	if !chunk.Success {
		return chunk
	}
	if chunk.Data == nil {
		chunk.Data = map[string]interface{}{}
	}
	chunk.Data["lane"] = WikiLaneChunkFallback
	chunk.Data["fallback_reason"] = outcome.FallbackReason

	section := ""
	if len(outcome.Pages) > 0 {
		body, omitted := r.renderPages(outcome.Pages, r.wikiBudget(ctx), false)
		section = fmt.Sprintf("<related_pages confidence=\"weak\" count=\"%d\">\n%s</related_pages>\n",
			len(outcome.Pages), body)
		if len(omitted) > 0 {
			chunk.Data["omitted_pages"] = omitted
		}
		chunk.Data["related_pages"] = wikiHitRows(outcome.Pages, false)
	}
	chunk.Output = fmt.Sprintf(
		"<retrieval lane=\"%s\" fallback_reason=\"%s\">\n%s<chunks>\n%s\n</chunks>\n</retrieval>",
		WikiLaneChunkFallback, xmlEscape(outcome.FallbackReason), section, chunk.Output)
	return chunk
}

func (r *WikiFirstRetriever) wikiBudget(ctx context.Context) int {
	budget := int(float64(OutputBudget(ctx)) * r.policy.WikiBudgetRatio)
	if budget < 200 {
		budget = 200
	}
	return budget
}

// renderPages serializes the wiki segment within budget runes. Content is
// included only for the wiki lane; related pages carry the summary alone.
func (r *WikiFirstRetriever) renderPages(
	pages []WikiPageHit, budget int, includeContent bool,
) (string, []string) {
	if len(pages) == 0 {
		return "", nil
	}
	var sb strings.Builder
	used := 0
	var omitted []string
	for i, hit := range pages {
		if hit.Page == nil {
			continue
		}
		left := len(pages) - i
		remaining := budget - used
		if remaining <= 120 {
			omitted = append(omitted, hit.Page.Slug)
			continue
		}
		share := remaining / left
		summary := strings.TrimSpace(hit.Page.Summary)
		if summary != "" {
			summary = TruncateToolOutput(summary, share/3)
		}
		entry := fmt.Sprintf(
			"<page slug=\"%s\" title=\"%s\" kb=\"%s\" type=\"%s\" quality=\"%s\" coverage=\"%.2f\" inferred=\"%t\">\n",
			xmlEscape(hit.Page.Slug), xmlEscape(hit.Page.Title), xmlEscape(hit.KBID),
			xmlEscape(hit.Page.PageType), hit.Quality, hit.Coverage, hit.Inferred)
		if summary != "" {
			entry += fmt.Sprintf("<summary>%s</summary>\n", xmlEscape(summary))
		}
		if includeContent && hit.Page.Content != "" {
			content := strings.TrimSpace(hit.Page.Content)
			contentBudget := share - utf8.RuneCountInString(entry)
			if contentBudget < 80 {
				contentBudget = 80
			}
			entry += fmt.Sprintf("<content>%s</content>\n", xmlEscape(TruncateToolOutput(content, contentBudget)))
		}
		entry += "</page>\n"
		used += utf8.RuneCountInString(entry)
		sb.WriteString(entry)
	}
	if len(omitted) > 0 {
		fmt.Fprintf(&sb, "<omitted slugs=\"%s\"/>\n", xmlEscape(strings.Join(omitted, ",")))
	}
	return sb.String(), omitted
}

// wikiHitRows builds the structured rows shared by the agent Data payload and
// the MCP structuredContent. Every wiki row is tagged source_type=wiki_page;
// chunk rows are tagged by the chunk formatter.
func wikiHitRows(pages []WikiPageHit, includeContent bool) []map[string]interface{} {
	rows := make([]map[string]interface{}, 0, len(pages))
	for _, hit := range pages {
		if hit.Page == nil {
			continue
		}
		row := map[string]interface{}{
			"source_type":       "wiki_page",
			"page_slug":         hit.Page.Slug,
			"page_title":        hit.Page.Title,
			"page_type":         hit.Page.PageType,
			"knowledge_base_id": hit.KBID,
			"inferred":          hit.Inferred,
			"quality":           hit.Quality,
			"coverage":          hit.Coverage,
			"source_refs":       hit.Page.SourceRefs,
			"summary":           hit.Page.Summary,
		}
		if includeContent {
			row["content"] = hit.Page.Content
		}
		rows = append(rows, row)
	}
	return rows
}

// WikiRelatedPages is the compact {slug,title,summary} projection grep_chunks
// appends to structuredContent.
func WikiRelatedPages(pages []WikiPageHit) []map[string]interface{} {
	rows := make([]map[string]interface{}, 0, len(pages))
	for _, hit := range pages {
		if hit.Page == nil {
			continue
		}
		rows = append(rows, map[string]interface{}{
			"slug":    hit.Page.Slug,
			"title":   hit.Page.Title,
			"summary": hit.Page.Summary,
		})
	}
	return rows
}

func firstRunes(s string, n int) string {
	if n <= 0 {
		return s
	}
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}
