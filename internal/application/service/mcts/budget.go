package mcts

import "time"

// Run termination reasons exposed in Stats.StopReason.
const (
	StopCompleted       = "completed"
	StopTreeExhausted   = "tree_exhausted"
	StopDepthLimit      = "depth_limit"
	StopNoCandidates    = "no_candidates"
	StopGateBudget      = "gate_budget_exhausted"
	StopCandidateBudget = "candidate_budget_exhausted"
	StopWallClock       = "wall_clock"
	StopContextCanceled = "context_canceled"
)

// BudgetConfig bounds one run. Model calls are the expensive resource, so both
// the gate and the judge are metered in calls (the gate in states, the judge in
// API batches), plus a per-run candidate generation cap and a wall clock.
type BudgetConfig struct {
	// MaxGateCalls caps candidate states sent to the coarse gate.
	MaxGateCalls int
	// MaxJudgeCalls caps judge API calls (batches).
	MaxJudgeCalls int
	// MaxJudgeEdges caps candidate edges sent to the judge.
	MaxJudgeEdges int
	// MaxCandidates caps candidate generation across the run.
	MaxCandidates int
	// MaxWallClock caps run duration; zero disables the clock.
	MaxWallClock time.Duration
}

// Budget tracks consumption for one run and owns the stop reason.
type Budget struct {
	cfg   BudgetConfig
	now   func() time.Time
	start time.Time

	GateCalls  int
	JudgeCalls int
	JudgeEdges int
	Candidates int

	stop string
}

// NewBudget starts a budget. now is injectable for deterministic tests.
func NewBudget(cfg BudgetConfig, now func() time.Time) *Budget {
	if now == nil {
		now = time.Now
	}
	return &Budget{cfg: cfg, now: now, start: now()}
}

// OK reports whether the search may continue. Judge exhaustion is deliberately
// not a stop condition: the search switches to proxy values instead.
func (b *Budget) OK() bool {
	if b.stop != "" {
		return false
	}
	if b.cfg.MaxWallClock > 0 && b.now().Sub(b.start) >= b.cfg.MaxWallClock {
		b.stop = StopWallClock
		return false
	}
	return true
}

// Stop records the first stop reason.
func (b *Budget) Stop(reason string) {
	if b.stop == "" {
		b.stop = reason
	}
}

// Reason returns the recorded stop reason.
func (b *Budget) Reason() string { return b.stop }

// ReserveCandidates consumes up to n candidate slots and returns how many were
// allowed. Reaching the cap stops the run.
func (b *Budget) ReserveCandidates(n int) int {
	if n <= 0 {
		return 0
	}
	if b.cfg.MaxCandidates <= 0 {
		b.Candidates += n
		return n
	}
	remaining := b.cfg.MaxCandidates - b.Candidates
	if remaining <= 0 {
		b.Stop(StopCandidateBudget)
		return 0
	}
	allowed := n
	if allowed > remaining {
		allowed = remaining
	}
	b.Candidates += allowed
	if b.Candidates >= b.cfg.MaxCandidates {
		b.Stop(StopCandidateBudget)
	}
	return allowed
}

// CanGate reports whether n more states fit the gate budget.
func (b *Budget) CanGate(n int) bool {
	if b.cfg.MaxGateCalls <= 0 {
		return true
	}
	return b.GateCalls < b.cfg.MaxGateCalls && b.GateCalls+n <= b.cfg.MaxGateCalls
}

// ConsumeGate records n gate states.
func (b *Budget) ConsumeGate(n int) { b.GateCalls += n }

// CanJudge reports whether one more judge batch of n edges fits the budget.
func (b *Budget) CanJudge(edges int) bool {
	if b.cfg.MaxJudgeCalls > 0 && b.JudgeCalls >= b.cfg.MaxJudgeCalls {
		return false
	}
	if b.cfg.MaxJudgeEdges > 0 && b.JudgeEdges+edges > b.cfg.MaxJudgeEdges {
		return false
	}
	return true
}

// ConsumeJudge records one judge batch.
func (b *Budget) ConsumeJudge(edges int) {
	b.JudgeCalls++
	b.JudgeEdges += edges
}

// JudgeEdgesLeft returns how many judge edges remain (a large number when the
// edge cap is disabled).
func (b *Budget) JudgeEdgesLeft() int {
	if b.cfg.MaxJudgeEdges <= 0 {
		return int(^uint(0) >> 1)
	}
	left := b.cfg.MaxJudgeEdges - b.JudgeEdges
	if left < 0 {
		return 0
	}
	return left
}

// JudgeCallsLeft returns how many judge batches remain.
func (b *Budget) JudgeCallsLeft() int {
	if b.cfg.MaxJudgeCalls <= 0 {
		return int(^uint(0) >> 1)
	}
	left := b.cfg.MaxJudgeCalls - b.JudgeCalls
	if left < 0 {
		return 0
	}
	return left
}
