package tools

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
)

func testPolicy() WikiFirstPolicy {
	policy := DefaultWikiFirstPolicy()
	policy.Enabled = true
	policy.ProbeTimeout = 50 * time.Millisecond
	policy.ReadTimeout = 50 * time.Millisecond
	return policy
}

func testPage(kbID, slug, title, summary, content string) *types.WikiPage {
	return &types.WikiPage{
		KnowledgeBaseID: kbID,
		Slug:            slug,
		Title:           title,
		PageType:        types.WikiPageTypeConcept,
		Summary:         summary,
		Content:         content,
		SourceRefs:      types.StringArray{"doc-1|Doc"},
	}
}

func newTestRetriever(
	t *testing.T, policy WikiFirstPolicy, pages ...*types.WikiPage,
) *WikiFirstRetriever {
	t.Helper()
	r := &WikiFirstRetriever{
		policy: policy,
		scopes: NewWikiScopesFromKBIDs([]string{"kb-1"}),
		search: func(context.Context, string, string, int) ([]*types.WikiPage, error) {
			return pages, nil
		},
		read: func(_ context.Context, _ string, slug string) (*types.WikiPage, error) {
			for _, page := range pages {
				if page.Slug == slug {
					return page, nil
				}
			}
			return nil, errors.New("not found")
		},
		edges: NoopInferredEdgeFetcher{},
	}
	return r
}

func TestProbeStrongSkipsChunkLane(t *testing.T) {
	r := newTestRetriever(t, testPolicy(), testPage(
		"kb-1", "concept/rag", "RAG", "Retrieval augmented generation.", "Body."))
	outcome, used := r.Probe(context.Background(), "What is RAG?", nil)
	if !used {
		t.Fatal("expected the probe to run")
	}
	if outcome.Lane != WikiLaneWiki || outcome.FallbackReason != WikiFallbackStrong {
		t.Fatalf("lane=%s reason=%s", outcome.Lane, outcome.FallbackReason)
	}
	if len(outcome.Pages) != 1 || outcome.Pages[0].Quality != WikiQualityStrong {
		t.Fatalf("pages = %+v", outcome.Pages)
	}
}

func TestProbeWeakFallbackCarriesRelatedPages(t *testing.T) {
	r := newTestRetriever(t, testPolicy(), testPage(
		"kb-1", "concept/other", "Billing policy", "Mentions rag once in passing.", "Body."))
	outcome, used := r.Probe(context.Background(), "RAG pipeline design", nil)
	if !used {
		t.Fatal("expected the probe to run")
	}
	if outcome.Lane != WikiLaneChunkFallback || outcome.FallbackReason != WikiFallbackWeak {
		t.Fatalf("lane=%s reason=%s", outcome.Lane, outcome.FallbackReason)
	}
	if len(outcome.Pages) != 1 || outcome.Pages[0].Quality != WikiQualityWeak {
		t.Fatalf("pages = %+v", outcome.Pages)
	}
}

func TestProbeContentOnlyUsesBoundedBodyCoverage(t *testing.T) {
	r := newTestRetriever(t, testPolicy(), testPage(
		"kb-1", "concept/x", "Unrelated title", "",
		"RAG pipeline design is discussed here from the first line."))
	outcome, _ := r.Probe(context.Background(), "RAG pipeline design", nil)
	if outcome.Lane != WikiLaneWiki {
		t.Fatalf("content-only hit with full prefix coverage should be strong, got lane=%s reason=%s",
			outcome.Lane, outcome.FallbackReason)
	}

	long := strings.Repeat("filler ", 200) + "RAG pipeline design"
	r = newTestRetriever(t, testPolicy(), testPage("kb-1", "concept/y", "Unrelated title", "", long))
	outcome, _ = r.Probe(context.Background(), "RAG pipeline design", nil)
	if outcome.FallbackReason != WikiFallbackWeak {
		t.Fatalf("terms beyond the prefix must stay weak, got %s", outcome.FallbackReason)
	}
}

func TestProbeNoneAndFiltered(t *testing.T) {
	r := newTestRetriever(t, testPolicy())
	outcome, used := r.Probe(context.Background(), "anything", nil)
	if !used || outcome.FallbackReason != WikiFallbackNone || len(outcome.Pages) != 0 {
		t.Fatalf("used=%t outcome=%+v", used, outcome)
	}

	page := testPage("kb-1", "concept/rag", "RAG", "Retrieval augmented generation.", "Body.")
	page.SourceRefs = types.StringArray{"doc-2|Other"}
	r = newTestRetriever(t, testPolicy(), page)
	r.scopes = []WikiScope{{KnowledgeBaseID: "kb-1", KnowledgeIDs: []string{"doc-1"}}}
	outcome, used = r.Probe(context.Background(), "What is RAG?", nil)
	if !used {
		t.Fatal("expected the probe to run")
	}
	if outcome.FallbackReason != WikiFallbackFiltered || len(outcome.Pages) != 0 {
		t.Fatalf("outcome = %+v", outcome)
	}
}

func TestProbeTimeout(t *testing.T) {
	policy := testPolicy()
	policy.ProbeTimeout = 5 * time.Millisecond
	r := newTestRetriever(t, policy)
	r.search = func(ctx context.Context, _ string, _ string, _ int) ([]*types.WikiPage, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	outcome, used := r.Probe(context.Background(), "RAG", nil)
	if !used {
		t.Fatal("expected the probe to run")
	}
	if outcome.Lane != WikiLaneChunkFallback || outcome.FallbackReason != WikiFallbackTimeout {
		t.Fatalf("lane=%s reason=%s", outcome.Lane, outcome.FallbackReason)
	}
}

func TestProbeOncePerTurn(t *testing.T) {
	r := newTestRetriever(t, testPolicy(), testPage("kb-1", "concept/rag", "RAG", "Retrieval.", "Body."))
	if _, used := r.Probe(context.Background(), "RAG", nil); !used {
		t.Fatal("first probe should run")
	}
	if _, used := r.Probe(context.Background(), "RAG", nil); used {
		t.Fatal("second probe in the same turn must be skipped")
	}

	policy := testPolicy()
	policy.ProbeOncePerTurn = false
	r = newTestRetriever(t, policy, testPage("kb-1", "concept/rag", "RAG", "Retrieval.", "Body."))
	if _, used := r.Probe(context.Background(), "RAG", nil); !used {
		t.Fatal("always policy: first probe should run")
	}
	if _, used := r.Probe(context.Background(), "RAG", nil); !used {
		t.Fatal("always policy: second probe should run")
	}
}

func TestProbeDisabledAndUnknownKB(t *testing.T) {
	policy := testPolicy()
	policy.Enabled = false
	r := newTestRetriever(t, policy, testPage("kb-1", "concept/rag", "RAG", "Retrieval.", "Body."))
	if _, used := r.Probe(context.Background(), "RAG", nil); used {
		t.Fatal("disabled policy must not probe")
	}

	r = newTestRetriever(t, testPolicy(), testPage("kb-1", "concept/rag", "RAG", "Retrieval.", "Body."))
	if _, used := r.Probe(context.Background(), "RAG", []string{"kb-2"}); used {
		t.Fatal("a request scoped to a non-wiki KB must not probe")
	}
}

func TestProbeMinStrongHitsFallsBack(t *testing.T) {
	policy := testPolicy()
	policy.MinStrongHits = 2
	r := newTestRetriever(t, policy, testPage("kb-1", "concept/rag", "RAG", "Retrieval.", "Body."))
	outcome, _ := r.Probe(context.Background(), "RAG", nil)
	if outcome.Lane != WikiLaneChunkFallback || outcome.FallbackReason != WikiFallbackWeak {
		t.Fatalf("lane=%s reason=%s", outcome.Lane, outcome.FallbackReason)
	}
	if len(outcome.Pages) != 1 || outcome.Pages[0].Quality != WikiQualityStrong {
		t.Fatalf("related pages = %+v", outcome.Pages)
	}
}

type stubEdgeFetcher struct {
	edges []WikiInferredEdge
	calls int
}

func (s *stubEdgeFetcher) AppliedOutEdges(context.Context, string, []string) ([]WikiInferredEdge, error) {
	s.calls++
	return s.edges, nil
}

func TestProbeInferredExpansion(t *testing.T) {
	seed := testPage("kb-1", "concept/rag", "RAG", "Retrieval augmented generation.", "Body.")
	neighbour := testPage("kb-1", "concept/embedding", "Embedding", "Vector representation.", "Body.")
	r := newTestRetriever(t, testPolicy(), seed, neighbour)
	fetcher := &stubEdgeFetcher{edges: []WikiInferredEdge{{
		SourceSlug: "concept/rag", TargetSlug: "concept/embedding", RelationType: "depends_on",
	}}}
	r.WithInferredEdgeFetcher(fetcher)

	outcome, _ := r.Probe(context.Background(), "RAG", nil)
	if fetcher.calls != 1 {
		t.Fatalf("edge fetcher calls = %d", fetcher.calls)
	}
	if len(outcome.Pages) != 2 {
		t.Fatalf("pages = %+v", outcome.Pages)
	}
	if !outcome.Pages[1].Inferred || outcome.Pages[1].Page.Slug != "concept/embedding" {
		t.Fatalf("inferred page = %+v", outcome.Pages[1])
	}
}

func TestRenderChunkFallbackKeepsChunkPayload(t *testing.T) {
	r := newTestRetriever(t, testPolicy())
	outcome := WikiFirstOutcome{
		Lane:           WikiLaneChunkFallback,
		FallbackReason: WikiFallbackWeak,
		Pages: []WikiPageHit{{
			Page: testPage("kb-1", "concept/rag", "RAG", "Weak summary.", "Body."),
			KBID: "kb-1", Quality: WikiQualityWeak, Coverage: 0.2,
		}},
	}
	chunk := &types.ToolResult{
		Success: true,
		Output:  "<search_results count=\"1\"><chunk score=\"0.900\">x</chunk></search_results>",
		Data:    map[string]interface{}{"results": []interface{}{map[string]interface{}{"chunk_id": "c1"}}, "count": 1},
	}
	merged := r.RenderChunkFallback(context.Background(), outcome, chunk)
	if !strings.Contains(merged.Output, `<retrieval lane="chunk_fallback" fallback_reason="weak">`) {
		t.Fatalf("missing envelope: %s", merged.Output)
	}
	if !strings.Contains(merged.Output, chunk.Output) {
		t.Fatalf("chunk payload was altered: %s", merged.Output)
	}
	if !strings.Contains(merged.Output, `<related_pages confidence="weak" count="1">`) {
		t.Fatalf("missing related pages: %s", merged.Output)
	}
	if merged.Data["lane"] != WikiLaneChunkFallback || merged.Data["fallback_reason"] != WikiFallbackWeak {
		t.Fatalf("data = %+v", merged.Data)
	}
	if rows, ok := merged.Data["results"].([]interface{}); !ok || len(rows) != 1 {
		t.Fatalf("chunk rows must be preserved, got %+v", merged.Data["results"])
	}
}

func TestRenderChunkFallbackWithoutPages(t *testing.T) {
	r := newTestRetriever(t, testPolicy())
	chunk := &types.ToolResult{Success: true, Output: "<search_results/>", Data: map[string]interface{}{}}
	merged := r.RenderChunkFallback(context.Background(), WikiFirstOutcome{
		Lane: WikiLaneChunkFallback, FallbackReason: WikiFallbackNone,
	}, chunk)
	if strings.Contains(merged.Output, "related_pages") {
		t.Fatalf("none must not carry related pages: %s", merged.Output)
	}
	if !strings.Contains(merged.Output, `fallback_reason="none"`) {
		t.Fatalf("missing reason: %s", merged.Output)
	}
}

type stubInferredLinkSource struct {
	links    []*types.WikiInferredLink
	gotKB    string
	gotSlugs []string
}

func (s *stubInferredLinkSource) ListAppliedForSlugs(
	_ context.Context, kbID string, slugs []string,
) ([]*types.WikiInferredLink, error) {
	s.gotKB = kbID
	s.gotSlugs = append([]string(nil), slugs...)
	return s.links, nil
}

func TestRepoInferredEdgeFetcherKeepsAppliedOutEdges(t *testing.T) {
	source := &stubInferredLinkSource{links: []*types.WikiInferredLink{
		{
			SourceSlug: "concept/rag", TargetSlug: "concept/embedding",
			RelationType: "depends_on", Status: types.WikiInferredLinkApplied,
		},
		{
			// The seed matched as a target, not as the source: not an out-edge.
			SourceSlug: "other/page", TargetSlug: "concept/rag",
			RelationType: "mentions", Status: types.WikiInferredLinkApplied,
		},
		{
			SourceSlug: "concept/rag", TargetSlug: "concept/reverted",
			RelationType: "related_to", Status: types.WikiInferredLinkReverted,
		},
		nil,
	}}

	edges, err := NewRepoInferredEdgeFetcher(source).AppliedOutEdges(
		context.Background(), "kb-1", []string{"concept/rag"},
	)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if source.gotKB != "kb-1" || len(source.gotSlugs) != 1 || source.gotSlugs[0] != "concept/rag" {
		t.Fatalf("repository call = kb %q slugs %v", source.gotKB, source.gotSlugs)
	}
	if len(edges) != 1 {
		t.Fatalf("edges = %+v", edges)
	}
	if edges[0].SourceSlug != "concept/rag" || edges[0].TargetSlug != "concept/embedding" ||
		edges[0].RelationType != "depends_on" {
		t.Fatalf("edge = %+v", edges[0])
	}
}

func TestRepoInferredEdgeFetcherWithoutSourceIsNoop(t *testing.T) {
	edges, err := NewRepoInferredEdgeFetcher(nil).AppliedOutEdges(
		context.Background(), "kb-1", []string{"concept/rag"},
	)
	if err != nil || len(edges) != 0 {
		t.Fatalf("edges = %+v, err = %v", edges, err)
	}
}

// stubDecider is a controllable KnowledgeDecider for decider_verify tests.
type stubDecider struct {
	health   types.DeciderHealth
	scores   []types.DeciderScore
	err      error
	calls    int
	requests []types.DeciderRequest
}

func (s *stubDecider) Boot(context.Context) error { return nil }

func (s *stubDecider) ScoreBatch(
	_ context.Context, reqs []types.DeciderRequest,
) ([]types.DeciderScore, error) {
	s.calls++
	s.requests = append([]types.DeciderRequest(nil), reqs...)
	return s.scores, s.err
}

func (s *stubDecider) Health(context.Context) types.DeciderHealth { return s.health }

func (s *stubDecider) Status(context.Context) types.DeciderStatus {
	return types.DeciderStatus{DeciderHealth: s.health}
}

func (s *stubDecider) Close(context.Context) error { return nil }

func weakPagesFixture() []*types.WikiPage {
	return []*types.WikiPage{
		testPage("kb-1", "concept/billing", "Billing policy", "Mentions rag once in passing.", "Body."),
		testPage("kb-1", "concept/shipping", "Shipping policy", "Mentions rag once in passing.", "Body."),
	}
}

func TestDeciderVerifyOffSkipsGate(t *testing.T) {
	policy := testPolicy()
	decider := &stubDecider{}
	r := newTestRetriever(t, policy, weakPagesFixture()...).WithDecider(decider)

	outcome, _ := r.Probe(context.Background(), "RAG pipeline design", nil)
	if decider.calls != 0 {
		t.Fatalf("gate called %d times with decider_verify off", decider.calls)
	}
	if len(outcome.Pages) != 2 {
		t.Fatalf("pages = %+v", outcome.Pages)
	}
}

func TestDeciderVerifyDropsOnlyDropBand(t *testing.T) {
	policy := testPolicy()
	policy.DeciderVerify = true
	decider := &stubDecider{scores: []types.DeciderScore{
		{ID: "0", Band: types.GateBandDrop},
		{ID: "1", Band: types.GateBandKeep},
	}}
	r := newTestRetriever(t, policy, weakPagesFixture()...).WithDecider(decider)

	outcome, _ := r.Probe(context.Background(), "RAG pipeline design", nil)
	if decider.calls != 1 {
		t.Fatalf("gate calls = %d", decider.calls)
	}
	if len(decider.requests) != 2 {
		t.Fatalf("gate requests = %+v", decider.requests)
	}
	if decider.requests[0].Query != "RAG pipeline design" ||
		decider.requests[0].RelationType != "related_to" ||
		decider.requests[0].Lang != "en" {
		t.Fatalf("request shape = %+v", decider.requests[0])
	}
	if len(outcome.Pages) != 1 || outcome.Pages[0].Page.Slug != "concept/shipping" {
		t.Fatalf("pages = %+v", outcome.Pages)
	}
	if outcome.Lane != WikiLaneChunkFallback || outcome.FallbackReason != WikiFallbackWeak {
		t.Fatalf("lane=%s reason=%s", outcome.Lane, outcome.FallbackReason)
	}
}

func TestDeciderVerifyFailsOpen(t *testing.T) {
	cases := []struct {
		name    string
		decider *stubDecider
	}{
		{"gate bypass", &stubDecider{health: types.DeciderHealth{Bypass: true}}},
		{"score error", &stubDecider{err: errors.New("gate down")}},
		{"degraded score", &stubDecider{scores: []types.DeciderScore{
			{ID: "0", Band: types.GateBandDrop, Degraded: true},
		}}},
		{"missing score", &stubDecider{scores: []types.DeciderScore{
			{ID: "1", Band: types.GateBandKeep},
		}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			policy := testPolicy()
			policy.DeciderVerify = true
			r := newTestRetriever(t, policy, weakPagesFixture()...).WithDecider(tc.decider)
			outcome, _ := r.Probe(context.Background(), "RAG pipeline design", nil)
			if len(outcome.Pages) != 2 {
				t.Fatalf("fail-open must keep every page, got %+v", outcome.Pages)
			}
		})
	}
}

func TestDeciderVerifyWithoutDeciderKeepsPages(t *testing.T) {
	policy := testPolicy()
	policy.DeciderVerify = true
	r := newTestRetriever(t, policy, weakPagesFixture()...)

	outcome, _ := r.Probe(context.Background(), "RAG pipeline design", nil)
	if len(outcome.Pages) != 2 {
		t.Fatalf("pages = %+v", outcome.Pages)
	}
}

func TestDeciderLangDetectsChinese(t *testing.T) {
	if got := deciderLang("什么是 RAG"); got != "zh" {
		t.Fatalf("lang = %q", got)
	}
	if got := deciderLang("what is RAG"); got != "en" {
		t.Fatalf("lang = %q", got)
	}
}
