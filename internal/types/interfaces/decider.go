package interfaces

import (
	"context"

	"github.com/Tencent/WeKnora/internal/types"
)

// KnowledgeDecider is the OpenDecider-nano coarse gate. It only decides
// whether a candidate deserves an LLM judge call; it never accepts an edge.
// Every method must fail open: when the gate is unavailable the returned scores
// are band=bypass and callers continue on the pure LLM path.
type KnowledgeDecider interface {
	// Boot spawns/attaches the sidecar, waits for /health, runs the
	// /v1/systemone probe and warms up. It is idempotent.
	Boot(ctx context.Context) error
	// ScoreBatch is the only scoring entry point. It sends pointwise
	// candidates to /batch and classifies them into gate bands.
	ScoreBatch(ctx context.Context, reqs []types.DeciderRequest) ([]types.DeciderScore, error)
	// Health returns the gate state. degraded/stopped means callers should
	// bypass the gate rather than skip inference.
	Health(ctx context.Context) types.DeciderHealth
	// Status is Health plus cumulative counters (observability endpoint).
	Status(ctx context.Context) types.DeciderStatus
	// Close releases the sidecar process.
	Close(ctx context.Context) error
}

// KnowledgeJudge is the LLM judgment layer behind the gate. It never panics or
// blocks a run: candidates it cannot score are returned as failed or proxy
// verdicts, which callers must not write.
type KnowledgeJudge interface {
	// JudgeBatch applies the gate admission rules, the Q9 direct pass, the run
	// quota and audit sampling, then asks the workspace chat model for scores.
	// The returned slice is parallel to candidates.
	JudgeBatch(ctx context.Context, candidates []types.JudgeCandidate) []types.JudgeVerdict
	// Status returns cumulative judge counters (observability endpoint).
	Status(ctx context.Context) types.JudgeCounters
}
