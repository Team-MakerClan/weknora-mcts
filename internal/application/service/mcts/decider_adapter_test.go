package mcts

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
)

// adapterGate scripts gate bands by ID suffix.
type adapterGate struct {
	mu      sync.Mutex
	batches int
	states  int
}

func (g *adapterGate) ScoreBatch(_ context.Context, reqs []types.DeciderRequest) ([]types.DeciderScore, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.batches++
	g.states += len(reqs)
	out := make([]types.DeciderScore, 0, len(reqs))
	for _, req := range reqs {
		score := types.DeciderScore{ID: req.ID, Score: 0.7, Band: types.GateBandKeep, Level: types.DeciderLevelSupport}
		switch {
		case strings.Contains(req.ID, "-drop"):
			score.Score, score.Band, score.Level = 0.1, types.GateBandDrop, types.DeciderLevelReject
		case strings.Contains(req.ID, "-border"):
			score.Score, score.Band, score.Level = 0.5, types.GateBandBorderline, types.DeciderLevelWeak
		case strings.Contains(req.ID, "-direct"):
			score.Score, score.Band, score.Level = 0.95, types.GateBandKeep, types.DeciderLevelStrong
			score.DirectPass, score.NeedsAudit = true, true
		}
		out = append(out, score)
	}
	return out, nil
}

// quotaJudge mimics the decider judge: it records the run id, applies a
// per-run edge quota, and can force proxy/direct/failed outcomes.
type quotaJudge struct {
	mu       sync.Mutex
	mode     string // "", "proxy", "direct"
	quota    int    // max judged edges per run; 0 = unlimited
	runIDs   []string
	batches  int
	received int
	judged   map[string]int
	counters types.JudgeCounters
}

func newQuotaJudge(mode string, quota int) *quotaJudge {
	return &quotaJudge{mode: mode, quota: quota, judged: map[string]int{}}
}

func (j *quotaJudge) JudgeBatch(ctx context.Context, candidates []types.JudgeCandidate) []types.JudgeVerdict {
	j.mu.Lock()
	defer j.mu.Unlock()

	runID, _ := types.JudgeRunIDFromContext(ctx)
	j.runIDs = append(j.runIDs, runID)
	j.batches++
	j.received += len(candidates)
	j.counters.Calls++

	verdicts := make([]types.JudgeVerdict, len(candidates))
	for i, cand := range candidates {
		edge := cand.Edge
		proxy := func() {
			edge.Score = 0.6 * edge.GateScore
			edge.Proxy = true
			verdicts[i] = types.JudgeVerdict{Edge: edge, Proxy: true}
			j.counters.Proxied++
		}
		judged := func() {
			edge.Score = 0.8
			edge.JudgeSource = types.JudgeSourceLLM
			verdicts[i] = types.JudgeVerdict{Edge: edge, Judged: true, Reason: "support"}
			j.counters.Judged++
		}
		switch j.mode {
		case "proxy":
			proxy()
		case "direct":
			if edge.GateScore >= 0.9 {
				edge.Score = edge.GateScore
				edge.JudgeSource = types.JudgeSourceGateDirect
				edge.NeedsAudit = true
				verdicts[i] = types.JudgeVerdict{Edge: edge, Direct: true}
				j.counters.Direct++
				continue
			}
			judged()
		default:
			if j.quota > 0 && j.judged[runID] >= j.quota {
				proxy()
				continue
			}
			j.judged[runID]++
			judged()
		}
	}
	return verdicts
}

func (j *quotaJudge) Status(context.Context) types.JudgeCounters {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.counters
}

// countingLeafScorer records every invocation and returns writable scores.
type countingLeafScorer struct {
	calls  int
	inputs int
	runIDs []string
	score  float64
}

func (c *countingLeafScorer) ScoreLeaf(_ context.Context, runID string, leaf []LeafInput) LeafResult {
	c.calls++
	c.inputs += len(leaf)
	c.runIDs = append(c.runIDs, runID)
	res := LeafResult{Scores: make([]LeafScore, 0, len(leaf))}
	for _, in := range leaf {
		res.Scores = append(res.Scores, LeafScore{
			Candidate:   in.Candidate,
			GateScore:   0.7,
			Score:       c.score,
			Band:        types.GateBandKeep,
			JudgeSource: types.JudgeSourceLLM,
			Writable:    true,
		})
	}
	return res
}

// fixedSource emits the given candidates only for one endpoint.
func fixedSource(endpoint string, targets ...string) *fakeSource {
	return &fakeSource{name: "fixed", fn: func(req CandidateRequest) []Candidate {
		if req.EndpointSlug != endpoint {
			return nil
		}
		out := make([]Candidate, 0, len(targets))
		for _, target := range targets {
			out = append(out, Candidate{
				SourceSlug:   endpoint,
				TargetSlug:   target,
				RelationType: "related_to",
				Source:       "fixed",
				Prior:        0.5,
				Evidence: []types.Evidence{{
					Kind: types.EvidenceKindPageSnippet, RefID: endpoint, Text: target, Weight: 1,
				}},
			})
		}
		return out
	}}
}

func TestLeafScorerIsInvokedWithRunID(t *testing.T) {
	scorer := &countingLeafScorer{score: 0.9}
	search := NewSearch(testConfig(), nil,
		[]CandidateSource{fixedSource("anchor", "anchor-x")}, nil, nil).
		WithLeafScorer(scorer)
	edges, stats := search.RunWithID(context.Background(), "run-leaf", "anchor")

	if scorer.calls == 0 || scorer.inputs == 0 {
		t.Fatalf("leaf scorer not invoked: calls=%d inputs=%d", scorer.calls, scorer.inputs)
	}
	for _, id := range scorer.runIDs {
		if id != "run-leaf" {
			t.Fatalf("run id = %q, want run-leaf", id)
		}
	}
	if stats.RunID != "run-leaf" || stats.LeafEvaluations == 0 {
		t.Fatalf("stats = %+v", stats)
	}
	if len(edges) != 1 || edges[0].Score != 0.9 || edges[0].JudgeSource != types.JudgeSourceLLM {
		t.Fatalf("edges = %+v", edges)
	}
}

func TestDeciderLeafProxyPath(t *testing.T) {
	gate := &adapterGate{}
	judge := newQuotaJudge("proxy", 0)
	search := NewDeciderSearch(testConfig(), nil,
		[]CandidateSource{fixedSource("anchor", "anchor-x")}, gate, judge)
	edges, stats := search.RunWithID(context.Background(), "run-proxy", "anchor")

	if len(edges) != 0 {
		t.Fatalf("proxy edges must not be written: %+v", edges)
	}
	if stats.ProxyValues == 0 || !stats.JudgeBudgetExhausted {
		t.Fatalf("proxy path not observed: %+v", stats)
	}
	if judge.batches == 0 || judge.received == 0 {
		t.Fatalf("judge not called: %+v", judge)
	}
	for _, id := range judge.runIDs {
		if id != "run-proxy" {
			t.Fatalf("judge run id = %q, want run-proxy", id)
		}
	}
}

func TestDeciderLeafDirectPath(t *testing.T) {
	gate := &adapterGate{}
	judge := newQuotaJudge("direct", 0)
	search := NewDeciderSearch(testConfig(), nil,
		[]CandidateSource{fixedSource("anchor", "anchor-drop", "anchor-direct", "anchor-border")}, gate, judge)
	edges, stats := search.RunWithID(context.Background(), "run-direct", "anchor")

	byTarget := map[string]types.EdgeHypothesis{}
	for _, edge := range edges {
		byTarget[edge.TargetSlug] = edge
	}
	if _, ok := byTarget["anchor-drop"]; ok {
		t.Fatalf("drop candidate reached the output: %+v", edges)
	}
	direct, ok := byTarget["anchor-direct"]
	if !ok || direct.JudgeSource != types.JudgeSourceGateDirect || !direct.NeedsAudit {
		t.Fatalf("direct edge = %+v", direct)
	}
	if direct.Score != 0.95 || direct.GateScore != 0.95 {
		t.Fatalf("direct scores = %+v", direct)
	}
	border, ok := byTarget["anchor-border"]
	if !ok || border.JudgeSource != types.JudgeSourceLLM || border.Score != 0.8 {
		t.Fatalf("borderline edge = %+v", border)
	}
	if stats.GateDropped != 1 || stats.DirectPasses != 1 {
		t.Fatalf("stats = %+v", stats)
	}
	// The drop candidate must never be sent to the judge.
	if judge.received != 2 {
		t.Fatalf("judge received %d candidates, want 2 (keep+borderline)", judge.received)
	}
}

func TestDeciderLeafRunBudgetExhausted(t *testing.T) {
	gate := &adapterGate{}
	judge := newQuotaJudge("", 1) // one judged edge per run id
	search := NewDeciderSearch(testConfig(), nil,
		[]CandidateSource{branchingSource()}, gate, judge)
	edges, stats := search.RunWithID(context.Background(), "run-budget", "anchor")

	if stats.ProxyValues == 0 || !stats.JudgeBudgetExhausted {
		t.Fatalf("budget exhaustion not observed: %+v", stats)
	}
	if len(edges) != 1 || edges[0].JudgeSource != types.JudgeSourceLLM {
		t.Fatalf("only the judged edge is writable: %+v", edges)
	}
	if len(judge.runIDs) < 2 {
		t.Fatalf("expected several judge batches, got %d", len(judge.runIDs))
	}
	for _, id := range judge.runIDs {
		if id != "run-budget" {
			t.Fatalf("judge run id = %q, want run-budget", id)
		}
	}
}
