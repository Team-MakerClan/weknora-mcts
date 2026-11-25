package decider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/types"
)

func boolPtr(v bool) *bool { return &v }

// fakeSidecar implements the three protocol endpoints with switchable failure
// modes, so tests never need the real model or a Python process.
type fakeSidecar struct {
	mu sync.Mutex

	healthStatus  int
	probeStatus   int
	batchStatus   int
	batchDelay    time.Duration
	outputTokens  int
	probsForState func(state string) []float64

	healthCalls int
	scoreCalls  int
	batchCalls  int
	batchSizes  []int
}

func (f *fakeSidecar) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.healthCalls++
		status := f.healthStatus
		f.mu.Unlock()
		if status != 0 {
			http.Error(w, "unhealthy", status)
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("/v1/systemone", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.scoreCalls++
		status := f.probeStatus
		f.mu.Unlock()
		if status != 0 {
			http.Error(w, "model not ready", status)
			return
		}
		_, _ = w.Write([]byte(`{"answers":{"relation":{"type":"noul","probabilities":{"false":0.1,"true":0.9}}},"usage":{"output_tokens":0}}`))
	})
	mux.HandleFunc("/v1/systemone/batch", func(w http.ResponseWriter, r *http.Request) {
		var req batchRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.batchCalls++
		f.batchSizes = append(f.batchSizes, len(req.States))
		status, delay, outputTokens := f.batchStatus, f.batchDelay, f.outputTokens
		probsFor := f.probsForState
		f.mu.Unlock()
		if delay > 0 {
			time.Sleep(delay)
		}
		if status != 0 {
			http.Error(w, "batch failed", status)
			return
		}
		if probsFor == nil {
			probsFor = fakeProbs
		}
		resp := batchResponse{TotalUsage: systemoneUsage{OutputTokens: outputTokens}}
		for _, state := range req.States {
			probs := probsFor(state)
			resp.Results = append(resp.Results, systemoneResponse{
				Answers: map[string]systemoneResult{
					systemoneQuestionName: {
						Type: "score",
						Probabilities: map[string]float64{
							"reject": probs[0], "weak": probs[1], "support": probs[2], "strong": probs[3],
						},
					},
				},
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	})
	return mux
}

func fakeProbs(state string) []float64 {
	switch {
	case strings.Contains(state, "tag-drop"):
		return []float64{0.7, 0.2, 0.1, 0}
	case strings.Contains(state, "tag-border"):
		return []float64{0.2, 0.5, 0.2, 0.1}
	case strings.Contains(state, "tag-invalid"):
		return []float64{0.5, 0.5, 0.5, 0}
	default:
		return []float64{0.1, 0.2, 0.3, 0.4}
	}
}

func (f *fakeSidecar) snapshot() (health, score, batch int, sizes []int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.healthCalls, f.scoreCalls, f.batchCalls, append([]int(nil), f.batchSizes...)
}

func newTestManager(t *testing.T, fake *fakeSidecar, mutate func(*config.Config)) *Manager {
	t.Helper()
	server := httptest.NewServer(fake.handler())
	t.Cleanup(server.Close)
	cfg := &config.Config{
		Decider: &config.DeciderConfig{
			Enabled:          true,
			BaseURL:          server.URL,
			ManageProcess:    boolPtr(false),
			BootTimeout:      2 * time.Second,
			ProbeTimeout:     200 * time.Millisecond,
			ProbeRetries:     2,
			Warmup:           boolPtr(false),
			BatchSize:        2,
			MaxConcurrency:   1,
			RequestTimeoutMS: 500,
			QueueCapacity:    512,
		},
		MCTS: &config.MCTSConfig{Gate: &config.MCTSGateConfig{}},
	}
	if mutate != nil {
		mutate(cfg)
	}
	m := NewManager(cfg, nil)
	t.Cleanup(func() { _ = m.Close(context.Background()) })
	return m
}

func TestManagerBootReady(t *testing.T) {
	fake := &fakeSidecar{}
	m := newTestManager(t, fake, nil)

	if err := m.Boot(context.Background()); err != nil {
		t.Fatalf("Boot() error = %v", err)
	}
	health := m.Health(context.Background())
	if health.State != types.DeciderStateReady {
		t.Fatalf("state = %q, want ready (last error %q)", health.State, health.LastError)
	}
	if health.Bypass {
		t.Fatal("ready gate must not report bypass")
	}
	_, scoreCalls, _, _ := fake.snapshot()
	if scoreCalls != 1 {
		t.Fatalf("/v1/systemone calls = %d, want 1 probe", scoreCalls)
	}

	// Boot is idempotent and must not re-run the probe.
	if err := m.Boot(context.Background()); err != nil {
		t.Fatalf("second Boot() error = %v", err)
	}
	if _, scoreCalls, _, _ := fake.snapshot(); scoreCalls != 1 {
		t.Fatalf("/v1/systemone calls after second Boot = %d, want 1", scoreCalls)
	}
}

func TestManagerWarmupRecordsLatency(t *testing.T) {
	fake := &fakeSidecar{}
	m := newTestManager(t, fake, func(cfg *config.Config) {
		cfg.Decider.Warmup = boolPtr(true)
		cfg.Decider.WarmupSamples = 2
	})
	if err := m.Boot(context.Background()); err != nil {
		t.Fatalf("Boot() error = %v", err)
	}
	_, scoreCalls, _, _ := fake.snapshot()
	if scoreCalls != 3 { // 1 probe + 2 warmup samples
		t.Fatalf("/v1/systemone calls = %d, want 3", scoreCalls)
	}
}

func TestManagerBootHealthTimeoutDegrades(t *testing.T) {
	fake := &fakeSidecar{healthStatus: http.StatusServiceUnavailable}
	m := newTestManager(t, fake, func(cfg *config.Config) {
		cfg.Decider.BootTimeout = 300 * time.Millisecond
	})

	started := time.Now()
	if err := m.Boot(context.Background()); err != nil {
		t.Fatalf("Boot() with required=false error = %v, want nil", err)
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("Boot() blocked for %s, want it to respect the 300ms boot timeout", elapsed)
	}
	health := m.Health(context.Background())
	if health.State != types.DeciderStateDegraded {
		t.Fatalf("state = %q, want degraded", health.State)
	}
	if !health.Bypass {
		t.Fatal("degraded gate must report bypass")
	}
	if health.LastError == "" {
		t.Fatal("degraded gate must expose last_error")
	}
}

func TestManagerBootRequiredReturnsError(t *testing.T) {
	fake := &fakeSidecar{healthStatus: http.StatusServiceUnavailable}
	m := newTestManager(t, fake, func(cfg *config.Config) {
		cfg.Decider.Required = true
		cfg.Decider.BootTimeout = 200 * time.Millisecond
	})
	if err := m.Boot(context.Background()); err == nil {
		t.Fatal("Boot() with required=true error = nil, want a failure")
	}
}

func TestManagerProbeFailureDegrades(t *testing.T) {
	fake := &fakeSidecar{probeStatus: http.StatusServiceUnavailable}
	m := newTestManager(t, fake, nil)
	if err := m.Boot(context.Background()); err != nil {
		t.Fatalf("Boot() error = %v, want nil (degrade only)", err)
	}
	if state := m.Health(context.Background()).State; state != types.DeciderStateDegraded {
		t.Fatalf("state = %q, want degraded: /health alone must not mark the gate ready", state)
	}
}

func TestManagerSpawnFailureDegrades(t *testing.T) {
	fake := &fakeSidecar{}
	m := newTestManager(t, fake, func(cfg *config.Config) {
		cfg.Decider.ManageProcess = boolPtr(true)
		cfg.Decider.ProcessBin = "definitely-not-opendecider"
	})
	spawned := false
	m.spawn = func(name string, args ...string) *exec.Cmd {
		spawned = true
		return exec.Command("definitely-not-a-real-binary-for-tests")
	}
	if err := m.Boot(context.Background()); err != nil {
		t.Fatalf("Boot() error = %v, want nil (degrade only)", err)
	}
	if !spawned {
		t.Fatal("Boot() did not use the injected spawn function")
	}
	if state := m.Health(context.Background()).State; state != types.DeciderStateDegraded {
		t.Fatalf("state = %q, want degraded after a spawn failure", state)
	}
}

func TestManagerScoreBatchBands(t *testing.T) {
	fake := &fakeSidecar{}
	m := newTestManager(t, fake, nil)
	if err := m.Boot(context.Background()); err != nil {
		t.Fatalf("Boot() error = %v", err)
	}

	reqs := []types.DeciderRequest{
		{ID: "a", Query: "tag-drop", Candidate: "candidate", RelationType: "related_to"},
		{ID: "b", Query: "tag-border", Candidate: "candidate", RelationType: "related_to"},
		{ID: "c", Query: "tag-keep", Candidate: "candidate", RelationType: "related_to"},
		{ID: "d", Query: "tag-keep", Candidate: "candidate", RelationType: "related_to"},
		{ID: "e", Query: "tag-invalid", Candidate: "candidate", RelationType: "related_to"},
	}
	scores, err := m.ScoreBatch(context.Background(), reqs)
	if err != nil {
		t.Fatalf("ScoreBatch() error = %v", err)
	}
	wantBands := map[string]string{
		"a": types.GateBandDrop,
		"b": types.GateBandBorderline,
		"c": types.GateBandKeep,
		"d": types.GateBandKeep,
		"e": types.GateBandBorderline,
	}
	for _, score := range scores {
		if score.Band != wantBands[score.ID] {
			t.Errorf("candidate %s band = %q, want %q", score.ID, score.Band, wantBands[score.ID])
		}
	}
	if !scores[4].Degraded {
		t.Fatal("invalid probabilities must degrade the candidate")
	}
	if len(scores) != len(reqs) {
		t.Fatalf("scores = %d, want %d", len(scores), len(reqs))
	}

	_, _, batchCalls, sizes := fake.snapshot()
	if batchCalls != 3 {
		t.Fatalf("batch calls = %d, want 3 for batch_size=2 and 5 candidates", batchCalls)
	}
	if len(sizes) != 3 || sizes[0] != 2 || sizes[1] != 2 || sizes[2] != 1 {
		t.Fatalf("batch sizes = %v, want [2 2 1]", sizes)
	}

	status := m.Status(context.Background())
	if status.Counters.Requests != 5 {
		t.Fatalf("requests counter = %d, want 5", status.Counters.Requests)
	}
	if status.Counters.Bands[types.GateBandDrop] != 1 ||
		status.Counters.Bands[types.GateBandBorderline] != 2 ||
		status.Counters.Bands[types.GateBandKeep] != 2 {
		t.Fatalf("band counters = %v, want drop=1 borderline=2 keep=2", status.Counters.Bands)
	}
}

func TestManagerScoreBatchBypassesOnServerError(t *testing.T) {
	fake := &fakeSidecar{batchStatus: http.StatusInternalServerError}
	m := newTestManager(t, fake, nil)
	if err := m.Boot(context.Background()); err != nil {
		t.Fatalf("Boot() error = %v", err)
	}
	scores, err := m.ScoreBatch(context.Background(), []types.DeciderRequest{{ID: "a", Query: "tag-keep"}})
	if err != nil {
		t.Fatalf("ScoreBatch() error = %v, want nil (bypass instead)", err)
	}
	if scores[0].Band != types.GateBandBypass || !scores[0].Degraded {
		t.Fatalf("score = %+v, want band=bypass degraded", scores[0])
	}
	if status := m.Status(context.Background()); status.Counters.Errors == 0 {
		t.Fatal("errors counter must record the failed batch")
	}
}

func TestManagerScoreBatchTimeoutBypasses(t *testing.T) {
	fake := &fakeSidecar{batchDelay: 200 * time.Millisecond}
	m := newTestManager(t, fake, func(cfg *config.Config) {
		cfg.Decider.RequestTimeoutMS = 50
	})
	if err := m.Boot(context.Background()); err != nil {
		t.Fatalf("Boot() error = %v", err)
	}
	scores, err := m.ScoreBatch(context.Background(), []types.DeciderRequest{{ID: "a", Query: "tag-keep"}})
	if err != nil {
		t.Fatalf("ScoreBatch() error = %v, want nil (bypass instead)", err)
	}
	if scores[0].Band != types.GateBandBypass {
		t.Fatalf("band = %q, want bypass after a request timeout", scores[0].Band)
	}
	if status := m.Status(context.Background()); status.Counters.Timeouts == 0 {
		t.Fatal("timeouts counter must record the timed-out batch")
	}
}

func TestManagerScoreBatchBypassesChinese(t *testing.T) {
	fake := &fakeSidecar{}
	m := newTestManager(t, fake, func(cfg *config.Config) {
		cfg.MCTS.Gate.ZhMode = types.DeciderZhModeSkip
	})
	if err := m.Boot(context.Background()); err != nil {
		t.Fatalf("Boot() error = %v", err)
	}
	_, _, before, _ := fake.snapshot()
	scores, err := m.ScoreBatch(context.Background(), []types.DeciderRequest{{
		ID:        "zh",
		Query:     "应收账款融资流程",
		Candidate: "供应链金融为买卖双方延长账期。",
	}})
	if err != nil {
		t.Fatalf("ScoreBatch() error = %v", err)
	}
	if scores[0].Band != types.GateBandBypass {
		t.Fatalf("band = %q, want bypass for Chinese content", scores[0].Band)
	}
	if _, _, after, _ := fake.snapshot(); after != before {
		t.Fatalf("batch calls = %d, want no call for Chinese content", after)
	}
}

func TestManagerScoreBatchForcedChinese(t *testing.T) {
	fake := &fakeSidecar{}
	m := newTestManager(t, fake, func(cfg *config.Config) {
		cfg.MCTS.Gate.ZhMode = types.DeciderZhModeForce
	})
	if err := m.Boot(context.Background()); err != nil {
		t.Fatalf("Boot() error = %v", err)
	}
	scores, err := m.ScoreBatch(context.Background(), []types.DeciderRequest{{
		ID:        "zh",
		Query:     "应收账款融资流程",
		Candidate: "供应链金融为买卖双方延长账期。",
	}})
	if err != nil {
		t.Fatalf("ScoreBatch() error = %v", err)
	}
	if scores[0].Band != types.GateBandKeep {
		t.Fatalf("band = %q, want keep with zh_mode=force", scores[0].Band)
	}
	if _, _, calls, _ := fake.snapshot(); calls != 1 {
		t.Fatalf("batch calls = %d, want 1 with zh_mode=force", calls)
	}
}

func TestManagerScoreBatchBypassesBeforeBoot(t *testing.T) {
	fake := &fakeSidecar{}
	m := newTestManager(t, fake, nil)
	scores, err := m.ScoreBatch(context.Background(), []types.DeciderRequest{{ID: "a", Query: "tag-keep"}})
	if err != nil {
		t.Fatalf("ScoreBatch() error = %v", err)
	}
	if scores[0].Band != types.GateBandBypass {
		t.Fatalf("band = %q, want bypass before Boot", scores[0].Band)
	}
	if _, _, calls, _ := fake.snapshot(); calls != 0 {
		t.Fatalf("batch calls = %d, want 0 before Boot", calls)
	}
}

// stubTranslator is an injectable stand-in for the workspace chat model.
type stubTranslator struct {
	mu    sync.Mutex
	calls int
	texts [][]string
	delay time.Duration
	err   error
}

func (s *stubTranslator) Translate(ctx context.Context, texts []string) ([]string, error) {
	s.mu.Lock()
	s.calls++
	s.texts = append(s.texts, append([]string(nil), texts...))
	delay, err := s.delay, s.err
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
	out := make([]string, len(texts))
	for i, text := range texts {
		out[i] = "EN: " + text
	}
	return out, nil
}

func (s *stubTranslator) snapshot() (int, [][]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls, append([][]string(nil), s.texts...)
}

func TestManagerTranslatesChineseBeforeScoring(t *testing.T) {
	fake := &fakeSidecar{}
	m := newTestManager(t, fake, func(cfg *config.Config) {
		cfg.MCTS.Gate.ZhMode = types.DeciderZhModeTranslate
	})
	translator := &stubTranslator{}
	m.translator = translator
	if err := m.Boot(context.Background()); err != nil {
		t.Fatalf("Boot() error = %v", err)
	}

	scores, err := m.ScoreBatch(context.Background(), []types.DeciderRequest{{
		ID:        "zh",
		Query:     "应收账款融资流程",
		Candidate: "供应链金融为买卖双方延长账期。",
	}})
	if err != nil {
		t.Fatalf("ScoreBatch() error = %v", err)
	}
	if scores[0].Band != types.GateBandKeep {
		t.Fatalf("band = %q, want keep after translation", scores[0].Band)
	}
	calls, texts := translator.snapshot()
	if calls != 1 {
		t.Fatalf("translator calls = %d, want 1", calls)
	}
	if len(texts[0]) != 2 {
		t.Fatalf("translated segments = %v, want query and candidate", texts[0])
	}
	if _, _, batchCalls, _ := fake.snapshot(); batchCalls != 1 {
		t.Fatalf("batch calls = %d, want 1", batchCalls)
	}
	counters := m.Status(context.Background()).Counters
	if counters.TranslateCalls != 1 || counters.TranslateFailed != 0 {
		t.Fatalf("translate counters = %d/%d, want calls=1 failed=0",
			counters.TranslateCalls, counters.TranslateFailed)
	}
}

func TestManagerTranslationFailureBypasses(t *testing.T) {
	fake := &fakeSidecar{}
	m := newTestManager(t, fake, nil)
	translator := &stubTranslator{err: errors.New("model unavailable")}
	m.translator = translator
	if err := m.Boot(context.Background()); err != nil {
		t.Fatalf("Boot() error = %v", err)
	}
	_, _, before, _ := fake.snapshot()

	scores, err := m.ScoreBatch(context.Background(), []types.DeciderRequest{
		{ID: "zh", Query: "应收账款融资流程", Candidate: "供应链金融。"},
		{ID: "en", Query: "tag-keep", Candidate: "candidate", Lang: "en"},
	})
	if err != nil {
		t.Fatalf("ScoreBatch() error = %v, want nil (bypass instead)", err)
	}
	if scores[0].Band != types.GateBandBypass || !scores[0].Degraded {
		t.Fatalf("zh score = %+v, want band=bypass degraded", scores[0])
	}
	if scores[1].Band != types.GateBandKeep {
		t.Fatalf("en band = %q, want keep: a translation failure must not affect English input", scores[1].Band)
	}
	if _, _, after, _ := fake.snapshot(); after != before+1 {
		t.Fatalf("batch calls = %d, want only the English candidate scored", after-before)
	}
	counters := m.Status(context.Background()).Counters
	if counters.TranslateCalls != 1 || counters.TranslateFailed != 1 {
		t.Fatalf("translate counters = %d/%d, want calls=1 failed=1",
			counters.TranslateCalls, counters.TranslateFailed)
	}
}

func TestManagerTranslationTimeoutBypasses(t *testing.T) {
	fake := &fakeSidecar{}
	m := newTestManager(t, fake, func(cfg *config.Config) {
		cfg.MCTS.Gate.TranslateTimeout = 40 * time.Millisecond
	})
	m.translator = &stubTranslator{delay: 500 * time.Millisecond}
	if err := m.Boot(context.Background()); err != nil {
		t.Fatalf("Boot() error = %v", err)
	}
	_, _, before, _ := fake.snapshot()

	started := time.Now()
	scores, err := m.ScoreBatch(context.Background(), []types.DeciderRequest{{
		ID: "zh", Query: "应收账款融资流程", Candidate: "供应链金融。",
	}})
	if err != nil {
		t.Fatalf("ScoreBatch() error = %v, want nil (bypass instead)", err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("ScoreBatch() blocked for %s, want the translation timeout to apply", elapsed)
	}
	if scores[0].Band != types.GateBandBypass {
		t.Fatalf("band = %q, want bypass after a translation timeout", scores[0].Band)
	}
	if _, _, after, _ := fake.snapshot(); after != before {
		t.Fatalf("batch calls = %d, want none after a translation timeout", after-before)
	}
	if counters := m.Status(context.Background()).Counters; counters.TranslateFailed != 1 {
		t.Fatalf("translate_failed = %d, want 1", counters.TranslateFailed)
	}
}

func TestManagerMissingTranslatorBypasses(t *testing.T) {
	fake := &fakeSidecar{}
	m := newTestManager(t, fake, nil)
	if err := m.Boot(context.Background()); err != nil {
		t.Fatalf("Boot() error = %v", err)
	}
	scores, err := m.ScoreBatch(context.Background(), []types.DeciderRequest{{
		ID: "zh", Query: "应收账款融资流程", Candidate: "供应链金融。",
	}})
	if err != nil {
		t.Fatalf("ScoreBatch() error = %v", err)
	}
	if scores[0].Band != types.GateBandBypass {
		t.Fatalf("band = %q, want bypass without a translator", scores[0].Band)
	}
	if counters := m.Status(context.Background()).Counters; counters.TranslateFailed != 1 {
		t.Fatalf("translate_failed = %d, want 1", counters.TranslateFailed)
	}
}

func TestManagerMarksDirectPass(t *testing.T) {
	fake := &fakeSidecar{probsForState: func(string) []float64 {
		return []float64{0.01, 0.04, 0.05, 0.90} // expected value 0.95
	}}
	m := newTestManager(t, fake, nil)
	if err := m.Boot(context.Background()); err != nil {
		t.Fatalf("Boot() error = %v", err)
	}
	scores, err := m.ScoreBatch(context.Background(), []types.DeciderRequest{{
		ID: "a", Query: "tag-keep", Candidate: "candidate",
	}})
	if err != nil {
		t.Fatalf("ScoreBatch() error = %v", err)
	}
	if scores[0].Band != types.GateBandKeep {
		t.Fatalf("band = %q, want keep", scores[0].Band)
	}
	if !scores[0].DirectPass || !scores[0].NeedsAudit {
		t.Fatalf("score = %+v, want direct_pass and needs_audit recorded", scores[0])
	}
}

func TestNoopDeciderAlwaysBypasses(t *testing.T) {
	var decider = NewNoop()
	if err := decider.Boot(context.Background()); err != nil {
		t.Fatalf("Boot() error = %v", err)
	}
	scores, err := decider.ScoreBatch(context.Background(), []types.DeciderRequest{{ID: "a"}})
	if err != nil {
		t.Fatalf("ScoreBatch() error = %v", err)
	}
	if scores[0].Band != types.GateBandBypass {
		t.Fatalf("band = %q, want bypass", scores[0].Band)
	}
	if !decider.Health(context.Background()).Bypass {
		t.Fatal("Noop health must report bypass")
	}
	if status := decider.Status(context.Background()); status.Counters.Bypass != 1 {
		t.Fatalf("bypass counter = %d, want 1", status.Counters.Bypass)
	}
}
