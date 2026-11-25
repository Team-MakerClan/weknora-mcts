package decider

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math/rand"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/sirupsen/logrus"
)

const (
	// judgeProxyFactor is the leaf proxy value used when the run quota is
	// exhausted (方案 §4.4.4). Proxy edges are never written.
	judgeProxyFactor = 0.6
	// judgeMaxEvidence caps evidence summaries per candidate.
	judgeMaxEvidence = 3
	// judgeEvidenceChars caps one evidence summary, as in §3.1.
	judgeEvidenceChars = 300
	// judgeMaxReasonChars caps the rationale stored on an edge.
	judgeMaxReasonChars = 200
)

// Judge is the LLM judgment layer behind the coarse gate. It admits gate
// survivors, applies the Q9 direct pass / audit sampling and the run quota,
// and asks the workspace default chat model for a structured score.
type Judge struct {
	cfg     *config.MCTSJudgeConfig
	gateCfg *config.MCTSGateConfig
	models  interfaces.ModelService
	enabled bool
	// breaker is shared with the gate: audit outcomes accumulate here and, once
	// tripped, force the gate to bypass and direct_pass off.
	breaker *auditBreaker
	// sampleSeed makes direct-pass sampling reproducible (judge.sample_seed).
	sampleSeed int64
	now        func() time.Time

	// runMu guards runs: the quota that accumulates across JudgeBatch calls
	// sharing a types.WithJudgeRunID context.
	runMu sync.Mutex
	runs  map[string]*judgeRunQuota

	counterMu sync.Mutex
	counters  types.JudgeCounters
}

const (
	// judgeRunTTL drops idle run quotas so the map cannot grow forever.
	judgeRunTTL = 24 * time.Hour
	// judgeRunMaxRuns bounds the run quota map.
	judgeRunMaxRuns = 256
)

// judgeRunQuota is the per-run budget consumption.
type judgeRunQuota struct {
	edges    int64
	calls    int64
	lastUsed time.Time
}

// NewJudge builds the judge. It is disabled when the mcts section or the model
// service is missing; a disabled judge proxies every candidate, which callers
// must not write.
func NewJudge(cfg *config.Config, models interfaces.ModelService) *Judge {
	judge := &Judge{
		models: models,
		now:    time.Now,
		runs:   make(map[string]*judgeRunQuota),
		enabled: cfg != nil && cfg.MCTS != nil && models != nil &&
			cfg.MCTS.Judge.EnabledOrDefault(),
	}
	if cfg != nil && cfg.MCTS != nil {
		judge.cfg = cfg.MCTS.Judge
		judge.gateCfg = cfg.MCTS.Gate
		judge.sampleSeed = cfg.MCTS.Judge.SampleSeed
	}
	judge.breaker = auditBreakerFor(judge.gateCfg)
	return judge
}

// Status returns a snapshot of the judge counters. The audit gap map is copied
// so callers never observe a concurrent write.
func (j *Judge) Status(context.Context) types.JudgeCounters {
	j.counterMu.Lock()
	defer j.counterMu.Unlock()
	snapshot := j.counters
	if len(j.counters.AuditGapBuckets) > 0 {
		buckets := make(map[string]int64, len(j.counters.AuditGapBuckets))
		for bucket, count := range j.counters.AuditGapBuckets {
			buckets[bucket] = count
		}
		snapshot.AuditGapBuckets = buckets
	}
	// Nil while the breaker is disabled, keeping the response unchanged.
	snapshot.Breaker = j.breaker.Status()
	if shadow := j.counters.Shadow; shadow != nil {
		copied := &types.ShadowCounters{
			Samples:      shadow.Samples,
			Bands:        make(map[string]types.ShadowBandCounters, len(shadow.Bands)),
			JudgeSources: make(map[string]int64, len(shadow.JudgeSources)),
		}
		for band, stats := range shadow.Bands {
			copied.Bands[band] = stats
		}
		for source, count := range shadow.JudgeSources {
			copied.JudgeSources[source] = count
		}
		snapshot.Shadow = copied
	}
	return snapshot
}

// JudgeBatch implements interfaces.KnowledgeJudge. The returned slice is
// parallel to candidates: drop keeps the edge untouched, every other candidate
// receives a score, a proxy value, or a failure marker.
//
// Shadow mode (mcts.gate.shadow_mode) takes a separate path that judges every
// candidate, so the gate's bands can be compared with the LLM verdicts.
func (j *Judge) JudgeBatch(ctx context.Context, candidates []types.JudgeCandidate) []types.JudgeVerdict {
	if j.gateCfg.ShadowModeEnabled() {
		return j.judgeShadowBatch(ctx, candidates)
	}
	return j.judgeBatch(ctx, candidates)
}

// judgeShadowBatch is the calibration path. Nothing is pruned: drop-band
// candidates are judged too, direct_pass is off and the run quota is not
// applied (a proxied candidate would have no verdict to pair with its band).
// Cost is therefore higher than in normal mode by design.
func (j *Judge) judgeShadowBatch(
	ctx context.Context, candidates []types.JudgeCandidate,
) []types.JudgeVerdict {
	verdicts := make([]types.JudgeVerdict, len(candidates))
	if len(candidates) == 0 {
		return verdicts
	}

	// Judge unavailable: nothing may be written and nothing can be calibrated.
	if !j.enabled {
		for i, candidate := range candidates {
			verdicts[i] = proxyVerdict(candidate.Edge)
		}
		j.addCounters(types.JudgeCounters{Proxied: int64(len(candidates))})
		j.recordShadow(ctx, candidates, verdicts)
		return verdicts
	}

	model, err := j.chatModel(ctx)
	if err != nil {
		for i := range candidates {
			verdicts[i] = failedVerdict(candidates[i].Edge)
		}
		j.addCounters(types.JudgeCounters{Failed: int64(len(candidates))})
		j.recordShadow(ctx, candidates, verdicts)
		return verdicts
	}

	all := make([]int, len(candidates))
	for i := range all {
		all[i] = i
	}
	chunks := chunkInts(all, j.cfg.BatchSizeOr())

	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		calls  int64
		judged int64
		failed int64
		sem    = make(chan struct{}, j.cfg.ConcurrencyOr())
	)
	for _, idx := range chunks {
		wg.Add(1)
		sem <- struct{}{}
		go func(idx []int) {
			defer wg.Done()
			defer func() { <-sem }()
			results, err := j.judgeChunk(ctx, model, candidates, idx)
			mu.Lock()
			defer mu.Unlock()
			calls++
			if err != nil {
				failed += int64(len(idx))
				for _, i := range idx {
					verdicts[i] = failedVerdict(candidates[i].Edge)
				}
				return
			}
			for _, i := range idx {
				result := results[i]
				verdicts[i] = types.JudgeVerdict{
					Edge:   judgeEdge(candidates[i].Edge, result.Score, result.Reason),
					Judged: true,
					Reason: result.Reason,
				}
				judged++
			}
		}(idx)
	}
	wg.Wait()

	j.addCounters(types.JudgeCounters{Calls: calls, Judged: judged, Failed: failed})
	j.recordShadow(ctx, candidates, verdicts)
	return verdicts
}

func (j *Judge) judgeBatch(ctx context.Context, candidates []types.JudgeCandidate) []types.JudgeVerdict {
	verdicts := make([]types.JudgeVerdict, len(candidates))
	if len(candidates) == 0 {
		return verdicts
	}

	// Judge unavailable: nothing may be written this run.
	if !j.enabled {
		for i, candidate := range candidates {
			verdicts[i] = proxyVerdict(candidate.Edge)
		}
		j.addCounters(types.JudgeCounters{Proxied: int64(len(candidates))})
		return verdicts
	}

	runID, hasRun := types.JudgeRunIDFromContext(ctx)
	// Direct-pass sampling uses a seed-derived PRNG, never the global
	// math/rand: the same run, seed and input sample identically.
	rng := j.samplingRand(runID, hasRun)

	keepQ := make([]int, 0, len(candidates))
	borderQ := make([]int, 0, len(candidates))
	bypassQ := make([]int, 0, len(candidates))
	auditQ := make([]int, 0, len(candidates))
	// While the breaker is open the gate is untrusted: every candidate is
	// bypassed (Chinese and English alike) and judged by the LLM. The gate
	// already returns band=bypass in that state; this covers callers whose
	// bands were produced elsewhere.
	bypassAll := j.breaker.ForceBypass()
	var direct, sampled, proxied int64
	for i, candidate := range candidates {
		if bypassAll {
			bypassQ = append(bypassQ, i)
			continue
		}
		switch candidate.Band {
		case types.GateBandDrop:
			// Rejected by the gate: never sent to the LLM.
			verdicts[i] = types.JudgeVerdict{Edge: candidate.Edge}
		case types.GateBandBypass:
			bypassQ = append(bypassQ, i)
		default:
			// Q9 only shortcuts keep-band candidates; borderline scores are
			// below the keep threshold by construction.
			if candidate.Band == types.GateBandKeep && j.directPass(candidate.Edge.GateScore) {
				verdicts[i] = directVerdict(candidate.Edge, rng.Float64() < j.gateCfg.DirectPassSampleRatioOr())
				direct++
				if verdicts[i].Sampled {
					sampled++
					// Sampled direct passes are re-judged below: the audit call
					// consumes quota and is reported separately from Judged.
					auditQ = append(auditQ, i)
				}
				continue
			}
			if candidate.Band == types.GateBandBorderline {
				borderQ = append(borderQ, i)
			} else {
				keepQ = append(keepQ, i)
			}
		}
	}

	// keep first (desc), borderline as the queue tail (desc, shed on quota).
	sortByGateScore(keepQ, candidates)
	sortByGateScore(borderQ, candidates)
	sortByGateScore(bypassQ, candidates)
	queue := append(keepQ, borderQ...)

	// A bypass pool only exists when the gate is off or degraded; it is
	// truncated by bypass_max_edges instead of the gate-driven budget.
	if limit := j.cfg.BypassMaxEdgesOr(); len(bypassQ) > limit {
		for _, i := range bypassQ[limit:] {
			verdicts[i] = proxyVerdict(candidates[i].Edge)
			proxied++
		}
		bypassQ = bypassQ[:limit]
	}

	// Audit edges go last: real judgments get the quota first, so a truncated
	// tail only sheds audits. The direct verdict itself stays valid.
	ordered := append(queue, bypassQ...)
	auditFlags := make([]bool, len(candidates))
	for _, i := range auditQ {
		auditFlags[i] = true
	}
	combined := append(ordered, auditQ...)
	if len(combined) == 0 {
		j.addCounters(types.JudgeCounters{Direct: direct, Sampled: sampled, Proxied: proxied})
		return verdicts
	}

	// Reserve quota. With a run id the budget accumulates across JudgeBatch
	// calls of the same run; without one each batch gets its own budget.
	// Audits use the same budget: the combined slice is chunked uniformly, so
	// the reserved call count matches the calls actually issued.
	var auditSkipped int64
	allowed, _ := j.reserveBudget(ctx, len(combined))
	if allowed < len(combined) {
		for _, i := range combined[allowed:] {
			if auditFlags[i] {
				auditSkipped++
				continue
			}
			verdicts[i] = proxyVerdict(candidates[i].Edge)
			proxied++
		}
		combined = combined[:allowed]
	}
	if len(combined) == 0 {
		j.addCounters(types.JudgeCounters{
			Direct: direct, Sampled: sampled, Proxied: proxied, AuditSkipped: auditSkipped,
		})
		return verdicts
	}

	model, err := j.chatModel(ctx)
	if err != nil {
		for _, i := range combined {
			if auditFlags[i] {
				verdicts[i] = auditFailedVerdict(verdicts[i])
				continue
			}
			verdicts[i] = failedVerdict(candidates[i].Edge)
		}
		j.addCounters(types.JudgeCounters{
			Direct:       direct,
			Sampled:      sampled,
			Proxied:      proxied,
			AuditSkipped: auditSkipped,
			Failed:       int64(len(combined)),
		})
		return verdicts
	}

	rejectBelow := j.cfg.AuditRejectBelowOr()
	gapThreshold := j.cfg.AuditGapThresholdOr()
	chunks := chunkInts(combined, j.cfg.BatchSizeOr())

	var (
		wg         sync.WaitGroup
		mu         sync.Mutex
		calls      int64
		judged     int64
		failed     int64
		audited    int64
		rejected   int64
		disagreed  int64
		gapBuckets = make(map[string]int64)
		sem        = make(chan struct{}, j.cfg.ConcurrencyOr())
	)
	for _, idx := range chunks {
		wg.Add(1)
		sem <- struct{}{}
		go func(idx []int) {
			defer wg.Done()
			defer func() { <-sem }()
			results, err := j.judgeChunk(ctx, model, candidates, idx)
			mu.Lock()
			defer mu.Unlock()
			calls++
			if err != nil {
				failed += int64(len(idx))
				for _, i := range idx {
					if auditFlags[i] {
						verdicts[i] = auditFailedVerdict(verdicts[i])
						continue
					}
					verdicts[i] = failedVerdict(candidates[i].Edge)
				}
				return
			}
			for _, i := range idx {
				result := results[i]
				if auditFlags[i] {
					// Record-only: the direct verdict keeps Score=gate_score.
					verdict := verdicts[i]
					verdict.Audited = true
					verdict.AuditScore = result.Score
					verdict.Reason = result.Reason
					verdict.Edge.AuditScore = result.Score
					gap := verdict.Edge.GateScore - result.Score
					below := result.Score < rejectBelow
					if below {
						rejected++
					}
					if below || gap >= gapThreshold {
						verdict.AuditDisagree = true
						verdict.Edge.AuditDisagree = true
						disagreed++
					}
					audited++
					gapBuckets[auditGapBucket(gap)]++
					verdicts[i] = verdict
					// Feed the audit-miss breaker (no-op while it is disabled).
					j.breaker.Observe(below, verdict.AuditDisagree)
					continue
				}
				verdicts[i] = types.JudgeVerdict{
					Edge:   judgeEdge(candidates[i].Edge, result.Score, result.Reason),
					Judged: true,
					Reason: result.Reason,
				}
				judged++
			}
		}(idx)
	}
	wg.Wait()

	j.addCounters(types.JudgeCounters{
		Calls:           calls,
		Judged:          judged,
		Failed:          failed,
		Direct:          direct,
		Sampled:         sampled,
		Proxied:         proxied,
		Audited:         audited,
		AuditRejected:   rejected,
		AuditDisagree:   disagreed,
		AuditSkipped:    auditSkipped,
		AuditGapBuckets: gapBuckets,
	})
	return verdicts
}

// directPass mirrors the gate's Q9 shortcut: a keep-band score above the
// threshold may skip the LLM call. The audit breaker disables the shortcut
// while it is open, and shadow mode disables it outright because calibration
// needs an LLM verdict for every candidate.
func (j *Judge) directPass(score float64) bool {
	return !j.gateCfg.ShadowModeEnabled() &&
		j.gateCfg.DirectPassEnabledOrDefault() &&
		j.breaker.AllowDirectPass() &&
		score >= j.gateCfg.DirectPassAboveOr()
}

// samplingRand derives a deterministic PRNG per batch. A run id is mixed into
// the seed so the same run samples identically; the seed config alone governs
// batches without a run id.
func (j *Judge) samplingRand(runID string, hasRun bool) *rand.Rand {
	seed := j.sampleSeed
	if hasRun {
		h := fnv.New64a()
		_, _ = h.Write([]byte(runID))
		seed ^= int64(h.Sum64())
	}
	return rand.New(rand.NewSource(seed))
}

// reserveBudget returns how many leading candidates may be judged and how many
// chat calls that costs. With a run id it consumes the run's remaining
// max_edges / max_calls_per_run and accumulates the spend; without one it
// applies the same caps per batch, which keeps the historical behavior.
//
// The reservation is conservative: a batch that later fails (model lookup or
// call error) still consumes run quota, so one bad run cannot retry forever.
func (j *Judge) reserveBudget(ctx context.Context, want int) (edges, calls int) {
	batchSize := j.cfg.BatchSizeOr()
	maxEdges := j.cfg.MaxEdgesOr()
	maxCalls := j.cfg.MaxCallsPerRunOr()

	runID, hasRun := types.JudgeRunIDFromContext(ctx)
	if !hasRun {
		edges = want
		if edges > maxEdges {
			edges = maxEdges
		}
		if capByCalls := maxCalls * batchSize; edges > capByCalls {
			edges = capByCalls
		}
		return edges, (edges + batchSize - 1) / batchSize
	}

	j.runMu.Lock()
	defer j.runMu.Unlock()
	state := j.runState(runID)
	remainingEdges := int64(maxEdges) - state.edges
	remainingCalls := int64(maxCalls) - state.calls
	edges = want
	if remainingEdges < int64(edges) {
		edges = int(remainingEdges)
	}
	if remainingCalls <= 0 {
		edges = 0
	} else if capByCalls := int(remainingCalls) * batchSize; edges > capByCalls {
		edges = capByCalls
	}
	if edges < 0 {
		edges = 0
	}
	calls = (edges + batchSize - 1) / batchSize

	state.edges += int64(edges)
	state.calls += int64(calls)
	state.lastUsed = j.now()
	return edges, calls
}

// runState returns the quota record for runID, pruning idle runs first. The
// caller must hold runMu.
func (j *Judge) runState(runID string) *judgeRunQuota {
	if state, ok := j.runs[runID]; ok {
		state.lastUsed = j.now()
		return state
	}
	if len(j.runs) >= judgeRunMaxRuns {
		now := j.now()
		for id, state := range j.runs {
			if now.Sub(state.lastUsed) > judgeRunTTL {
				delete(j.runs, id)
			}
		}
		if len(j.runs) >= judgeRunMaxRuns {
			var oldestID string
			var oldest time.Time
			for id, state := range j.runs {
				if oldestID == "" || state.lastUsed.Before(oldest) {
					oldestID, oldest = id, state.lastUsed
				}
			}
			delete(j.runs, oldestID)
		}
	}
	state := &judgeRunQuota{lastUsed: j.now()}
	j.runs[runID] = state
	return state
}

// chatModel resolves judge.model, or the workspace default chat model (Q8).
func (j *Judge) chatModel(ctx context.Context) (chat.Chat, error) {
	modelID := j.cfg.ModelOr()
	if modelID == "" {
		if _, ok := types.TenantIDFromContext(ctx); !ok {
			return nil, fmt.Errorf("judge: tenant missing from context")
		}
		models, err := j.models.ListModels(ctx)
		if err != nil {
			return nil, fmt.Errorf("judge: list models: %w", err)
		}
		picked := types.PickUtilityModel(models)
		if picked == nil {
			return nil, fmt.Errorf("judge: no active chat model in workspace")
		}
		modelID = picked.ID
	}
	model, err := j.models.GetChatModel(ctx, modelID)
	if err != nil {
		return nil, fmt.Errorf("judge: get chat model %q: %w", modelID, err)
	}
	return model, nil
}

type judgeResult struct {
	Score  float64
	Reason string
}

// judgeChunk issues one structured call for a batch of candidates.
func (j *Judge) judgeChunk(
	ctx context.Context, model chat.Chat, candidates []types.JudgeCandidate, idx []int,
) (map[int]judgeResult, error) {
	payload := make([]judgeInput, 0, len(idx))
	for _, i := range idx {
		payload = append(payload, buildJudgeInput(i, candidates[i].Edge))
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	thinking := false
	callCtx, cancel := context.WithTimeout(ctx, j.cfg.TimeoutOr())
	defer cancel()
	response, err := model.Chat(callCtx, []chat.Message{
		{Role: "system", Content: judgeSystemPrompt},
		{Role: "user", Content: string(body)},
	}, &chat.ChatOptions{
		Temperature:         0,
		MaxCompletionTokens: 128 * len(idx),
		Thinking:            &thinking,
	})
	if err != nil {
		return nil, fmt.Errorf("judge: chat: %w", err)
	}
	return parseJudgeReply(response.Content, idx)
}

// judgeInput is the per-candidate payload sent to the judge model.
type judgeInput struct {
	Index     int      `json:"index"`
	Source    string   `json:"source"`
	Target    string   `json:"target"`
	Relation  string   `json:"relation"`
	GateScore float64  `json:"gate_score"`
	Evidence  []string `json:"evidence,omitempty"`
}

func buildJudgeInput(index int, edge types.EdgeHypothesis) judgeInput {
	evidence := make([]string, 0, judgeMaxEvidence)
	for i, item := range edge.Evidence {
		if i >= judgeMaxEvidence {
			break
		}
		text := strings.TrimSpace(item.Text)
		if text == "" {
			continue
		}
		if r := []rune(text); len(r) > judgeEvidenceChars {
			text = string(r[:judgeEvidenceChars]) + "…"
		}
		evidence = append(evidence, text)
	}
	return judgeInput{
		Index:     index,
		Source:    edge.SourceSlug,
		Target:    edge.TargetSlug,
		Relation:  edge.RelationType,
		GateScore: edge.GateScore,
		Evidence:  evidence,
	}
}

const judgeSystemPrompt = `You review candidate links between wiki pages in a knowledge base.
For every input candidate decide whether the relation is genuinely supported by the evidence.
Judge only the semantic relation: topical overlap alone is not enough.
Reply with a JSON array only, one object per input, in this exact shape:
[{"index":0,"score":0.82,"reason":"short justification, at most 200 characters"}]
score is a number in [0,1]; use 0 when the relation is unsupported or contradicted.`

// parseJudgeReply decodes the structured reply. Any malformed reply fails the
// whole chunk: a wrong count, duplicated or out-of-range index, or a score
// outside [0,1].
func parseJudgeReply(content string, idx []int) (map[int]judgeResult, error) {
	type replyItem struct {
		Index  int     `json:"index"`
		Score  float64 `json:"score"`
		Reason string  `json:"reason"`
	}
	var items []replyItem
	if err := json.Unmarshal([]byte(stripCodeFence(content)), &items); err != nil {
		return nil, fmt.Errorf("judge: decode reply: %w", err)
	}
	if len(items) != len(idx) {
		return nil, fmt.Errorf("judge: got %d verdicts, want %d", len(items), len(idx))
	}
	allowed := make(map[int]struct{}, len(idx))
	for _, i := range idx {
		allowed[i] = struct{}{}
	}
	out := make(map[int]judgeResult, len(idx))
	for _, item := range items {
		if _, ok := allowed[item.Index]; !ok {
			return nil, fmt.Errorf("judge: unexpected index %d", item.Index)
		}
		if _, dup := out[item.Index]; dup {
			return nil, fmt.Errorf("judge: duplicate index %d", item.Index)
		}
		if item.Score < 0 || item.Score > 1 {
			return nil, fmt.Errorf("judge: score %v out of range at index %d", item.Score, item.Index)
		}
		reason := strings.TrimSpace(item.Reason)
		if r := []rune(reason); len(r) > judgeMaxReasonChars {
			reason = string(r[:judgeMaxReasonChars]) + "…"
		}
		out[item.Index] = judgeResult{Score: item.Score, Reason: reason}
	}
	return out, nil
}

func stripCodeFence(content string) string {
	text := strings.TrimSpace(content)
	if !strings.HasPrefix(text, "```") {
		return text
	}
	if idx := strings.Index(text, "\n"); idx >= 0 {
		text = text[idx+1:]
	}
	return strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(text), "```"))
}

func directVerdict(edge types.EdgeHypothesis, sampled bool) types.JudgeVerdict {
	edge.Score = edge.GateScore
	edge.JudgeSource = types.JudgeSourceGateDirect
	edge.NeedsAudit = true
	edge.Proxy = false
	return types.JudgeVerdict{Edge: edge, Direct: true, Sampled: sampled}
}

func proxyVerdict(edge types.EdgeHypothesis) types.JudgeVerdict {
	edge.Score = judgeProxyFactor * edge.GateScore
	edge.Proxy = true
	edge.NeedsAudit = false
	return types.JudgeVerdict{Edge: edge, Proxy: true}
}

func failedVerdict(edge types.EdgeHypothesis) types.JudgeVerdict {
	return types.JudgeVerdict{Edge: edge, Failed: true}
}

// auditFailedVerdict keeps the direct verdict flags but marks the audit call as
// failed, so the edge follows the existing Failed rule (never written).
func auditFailedVerdict(verdict types.JudgeVerdict) types.JudgeVerdict {
	verdict.Failed = true
	return verdict
}

// auditGapBucket classifies gate_score − audit_score for the observable
// distribution. Negative gaps mean the audit scored the edge higher.
func auditGapBucket(gap float64) string {
	switch {
	case gap < 0:
		return "judge_higher"
	case gap < 0.10:
		return "0.00-0.10"
	case gap < 0.20:
		return "0.10-0.20"
	case gap < 0.30:
		return "0.20-0.30"
	default:
		return ">=0.30"
	}
}

func judgeEdge(edge types.EdgeHypothesis, score float64, reason string) types.EdgeHypothesis {
	edge.Score = score
	edge.JudgeSource = types.JudgeSourceLLM
	edge.JudgeReason = reason
	edge.Proxy = false
	return edge
}

func sortByGateScore(idx []int, candidates []types.JudgeCandidate) {
	sort.SliceStable(idx, func(a, b int) bool {
		return candidates[idx[a]].Edge.GateScore > candidates[idx[b]].Edge.GateScore
	})
}

func chunkInts(items []int, size int) [][]int {
	if size <= 0 {
		size = 1
	}
	chunks := make([][]int, 0, (len(items)+size-1)/size)
	for start := 0; start < len(items); start += size {
		end := start + size
		if end > len(items) {
			end = len(items)
		}
		chunks = append(chunks, items[start:end])
	}
	return chunks
}

// Shadow sample verdict labels. keep/reject split on judge.audit_reject_below,
// the judge's own keep boundary, so the band rates can be read directly.
const (
	shadowVerdictKeep   = "keep"
	shadowVerdictReject = "reject"
	shadowVerdictFailed = "failed"
	shadowVerdictProxy  = "proxy"

	shadowSourceLLM    = types.JudgeSourceLLM
	shadowSourceFailed = "failed"
	shadowSourceProxy  = "proxy"
	shadowSourceNone   = "none"
)

// shadowBand restores a candidate's real gate band. Shadow drops reach the
// judge as borderline so no layer prunes them, which makes the explicit flag
// authoritative; every other band is already the gate's own.
func shadowBand(candidate types.JudgeCandidate) string {
	if candidate.ShadowDrop {
		return types.GateBandDrop
	}
	if candidate.Band == "" {
		return types.GateBandBypass
	}
	return candidate.Band
}

// recordShadow writes one paired (band, verdict) calibration sample per
// candidate as a structured log line and folds it into JudgeCounters.Shadow.
// Pairing a log line with the counters keeps the samples replayable while the
// API shows whether enough have accumulated.
func (j *Judge) recordShadow(
	ctx context.Context, candidates []types.JudgeCandidate, verdicts []types.JudgeVerdict,
) {
	runID, _ := types.JudgeRunIDFromContext(ctx)
	pass := j.cfg.AuditRejectBelowOr()
	delta := types.ShadowCounters{
		Bands:        make(map[string]types.ShadowBandCounters),
		JudgeSources: make(map[string]int64),
	}
	for i, candidate := range candidates {
		band := shadowBand(candidate)
		verdict := verdicts[i]
		judgeScore := verdict.Edge.Score
		judgeVerdict := shadowVerdictFailed
		source := shadowSourceNone
		stats := delta.Bands[band]
		stats.Candidates++
		switch {
		case verdict.Failed:
			stats.Failed++
			source = shadowSourceFailed
		case verdict.Proxy:
			// Only reachable when the judge itself is disabled.
			judgeVerdict = shadowVerdictProxy
			source = shadowSourceProxy
		case verdict.Judged:
			stats.Judged++
			source = shadowSourceLLM
			if judgeScore >= pass {
				stats.Accepted++
				judgeVerdict = shadowVerdictKeep
			} else {
				stats.Rejected++
				judgeVerdict = shadowVerdictReject
			}
		}
		delta.Bands[band] = stats
		delta.JudgeSources[source]++
		delta.Samples++

		logger.Infof(logger.WithFields(ctx, logrus.Fields{
			"shadow":            true,
			"run_id":            runID,
			"knowledge_base_id": candidate.KnowledgeBaseID,
			"source_slug":       candidate.Edge.SourceSlug,
			"target_slug":       candidate.Edge.TargetSlug,
			"relation_type":     candidate.Edge.RelationType,
			"gate_score":        candidate.Edge.GateScore,
			"band":              band,
			"judge_score":       judgeScore,
			"judge_verdict":     judgeVerdict,
			"judge_source":      source,
		}), "[decider] shadow_sample")
	}
	j.addShadow(delta)
}

// addShadow folds one batch of calibration samples into the cumulative
// counters. It shares counterMu with addCounters so Status never observes a
// partial write.
func (j *Judge) addShadow(delta types.ShadowCounters) {
	if delta.Samples == 0 {
		return
	}
	j.counterMu.Lock()
	defer j.counterMu.Unlock()
	if j.counters.Shadow == nil {
		j.counters.Shadow = &types.ShadowCounters{
			Bands:        make(map[string]types.ShadowBandCounters),
			JudgeSources: make(map[string]int64),
		}
	}
	shadow := j.counters.Shadow
	shadow.Samples += delta.Samples
	for band, stats := range delta.Bands {
		total := shadow.Bands[band]
		total.Candidates += stats.Candidates
		total.Judged += stats.Judged
		total.Accepted += stats.Accepted
		total.Rejected += stats.Rejected
		total.Failed += stats.Failed
		shadow.Bands[band] = total
	}
	for source, count := range delta.JudgeSources {
		shadow.JudgeSources[source] += count
	}
}

func (j *Judge) addCounters(delta types.JudgeCounters) {
	j.counterMu.Lock()
	j.counters.Calls += delta.Calls
	j.counters.Judged += delta.Judged
	j.counters.Failed += delta.Failed
	j.counters.Direct += delta.Direct
	j.counters.Sampled += delta.Sampled
	j.counters.Proxied += delta.Proxied
	j.counters.Audited += delta.Audited
	j.counters.AuditRejected += delta.AuditRejected
	j.counters.AuditDisagree += delta.AuditDisagree
	j.counters.AuditSkipped += delta.AuditSkipped
	for bucket, count := range delta.AuditGapBuckets {
		if j.counters.AuditGapBuckets == nil {
			j.counters.AuditGapBuckets = make(map[string]int64)
		}
		j.counters.AuditGapBuckets[bucket] += count
	}
	j.counterMu.Unlock()
}

// ensure the interface stays satisfied without importing it at call sites.
var _ interfaces.KnowledgeJudge = (*Judge)(nil)
