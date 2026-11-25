package mcts

import (
	"context"

	"github.com/Tencent/WeKnora/internal/types"
)

// JudgePort is the narrow view of the decider judge used by the leaf adapter.
// The decider package's *Judge satisfies it as-is; mcts never imports decider.
type JudgePort interface {
	// JudgeBatch applies gate admission, the Q9 direct pass, the run-scoped
	// quota and audit sampling, then asks the chat model for scores.
	JudgeBatch(ctx context.Context, candidates []types.JudgeCandidate) []types.JudgeVerdict
	// Status returns cumulative judge counters; the adapter only uses their
	// delta to report call counts.
	Status(ctx context.Context) types.JudgeCounters
}

// LeafInput is one candidate edge handed to a leaf scorer. The query and
// candidate text are the same pointwise payload the gate receives.
type LeafInput struct {
	ID            string
	Candidate     Candidate
	Query         string
	CandidateText string
	// KnowledgeBaseID is the run's knowledge base, used only to label shadow
	// calibration samples.
	KnowledgeBaseID string
}

// LeafScore is the full outcome for one candidate. GateScore keeps the coarse
// gate value; Score is the judge value, the gate value for a direct pass, or
// the 0.6x proxy value. Proxy and Failed edges are never written.
type LeafScore struct {
	Candidate   Candidate
	GateScore   float64
	Score       float64
	Band        string
	JudgeSource string
	JudgeReason string
	NeedsAudit  bool
	Proxy       bool
	Failed      bool
	Dropped     bool
	Writable    bool
}

// LeafResult is one leaf-scoring round. Gate/Judge counters feed Stats.
type LeafResult struct {
	Scores       []LeafScore
	GateCalls    int
	GateBatches  int
	GateErrors   int
	GateBypassed int
	JudgeCalls   int
	JudgeEdges   int
}

// LeafScorer scores the candidates of one leaf. The production implementation
// is DeciderLeafScorer; tests can substitute a deterministic fake.
type LeafScorer interface {
	ScoreLeaf(ctx context.Context, runID string, leaf []LeafInput) LeafResult
}

// DeciderLeafScorer bridges the MCTS leaf step to the decider: candidates go
// through the coarse gate first, then keep/borderline/bypass survivors are
// judged. The run id is attached to the judge context so the decider can
// accumulate its run-level quota across leaves.
type DeciderLeafScorer struct {
	gate      GateScorer
	judge     JudgePort
	gateBatch int
}

// NewDeciderLeafScorer builds the adapter. A nil gate means every candidate
// bypasses the gate; a nil judge means every survivor becomes a proxy value.
func NewDeciderLeafScorer(gate GateScorer, judge JudgePort, gateBatch int) *DeciderLeafScorer {
	if gateBatch <= 0 {
		gateBatch = DefaultGateBatchStates
	}
	return &DeciderLeafScorer{gate: gate, judge: judge, gateBatch: gateBatch}
}

// ScoreLeaf runs the two-stage pipeline. Gate failures fail open: the affected
// candidates continue on the pure judge path as bypass.
func (d *DeciderLeafScorer) ScoreLeaf(ctx context.Context, runID string, leaf []LeafInput) LeafResult {
	res := LeafResult{Scores: make([]LeafScore, len(leaf))}
	if len(leaf) == 0 {
		return res
	}

	gateScores := make([]types.DeciderScore, len(leaf))
	if d.gate != nil {
		for start := 0; start < len(leaf); start += d.gateBatch {
			end := start + d.gateBatch
			if end > len(leaf) {
				end = len(leaf)
			}
			reqs := make([]types.DeciderRequest, 0, end-start)
			for _, in := range leaf[start:end] {
				reqs = append(reqs, types.DeciderRequest{
					ID:           in.ID,
					Query:        in.Query,
					Candidate:    in.CandidateText,
					RelationType: in.Candidate.RelationType,
				})
			}
			res.GateCalls += len(reqs)
			res.GateBatches++
			scores, err := d.gate.ScoreBatch(ctx, reqs)
			if err != nil {
				res.GateErrors++
				continue
			}
			byID := make(map[string]types.DeciderScore, len(scores))
			for _, score := range scores {
				byID[score.ID] = score
			}
			for i := start; i < end; i++ {
				if score, ok := byID[leaf[i].ID]; ok {
					gateScores[i] = score
				}
			}
		}
	}

	type queued struct {
		index int
		band  string
	}
	queue := make([]queued, 0, len(leaf))
	for i, in := range leaf {
		score := gateScores[i]
		band := score.Band
		bypass := false
		switch {
		case d.gate == nil || band == "":
			band = types.GateBandBypass
			bypass = true
		case band == types.GateBandBypass || score.Degraded:
			bypass = true
		}
		if bypass {
			res.GateBypassed++
		}
		res.Scores[i] = LeafScore{
			Candidate: in.Candidate,
			GateScore: score.Score,
			Band:      band,
		}
		if band == types.GateBandDrop {
			res.Scores[i].Dropped = true
			continue
		}
		queue = append(queue, queued{index: i, band: band})
	}
	if len(queue) == 0 {
		return res
	}

	if d.judge == nil {
		for _, item := range queue {
			ls := &res.Scores[item.index]
			ls.Score = proxyValue(ls.GateScore, leaf[item.index].Candidate.Prior)
			ls.Proxy = true
		}
		return res
	}

	candidates := make([]types.JudgeCandidate, 0, len(queue))
	for _, item := range queue {
		in := leaf[item.index]
		candidates = append(candidates, types.JudgeCandidate{
			Edge:            leafHypothesis(in, res.Scores[item.index].GateScore),
			Band:            item.band,
			KnowledgeBaseID: in.KnowledgeBaseID,
			ShadowDrop:      gateScores[item.index].ShadowDrop,
		})
	}

	before := d.judge.Status(ctx)
	verdicts := d.judge.JudgeBatch(types.WithJudgeRunID(ctx, runID), candidates)
	after := d.judge.Status(ctx)
	res.JudgeEdges = len(candidates)
	res.JudgeCalls = int(after.Calls - before.Calls)

	for i, item := range queue {
		ls := &res.Scores[item.index]
		cand := leaf[item.index].Candidate
		if i >= len(verdicts) {
			ls.Score = proxyValue(ls.GateScore, cand.Prior)
			ls.Proxy = true
			continue
		}
		applyVerdict(ls, verdicts[i], cand)
	}
	return res
}

// applyVerdict maps one decider verdict onto the MCTS scoring vocabulary.
func applyVerdict(ls *LeafScore, verdict types.JudgeVerdict, cand Candidate) {
	switch {
	case verdict.Failed:
		ls.Failed = true
		ls.Writable = false
		ls.Score = 0
	case verdict.Proxy:
		ls.Proxy = true
		ls.Score = verdict.Edge.Score
		if ls.Score <= 0 {
			ls.Score = proxyValue(ls.GateScore, cand.Prior)
		}
	case verdict.Direct:
		ls.JudgeSource = types.JudgeSourceGateDirect
		ls.Score = verdict.Edge.Score
		if ls.Score <= 0 {
			ls.Score = ls.GateScore
		}
		ls.NeedsAudit = true
		ls.Writable = true
	case verdict.Judged:
		ls.JudgeSource = types.JudgeSourceLLM
		ls.Score = verdict.Edge.Score
		ls.JudgeReason = verdict.Reason
		ls.Writable = true
	default:
		// Drop verdict from the judge: never written.
		ls.Dropped = true
	}
}

func leafHypothesis(in LeafInput, gateScore float64) types.EdgeHypothesis {
	cand := in.Candidate
	return types.EdgeHypothesis{
		SourceSlug:   cand.SourceSlug,
		TargetSlug:   cand.TargetSlug,
		RelationType: cand.RelationType,
		Direction:    cand.Direction,
		Evidence:     cand.Evidence,
		GateScore:    gateScore,
		Source:       cand.Source,
	}
}

// proxyValue is the documented 0.6x fallback (方案 §4.4.4). When the gate was
// bypassed there is no gate score, so the candidate prior stands in for it.
func proxyValue(gateScore, prior float64) float64 {
	base := gateScore
	if base <= 0 {
		base = prior
	}
	return 0.6 * clamp01(base)
}
