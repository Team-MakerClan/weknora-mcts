package service

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/robfig/cron/v3"
)

// inferenceScheduleParser speaks the same six-field (with seconds) dialect as
// the data-source scheduler so operators only learn one cron syntax.
var inferenceScheduleParser = cron.NewParser(
	cron.Second | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor,
)

// ValidateInferenceSchedule accepts the scheduler's cron syntax. An empty
// expression falls back to the documented default and remains valid.
func ValidateInferenceSchedule(spec string) error {
	if spec == "" {
		return nil
	}
	if _, err := inferenceScheduleParser.Parse(spec); err != nil {
		return fmt.Errorf("invalid cron expression %q: %w", spec, err)
	}
	return nil
}

// InferenceScheduler runs the optional periodic MCTS re-inference sweep.
//
// It is off unless mcts.enabled AND mcts.periodic_enabled are both true; with
// either switch off Start is a no-op and the process behaves exactly as it did
// before this scheduler existed. Each tick walks every wiki-enabled knowledge
// base and asks TriggerInference to enqueue a run. Overlap and cross-instance
// duplication are absorbed downstream: TriggerInference skips a KB that already
// has a pending/running run, and the asynq task carries a stable TaskID per KB.
type InferenceScheduler struct {
	cfg       *config.Config
	kbRepo    interfaces.KnowledgeBaseRepository
	inference interfaces.WikiInferenceService

	mu      sync.Mutex
	cron    *cron.Cron
	started bool
}

// NewInferenceScheduler builds the periodic sweep scheduler.
func NewInferenceScheduler(
	cfg *config.Config,
	kbRepo interfaces.KnowledgeBaseRepository,
	inference interfaces.WikiInferenceService,
) *InferenceScheduler {
	return &InferenceScheduler{cfg: cfg, kbRepo: kbRepo, inference: inference}
}

// Start registers and launches the cron runner. It returns nil without doing
// anything when the feature is off, and an error only for an invalid cron
// expression (a misconfiguration worth surfacing at boot).
func (s *InferenceScheduler) Start(ctx context.Context) error {
	if s == nil || s.cfg == nil || !s.cfg.MCTS.PeriodicEnabledOr() {
		return nil
	}
	spec := s.cfg.MCTS.PeriodicCronOr()
	if err := ValidateInferenceSchedule(spec); err != nil {
		return err
	}

	runner := cron.New(cron.WithParser(inferenceScheduleParser), cron.WithChain(
		cron.Recover(cron.DefaultLogger),
		cron.SkipIfStillRunning(cron.DefaultLogger),
	))
	if _, err := runner.AddFunc(spec, s.sweep); err != nil {
		return fmt.Errorf("register mcts periodic sweep: %w", err)
	}

	s.mu.Lock()
	s.cron = runner
	s.started = true
	s.mu.Unlock()

	runner.Start()
	logger.Infof(ctx, "[MCTS] periodic re-inference scheduled: %s", spec)
	return nil
}

// Stop gracefully stops the cron runner.
func (s *InferenceScheduler) Stop() {
	s.StopWithin(0)
}

// StopWithin is Stop with a bound. timeout <= 0 waits until an in-flight sweep
// finishes. Mirrors the data-source scheduler's shutdown contract.
func (s *InferenceScheduler) StopWithin(timeout time.Duration) {
	if s == nil {
		return
	}
	s.mu.Lock()
	runner := s.cron
	s.cron = nil
	s.started = false
	s.mu.Unlock()
	if runner == nil {
		return
	}
	done := runner.Stop()
	if timeout <= 0 {
		<-done.Done()
		return
	}
	select {
	case <-done.Done():
	case <-time.After(timeout):
		logger.Warnf(context.Background(),
			"[MCTS] periodic sweep still running after %s; continuing shutdown", timeout)
	}
}

// sweep is the cron callback. It runs detached from any request context with a
// wall-clock budget so a stuck KB can't hold the cron goroutine forever.
func (s *InferenceScheduler) sweep() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	s.sweepOnce(ctx)
}

// sweepOnce triggers one re-inference per wiki-enabled knowledge base.
// Failures are logged per KB and never abort the sweep.
func (s *InferenceScheduler) sweepOnce(ctx context.Context) {
	if s.inference == nil || s.kbRepo == nil {
		return
	}
	kbs, err := s.kbRepo.ListKnowledgeBases(ctx)
	if err != nil {
		logger.Warnf(ctx, "[MCTS] periodic sweep: list knowledge bases failed: %v", err)
		return
	}
	triggered := 0
	for _, kb := range kbs {
		if kb == nil || !kb.IsWikiEnabled() {
			continue
		}
		run, err := s.inference.TriggerInference(ctx, kb.TenantID, kb.ID, types.InferenceReasonPeriodic)
		if err != nil {
			logger.Warnf(ctx, "[MCTS] periodic sweep: trigger kb %s failed: %v", kb.ID, err)
			continue
		}
		if run != nil {
			triggered++
		}
	}
	logger.Infof(ctx, "[MCTS] periodic sweep: %d/%d wiki knowledge bases triggered", triggered, len(kbs))
}
