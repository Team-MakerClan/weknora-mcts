package mcts

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/types"
)

func baseFacts() *fakeFacts {
	return &fakeFacts{
		pages: map[string]*PageFact{
			"a": {
				Slug: "a", Title: "Alpha", PageType: types.WikiPageTypeEntity,
				Status: types.WikiPageStatusPublished, ParentSlug: "cat",
				SourceRefs: []string{"doc1|chunk"}, Aliases: []string{"A"},
			},
			"b": {
				Slug: "b", Title: "Beta", Summary: "beta summary",
				PageType: types.WikiPageTypeEntity, Status: types.WikiPageStatusPublished,
				InLinks: []string{"x", "y"}, ParentSlug: "cat", SourceRefs: []string{"doc1"},
			},
			"c": {
				Slug: "c", Title: "Gamma", PageType: types.WikiPageTypeConcept,
				Status: types.WikiPageStatusPublished,
			},
			"summary/doc1": {
				Slug: "summary/doc1", Title: "Doc One", PageType: types.WikiPageTypeSummary,
				Status: types.WikiPageStatusPublished,
			},
		},
	}
}

func collectNames(ctx context.Context, source CandidateSource, endpoint string) []string {
	cands, _ := source.Collect(ctx, CandidateRequest{
		KnowledgeBaseID: "kb", AnchorSlug: "a", EndpointSlug: endpoint, Limit: 10,
	})
	var out []string
	for _, cand := range cands {
		out = append(out, cand.SourceSlug+"->"+cand.TargetSlug)
	}
	return out
}

func contains(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

func TestLintMissingRefSource(t *testing.T) {
	facts := baseFacts()
	facts.issues = []LintIssue{{
		Type: lintIssueMissingCrossRef, PageSlug: "a", TargetSlug: "b", Description: "mentions Beta",
	}}
	source := &lintMissingRefSource{facts: facts}
	if got := collectNames(context.Background(), source, "a"); !contains(got, "a->b") {
		t.Fatalf("out direction missing: %v", got)
	}
	cands, _ := source.Collect(context.Background(), CandidateRequest{
		KnowledgeBaseID: "kb", EndpointSlug: "b",
	})
	if len(cands) != 1 || cands[0].Direction != "in" {
		t.Fatalf("in direction missing: %+v", cands)
	}
	if cands[0].Prior < 0.9 {
		t.Fatalf("missing ref prior = %v", cands[0].Prior)
	}
}

func TestLintOrphanSource(t *testing.T) {
	facts := baseFacts()
	facts.issues = []LintIssue{{Type: lintIssueOrphanPage, PageSlug: "a"}}
	source := &lintOrphanSource{facts: facts}
	if got := collectNames(context.Background(), source, "a"); !contains(got, "a->summary/doc1") {
		t.Fatalf("orphan summary candidate missing: %v", got)
	}
	// Non-orphan endpoints yield nothing.
	if got := collectNames(context.Background(), source, "b"); len(got) != 0 {
		t.Fatalf("unexpected candidates: %v", got)
	}
}

func TestGraphAndChunkSources(t *testing.T) {
	facts := baseFacts()
	facts.neighbors = map[string][]string{"Alpha": {"Beta"}, "A": {"Beta"}}
	graph := &graphNeighborSource{facts: facts}
	if got := collectNames(context.Background(), graph, "a"); !contains(got, "a->b") {
		t.Fatalf("graph neighbor missing: %v", got)
	}

	facts.cooccur = map[[2]string][]string{{"Alpha", "Gamma"}: {"chunk-1", "chunk-2"}}
	chunk := &chunkCooccurSource{facts: facts}
	cands, _ := chunk.Collect(context.Background(), CandidateRequest{KnowledgeBaseID: "kb", EndpointSlug: "a"})
	if len(cands) != 1 || cands[0].TargetSlug != "c" {
		t.Fatalf("chunk co-occurrence = %+v", cands)
	}
	if cands[0].Evidence[0].Kind != types.EvidenceKindChunk {
		t.Fatalf("chunk evidence = %+v", cands[0].Evidence)
	}
	// Concept pages are not graph entities; the graph source must stay empty.
	if got := collectNames(context.Background(), graph, "c"); len(got) != 0 {
		t.Fatalf("concept page must not be expanded through the graph: %v", got)
	}
}

func TestPostgresSources(t *testing.T) {
	facts := baseFacts()
	facts.bySourceRefs = map[string][]*PageFact{
		"doc1|chunk": {facts.pages["b"], facts.pages["a"]},
		"doc1":       {facts.pages["b"]},
	}
	sameDoc := &sameDocumentSource{facts: facts}
	if got := collectNames(context.Background(), sameDoc, "a"); !contains(got, "a->b") {
		t.Fatalf("same document candidate missing: %v", got)
	}

	facts.similar = map[string][]*PageFact{"Alpha": {facts.pages["c"]}}
	similar := &semanticTitleSource{facts: facts}
	if got := collectNames(context.Background(), similar, "a"); !contains(got, "a->c") {
		t.Fatalf("semantic title candidate missing: %v", got)
	}

	facts.siblings = map[string][]*PageFact{"cat": {facts.pages["a"], facts.pages["b"]}}
	taxonomy := &taxonomySource{facts: facts}
	if got := collectNames(context.Background(), taxonomy, "a"); !contains(got, "a->b") {
		t.Fatalf("taxonomy candidate missing: %v", got)
	}
}

func TestBuildSourcesToggles(t *testing.T) {
	off := false
	cfg := &config.MCTSSourcesConfig{
		LintMissingRef: &off,
		GraphNeighbor:  &off,
		Taxonomy:       &off,
	}
	sources := BuildSources(baseFacts(), cfg)
	names := map[string]bool{}
	for _, source := range sources {
		names[source.Name()] = true
	}
	for _, disabled := range []string{SourceLintMissingRef, SourceGraphNeighbor, SourceTaxonomy} {
		if names[disabled] {
			t.Fatalf("%s should be disabled", disabled)
		}
	}
	for _, enabled := range []string{SourceLintOrphan, SourceChunkCooccur, SourceSameDocument, SourceSemanticTitle} {
		if !names[enabled] {
			t.Fatalf("%s should be enabled", enabled)
		}
	}
	if len(BuildSources(baseFacts(), nil)) != 7 {
		t.Fatal("nil config must leave every candidate source on")
	}
}
