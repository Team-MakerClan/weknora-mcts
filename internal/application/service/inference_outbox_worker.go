package service

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/gorm"
)

const (
	inferenceOutboxInterval   = 30 * time.Second
	inferenceOutboxBatch      = 20
	inferenceOutboxLease      = 5 * time.Minute
	inferenceOutboxMaxTries   = 5
	inferenceOutboxBaseDelay  = 30 * time.Second
	inferenceOutboxTickBudget = 5 * time.Minute
)

// detailedTrigger is implemented by inferenceService. The worker falls back to
// doing nothing when an alternative WikiInferenceService lacks it.
type detailedTrigger interface {
	TriggerInferenceDetailed(
		ctx context.Context, tenantID uint64, kbID, reason string,
	) (TriggerOutcome, error)
}

// InferenceOutboxWorker drains mcts_inference_outbox. It runs its own loop
// instead of reusing the periodic cron so archive/transfer intents do not wait
// for the daily sweep. Both paths call TriggerInference, whose pending/running
// dedupe plus the stable per-KB TaskID keep them from double-triggering.
//
// The worker only consumes rows when mcts is enabled; the terminal
// skipped(soft_deleted) row is written by the delete path regardless.
type InferenceOutboxWorker struct {
	cfg     *config.Config
	repo    interfaces.InferenceOutboxRepository
	kb      interfaces.KnowledgeBaseService
	trigger detailedTrigger

	mu      sync.Mutex
	cancel  context.CancelFunc
	done    chan struct{}
	started bool
}

// NewInferenceOutboxWorker builds the outbox consumer.
func NewInferenceOutboxWorker(
	cfg *config.Config,
	repo interfaces.InferenceOutboxRepository,
	kb interfaces.KnowledgeBaseService,
	inference interfaces.WikiInferenceService,
) *InferenceOutboxWorker {
	w := &InferenceOutboxWorker{cfg: cfg, repo: repo, kb: kb}
	if t, ok := inference.(detailedTrigger); ok {
		w.trigger = t
	}
	return w
}

// Start launches the loop when mcts is enabled at boot. With mcts off it logs
// once and returns, matching the scheduler's "off means no-op" contract.
func (w *InferenceOutboxWorker) Start(ctx context.Context) {
	if w == nil || w.repo == nil || w.trigger == nil {
		return
	}
	if w.cfg == nil || w.cfg.MCTS == nil || !w.cfg.MCTS.Enabled {
		logger.Infof(ctx, "[MCTS] outbox worker idle: mcts disabled")
		return
	}
	w.mu.Lock()
	if w.started {
		w.mu.Unlock()
		return
	}
	loopCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	w.cancel = cancel
	w.done = done
	w.started = true
	w.mu.Unlock()

	go w.loop(loopCtx, done)
	logger.Infof(ctx, "[MCTS] outbox worker started (interval %s)", inferenceOutboxInterval)
}

// Stop cancels the loop and waits for the in-flight tick to return.
func (w *InferenceOutboxWorker) Stop() {
	if w == nil {
		return
	}
	w.mu.Lock()
	cancel := w.cancel
	done := w.done
	w.cancel = nil
	w.done = nil
	w.started = false
	w.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	if done != nil {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			logger.Warnf(context.Background(), "[MCTS] outbox worker still stopping after 5s")
		}
	}
}

func (w *InferenceOutboxWorker) loop(ctx context.Context, done chan struct{}) {
	defer close(done)
	ticker := time.NewTicker(inferenceOutboxInterval)
	defer ticker.Stop()
	w.tick(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.tick(ctx)
		}
	}
}

func (w *InferenceOutboxWorker) tick(ctx context.Context) {
	// Re-check the switch each tick so a reload that disables mcts stops
	// consumption without needing a restart.
	if w.cfg == nil || w.cfg.MCTS == nil || !w.cfg.MCTS.Enabled {
		return
	}
	tctx, cancel := context.WithTimeout(ctx, inferenceOutboxTickBudget)
	defer cancel()

	if n, err := w.repo.RecoverStale(tctx, time.Now()); err != nil {
		logger.Warnf(tctx, "[MCTS] outbox recover stale: %v", err)
	} else if n > 0 {
		logger.Warnf(tctx, "[MCTS] outbox recovered %d stale rows", n)
	}
	rows, err := w.repo.ClaimDue(tctx, time.Now(), inferenceOutboxBatch, inferenceOutboxLease)
	if err != nil {
		logger.Warnf(tctx, "[MCTS] outbox claim due: %v", err)
		return
	}
	for _, row := range rows {
		w.process(tctx, row)
	}
}

func (w *InferenceOutboxWorker) process(ctx context.Context, row *types.MCTSInferenceOutbox) {
	if w.kb != nil {
		kb, err := w.kb.GetKnowledgeBaseByIDOnly(ctx, row.KnowledgeBaseID)
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			w.markSkipped(ctx, row, types.InferenceSkipArchived)
			return
		case err != nil:
			w.fail(ctx, row, err)
			return
		case kb == nil || !kb.IsWikiEnabled():
			w.markSkipped(ctx, row, types.InferenceSkipArchived)
			return
		}
	}
	outcome, err := w.trigger.TriggerInferenceDetailed(
		ctx, row.TenantID, row.KnowledgeBaseID, row.Reason)
	if err != nil {
		w.fail(ctx, row, err)
		return
	}
	if outcome.Skipped {
		reason := outcome.SkipReason
		if reason == "" {
			reason = types.InferenceSkipArchived
		}
		w.markSkipped(ctx, row, reason)
		return
	}
	runID := ""
	if outcome.Run != nil {
		runID = outcome.Run.ID
	}
	if err := w.repo.MarkDone(ctx, row.ID, runID); err != nil {
		logger.Warnf(ctx, "[MCTS] outbox mark done %d: %v", row.ID, err)
	}
}

func (w *InferenceOutboxWorker) markSkipped(
	ctx context.Context, row *types.MCTSInferenceOutbox, reason string,
) {
	if err := w.repo.MarkSkipped(ctx, row.ID, reason); err != nil {
		logger.Warnf(ctx, "[MCTS] outbox mark skipped %d: %v", row.ID, err)
	}
}

func (w *InferenceOutboxWorker) fail(
	ctx context.Context, row *types.MCTSInferenceOutbox, cause error,
) {
	next := time.Now().Add(inferenceOutboxBaseDelay << uint(row.Attempts))
	if row.Attempts+1 >= inferenceOutboxMaxTries {
		// Terminal failure: next_attempt_at=now but attempts hits the cap, so
		// ClaimDue no longer picks it up. Replay is the manual escape hatch.
		next = time.Now()
		logger.Warnf(ctx, "[MCTS] outbox row %d failed after %d attempts: %v",
			row.ID, row.Attempts+1, cause)
	}
	if err := w.repo.MarkFailed(ctx, row.ID, cause.Error(), next); err != nil {
		logger.Warnf(ctx, "[MCTS] outbox mark failed %d: %v", row.ID, err)
	}
}
