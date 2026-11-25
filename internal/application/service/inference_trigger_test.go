package service

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/hibiken/asynq"
)

// --- stubs ---------------------------------------------------------------

type stubTriggerRepo struct {
	interfaces.InferenceRepository
	runs    []*types.WikiInferenceRun
	created int
}

func (r *stubTriggerRepo) CreateRun(_ context.Context, run *types.WikiInferenceRun) error {
	r.created++
	r.runs = append([]*types.WikiInferenceRun{run}, r.runs...)
	return nil
}

func (r *stubTriggerRepo) ListRuns(
	context.Context, string, int, int,
) ([]*types.WikiInferenceRun, int64, error) {
	return r.runs, int64(len(r.runs)), nil
}

func (r *stubTriggerRepo) UpdateRun(context.Context, *types.WikiInferenceRun) error { return nil }

func (r *stubTriggerRepo) GetRun(
	_ context.Context, kbID, runID string,
) (*types.WikiInferenceRun, error) {
	return &types.WikiInferenceRun{ID: runID, KnowledgeBaseID: kbID}, nil
}

type stubTriggerKB struct {
	interfaces.KnowledgeBaseService
	kb *types.KnowledgeBase
}

func (k *stubTriggerKB) GetKnowledgeBaseByIDOnly(
	context.Context, string,
) (*types.KnowledgeBase, error) {
	return k.kb, nil
}

type stubTriggerEnqueuer struct {
	enqueued []*asynq.Task
	conflict bool
}

func (e *stubTriggerEnqueuer) Enqueue(
	task *asynq.Task, _ ...asynq.Option,
) (*asynq.TaskInfo, error) {
	if e.conflict {
		return nil, asynq.ErrTaskIDConflict
	}
	e.enqueued = append(e.enqueued, task)
	return &asynq.TaskInfo{}, nil
}

func triggerBoolPtr(v bool) *bool { return &v }

func newTriggerService(
	mctsCfg *config.MCTSConfig, repo *stubTriggerRepo, enq *stubTriggerEnqueuer,
) *inferenceService {
	return &inferenceService{
		cfg:  &config.Config{MCTS: mctsCfg},
		repo: repo,
		kb: &stubTriggerKB{kb: &types.KnowledgeBase{
			ID: "kb-1", TenantID: 7,
			IndexingStrategy: types.IndexingStrategy{WikiEnabled: true},
		}},
		enqueuer: enq,
	}
}

// --- trigger tests -------------------------------------------------------

func TestTriggerInferenceDisabledDoesNotEnqueue(t *testing.T) {
	repo := &stubTriggerRepo{}
	enq := &stubTriggerEnqueuer{}
	svc := newTriggerService(&config.MCTSConfig{
		Enabled:         false,
		TriggerOnIngest: boolPtr(true),
	}, repo, enq)

	run, err := svc.TriggerInference(context.Background(), 7, "kb-1", types.InferenceReasonIngest)
	if err != nil || run != nil {
		t.Fatalf("run = %v, err = %v; want nil, nil", run, err)
	}
	if repo.created != 0 || len(enq.enqueued) != 0 {
		t.Fatalf("created = %d, enqueued = %d; want 0, 0", repo.created, len(enq.enqueued))
	}
}

func TestTriggerInferenceIngestSwitchOffDoesNotEnqueue(t *testing.T) {
	for name, mctsCfg := range map[string]*config.MCTSConfig{
		"nil switch":   {Enabled: true},
		"switch false": {Enabled: true, TriggerOnIngest: boolPtr(false)},
	} {
		t.Run(name, func(t *testing.T) {
			repo := &stubTriggerRepo{}
			enq := &stubTriggerEnqueuer{}
			svc := newTriggerService(mctsCfg, repo, enq)

			run, err := svc.TriggerInference(context.Background(), 7, "kb-1", types.InferenceReasonIngest)
			if err != nil || run != nil {
				t.Fatalf("run = %v, err = %v; want nil, nil", run, err)
			}
			if repo.created != 0 || len(enq.enqueued) != 0 {
				t.Fatalf("created = %d, enqueued = %d; want 0, 0", repo.created, len(enq.enqueued))
			}
		})
	}
}

func TestTriggerInferenceEnqueuesOnce(t *testing.T) {
	repo := &stubTriggerRepo{}
	enq := &stubTriggerEnqueuer{}
	svc := newTriggerService(&config.MCTSConfig{
		Enabled:         true,
		TriggerOnIngest: boolPtr(true),
	}, repo, enq)

	run, err := svc.TriggerInference(context.Background(), 7, "kb-1", types.InferenceReasonIngest)
	if err != nil {
		t.Fatalf("trigger: %v", err)
	}
	if run == nil || run.Status != types.WikiInferenceRunPending {
		t.Fatalf("run = %#v; want a pending run", run)
	}
	if repo.created != 1 || len(enq.enqueued) != 1 {
		t.Fatalf("created = %d, enqueued = %d; want 1, 1", repo.created, len(enq.enqueued))
	}
	if got := enq.enqueued[0].Type(); got != types.TypeMCTSInfer {
		t.Fatalf("task type = %q, want %q", got, types.TypeMCTSInfer)
	}
}

func TestTriggerInferenceSkipsActiveRun(t *testing.T) {
	repo := &stubTriggerRepo{runs: []*types.WikiInferenceRun{
		{ID: "r-old", KnowledgeBaseID: "kb-1", Status: types.WikiInferenceRunRunning},
	}}
	enq := &stubTriggerEnqueuer{}
	svc := newTriggerService(&config.MCTSConfig{
		Enabled:         true,
		TriggerOnIngest: boolPtr(true),
	}, repo, enq)

	run, err := svc.TriggerInference(context.Background(), 7, "kb-1", types.InferenceReasonIngest)
	if err != nil || run != nil {
		t.Fatalf("run = %v, err = %v; want nil, nil", run, err)
	}
	if repo.created != 0 || len(enq.enqueued) != 0 {
		t.Fatalf("created = %d, enqueued = %d; want 0, 0", repo.created, len(enq.enqueued))
	}
}

func TestTriggerInferenceDedupesOnTaskIDConflict(t *testing.T) {
	repo := &stubTriggerRepo{}
	enq := &stubTriggerEnqueuer{conflict: true}
	svc := newTriggerService(&config.MCTSConfig{
		Enabled:         true,
		TriggerOnIngest: boolPtr(true),
	}, repo, enq)

	run, err := svc.TriggerInference(context.Background(), 7, "kb-1", types.InferenceReasonIngest)
	if err != nil || run != nil {
		// A concurrent caller already queued the same KB; this is success, not
		// an error the ingest path should surface.
		t.Fatalf("run = %v, err = %v; want nil, nil", run, err)
	}
	if len(enq.enqueued) != 0 {
		t.Fatalf("enqueued = %d; want 0", len(enq.enqueued))
	}
}

// --- scheduler tests -----------------------------------------------------

type stubKBLister struct {
	interfaces.KnowledgeBaseRepository
	kbs []*types.KnowledgeBase
}

func (r *stubKBLister) ListKnowledgeBases(context.Context) ([]*types.KnowledgeBase, error) {
	return r.kbs, nil
}

type stubPeriodicInference struct {
	interfaces.WikiInferenceService
	calls   []string
	reasons []string
}

func (s *stubPeriodicInference) TriggerInference(
	_ context.Context, _ uint64, kbID, reason string,
) (*types.WikiInferenceRun, error) {
	s.calls = append(s.calls, kbID)
	s.reasons = append(s.reasons, reason)
	return &types.WikiInferenceRun{ID: "run-" + kbID}, nil
}

func TestValidateInferenceSchedule(t *testing.T) {
	for _, spec := range []string{"", "0 0 3 * * *", "*/30 * * * * *", "@daily"} {
		if err := ValidateInferenceSchedule(spec); err != nil {
			t.Fatalf("ValidateInferenceSchedule(%q) = %v, want nil", spec, err)
		}
	}
	for _, spec := range []string{"not a cron", "0 0 3 * *", "61 0 0 * * *"} {
		if err := ValidateInferenceSchedule(spec); err == nil {
			t.Fatalf("ValidateInferenceSchedule(%q) = nil, want error", spec)
		}
	}
	if err := ValidateInferenceSchedule(config.DefaultMCTSPeriodicCron); err != nil {
		t.Fatalf("default cron is invalid: %v", err)
	}
}

func TestInferenceSchedulerDisabledDoesNotStart(t *testing.T) {
	cases := map[string]*config.Config{
		"no mcts":        {},
		"master off":     {MCTS: &config.MCTSConfig{Enabled: false, PeriodicEnabled: boolPtr(true)}},
		"periodic off":   {MCTS: &config.MCTSConfig{Enabled: true}},
		"periodic false": {MCTS: &config.MCTSConfig{Enabled: true, PeriodicEnabled: boolPtr(false)}},
	}
	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			scheduler := NewInferenceScheduler(cfg, &stubKBLister{}, &stubPeriodicInference{})
			if err := scheduler.Start(context.Background()); err != nil {
				t.Fatalf("Start: %v", err)
			}
			if scheduler.started || scheduler.cron != nil {
				t.Fatal("scheduler started while disabled")
			}
		})
	}
}

func TestInferenceSchedulerRejectsInvalidCron(t *testing.T) {
	cfg := &config.Config{MCTS: &config.MCTSConfig{
		Enabled:         true,
		PeriodicEnabled: boolPtr(true),
		PeriodicCron:    "nope",
	}}
	scheduler := NewInferenceScheduler(cfg, &stubKBLister{}, &stubPeriodicInference{})
	if err := scheduler.Start(context.Background()); err == nil {
		t.Fatal("Start accepted an invalid cron expression")
	}
	if scheduler.started {
		t.Fatal("scheduler started with an invalid cron expression")
	}
}

func TestInferenceSchedulerStartsAndStops(t *testing.T) {
	cfg := &config.Config{MCTS: &config.MCTSConfig{
		Enabled:         true,
		PeriodicEnabled: boolPtr(true),
		PeriodicCron:    "0 0 3 * * *",
	}}
	scheduler := NewInferenceScheduler(cfg, &stubKBLister{}, &stubPeriodicInference{})
	if err := scheduler.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !scheduler.started || scheduler.cron == nil {
		t.Fatal("scheduler did not start")
	}
	scheduler.StopWithin(0)
	if scheduler.cron != nil {
		t.Fatal("cron runner not cleared after stop")
	}
}

func TestInferenceSchedulerSweepTriggersWikiKBsOnly(t *testing.T) {
	kbs := []*types.KnowledgeBase{
		{ID: "kb-wiki", TenantID: 1, IndexingStrategy: types.IndexingStrategy{WikiEnabled: true}},
		{ID: "kb-plain", TenantID: 2},
		nil,
	}
	inference := &stubPeriodicInference{}
	scheduler := NewInferenceScheduler(
		&config.Config{MCTS: &config.MCTSConfig{Enabled: true}},
		&stubKBLister{kbs: kbs},
		inference,
	)

	scheduler.sweepOnce(context.Background())

	if len(inference.calls) != 1 || inference.calls[0] != "kb-wiki" {
		t.Fatalf("calls = %v, want [kb-wiki]", inference.calls)
	}
	if len(inference.reasons) != 1 || inference.reasons[0] != types.InferenceReasonPeriodic {
		t.Fatalf("reasons = %v, want [%s]", inference.reasons, types.InferenceReasonPeriodic)
	}
}
