package mcts

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
)

// fakeFacts is an in-memory FactStore.
type fakeFacts struct {
	pages        map[string]*PageFact
	issues       []LintIssue
	similar      map[string][]*PageFact
	neighbors    map[string][]string
	cooccur      map[[2]string][]string
	bySourceRefs map[string][]*PageFact
	siblings     map[string][]*PageFact
}

func (f *fakeFacts) Page(_ context.Context, _, slug string) (*PageFact, error) {
	return f.pages[slug], nil
}

func (f *fakeFacts) Pages(_ context.Context, _ string, slugs []string) ([]*PageFact, error) {
	var out []*PageFact
	for _, slug := range slugs {
		if page := f.pages[slug]; page != nil {
			out = append(out, page)
		}
	}
	return out, nil
}

func (f *fakeFacts) PagesByTitles(_ context.Context, _ string, titles []string) ([]*PageFact, error) {
	want := map[string]bool{}
	for _, title := range titles {
		want[title] = true
	}
	var out []*PageFact
	for _, page := range f.pages {
		if want[page.Title] || want[page.Slug] {
			out = append(out, page)
		}
	}
	return out, nil
}

func (f *fakeFacts) LintIssues(_ context.Context, _ string) ([]LintIssue, error) {
	return f.issues, nil
}

func (f *fakeFacts) SimilarTitles(_ context.Context, _, title string, _ int) ([]*PageFact, error) {
	return f.similar[title], nil
}

func (f *fakeFacts) GraphNeighbors(_ context.Context, _ string, names []string) (map[string][]string, error) {
	out := map[string][]string{}
	for _, name := range names {
		out[name] = append(out[name], f.neighbors[name]...)
	}
	return out, nil
}

func (f *fakeFacts) ChunkCooccur(_ context.Context, _ string, names []string) (map[[2]string][]string, error) {
	want := map[string]bool{}
	for _, name := range names {
		want[name] = true
	}
	out := map[[2]string][]string{}
	for pair, chunks := range f.cooccur {
		if want[pair[0]] || want[pair[1]] {
			out[pair] = chunks
		}
	}
	return out, nil
}

func (f *fakeFacts) PagesBySourceRefs(_ context.Context, _ string, refs []string) ([]*PageFact, error) {
	seen := map[string]bool{}
	var out []*PageFact
	for _, ref := range refs {
		for _, page := range f.bySourceRefs[ref] {
			if !seen[page.Slug] {
				seen[page.Slug] = true
				out = append(out, page)
			}
		}
	}
	return out, nil
}

func (f *fakeFacts) Siblings(_ context.Context, _, parentSlug string) ([]*PageFact, error) {
	return f.siblings[parentSlug], nil
}

// staticSource returns a fixed set of candidates for every endpoint.
type staticSource struct {
	name string
	fn   func(CandidateRequest) []Candidate
}

func (s *staticSource) Name() string { return s.name }

func (s *staticSource) Collect(_ context.Context, req CandidateRequest) ([]Candidate, error) {
	return s.fn(req), nil
}

func policyForTest(facts FactStore, mut func(*PolicyConfig)) *Policy {
	cfg := PolicyConfig{
		Branching:               2,
		MaxDepth:                3,
		MaxInferredEdgesPerPage: 15,
		MaxInferredRatio:        0.2,
		Weights:                 DefaultRewardWeights(),
	}
	if mut != nil {
		mut(&cfg)
	}
	return NewPolicy(cfg, facts, "kb")
}

func entityFact(slug string) *PageFact {
	return &PageFact{Slug: slug, Title: slug, PageType: types.WikiPageTypeEntity, Status: types.WikiPageStatusPublished}
}

func TestPolicyDedupesTopKAndSkipsVisited(t *testing.T) {
	facts := &fakeFacts{pages: map[string]*PageFact{}}
	for _, slug := range []string{"anchor", "b", "c", "d", "e"} {
		facts.pages[slug] = entityFact(slug)
	}
	source := &staticSource{name: "fake", fn: func(req CandidateRequest) []Candidate {
		if req.EndpointSlug != "anchor" {
			return nil
		}
		return []Candidate{
			{SourceSlug: "anchor", TargetSlug: "b", RelationType: "related_to", Source: "s1", Prior: 0.9},
			{SourceSlug: "anchor", TargetSlug: "b", RelationType: "related_to", Source: "s2", Prior: 0.8,
				Evidence: []types.Evidence{{Kind: types.EvidenceKindChunk, RefID: "c1", Text: "x", Weight: 1}}},
			{SourceSlug: "anchor", TargetSlug: "c", RelationType: "related_to", Source: "s1", Prior: 0.7},
			{SourceSlug: "anchor", TargetSlug: "d", RelationType: "related_to", Source: "s1", Prior: 0.6},
			{SourceSlug: "anchor", TargetSlug: "e", RelationType: "related_to", Source: "s1", Prior: 0.5},
		}
	}}
	policy := policyForTest(facts, nil)
	res := policy.ExpandActions(context.Background(), NewState("anchor"), []CandidateSource{source})
	if len(res.Actions) != 2 {
		t.Fatalf("top-K = %d actions, want 2 (%+v)", len(res.Actions), res.Actions)
	}
	if res.Actions[0].Candidate.TargetSlug != "b" || res.Actions[1].Candidate.TargetSlug != "c" {
		t.Fatalf("wrong order: %+v", res.Actions)
	}
	if len(res.Actions[0].Candidate.Evidence) != 1 {
		t.Fatalf("duplicate evidence was not merged: %+v", res.Actions[0].Candidate)
	}

	state := NewState("anchor")
	state.VisitedKey[types.EdgeKey("kb", "anchor", "b", "related_to")] = true
	res = policy.ExpandActions(context.Background(), state, []CandidateSource{source})
	for _, action := range res.Actions {
		if action.Candidate.TargetSlug == "b" {
			t.Fatal("visited edge must not be proposed again")
		}
	}
}

func TestPolicyHardFilters(t *testing.T) {
	archived := entityFact("archived")
	archived.Status = types.WikiPageStatusArchived
	index := entityFact("index")
	index.PageType = types.WikiPageTypeIndex
	summary := entityFact("summary")
	summary.PageType = types.WikiPageTypeSummary
	linked := entityFact("linked")
	existing := entityFact("anchor")
	existing.OutLinks = []string{"l1", "l2", "l3", "l4", "linked"}

	facts := &fakeFacts{pages: map[string]*PageFact{
		"anchor": existing, "archived": archived, "index": index, "summary": summary, "linked": linked,
	}}
	source := &staticSource{name: "fake", fn: func(req CandidateRequest) []Candidate {
		if req.EndpointSlug != "anchor" {
			return nil
		}
		var out []Candidate
		for _, target := range []string{"archived", "index", "summary", "linked"} {
			out = append(out, Candidate{
				SourceSlug: "anchor", TargetSlug: target, RelationType: "related_to", Source: "fake", Prior: 0.5,
			})
		}
		// Self loops are dropped too.
		out = append(out, Candidate{SourceSlug: "anchor", TargetSlug: "anchor", RelationType: "related_to", Source: "fake"})
		return out
	}}
	policy := policyForTest(facts, nil)
	res := policy.ExpandActions(context.Background(), NewState("anchor"), []CandidateSource{source})
	if len(res.Actions) != 1 || res.Actions[0].Kind != ActionStop {
		t.Fatalf("all candidates should be pruned, got %+v", res.Actions)
	}

	// The orphan source is the only one allowed to point at a summary page.
	orphan := &staticSource{name: SourceLintOrphan, fn: func(req CandidateRequest) []Candidate {
		return []Candidate{{SourceSlug: "anchor", TargetSlug: "summary", RelationType: "related_to", Source: SourceLintOrphan, Prior: 0.7}}
	}}
	res = policy.ExpandActions(context.Background(), NewState("anchor"), []CandidateSource{orphan})
	if len(res.Actions) != 1 || res.Actions[0].Candidate.TargetSlug != "summary" {
		t.Fatalf("orphan summary edge should pass, got %+v", res.Actions)
	}
}

func TestPolicyDegreeCap(t *testing.T) {
	facts := &fakeFacts{pages: map[string]*PageFact{
		"anchor": entityFact("anchor"),
		"b":      entityFact("b"),
		"c":      entityFact("c"),
	}}
	source := &staticSource{name: "fake", fn: func(req CandidateRequest) []Candidate {
		if req.EndpointSlug != "anchor" {
			return nil
		}
		return []Candidate{
			{SourceSlug: "anchor", TargetSlug: "b", RelationType: "related_to", Source: "fake", Prior: 0.9},
			{SourceSlug: "anchor", TargetSlug: "c", RelationType: "related_to", Source: "fake", Prior: 0.8},
		}
	}}
	policy := policyForTest(facts, func(cfg *PolicyConfig) { cfg.MaxInferredEdgesPerPage = 1 })
	first := policy.ExpandActions(context.Background(), NewState("anchor"), []CandidateSource{source})
	if len(first.Actions) != 2 {
		t.Fatalf("both candidates should pass before the quota is used: %+v", first.Actions)
	}
	policy.ObserveProduced(first.Actions[0].Candidate)
	if policy.CanAdmitOutput(first.Actions[1].Candidate) {
		t.Fatal("the second inferred edge exceeds the per-page cap")
	}
	second := policy.ExpandActions(context.Background(), NewState("anchor"), []CandidateSource{source})
	if len(second.Actions) != 1 || second.Actions[0].Kind != ActionStop {
		t.Fatalf("quota must prune every further candidate: %+v", second.Actions)
	}
}

func TestPolicyRewardPrefersOrphanLink(t *testing.T) {
	orphan := entityFact("orphan")
	orphan.InLinks = nil
	target := entityFact("target")
	target.InLinks = []string{"someone"}
	facts := &fakeFacts{pages: map[string]*PageFact{"orphan": orphan, "target": target}}
	policy := policyForTest(facts, nil)
	policy.loadPages(context.Background(), []string{"orphan", "target"})
	state := NewState("orphan")
	cand := Candidate{SourceSlug: "orphan", TargetSlug: "target", RelationType: "related_to", Source: "fake"}
	withOrphan := policy.Reward(context.Background(), state, cand, 0.0)
	if withOrphan <= 0 {
		t.Fatalf("structural bonus should lift a zero judge score, got %v", withOrphan)
	}
	target.InLinks = []string{"orphan"}
	cand.SourceSlug = "target"
	cand.TargetSlug = "orphan"
	withoutBonus := policy.Reward(context.Background(), state, cand, 0.0)
	if withoutBonus >= withOrphan {
		t.Fatalf("structural bonus not effective: %v >= %v", withoutBonus, withOrphan)
	}
}
