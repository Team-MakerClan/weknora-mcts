package decider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
)

// scriptedJudgeChat answers a judge request with one verdict per input.
type scriptedJudgeChat struct {
	mu      sync.Mutex
	calls   int
	inputs  [][]judgeInput
	scoreFn func(judgeInput) float64
	raw     string
	err     error
	delay   time.Duration
}

func (s *scriptedJudgeChat) Chat(
	ctx context.Context, messages []chat.Message, _ *chat.ChatOptions,
) (*types.ChatResponse, error) {
	s.mu.Lock()
	s.calls++
	var inputs []judgeInput
	if err := json.Unmarshal([]byte(messages[len(messages)-1].Content), &inputs); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	s.inputs = append(s.inputs, inputs)
	raw, err, delay := s.raw, s.err, s.delay
	scoreFn := s.scoreFn
	s.mu.Unlock()

	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err != nil {
		return nil, err
	}
	if raw != "" {
		return &types.ChatResponse{Content: raw}, nil
	}
	items := make([]map[string]any, len(inputs))
	for i, input := range inputs {
		score := 0.8
		if scoreFn != nil {
			score = scoreFn(input)
		}
		items[i] = map[string]any{"index": input.Index, "score": score, "reason": "ok"}
	}
	payload, err := json.Marshal(items)
	if err != nil {
		return nil, err
	}
	return &types.ChatResponse{Content: string(payload)}, nil
}

func (s *scriptedJudgeChat) ChatStream(
	context.Context, []chat.Message, *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	return nil, errors.New("not used")
}

func (s *scriptedJudgeChat) GetModelName() string { return "scripted-judge" }

func (s *scriptedJudgeChat) GetModelID() string { return "judge-1" }

func (s *scriptedJudgeChat) snapshot() (int, [][]judgeInput) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls, append([][]judgeInput(nil), s.inputs...)
}

func newTestJudge(
	t *testing.T, judgeCfg *config.MCTSJudgeConfig, gateCfg *config.MCTSGateConfig,
) (*Judge, *fakeModelService, *scriptedJudgeChat) {
	t.Helper()
	model := &scriptedJudgeChat{}
	svc := &fakeModelService{models: []*types.Model{utilityModel()}, chatModel: model}
	cfg := &config.Config{MCTS: &config.MCTSConfig{Gate: gateCfg, Judge: judgeCfg}}
	return NewJudge(cfg, svc), svc, model
}

func sampleRatio(v float64) *float64 { return &v }

func judgeCandidate(source string, gateScore float64, band string) types.JudgeCandidate {
	return types.JudgeCandidate{
		Edge: types.EdgeHypothesis{
			SourceSlug:   source,
			TargetSlug:   "target-" + source,
			RelationType: "related_to",
			GateScore:    gateScore,
		},
		Band: band,
	}
}

func TestJudgeRejectsGateDropped(t *testing.T) {
	judge, _, model := newTestJudge(t, &config.MCTSJudgeConfig{}, &config.MCTSGateConfig{})
	verdicts := judge.JudgeBatch(translatorCtx(), []types.JudgeCandidate{
		judgeCandidate("dropped", 0.10, types.GateBandDrop),
		judgeCandidate("kept", 0.70, types.GateBandKeep),
	})
	if verdicts[0].Judged || verdicts[0].Proxy || verdicts[0].Failed {
		t.Fatalf("dropped verdict = %+v, want untouched", verdicts[0])
	}
	if verdicts[0].Edge.Score != 0 {
		t.Fatalf("dropped edge score = %v, want 0 (gate must not accept)", verdicts[0].Edge.Score)
	}
	if !verdicts[1].Judged || verdicts[1].Edge.Score != 0.8 {
		t.Fatalf("kept verdict = %+v, want judged score 0.8", verdicts[1])
	}
	calls, inputs := model.snapshot()
	if calls != 1 || len(inputs[0]) != 1 || inputs[0][0].Source != "kept" {
		t.Fatalf("judge payload = %+v, want only the kept candidate", inputs)
	}
	if verdicts[1].Edge.JudgeSource != types.JudgeSourceLLM {
		t.Fatalf("judge_source = %q, want llm", verdicts[1].Edge.JudgeSource)
	}
	if verdicts[1].Edge.GateScore != 0.70 || verdicts[1].Edge.Score != 0.8 {
		t.Fatalf("gate_score/score = %v/%v, want them stored separately", verdicts[1].Edge.GateScore, verdicts[1].Edge.Score)
	}
}

func TestJudgeOrdersKeepBeforeBorderline(t *testing.T) {
	judge, _, model := newTestJudge(t, &config.MCTSJudgeConfig{}, &config.MCTSGateConfig{})
	judge.JudgeBatch(translatorCtx(), []types.JudgeCandidate{
		judgeCandidate("border-high", 0.45, types.GateBandBorderline),
		judgeCandidate("keep-low", 0.60, types.GateBandKeep),
		judgeCandidate("keep-high", 0.80, types.GateBandKeep),
	})
	_, inputs := model.snapshot()
	got := []string{inputs[0][0].Source, inputs[0][1].Source, inputs[0][2].Source}
	want := []string{"keep-high", "keep-low", "border-high"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("judge order = %v, want %v (keep desc, borderline tail)", got, want)
		}
	}
}

func TestJudgeQuotaExhaustionUsesProxy(t *testing.T) {
	judge, _, model := newTestJudge(t, &config.MCTSJudgeConfig{
		MaxCallsPerRun: 1,
		BatchSize:      2,
	}, &config.MCTSGateConfig{})

	candidates := []types.JudgeCandidate{
		judgeCandidate("a", 0.80, types.GateBandKeep),
		judgeCandidate("b", 0.70, types.GateBandKeep),
		judgeCandidate("c", 0.60, types.GateBandKeep),
		judgeCandidate("d", 0.50, types.GateBandKeep),
	}
	verdicts := judge.JudgeBatch(translatorCtx(), candidates)

	judged := 0
	for _, v := range verdicts {
		if v.Judged {
			judged++
			continue
		}
		if !v.Proxy || !v.Edge.Proxy {
			t.Fatalf("verdict = %+v, want a proxy value when the quota is exhausted", v)
		}
		if want := judgeProxyFactor * v.Edge.GateScore; v.Edge.Score != want {
			t.Fatalf("proxy score = %v, want %v", v.Edge.Score, want)
		}
	}
	if judged != 2 {
		t.Fatalf("judged = %d, want 2 (one call × batch_size)", judged)
	}
	if calls, _ := model.snapshot(); calls != 1 {
		t.Fatalf("chat calls = %d, want 1", calls)
	}
	counters := judge.Status(context.Background())
	if counters.Judged != 2 || counters.Proxied != 2 || counters.Calls != 1 {
		t.Fatalf("counters = %+v, want judged=2 proxied=2 calls=1", counters)
	}
}

func TestJudgeDirectPassAndSampling(t *testing.T) {
	judge, _, model := newTestJudge(t, &config.MCTSJudgeConfig{}, &config.MCTSGateConfig{
		DirectPassSampleRatio: sampleRatio(1.0),
	})
	model.scoreFn = func(judgeInput) float64 { return 0.85 }
	verdicts := judge.JudgeBatch(translatorCtx(), []types.JudgeCandidate{
		judgeCandidate("direct", 0.95, types.GateBandKeep),
	})
	v := verdicts[0]
	if !v.Direct || !v.Sampled || !v.Edge.NeedsAudit {
		t.Fatalf("verdict = %+v, want direct + sampled + needs_audit", v)
	}
	if v.Edge.Score != 0.95 || v.Edge.JudgeSource != types.JudgeSourceGateDirect {
		t.Fatalf("edge = %+v, want gate score with judge_source=gate_direct", v.Edge)
	}
	// Sampling triggers the audit re-judge, so one call is expected. The audit
	// never replaces the direct score.
	if calls, _ := model.snapshot(); calls != 1 {
		t.Fatalf("chat calls = %d, want 1 audit call", calls)
	}
	if !v.Audited || v.AuditScore != 0.85 || v.AuditDisagree || v.Edge.AuditDisagree {
		t.Fatalf("verdict = %+v, want audited at 0.85 without disagreement", v)
	}
	counters := judge.Status(context.Background())
	if counters.Direct != 1 || counters.Sampled != 1 || counters.Audited != 1 {
		t.Fatalf("counters = %+v, want direct=1 sampled=1 audited=1", counters)
	}
	if counters.Judged != 0 || counters.AuditDisagree != 0 {
		t.Fatalf("counters = %+v, want judged=0 disagree=0", counters)
	}

	noSample, _, noModel := newTestJudge(t, &config.MCTSJudgeConfig{}, &config.MCTSGateConfig{
		DirectPassSampleRatio: sampleRatio(0),
	})
	if v := noSample.JudgeBatch(translatorCtx(), []types.JudgeCandidate{
		judgeCandidate("direct", 0.95, types.GateBandKeep),
	})[0]; !v.Direct || v.Sampled || v.Audited {
		t.Fatalf("verdict = %+v, want direct without sampling or audit", v)
	}
	if calls, _ := noModel.snapshot(); calls != 0 {
		t.Fatalf("chat calls = %d, want 0 without sampling", calls)
	}
}

func TestJudgeDirectPassDisabledJudgesAll(t *testing.T) {
	off := false
	judge, _, model := newTestJudge(t, &config.MCTSJudgeConfig{}, &config.MCTSGateConfig{
		DirectPassEnabled: &off,
	})
	v := judge.JudgeBatch(translatorCtx(), []types.JudgeCandidate{
		judgeCandidate("high", 0.98, types.GateBandKeep),
	})[0]
	if !v.Judged || v.Direct {
		t.Fatalf("verdict = %+v, want every keep candidate judged by the LLM", v)
	}
	if calls, _ := model.snapshot(); calls != 1 {
		t.Fatalf("chat calls = %d, want 1", calls)
	}
	// direct_pass_enabled=false must never report a direct or sampled edge.
	if counters := judge.Status(context.Background()); counters.Direct != 0 || counters.Sampled != 0 || counters.Judged != 1 {
		t.Fatalf("counters = %+v, want direct=0 sampled=0 judged=1", counters)
	}
}

func TestJudgeParseFailureMarksFailed(t *testing.T) {
	judge, _, model := newTestJudge(t, &config.MCTSJudgeConfig{}, &config.MCTSGateConfig{})
	model.raw = "sorry, I cannot do that"
	verdicts := judge.JudgeBatch(translatorCtx(), []types.JudgeCandidate{
		judgeCandidate("a", 0.70, types.GateBandKeep),
		judgeCandidate("b", 0.60, types.GateBandKeep),
	})
	for _, v := range verdicts {
		if !v.Failed || v.Judged {
			t.Fatalf("verdict = %+v, want failed and unjudged", v)
		}
		if v.Edge.Score != 0 || v.Edge.JudgeSource != "" {
			t.Fatalf("edge = %+v, want no score (never written)", v.Edge)
		}
	}
	if counters := judge.Status(context.Background()); counters.Failed != 2 || counters.Judged != 0 {
		t.Fatalf("counters = %+v, want failed=2 judged=0", counters)
	}
}

func TestJudgeModelResolution(t *testing.T) {
	judge, svc, _ := newTestJudge(t, &config.MCTSJudgeConfig{}, &config.MCTSGateConfig{})
	judge.JudgeBatch(translatorCtx(), []types.JudgeCandidate{
		judgeCandidate("a", 0.70, types.GateBandKeep),
	})
	if resolved := svc.resolved(); len(resolved) != 1 || resolved[0] != "utility-1" {
		t.Fatalf("resolved model = %v, want the workspace Utility model", resolved)
	}

	explicit, svc, _ := newTestJudge(t, &config.MCTSJudgeConfig{Model: "judge-explicit"}, &config.MCTSGateConfig{})
	explicit.JudgeBatch(translatorCtx(), []types.JudgeCandidate{
		judgeCandidate("a", 0.70, types.GateBandKeep),
	})
	if resolved := svc.resolved(); len(resolved) != 1 || resolved[0] != "judge-explicit" {
		t.Fatalf("resolved model = %v, want judge-explicit", resolved)
	}
}

func TestJudgeWithoutTenantFailsCandidates(t *testing.T) {
	judge, _, _ := newTestJudge(t, &config.MCTSJudgeConfig{}, &config.MCTSGateConfig{})
	verdicts := judge.JudgeBatch(context.Background(), []types.JudgeCandidate{
		judgeCandidate("a", 0.70, types.GateBandKeep),
	})
	if !verdicts[0].Failed {
		t.Fatalf("verdict = %+v, want failed without a tenant context", verdicts[0])
	}
	if counters := judge.Status(context.Background()); counters.Failed != 1 {
		t.Fatalf("failed = %d, want 1", counters.Failed)
	}
}

func TestJudgeBypassCapApplies(t *testing.T) {
	judge, _, model := newTestJudge(t, &config.MCTSJudgeConfig{BypassMaxEdges: 2}, &config.MCTSGateConfig{})
	verdicts := judge.JudgeBatch(translatorCtx(), []types.JudgeCandidate{
		judgeCandidate("a", 0, types.GateBandBypass),
		judgeCandidate("b", 0, types.GateBandBypass),
		judgeCandidate("c", 0, types.GateBandBypass),
	})
	judged := 0
	for _, v := range verdicts {
		if v.Judged {
			judged++
		} else if !v.Proxy {
			t.Fatalf("verdict = %+v, want proxy beyond bypass_max_edges", v)
		}
	}
	if judged != 2 {
		t.Fatalf("judged = %d, want 2", judged)
	}
	if calls, _ := model.snapshot(); calls != 1 {
		t.Fatalf("chat calls = %d, want 1", calls)
	}
	// The truncated bypass tail is proxied, never judged or direct.
	if counters := judge.Status(context.Background()); counters.Proxied != 1 || counters.Direct != 0 {
		t.Fatalf("counters = %+v, want proxied=1 direct=0", counters)
	}
}

func TestJudgeCallTimeoutMarksFailed(t *testing.T) {
	judge, _, model := newTestJudge(t, &config.MCTSJudgeConfig{
		Timeout: 30 * time.Millisecond,
	}, &config.MCTSGateConfig{})
	model.delay = 500 * time.Millisecond

	started := time.Now()
	verdicts := judge.JudgeBatch(translatorCtx(), []types.JudgeCandidate{
		judgeCandidate("a", 0.70, types.GateBandKeep),
	})
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("JudgeBatch blocked for %s, want the per-call timeout", elapsed)
	}
	if !verdicts[0].Failed {
		t.Fatalf("verdict = %+v, want failed after the timeout", verdicts[0])
	}
	if counters := judge.Status(context.Background()); counters.Failed != 1 || counters.Calls != 1 {
		t.Fatalf("counters = %+v, want failed=1 calls=1", counters)
	}
}

func TestJudgeRunQuotaAccumulatesAcrossBatches(t *testing.T) {
	judge, _, model := newTestJudge(t, &config.MCTSJudgeConfig{
		MaxCallsPerRun: 1,
		BatchSize:      2,
	}, &config.MCTSGateConfig{})
	ctx := types.WithJudgeRunID(translatorCtx(), "run-1")

	first := judge.JudgeBatch(ctx, []types.JudgeCandidate{
		judgeCandidate("a", 0.80, types.GateBandKeep),
		judgeCandidate("b", 0.70, types.GateBandKeep),
		judgeCandidate("c", 0.60, types.GateBandKeep),
	})
	judged, proxied := countVerdicts(first)
	if judged != 2 || proxied != 1 {
		t.Fatalf("first batch judged/proxied = %d/%d, want 2/1", judged, proxied)
	}

	second := judge.JudgeBatch(ctx, []types.JudgeCandidate{
		judgeCandidate("d", 0.80, types.GateBandKeep),
		judgeCandidate("e", 0.70, types.GateBandKeep),
	})
	judged, proxied = countVerdicts(second)
	if judged != 0 || proxied != 2 {
		t.Fatalf("second batch judged/proxied = %d/%d, want 0/2 (run quota spent)", judged, proxied)
	}
	if calls, _ := model.snapshot(); calls != 1 {
		t.Fatalf("chat calls = %d, want 1 across the whole run", calls)
	}

	// A different run id gets a fresh budget.
	other := judge.JudgeBatch(
		types.WithJudgeRunID(translatorCtx(), "run-2"),
		[]types.JudgeCandidate{judgeCandidate("f", 0.80, types.GateBandKeep)},
	)
	if judged, _ := countVerdicts(other); judged != 1 {
		t.Fatalf("new run judged = %d, want 1", judged)
	}
	if counters := judge.Status(context.Background()); counters.Proxied != 3 {
		t.Fatalf("proxied = %d, want 3", counters.Proxied)
	}
}

func TestJudgeWithoutRunIDKeepsPerBatchQuota(t *testing.T) {
	judge, _, model := newTestJudge(t, &config.MCTSJudgeConfig{
		MaxCallsPerRun: 1,
		BatchSize:      2,
	}, &config.MCTSGateConfig{})

	for i := 0; i < 2; i++ {
		verdicts := judge.JudgeBatch(translatorCtx(), []types.JudgeCandidate{
			judgeCandidate(fmt.Sprintf("a%d", i), 0.80, types.GateBandKeep),
			judgeCandidate(fmt.Sprintf("b%d", i), 0.70, types.GateBandKeep),
		})
		if judged, proxied := countVerdicts(verdicts); judged != 2 || proxied != 0 {
			t.Fatalf("batch %d judged/proxied = %d/%d, want 2/0", i, judged, proxied)
		}
	}
	if calls, _ := model.snapshot(); calls != 2 {
		t.Fatalf("chat calls = %d, want 2 (quota resets per batch without a run id)", calls)
	}
}

func TestJudgeSamplingReproducibleWithSeed(t *testing.T) {
	gateCfg := &config.MCTSGateConfig{DirectPassSampleRatio: sampleRatio(0.5)}
	sample := func(seed int64) []bool {
		judge, _, _ := newTestJudge(t, &config.MCTSJudgeConfig{SampleSeed: seed}, gateCfg)
		candidates := make([]types.JudgeCandidate, 32)
		for i := range candidates {
			candidates[i] = judgeCandidate(fmt.Sprintf("c%d", i), 0.95, types.GateBandKeep)
		}
		verdicts := judge.JudgeBatch(translatorCtx(), candidates)
		out := make([]bool, len(verdicts))
		for i, v := range verdicts {
			out[i] = v.Sampled
		}
		return out
	}

	first, second, other := sample(7), sample(7), sample(8)
	if !slices.Equal(first, second) {
		t.Fatalf("same seed sampled differently:\n%v\n%v", first, second)
	}
	if slices.Equal(first, other) {
		t.Fatal("different seeds produced identical samples; seed is not honoured")
	}
	if !slices.Contains(first, true) {
		t.Fatal("no direct pass was sampled at ratio 0.5")
	}
}

func TestJudgeCountersAcrossBands(t *testing.T) {
	judge, _, _ := newTestJudge(t, &config.MCTSJudgeConfig{}, &config.MCTSGateConfig{
		DirectPassSampleRatio: sampleRatio(0),
	})
	verdicts := judge.JudgeBatch(translatorCtx(), []types.JudgeCandidate{
		judgeCandidate("drop1", 0.10, types.GateBandDrop),
		judgeCandidate("drop2", 0.20, types.GateBandDrop),
		judgeCandidate("direct", 0.95, types.GateBandKeep),
		judgeCandidate("judged", 0.70, types.GateBandKeep),
		judgeCandidate("border", 0.50, types.GateBandBorderline),
		judgeCandidate("bypass", 0, types.GateBandBypass),
	})
	judged, proxied := countVerdicts(verdicts)
	counters := judge.Status(context.Background())
	if counters.Direct != 1 || counters.Sampled != 0 {
		t.Fatalf("direct/sampled = %d/%d, want 1/0", counters.Direct, counters.Sampled)
	}
	if judged != 3 || counters.Judged != 3 {
		t.Fatalf("judged = %d/%d, want 3", judged, counters.Judged)
	}
	if proxied != 0 || counters.Proxied != 0 {
		t.Fatalf("proxied = %d/%d, want 0", proxied, counters.Proxied)
	}
	if counters.Failed != 0 || counters.Calls != 1 {
		t.Fatalf("failed/calls = %d/%d, want 0/1", counters.Failed, counters.Calls)
	}
	if verdicts[0].Judged || verdicts[1].Judged {
		t.Fatal("drop candidates must never be judged")
	}
}

func TestJudgeCountersQuotaWithDirectPass(t *testing.T) {
	judge, _, _ := newTestJudge(t, &config.MCTSJudgeConfig{
		MaxCallsPerRun: 1,
		BatchSize:      2,
	}, &config.MCTSGateConfig{DirectPassSampleRatio: sampleRatio(0)})
	ctx := types.WithJudgeRunID(translatorCtx(), "run-mixed")

	verdicts := judge.JudgeBatch(ctx, []types.JudgeCandidate{
		judgeCandidate("direct", 0.95, types.GateBandKeep),
		judgeCandidate("a", 0.80, types.GateBandKeep),
		judgeCandidate("b", 0.70, types.GateBandKeep),
		judgeCandidate("c", 0.60, types.GateBandKeep),
	})
	judged, proxied := countVerdicts(verdicts)
	if judged != 2 || proxied != 1 {
		t.Fatalf("judged/proxied = %d/%d, want 2/1", judged, proxied)
	}
	counters := judge.Status(context.Background())
	if counters.Direct != 1 || counters.Judged != 2 || counters.Proxied != 1 {
		t.Fatalf("counters = %+v, want direct=1 judged=2 proxied=1 (direct does not consume quota)", counters)
	}
}

func countVerdicts(verdicts []types.JudgeVerdict) (judged, proxied int) {
	for _, verdict := range verdicts {
		if verdict.Judged {
			judged++
		}
		if verdict.Proxy {
			proxied++
		}
	}
	return judged, proxied
}

func TestJudgeAuditDisagreementMarksEdge(t *testing.T) {
	judge, _, model := newTestJudge(t, &config.MCTSJudgeConfig{}, &config.MCTSGateConfig{
		DirectPassSampleRatio: sampleRatio(1.0),
	})
	model.scoreFn = func(in judgeInput) float64 {
		switch in.Source {
		case "rejected":
			return 0.10
		case "lower":
			return 0.60
		default:
			return 0.90
		}
	}
	verdicts := judge.JudgeBatch(translatorCtx(), []types.JudgeCandidate{
		judgeCandidate("rejected", 0.95, types.GateBandKeep),
		judgeCandidate("lower", 0.95, types.GateBandKeep),
		judgeCandidate("agree", 0.95, types.GateBandKeep),
	})
	bySource := make(map[string]types.JudgeVerdict, len(verdicts))
	for _, v := range verdicts {
		bySource[v.Edge.SourceSlug] = v
	}
	for source, wantAudit := range map[string]float64{"rejected": 0.10, "lower": 0.60, "agree": 0.90} {
		v := bySource[source]
		if !v.Audited || v.AuditScore != wantAudit {
			t.Fatalf("%s verdict = %+v, want audited at %v", source, v, wantAudit)
		}
		// Record-only: the edge keeps the gate score and the gate_direct source.
		if v.Edge.Score != 0.95 || v.Edge.JudgeSource != types.JudgeSourceGateDirect {
			t.Fatalf("%s edge = %+v, want unchanged gate_direct score", source, v.Edge)
		}
	}
	if !bySource["rejected"].AuditDisagree || !bySource["rejected"].Edge.AuditDisagree {
		t.Fatal("a direct keep judged reject must carry AuditDisagree")
	}
	if !bySource["lower"].AuditDisagree {
		t.Fatal("a direct pass scored 0.35 lower must carry AuditDisagree")
	}
	if bySource["agree"].AuditDisagree {
		t.Fatal("a direct pass scored 0.05 lower must agree")
	}
	counters := judge.Status(context.Background())
	if counters.Audited != 3 || counters.AuditRejected != 1 || counters.AuditDisagree != 2 {
		t.Fatalf("counters = %+v, want audited=3 rejected=1 disagree=2", counters)
	}
	if counters.Direct != 3 || counters.Sampled != 3 || counters.Judged != 0 || counters.Calls != 1 {
		t.Fatalf("counters = %+v, want direct=3 sampled=3 judged=0 calls=1", counters)
	}
	if got := counters.AuditGapBuckets[">=0.30"]; got != 2 {
		t.Fatalf("bucket >=0.30 = %d, want 2 (%+v)", got, counters.AuditGapBuckets)
	}
	if got := counters.AuditGapBuckets["0.00-0.10"]; got != 1 {
		t.Fatalf("bucket 0.00-0.10 = %d, want 1 (%+v)", got, counters.AuditGapBuckets)
	}
}

func TestJudgeAuditConsumesRunQuota(t *testing.T) {
	judge, _, model := newTestJudge(t, &config.MCTSJudgeConfig{
		MaxCallsPerRun: 1,
		BatchSize:      2,
	}, &config.MCTSGateConfig{DirectPassSampleRatio: sampleRatio(1.0)})
	ctx := types.WithJudgeRunID(translatorCtx(), "run-audit")

	verdicts := judge.JudgeBatch(ctx, []types.JudgeCandidate{
		judgeCandidate("direct", 0.95, types.GateBandKeep),
		judgeCandidate("a", 0.80, types.GateBandKeep),
		judgeCandidate("b", 0.70, types.GateBandKeep),
	})
	if judged, proxied := countVerdicts(verdicts); judged != 2 || proxied != 0 {
		t.Fatalf("judged/proxied = %d/%d, want 2/0", judged, proxied)
	}
	// Audits are appended last, so the exhausted budget skips the audit while
	// the direct edge itself stays valid.
	if v := verdicts[0]; !v.Direct || !v.Sampled || v.Audited || v.Failed {
		t.Fatalf("direct verdict = %+v, want sampled, unaudited and not failed", v)
	}
	counters := judge.Status(context.Background())
	if counters.Audited != 0 || counters.AuditSkipped != 1 || counters.Proxied != 0 {
		t.Fatalf("counters = %+v, want audited=0 skipped=1 proxied=0", counters)
	}
	if calls, _ := model.snapshot(); calls != 1 {
		t.Fatalf("chat calls = %d, want 1", calls)
	}

	// The run quota already covers the audit, so a later batch cannot audit.
	second := judge.JudgeBatch(ctx, []types.JudgeCandidate{
		judgeCandidate("direct2", 0.96, types.GateBandKeep),
	})
	if v := second[0]; !v.Sampled || v.Audited || v.Failed {
		t.Fatalf("second direct verdict = %+v, want sampled but unaudited", v)
	}
	if counters := judge.Status(context.Background()); counters.AuditSkipped != 2 {
		t.Fatalf("counters = %+v, want skipped=2 across the run", counters)
	}
	if calls, _ := model.snapshot(); calls != 1 {
		t.Fatalf("chat calls = %d, want the run budget to stay at 1", calls)
	}
}

func TestJudgeAuditFailureUsesFailed(t *testing.T) {
	judge, _, model := newTestJudge(t, &config.MCTSJudgeConfig{}, &config.MCTSGateConfig{
		DirectPassSampleRatio: sampleRatio(1.0),
	})
	model.err = errors.New("boom")
	v := judge.JudgeBatch(translatorCtx(), []types.JudgeCandidate{
		judgeCandidate("direct", 0.95, types.GateBandKeep),
	})[0]
	if !v.Failed || !v.Direct || !v.Sampled || v.Audited {
		t.Fatalf("verdict = %+v, want failed direct+sampled without an audit", v)
	}
	counters := judge.Status(context.Background())
	if counters.Failed != 1 || counters.Audited != 0 || counters.AuditDisagree != 0 || counters.Sampled != 1 {
		t.Fatalf("counters = %+v, want failed=1 audited=0 disagree=0 sampled=1", counters)
	}
}

func TestJudgeDisabledProxiesEverything(t *testing.T) {
	off := false
	judge, _, model := newTestJudge(t, &config.MCTSJudgeConfig{Enabled: &off}, &config.MCTSGateConfig{})
	verdicts := judge.JudgeBatch(translatorCtx(), []types.JudgeCandidate{
		judgeCandidate("a", 0.90, types.GateBandKeep),
	})
	if !verdicts[0].Proxy || verdicts[0].Judged {
		t.Fatalf("verdict = %+v, want proxy when the judge is disabled", verdicts[0])
	}
	if calls, _ := model.snapshot(); calls != 0 {
		t.Fatalf("chat calls = %d, want 0", calls)
	}
}
