package decider

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
)

// shadowDropCandidate mimics what the gate emits in shadow mode: the real band
// was drop, but the candidate is forwarded as borderline with ShadowDrop set.
func shadowDropCandidate(source string, gateScore float64) types.JudgeCandidate {
	candidate := judgeCandidate(source, gateScore, types.GateBandBorderline)
	candidate.ShadowDrop = true
	candidate.KnowledgeBaseID = "kb-shadow"
	return candidate
}

func TestShadowModeOffPrunesDropCandidates(t *testing.T) {
	m := newTestManager(t, &fakeSidecar{}, nil)
	if err := m.Boot(context.Background()); err != nil {
		t.Fatalf("Boot() error = %v", err)
	}
	scores, err := m.ScoreBatch(context.Background(), []types.DeciderRequest{
		{ID: "a", Query: "tag-drop", Candidate: "candidate", RelationType: "related_to"},
	})
	if err != nil {
		t.Fatalf("ScoreBatch() error = %v", err)
	}
	if scores[0].Band != types.GateBandDrop || scores[0].ShadowDrop {
		t.Fatalf("score = %+v, want an untouched drop band", scores[0])
	}
	if bands := m.Status(context.Background()).Counters.Bands; bands[types.GateBandDrop] != 1 {
		t.Fatalf("bands = %v, want one drop counted", bands)
	}
}

func TestShadowModeForwardsDropCandidates(t *testing.T) {
	m := newTestManager(t, &fakeSidecar{}, func(cfg *config.Config) {
		cfg.MCTS.Gate.ShadowMode = true
	})
	if err := m.Boot(context.Background()); err != nil {
		t.Fatalf("Boot() error = %v", err)
	}
	scores, err := m.ScoreBatch(context.Background(), []types.DeciderRequest{
		{ID: "a", Query: "tag-drop", Candidate: "candidate", RelationType: "related_to"},
		{ID: "b", Query: "tag-keep", Candidate: "candidate", RelationType: "related_to"},
	})
	if err != nil {
		t.Fatalf("ScoreBatch() error = %v", err)
	}
	if scores[0].Band != types.GateBandBorderline || !scores[0].ShadowDrop {
		t.Fatalf("drop score = %+v, want borderline with shadow_drop so nothing prunes it", scores[0])
	}
	if scores[0].DirectPass || scores[0].NeedsAudit {
		t.Fatalf("drop score = %+v, want no direct pass in shadow mode", scores[0])
	}
	// The band counter keeps the gate's own view.
	if bands := m.Status(context.Background()).Counters.Bands; bands[types.GateBandDrop] != 1 {
		t.Fatalf("bands = %v, want the real drop band counted", bands)
	}
	// Q9 is off even for a would-be direct pass.
	if m.gate.directPass(0.99) {
		t.Fatal("shadow mode must disable the direct-pass shortcut")
	}
}

func TestShadowModeJudgesEveryCandidateWithoutQuotaOrDirectPass(t *testing.T) {
	judge, _, model := newTestJudge(t, &config.MCTSJudgeConfig{
		MaxCallsPerRun: 1,
		BatchSize:      2,
	}, &config.MCTSGateConfig{
		ShadowMode:            true,
		DirectPassSampleRatio: sampleRatio(1.0),
	})
	model.scoreFn = func(in judgeInput) float64 {
		if in.Source == "drop-hit" {
			return 0.8
		}
		return 0.2
	}

	verdicts := judge.JudgeBatch(translatorCtx(), []types.JudgeCandidate{
		shadowDropCandidate("drop-hit", 0.10),
		shadowDropCandidate("drop-miss", 0.20),
		judgeCandidate("keep-high", 0.95, types.GateBandKeep),
		judgeCandidate("bypass", 0, types.GateBandBypass),
	})
	for i, verdict := range verdicts {
		if !verdict.Judged || verdict.Direct || verdict.Proxy || verdict.Failed {
			t.Fatalf("candidate %d verdict = %+v, want an LLM judgment", i, verdict)
		}
	}
	// The run quota (1 call × 2 edges) would normally proxy two of these.
	if calls, _ := model.snapshot(); calls != 2 {
		t.Fatalf("chat calls = %d, want 2 (quota must not prune shadow samples)", calls)
	}
	counters := judge.Status(context.Background())
	if counters.Judged != 4 || counters.Proxied != 0 || counters.Direct != 0 || counters.Sampled != 0 {
		t.Fatalf("counters = %+v, want judged=4 proxied=0 direct=0 sampled=0", counters)
	}
}

func TestShadowModeCountersByBand(t *testing.T) {
	judge, _, model := newTestJudge(t, &config.MCTSJudgeConfig{}, &config.MCTSGateConfig{
		ShadowMode: true,
	})
	scores := map[string]float64{
		"drop-pass": 0.80,
		"drop-miss": 0.10,
		"keep-pass": 0.90,
		"keep-miss": 0.20,
		"brd-pass":  0.50,
	}
	model.scoreFn = func(in judgeInput) float64 { return scores[in.Source] }

	judge.JudgeBatch(translatorCtx(), []types.JudgeCandidate{
		shadowDropCandidate("drop-pass", 0.10),
		shadowDropCandidate("drop-miss", 0.20),
		judgeCandidate("keep-pass", 0.70, types.GateBandKeep),
		judgeCandidate("keep-miss", 0.60, types.GateBandKeep),
		judgeCandidate("brd-pass", 0.50, types.GateBandBorderline),
	})

	shadow := judge.Status(context.Background()).Shadow
	if shadow == nil || shadow.Samples != 5 {
		t.Fatalf("shadow counters = %+v, want 5 samples", shadow)
	}
	drop := shadow.Bands[types.GateBandDrop]
	if drop.Candidates != 2 || drop.Judged != 2 || drop.Accepted != 1 || drop.Rejected != 1 {
		t.Fatalf("drop band = %+v, want 2 candidates with 1 accepted / 1 rejected", drop)
	}
	keep := shadow.Bands[types.GateBandKeep]
	if keep.Candidates != 2 || keep.Judged != 2 || keep.Accepted != 1 || keep.Rejected != 1 {
		t.Fatalf("keep band = %+v, want 2 candidates with 1 accepted / 1 rejected", keep)
	}
	border := shadow.Bands[types.GateBandBorderline]
	if border.Candidates != 1 || border.Accepted != 1 || border.Rejected != 0 {
		t.Fatalf("borderline band = %+v, want 1 accepted", border)
	}
	if shadow.JudgeSources[types.JudgeSourceLLM] != 5 {
		t.Fatalf("judge sources = %v, want 5 llm verdicts", shadow.JudgeSources)
	}
}

func TestShadowModeRecordsPairedSampleFields(t *testing.T) {
	judge, _, model := newTestJudge(t, &config.MCTSJudgeConfig{}, &config.MCTSGateConfig{
		ShadowMode: true,
	})
	model.scoreFn = func(judgeInput) float64 { return 0.9 }

	var buf bytes.Buffer
	logger.SetOutput(&buf)
	logger.SetLogLevel(logger.LevelInfo)
	t.Cleanup(func() { logger.SetOutput(os.Stdout) })

	candidate := shadowDropCandidate("source-a", 0.2)
	candidate.Edge.TargetSlug = "target-a"
	candidate.Edge.RelationType = "related_to"
	judge.JudgeBatch(types.WithJudgeRunID(translatorCtx(), "run-shadow"),
		[]types.JudgeCandidate{candidate})

	line := buf.String()
	for _, want := range []string{
		"[decider] shadow_sample",
		"shadow=true",
		"run_id=run-shadow",
		"knowledge_base_id=kb-shadow",
		"source_slug=source-a",
		"target_slug=target-a",
		"relation_type=related_to",
		"gate_score=0.2",
		"band=drop",
		"judge_score=0.9",
		"judge_verdict=keep",
		"judge_source=llm",
	} {
		if !strings.Contains(line, want) {
			t.Fatalf("shadow sample log %q missing %q", line, want)
		}
	}
}

func TestAuditBreakerInactiveInShadowMode(t *testing.T) {
	cfg := breakerTestConfig()
	cfg.ShadowMode = true
	breaker, _ := newTestBreaker(cfg)

	// These observations would trip a normal breaker (3/4 disagreements).
	for i := 0; i < 6; i++ {
		breaker.Observe(false, true)
	}
	if breaker.ForceBypass() {
		t.Fatal("shadow mode must not bypass the gate")
	}
	if !breaker.AllowDirectPass() {
		t.Fatal("shadow mode must not restrict direct_pass through the breaker")
	}
	status := breaker.Status()
	if status == nil || status.State != types.AuditBreakerStateClosed || status.WindowSamples != 0 {
		t.Fatalf("status = %+v, want a closed breaker with a frozen window", status)
	}
}

func TestShadowModeOffKeepsJudgeResponseUnchanged(t *testing.T) {
	judge, _, _ := newTestJudge(t, &config.MCTSJudgeConfig{}, &config.MCTSGateConfig{})
	judge.JudgeBatch(translatorCtx(), []types.JudgeCandidate{
		judgeCandidate("a", 0.70, types.GateBandKeep),
	})
	if counters := judge.Status(context.Background()); counters.Shadow != nil {
		t.Fatalf("shadow counters = %+v, want nil while shadow mode is off", counters.Shadow)
	}
}
