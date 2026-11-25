package mcts

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
)

// fakeSource is a pluggable deterministic candidate source for tests.
type fakeSource struct {
	name string
	fn   func(req CandidateRequest) []Candidate
	err  error
}

func (s *fakeSource) Name() string { return s.name }

func (s *fakeSource) Collect(_ context.Context, req CandidateRequest) ([]Candidate, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.fn(req), nil
}

// fakeGate scripts gate verdicts from the edge ID suffix.
type fakeGate struct {
	calls int
}

func (g *fakeGate) ScoreBatch(_ context.Context, reqs []types.DeciderRequest) ([]types.DeciderScore, error) {
	g.calls++
	out := make([]types.DeciderScore, 0, len(reqs))
	for _, req := range reqs {
		score := types.DeciderScore{ID: req.ID, Score: 0.7, Band: types.GateBandKeep, Level: "support"}
		switch {
		case strings.Contains(req.ID, "-drop"):
			score.Score, score.Band, score.Level = 0.1, types.GateBandDrop, "reject"
		case strings.Contains(req.ID, "-direct"):
			score.Score, score.Band, score.Level = 0.95, types.GateBandKeep, "strong"
			score.DirectPass = true
			score.NeedsAudit = true
		}
		out = append(out, score)
	}
	return out, nil
}

// fakeJudge always supports; the confidence is scripted per target.
type fakeJudge struct {
	calls int
	edges int
}

func (j *fakeJudge) ScoreEdges(_ context.Context, reqs []JudgeRequest) ([]JudgeResult, error) {
	j.calls++
	j.edges += len(reqs)
	out := make([]JudgeResult, 0, len(reqs))
	for _, req := range reqs {
		confidence := 0.8
		if strings.HasSuffix(req.TargetSlug, "-b") {
			confidence = 0.6
		}
		out = append(out, JudgeResult{ID: req.ID, Label: "support", Confidence: confidence})
	}
	return out, nil
}

func testConfig() Config {
	cfg := DefaultConfig("kb")
	cfg.MaxDepth = 2
	cfg.Branching = 3
	cfg.TopN = 20
	cfg.Seed = 7
	cfg.GateBatchStates = 8
	cfg.JudgeBatchSize = 8
	cfg.Budget = BudgetConfig{
		MaxGateCalls:  100,
		MaxJudgeCalls: 100,
		MaxJudgeEdges: 100,
		MaxCandidates: 100,
	}
	cfg.Policy = PolicyConfig{
		Branching:               3,
		MaxDepth:                2,
		MaxInferredEdgesPerPage: 15,
		MaxInferredRatio:        0.2,
		Weights:                 DefaultRewardWeights(),
	}
	return cfg
}

// branchingSource returns two distinct successors per endpoint, so the tree
// keeps growing until a budget stops it.
func branchingSource() *fakeSource {
	return &fakeSource{name: "fake_chain", fn: func(req CandidateRequest) []Candidate {
		return []Candidate{
			{
				SourceSlug:   req.EndpointSlug,
				TargetSlug:   req.EndpointSlug + "-a",
				RelationType: "related_to",
				Source:       "fake_chain",
				Prior:        0.9,
				Evidence: []types.Evidence{{
					Kind: types.EvidenceKindPageSnippet, RefID: req.EndpointSlug, Text: "a", Weight: 1,
				}},
			},
			{
				SourceSlug:   req.EndpointSlug,
				TargetSlug:   req.EndpointSlug + "-b",
				RelationType: "related_to",
				Source:       "fake_chain",
				Prior:        0.4,
				Evidence: []types.Evidence{{
					Kind: types.EvidenceKindChunk, RefID: req.EndpointSlug, Text: "b", Weight: 1,
				}},
			},
		}
	}}
}

func TestRunExpandsAndIsReproducible(t *testing.T) {
	cfg := testConfig()
	run := func() ([]types.EdgeHypothesis, Stats) {
		search := NewSearch(cfg, nil, []CandidateSource{branchingSource()}, &fakeGate{}, &fakeJudge{})
		return search.Run(context.Background(), "anchor")
	}
	edgesA, statsA := run()
	edgesB, statsB := run()
	if len(edgesA) == 0 {
		t.Fatal("expected inferred edges")
	}
	if !reflect.DeepEqual(edgesA, edgesB) {
		t.Fatalf("edges are not reproducible:\nA=%v\nB=%v", edgesA, edgesB)
	}
	if statsA.Iterations != statsB.Iterations ||
		statsA.Expansions != statsB.Expansions ||
		statsA.GateCalls != statsB.GateCalls ||
		statsA.JudgeCalls != statsB.JudgeCalls ||
		statsA.EdgesProduced != statsB.EdgesProduced ||
		statsA.StopReason != statsB.StopReason {
		t.Fatalf("stats are not reproducible:\nA=%+v\nB=%+v", statsA, statsB)
	}
	if statsA.Expansions < 2 {
		t.Fatalf("expected several expansions, got %+v", statsA)
	}
	if statsA.MaxDepthReached != cfg.MaxDepth {
		t.Fatalf("max depth = %d, want %d", statsA.MaxDepthReached, cfg.MaxDepth)
	}
	for _, edge := range edgesA {
		if edge.JudgeSource != types.JudgeSourceLLM {
			t.Fatalf("edge should come from the judge: %+v", edge)
		}
		if edge.SourceSlug == "" || edge.TargetSlug == "" || edge.RelationType == "" {
			t.Fatalf("incomplete edge: %+v", edge)
		}
	}
}

func TestRunNoCandidates(t *testing.T) {
	empty := &fakeSource{name: "empty", fn: func(CandidateRequest) []Candidate { return nil }}
	search := NewSearch(testConfig(), nil, []CandidateSource{empty}, nil, nil)
	edges, stats := search.Run(context.Background(), "anchor")
	if len(edges) != 0 {
		t.Fatalf("expected no edges, got %v", edges)
	}
	if stats.StopReason != StopNoCandidates {
		t.Fatalf("stop reason = %q, want %q", stats.StopReason, StopNoCandidates)
	}
	if stats.Iterations != 1 {
		t.Fatalf("iterations = %d, want 1 (Stop action)", stats.Iterations)
	}
}

func TestRunDepthLimit(t *testing.T) {
	cfg := testConfig()
	cfg.MaxDepth = 1
	cfg.Policy.MaxDepth = 1
	search := NewSearch(cfg, nil, []CandidateSource{branchingSource()}, nil, &fakeJudge{})
	edges, stats := search.Run(context.Background(), "anchor")
	if stats.MaxDepthReached > 1 {
		t.Fatalf("depth limit violated: %+v", stats)
	}
	if len(edges) == 0 {
		t.Fatal("expected the depth-1 edges to be judged")
	}
	for _, edge := range edges {
		if strings.Count(edge.SourceSlug, "-") > 0 && !strings.HasPrefix(edge.SourceSlug, "anchor-") {
			t.Fatalf("edge from beyond the depth limit: %+v", edge)
		}
	}
}

func TestRunGateDropDirectAndJudge(t *testing.T) {
	source := &fakeSource{name: "fixed", fn: func(req CandidateRequest) []Candidate {
		if req.EndpointSlug != "anchor" {
			return nil
		}
		var out []Candidate
		for _, suffix := range []string{"drop", "direct", "keep"} {
			out = append(out, Candidate{
				SourceSlug:   "anchor",
				TargetSlug:   "anchor-" + suffix,
				RelationType: "related_to",
				Source:       "fixed",
				Prior:        0.5,
				Evidence: []types.Evidence{{
					Kind: types.EvidenceKindPageSnippet, RefID: "anchor", Text: suffix, Weight: 1,
				}},
			})
		}
		return out
	}}
	gate := &fakeGate{}
	judge := &fakeJudge{}
	search := NewSearch(testConfig(), nil, []CandidateSource{source}, gate, judge)
	edges, stats := search.Run(context.Background(), "anchor")

	byTarget := map[string]types.EdgeHypothesis{}
	for _, edge := range edges {
		byTarget[edge.TargetSlug] = edge
	}
	if _, ok := byTarget["anchor-drop"]; ok {
		t.Fatal("drop-band candidate must never reach the output")
	}
	direct, ok := byTarget["anchor-direct"]
	if !ok || direct.JudgeSource != types.JudgeSourceGateDirect || !direct.NeedsAudit {
		t.Fatalf("direct pass edge = %+v", direct)
	}
	if direct.Score != 0.95 || direct.GateScore != 0.95 {
		t.Fatalf("direct pass score = %+v", direct)
	}
	kept, ok := byTarget["anchor-keep"]
	if !ok || kept.JudgeSource != types.JudgeSourceLLM || kept.Score != 0.8 {
		t.Fatalf("judged edge = %+v", kept)
	}
	if stats.GateDropped != 1 || stats.DirectPasses != 1 || judge.calls == 0 {
		t.Fatalf("stats = %+v calls=%d", stats, judge.calls)
	}
}

func TestRunJudgeBudgetProducesProxies(t *testing.T) {
	source := &fakeSource{name: "fixed", fn: func(req CandidateRequest) []Candidate {
		if req.EndpointSlug != "anchor" {
			return nil
		}
		var out []Candidate
		for _, suffix := range []string{"one", "two", "three"} {
			out = append(out, Candidate{
				SourceSlug: "anchor", TargetSlug: "anchor-" + suffix, RelationType: "related_to",
				Source: "fixed", Prior: 0.5,
				Evidence: []types.Evidence{{Kind: types.EvidenceKindPageSnippet, RefID: "anchor", Text: suffix, Weight: 1}},
			})
		}
		return out
	}}
	cfg := testConfig()
	cfg.Budget.MaxJudgeCalls = 1
	cfg.Budget.MaxJudgeEdges = 1
	cfg.JudgeBatchSize = 1
	gate := &fakeGate{}
	judge := &fakeJudge{}
	search := NewSearch(cfg, nil, []CandidateSource{source}, gate, judge)
	edges, stats := search.Run(context.Background(), "anchor")
	if !stats.JudgeBudgetExhausted {
		t.Fatalf("judge budget should be marked exhausted: %+v", stats)
	}
	if stats.ProxyValues < 2 {
		t.Fatalf("expected proxies for unjudged edges: %+v", stats)
	}
	if judge.calls != 1 || judge.edges != 1 {
		t.Fatalf("judge calls=%d edges=%d, want 1/1", judge.calls, judge.edges)
	}
	if len(edges) != 1 {
		t.Fatalf("only judged edges are writable, got %d: %+v", len(edges), edges)
	}
}

func TestRunGateBudgetStopsRun(t *testing.T) {
	source := &fakeSource{name: "fixed", fn: func(req CandidateRequest) []Candidate {
		if req.EndpointSlug != "anchor" {
			return nil
		}
		var out []Candidate
		for _, suffix := range []string{"a", "b", "c"} {
			out = append(out, Candidate{
				SourceSlug: "anchor", TargetSlug: "anchor-" + suffix, RelationType: "related_to",
				Source: "fixed", Prior: 0.5,
			})
		}
		return out
	}}
	cfg := testConfig()
	cfg.GateBatchStates = 2
	cfg.Budget.MaxGateCalls = 2
	gate := &fakeGate{}
	search := NewSearch(cfg, nil, []CandidateSource{source}, gate, &fakeJudge{})
	_, stats := search.Run(context.Background(), "anchor")
	if stats.GateCalls != 2 {
		t.Fatalf("gate calls = %d, want 2", stats.GateCalls)
	}
	if stats.StopReason != StopGateBudget {
		t.Fatalf("stop reason = %q, want %q", stats.StopReason, StopGateBudget)
	}
}

func TestRunCandidateBudgetStopsRun(t *testing.T) {
	cfg := testConfig()
	cfg.Budget.MaxCandidates = 1
	search := NewSearch(cfg, nil, []CandidateSource{branchingSource()}, nil, &fakeJudge{})
	_, stats := search.Run(context.Background(), "anchor")
	if stats.StopReason != StopCandidateBudget {
		t.Fatalf("stop reason = %q, want %q", stats.StopReason, StopCandidateBudget)
	}
	if stats.CandidatesGenerated == 0 {
		t.Fatalf("stats = %+v", stats)
	}
}
