package decider

import (
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/types"
)

// breakerClock drives the breaker in tests so cooldown and window expiry are
// deterministic.
type breakerClock struct {
	at time.Time
}

func (c *breakerClock) now() time.Time          { return c.at }
func (c *breakerClock) advance(d time.Duration) { c.at = c.at.Add(d) }

func newBreakerTestClock() *breakerClock {
	return &breakerClock{at: time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)}
}

func newTestBreaker(cfg *config.MCTSGateConfig) (*auditBreaker, *breakerClock) {
	clock := newBreakerTestClock()
	breaker := newAuditBreaker(cfg)
	breaker.now = clock.now
	return breaker, clock
}

func breakerTestConfig() *config.MCTSGateConfig {
	return &config.MCTSGateConfig{
		AuditBreakerEnabled:        true,
		AuditBreakerWindowSamples:  50,
		AuditBreakerWindow:         time.Minute,
		AuditBreakerMinSamples:     4,
		AuditBreakerRejectRatio:    0.50,
		AuditBreakerDisagreeRatio:  0.50,
		AuditBreakerCooldown:       time.Minute,
		AuditBreakerHalfOpenProbes: 1,
	}
}

func TestAuditBreakerStaysClosedBelowThreshold(t *testing.T) {
	breaker, _ := newTestBreaker(breakerTestConfig())
	for i := 0; i < 3; i++ {
		breaker.Observe(false, false)
	}
	breaker.Observe(false, true)

	if breaker.ForceBypass() {
		t.Fatal("breaker must stay closed at 1/4 disagreements")
	}
	if !breaker.AllowDirectPass() {
		t.Fatal("direct_pass must stay enabled below the threshold")
	}
	status := breaker.Status()
	if status == nil || status.State != types.AuditBreakerStateClosed {
		t.Fatalf("status = %+v, want closed", status)
	}
	if status.WindowSamples != 4 || status.WindowDisagree != 1 || status.WindowRejected != 0 {
		t.Fatalf("window = %+v, want 4 samples with 1 disagreement", status)
	}
	if status.DisagreeRatio != 0.25 {
		t.Fatalf("disagree ratio = %v, want 0.25", status.DisagreeRatio)
	}
}

func TestAuditBreakerOpensOnDisagreeRatio(t *testing.T) {
	breaker, _ := newTestBreaker(breakerTestConfig())
	breaker.Observe(false, true)
	breaker.Observe(false, true)
	breaker.Observe(false, false)
	breaker.Observe(false, true)

	if !breaker.ForceBypass() {
		t.Fatal("breaker must open at 3/4 disagreements")
	}
	if breaker.AllowDirectPass() {
		t.Fatal("direct_pass must be disabled while open")
	}
	status := breaker.Status()
	if status.State != types.AuditBreakerStateOpen || status.Reason != "audit_disagree_ratio" {
		t.Fatalf("status = %+v, want open for the disagree ratio", status)
	}
	// The window that tripped the breaker stays visible for diagnostics.
	if status.WindowSamples != 4 || status.WindowDisagree != 3 {
		t.Fatalf("window = %+v, want the 4 samples that tripped it", status)
	}
	if status.OpenedAt == "" || status.Since == "" {
		t.Fatal("OpenedAt/Since must record the trip time")
	}
}

func TestAuditBreakerOpensOnRejectRatio(t *testing.T) {
	cfg := breakerTestConfig()
	cfg.AuditBreakerRejectRatio = 0.25
	cfg.AuditBreakerDisagreeRatio = 0.90
	breaker, _ := newTestBreaker(cfg)

	breaker.Observe(true, true)
	breaker.Observe(true, true)
	breaker.Observe(false, false)
	breaker.Observe(false, false)

	if !breaker.ForceBypass() {
		t.Fatal("breaker must open at 2/4 rejections with a 0.25 threshold")
	}
	if status := breaker.Status(); status.Reason != "audit_reject_ratio" {
		t.Fatalf("reason = %q, want audit_reject_ratio", status.Reason)
	}
}

func TestAuditBreakerHalfOpenAfterCooldown(t *testing.T) {
	breaker, clock := newTestBreaker(breakerTestConfig())
	for i := 0; i < 4; i++ {
		breaker.Observe(false, true)
	}
	if !breaker.ForceBypass() {
		t.Fatal("breaker must be open before the cooldown")
	}

	clock.advance(time.Minute)

	if breaker.ForceBypass() {
		t.Fatal("breaker must not bypass after the cooldown")
	}
	if !breaker.AllowDirectPass() {
		t.Fatal("half-open must allow the probe direct pass")
	}
	status := breaker.Status()
	if status.State != types.AuditBreakerStateHalfOpen || status.Reason != "cooldown_elapsed" {
		t.Fatalf("status = %+v, want half_open after the cooldown", status)
	}
}

func TestAuditBreakerHalfOpenProbeRecovery(t *testing.T) {
	breaker, clock := newTestBreaker(breakerTestConfig())
	for i := 0; i < 4; i++ {
		breaker.Observe(false, true)
	}
	clock.advance(time.Minute)

	breaker.Observe(false, false) // probe agrees

	if breaker.ForceBypass() {
		t.Fatal("a successful probe must close the breaker")
	}
	status := breaker.Status()
	if status.State != types.AuditBreakerStateClosed || status.Reason != "probe_recovered" {
		t.Fatalf("status = %+v, want closed after the probe", status)
	}
	if status.WindowSamples != 0 {
		t.Fatalf("window = %d, want a fresh window after recovery", status.WindowSamples)
	}
}

func TestAuditBreakerHalfOpenProbeFailureReopens(t *testing.T) {
	breaker, clock := newTestBreaker(breakerTestConfig())
	for i := 0; i < 4; i++ {
		breaker.Observe(false, true)
	}
	clock.advance(time.Minute)

	breaker.Observe(true, true) // probe disagrees

	if !breaker.ForceBypass() {
		t.Fatal("a failed probe must reopen the breaker")
	}
	status := breaker.Status()
	if status.State != types.AuditBreakerStateOpen || status.Reason != "probe_disagreed" {
		t.Fatalf("status = %+v, want open after the failed probe", status)
	}

	// The cooldown restarts from the failed probe.
	clock.advance(30 * time.Second)
	if !breaker.ForceBypass() {
		t.Fatal("breaker must stay open for a full cooldown after the failed probe")
	}
}

func TestAuditBreakerWindowExpiresOldSamples(t *testing.T) {
	cfg := breakerTestConfig()
	cfg.AuditBreakerWindow = 10 * time.Second
	breaker, clock := newTestBreaker(cfg)

	breaker.Observe(false, false)
	breaker.Observe(false, false)
	clock.advance(11 * time.Second)

	// The two old samples are outside the window, so the next two disagreeing
	// audits are not enough to reach min_samples.
	breaker.Observe(false, true)
	breaker.Observe(false, true)
	if breaker.ForceBypass() {
		t.Fatal("expired samples must not count toward the threshold")
	}
	if status := breaker.Status(); status.WindowSamples != 2 {
		t.Fatalf("window = %d, want only the 2 fresh samples", status.WindowSamples)
	}

	breaker.Observe(false, true)
	breaker.Observe(false, true)
	if !breaker.ForceBypass() {
		t.Fatal("4 fresh disagreements must trip the breaker")
	}
}

func TestAuditBreakerWindowSampleCap(t *testing.T) {
	cfg := breakerTestConfig()
	cfg.AuditBreakerWindowSamples = 2
	cfg.AuditBreakerMinSamples = 4
	breaker, _ := newTestBreaker(cfg)

	for i := 0; i < 6; i++ {
		breaker.Observe(false, true)
	}

	if breaker.ForceBypass() {
		t.Fatal("the sample cap must keep the window below min_samples")
	}
	if status := breaker.Status(); status.WindowSamples != 2 {
		t.Fatalf("window = %d, want it capped at 2", status.WindowSamples)
	}
}

func TestAuditBreakerDisabledKeepsBehaviour(t *testing.T) {
	cfg := breakerTestConfig()
	cfg.AuditBreakerEnabled = false
	breaker, _ := newTestBreaker(cfg)

	for i := 0; i < 10; i++ {
		breaker.Observe(true, true)
	}

	if breaker.ForceBypass() {
		t.Fatal("a disabled breaker must never bypass the gate")
	}
	if !breaker.AllowDirectPass() {
		t.Fatal("a disabled breaker must never disable direct_pass")
	}
	if status := breaker.Status(); status != nil {
		t.Fatalf("status = %+v, want nil while disabled", status)
	}
}

func TestAuditBreakerRecentWindowTripsBeforeFullWindow(t *testing.T) {
	cfg := breakerTestConfig()
	cfg.AuditBreakerWindow = 14 * 24 * time.Hour
	cfg.AuditBreakerRecentWindow = time.Hour
	breaker, clock := newTestBreaker(cfg)

	for i := 0; i < 6; i++ {
		breaker.Observe(false, false)
	}
	clock.advance(2 * time.Hour)
	for i := 0; i < 4; i++ {
		breaker.Observe(false, true)
	}

	// Full window: 4/10 = 40% (below 50%). Recent hour: 4/4 = 100%.
	if !breaker.ForceBypass() {
		t.Fatal("the recent window must trip before the diluted full window")
	}
	status := breaker.Status()
	if status.Reason != "recent_audit_disagree_ratio" {
		t.Fatalf("reason = %q, want recent_audit_disagree_ratio", status.Reason)
	}
	if status.WindowSamples != 10 || status.RecentWindowSamples != 4 {
		t.Fatalf("windows = %d/%d, want 10 full and 4 recent", status.WindowSamples, status.RecentWindowSamples)
	}
	if status.DisagreeRatio != 0.4 || status.RecentDisagreeRatio != 1 {
		t.Fatalf("ratios = %v/%v, want 0.4 full and 1 recent",
			status.DisagreeRatio, status.RecentDisagreeRatio)
	}
	if status.RecentWindowSeconds != 3600 {
		t.Fatalf("recent window seconds = %d, want 3600", status.RecentWindowSeconds)
	}
}

func TestAuditBreakerRecentWindowDisabledByDefault(t *testing.T) {
	cfg := breakerTestConfig()
	cfg.AuditBreakerWindow = 14 * 24 * time.Hour
	breaker, clock := newTestBreaker(cfg)

	for i := 0; i < 6; i++ {
		breaker.Observe(false, false)
	}
	clock.advance(2 * time.Hour)
	for i := 0; i < 4; i++ {
		breaker.Observe(false, true)
	}

	if breaker.ForceBypass() {
		t.Fatal("without the recent window, 4/10 must not trip the breaker")
	}
	status := breaker.Status()
	if status.RecentWindowSeconds != 0 || status.RecentWindowSamples != 0 || status.RecentDisagreeRatio != 0 {
		t.Fatalf("recent stats = %+v, want them empty while the sub-window is off", status)
	}
}

func TestAuditBreakerRecentWindowNeedsMinSamples(t *testing.T) {
	cfg := breakerTestConfig()
	cfg.AuditBreakerWindow = 14 * 24 * time.Hour
	cfg.AuditBreakerRecentWindow = time.Hour
	breaker, clock := newTestBreaker(cfg)

	for i := 0; i < 6; i++ {
		breaker.Observe(false, false)
	}
	clock.advance(2 * time.Hour)
	breaker.Observe(false, true)
	breaker.Observe(false, true)

	if breaker.ForceBypass() {
		t.Fatal("the recent window must wait for min_samples before tripping")
	}
	if status := breaker.Status(); status.RecentWindowSamples != 2 {
		t.Fatalf("recent samples = %d, want 2", status.RecentWindowSamples)
	}
}

func TestJudgeAuditBreakerBypassesGateAndDirectPass(t *testing.T) {
	gateCfg := &config.MCTSGateConfig{
		DirectPassSampleRatio:      sampleRatio(1.0),
		AuditBreakerEnabled:        true,
		AuditBreakerMinSamples:     1,
		AuditBreakerRejectRatio:    0.90,
		AuditBreakerDisagreeRatio:  0.10,
		AuditBreakerCooldown:       time.Hour,
		AuditBreakerHalfOpenProbes: 1,
	}
	judge, _, model := newTestJudge(t, &config.MCTSJudgeConfig{}, gateCfg)
	clock := newBreakerTestClock()
	judge.breaker.now = clock.now

	model.scoreFn = func(judgeInput) float64 { return 0.35 }
	first := judge.JudgeBatch(translatorCtx(), []types.JudgeCandidate{
		judgeCandidate("direct", 0.95, types.GateBandKeep),
	})
	if !first[0].Audited || !first[0].AuditDisagree {
		t.Fatalf("verdict = %+v, want an audited disagreement", first[0])
	}
	if !judge.breaker.ForceBypass() {
		t.Fatal("one disagreeing audit must trip a min_samples=1 breaker")
	}

	model.scoreFn = func(judgeInput) float64 { return 0.80 }
	second := judge.JudgeBatch(translatorCtx(), []types.JudgeCandidate{
		judgeCandidate("dropped", 0.10, types.GateBandDrop),
		judgeCandidate("direct", 0.95, types.GateBandKeep),
	})
	// The open breaker bypasses the gate: even a drop-band candidate is judged
	// and no direct pass survives.
	if !second[0].Judged {
		t.Fatalf("verdict = %+v, want the drop-band candidate judged while open", second[0])
	}
	if !second[1].Judged || second[1].Direct {
		t.Fatalf("verdict = %+v, want a judged edge without direct_pass", second[1])
	}

	status := judge.Status(context.Background())
	if status.Breaker == nil {
		t.Fatal("audit_breaker must be exposed while enabled")
	}
	if status.Breaker.State != types.AuditBreakerStateOpen ||
		status.Breaker.Reason != "audit_disagree_ratio" {
		t.Fatalf("breaker = %+v, want open for the disagree ratio", status.Breaker)
	}
	if status.Breaker.WindowSamples != 1 || status.Breaker.WindowDisagree != 1 {
		t.Fatalf("breaker = %+v, want the tripping sample in the window", status.Breaker)
	}
}

func TestJudgeAuditBreakerHalfOpenProbeRecovers(t *testing.T) {
	gateCfg := &config.MCTSGateConfig{
		DirectPassSampleRatio:      sampleRatio(1.0),
		AuditBreakerEnabled:        true,
		AuditBreakerMinSamples:     1,
		AuditBreakerRejectRatio:    0.90,
		AuditBreakerDisagreeRatio:  0.10,
		AuditBreakerCooldown:       time.Minute,
		AuditBreakerHalfOpenProbes: 1,
	}
	judge, _, model := newTestJudge(t, &config.MCTSJudgeConfig{}, gateCfg)
	clock := newBreakerTestClock()
	judge.breaker.now = clock.now

	model.scoreFn = func(judgeInput) float64 { return 0.10 }
	judge.JudgeBatch(translatorCtx(), []types.JudgeCandidate{
		judgeCandidate("direct", 0.95, types.GateBandKeep),
	})
	if !judge.breaker.ForceBypass() {
		t.Fatal("the first disagreeing audit must open the breaker")
	}

	clock.advance(time.Minute)
	model.scoreFn = func(judgeInput) float64 { return 0.90 }
	probe := judge.JudgeBatch(translatorCtx(), []types.JudgeCandidate{
		judgeCandidate("direct", 0.95, types.GateBandKeep),
	})
	if !probe[0].Direct || !probe[0].Audited {
		t.Fatalf("verdict = %+v, want the half-open direct pass audited", probe[0])
	}
	if probe[0].AuditDisagree {
		t.Fatalf("verdict = %+v, want an agreeing probe", probe[0])
	}

	status := judge.Status(context.Background())
	if status.Breaker.State != types.AuditBreakerStateClosed ||
		status.Breaker.Reason != "probe_recovered" {
		t.Fatalf("breaker = %+v, want closed after the probe", status.Breaker)
	}
}

func TestJudgeAuditBreakerDisabledKeepsBehaviour(t *testing.T) {
	gateCfg := &config.MCTSGateConfig{
		DirectPassSampleRatio:     sampleRatio(1.0),
		AuditBreakerEnabled:       false,
		AuditBreakerMinSamples:    1,
		AuditBreakerDisagreeRatio: 0.01,
	}
	judge, _, model := newTestJudge(t, &config.MCTSJudgeConfig{}, gateCfg)
	model.scoreFn = func(judgeInput) float64 { return 0.10 }

	for i := 0; i < 3; i++ {
		verdict := judge.JudgeBatch(translatorCtx(), []types.JudgeCandidate{
			judgeCandidate("direct", 0.95, types.GateBandKeep),
		})[0]
		if !verdict.Direct || !verdict.Sampled || !verdict.Audited || !verdict.AuditDisagree {
			t.Fatalf("verdict = %+v, want the unchanged record-only audit", verdict)
		}
	}

	if judge.breaker.ForceBypass() {
		t.Fatal("a disabled breaker must not bypass the gate")
	}
	if status := judge.Status(context.Background()); status.Breaker != nil {
		t.Fatalf("breaker = %+v, want it omitted while disabled", status.Breaker)
	}
}

func TestManagerAuditBreakerBypassesAllCandidates(t *testing.T) {
	fake := &fakeSidecar{}
	manager := newTestManager(t, fake, func(cfg *config.Config) {
		cfg.MCTS.Gate = &config.MCTSGateConfig{
			AuditBreakerEnabled:       true,
			AuditBreakerMinSamples:    1,
			AuditBreakerRejectRatio:   0.10,
			AuditBreakerDisagreeRatio: 0.90,
		}
	})
	ctx := context.Background()
	if err := manager.Boot(ctx); err != nil {
		t.Fatalf("Boot() error = %v", err)
	}

	// One rejected audit trips the min_samples=1 breaker.
	manager.breaker.Observe(true, true)
	if !manager.breaker.ForceBypass() {
		t.Fatal("breaker must be open after a rejected audit")
	}

	scores, err := manager.ScoreBatch(ctx, []types.DeciderRequest{
		{ID: "drop", Query: "tag-drop anchor", Candidate: "tag-drop target", Lang: "zh"},
		{ID: "keep", Query: "keep anchor", Candidate: "keep target", Lang: "en"},
	})
	if err != nil {
		t.Fatalf("ScoreBatch() error = %v", err)
	}
	for _, score := range scores {
		if score.Band != types.GateBandBypass || !score.Degraded {
			t.Fatalf("score = %+v, want band=bypass while the breaker is open", score)
		}
		if score.DirectPass || score.NeedsAudit {
			t.Fatalf("score = %+v, want direct_pass forced off", score)
		}
	}
	if _, _, batchCalls, _ := fake.snapshot(); batchCalls != 0 {
		t.Fatalf("/batch calls = %d, want 0 (gate bypassed)", batchCalls)
	}
	if !manager.Health(ctx).Bypass {
		t.Fatal("health must report bypass while the audit breaker is open")
	}
	counters := manager.Status(ctx).Counters
	if counters.Bypass != 2 || counters.Bands[types.GateBandBypass] != 2 {
		t.Fatalf("counters = %+v, want both candidates counted as bypass", counters)
	}
}
