package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/application/service/mcts"
	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/google/uuid"
	"github.com/hibiken/asynq"
)

var (
	// ErrMCTSDisabled is returned when mcts.enabled is false.
	ErrMCTSDisabled = errors.New("mcts inference is disabled")
	// ErrNotWikiKnowledgeBase is returned for non-wiki knowledge bases.
	ErrNotWikiKnowledgeBase = errors.New("knowledge base is not wiki-enabled")
	// ErrInferenceRunInFlight is returned when an asynq task with the same
	// per-KB TaskID is already queued.
	ErrInferenceRunInFlight = errors.New("an inference run is already queued for this knowledge base")
)

const (
	inferenceTaskIDPrefix = "mcts:infer:"
	inferenceTaskTimeout  = 30 * time.Minute
	defaultAnchorLimit    = 20
	maxAnchorLimit        = 100
	// inferenceAuditRunIDSuffix gives the retry batch its own judge run id, so
	// retries do not consume the current run's judge quota.
	inferenceAuditRunIDSuffix = ":audit"
)

// InferenceTaskInspector is the small asynq subset used to classify a stable
// TaskID conflict. nil means "assume in flight" (fail safe).
type InferenceTaskInspector interface {
	GetTaskInfo(queue, taskID string) (*asynq.TaskInfo, error)
	DeleteTask(queue, taskID string) error
}

type noopInferenceTaskInspector struct{}

func (noopInferenceTaskInspector) GetTaskInfo(queue, taskID string) (*asynq.TaskInfo, error) {
	return nil, asynq.ErrTaskNotFound
}
func (noopInferenceTaskInspector) DeleteTask(queue, taskID string) error { return nil }

// NewNoopInferenceTaskInspector returns an inspector that always reports a
// missing task, which makes the conflict path treat the existing ID as stale
// and re-enqueue once.
func NewNoopInferenceTaskInspector() InferenceTaskInspector {
	return noopInferenceTaskInspector{}
}

// TriggerOutcome describes whether an outbox intent produced a run.
type TriggerOutcome struct {
	Run        *types.WikiInferenceRun
	Skipped    bool
	SkipReason string
}

// inferenceService orchestrates MCTS runs, persists candidates and applies
// accepted edges through the wiki page service. It is also the asynq handler
// for types.TypeMCTSInfer.
type inferenceService struct {
	cfg       *config.Config
	repo      interfaces.InferenceRepository
	wiki      interfaces.WikiPageService
	kb        interfaces.KnowledgeBaseService
	lint      *WikiLintService
	gate      interfaces.KnowledgeDecider
	judge     interfaces.KnowledgeJudge
	enqueuer  interfaces.TaskEnqueuer
	inspector InferenceTaskInspector
	facts     *inferenceFactStore
	mirror    interfaces.InferredGraphMirror
}

// NewWikiInferenceService builds the inference orchestration service.
func NewWikiInferenceService(
	cfg *config.Config,
	repo interfaces.InferenceRepository,
	wiki interfaces.WikiPageService,
	kb interfaces.KnowledgeBaseService,
	lint *WikiLintService,
	gate interfaces.KnowledgeDecider,
	judge interfaces.KnowledgeJudge,
	enqueuer interfaces.TaskEnqueuer,
	inspector InferenceTaskInspector,
	mirror interfaces.InferredGraphMirror,
) interfaces.WikiInferenceService {
	return &inferenceService{
		cfg:       cfg,
		repo:      repo,
		wiki:      wiki,
		kb:        kb,
		lint:      lint,
		gate:      gate,
		judge:     judge,
		enqueuer:  enqueuer,
		inspector: inspector,
		facts:     newInferenceFactStore(wiki, lint),
		mirror:    mirror,
	}
}

// Run creates a run record and either enqueues it or executes it inline.
func (s *inferenceService) Run(
	ctx context.Context, req *types.WikiInferenceRequest,
) (*types.WikiInferenceRun, error) {
	if req == nil || strings.TrimSpace(req.KnowledgeBaseID) == "" {
		return nil, errors.New("knowledge_base_id is required")
	}
	if s.cfg == nil || s.cfg.MCTS == nil || !s.cfg.MCTS.Enabled {
		return nil, ErrMCTSDisabled
	}
	kb, err := s.kb.GetKnowledgeBaseByIDOnly(ctx, req.KnowledgeBaseID)
	if err != nil {
		return nil, fmt.Errorf("get knowledge base: %w", err)
	}
	if !kb.IsWikiEnabled() {
		return nil, ErrNotWikiKnowledgeBase
	}

	scope := normalizeInferenceScope(req.Scope, req.Limit)
	run := &types.WikiInferenceRun{
		ID:              uuid.NewString(),
		TenantID:        req.TenantID,
		KnowledgeBaseID: req.KnowledgeBaseID,
		Status:          types.WikiInferenceRunPending,
		Scope:           marshalInferenceJSON(scope),
		Stats:           types.JSON("{}"),
	}
	if err := s.repo.CreateRun(ctx, run); err != nil {
		return nil, fmt.Errorf("create inference run: %w", err)
	}

	if req.Async {
		if err := s.enqueue(ctx, run); err != nil {
			run.Status = types.WikiInferenceRunFailed
			run.Error = err.Error()
			_ = s.repo.UpdateRun(ctx, run)
			return run, err
		}
		return run, nil
	}

	if err := s.ExecuteRun(ctx, req.TenantID, req.KnowledgeBaseID, run.ID); err != nil {
		return s.repo.GetRun(ctx, req.KnowledgeBaseID, run.ID)
	}
	return s.repo.GetRun(ctx, req.KnowledgeBaseID, run.ID)
}

func (s *inferenceService) enqueue(ctx context.Context, run *types.WikiInferenceRun) error {
	if s.enqueuer == nil {
		return errors.New("task enqueuer is not configured")
	}
	task, err := newInferenceTask(run)
	if err != nil {
		return err
	}
	if _, err := s.enqueuer.Enqueue(task); err != nil {
		if !errors.Is(err, asynq.ErrTaskIDConflict) {
			return fmt.Errorf("enqueue inference run: %w", err)
		}
		return s.resolveTaskIDConflict(ctx, run)
	}
	return nil
}

func newInferenceTask(run *types.WikiInferenceRun) (*asynq.Task, error) {
	payload := types.WikiInferencePayload{
		TenantID:        run.TenantID,
		KnowledgeBaseID: run.KnowledgeBaseID,
		RunID:           run.ID,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return asynq.NewTask(
		types.TypeMCTSInfer,
		raw,
		asynq.Queue(types.QueueWiki),
		asynq.TaskID(inferenceTaskIDPrefix+run.KnowledgeBaseID),
		asynq.MaxRetry(1),
		asynq.Timeout(inferenceTaskTimeout),
	), nil
}

// resolveTaskIDConflict implements the A-case: keep the stable per-KB TaskID,
// and only when the conflicting task is already archived/completed (no work
// left in it) delete it and enqueue exactly once more. Anything pending,
// scheduled, retrying or active is genuine in-flight work, so the caller is
// told to wait instead of spawning a duplicate.
func (s *inferenceService) resolveTaskIDConflict(
	ctx context.Context, run *types.WikiInferenceRun,
) error {
	if s.inspector == nil {
		return ErrInferenceRunInFlight
	}
	taskID := inferenceTaskIDPrefix + run.KnowledgeBaseID
	info, err := s.inspector.GetTaskInfo(types.QueueWiki, taskID)
	if err != nil {
		if !errors.Is(err, asynq.ErrTaskNotFound) {
			return fmt.Errorf("inspect conflicting task %s: %w", taskID, err)
		}
	} else {
		switch info.State {
		case asynq.TaskStateArchived, asynq.TaskStateCompleted:
			if err := s.inspector.DeleteTask(types.QueueWiki, taskID); err != nil {
				return fmt.Errorf("delete stale task %s: %w", taskID, err)
			}
		default:
			return ErrInferenceRunInFlight
		}
	}
	task, err := newInferenceTask(run)
	if err != nil {
		return err
	}
	if _, err := s.enqueuer.Enqueue(task); err != nil {
		return fmt.Errorf("re-enqueue inference run after cleanup: %w", err)
	}
	return nil
}

// TriggerInference starts one async run for a knowledge base when the reason's
// switch allows it. Runs already pending or running are deduplicated here; the
// stable asynq TaskID is the second line of defence for a race between callers.
func (s *inferenceService) TriggerInference(
	ctx context.Context, tenantID uint64, kbID, reason string,
) (*types.WikiInferenceRun, error) {
	if s.cfg == nil || s.cfg.MCTS == nil || !s.cfg.MCTS.Enabled {
		return nil, nil
	}
	switch reason {
	case types.InferenceReasonIngest:
		if !s.cfg.MCTS.TriggerOnIngestEnabled() {
			return nil, nil
		}
	case types.InferenceReasonPeriodic:
		if !s.cfg.MCTS.PeriodicEnabledOr() {
			return nil, nil
		}
	}
	runs, _, err := s.repo.ListRuns(ctx, kbID, 20, 0)
	if err != nil {
		return nil, err
	}
	for _, run := range runs {
		if run.Status == types.WikiInferenceRunPending || run.Status == types.WikiInferenceRunRunning {
			return nil, nil
		}
	}
	run, err := s.Run(ctx, &types.WikiInferenceRequest{
		TenantID:        tenantID,
		KnowledgeBaseID: kbID,
		Async:           true,
	})
	if errors.Is(err, ErrInferenceRunInFlight) {
		// A concurrent caller won the TaskID race; its run will do the work.
		return nil, nil
	}
	return run, err
}

// TriggerInferenceDetailed is the outbox-facing variant. It reports why no run
// was started (disabled / deduplicated) so the worker can record a terminal
// status instead of treating a nil run as success.
func (s *inferenceService) TriggerInferenceDetailed(
	ctx context.Context, tenantID uint64, kbID, reason string,
) (TriggerOutcome, error) {
	if s.cfg == nil || s.cfg.MCTS == nil || !s.cfg.MCTS.Enabled {
		return TriggerOutcome{Skipped: true, SkipReason: types.InferenceSkipMCTSDisabled}, nil
	}
	run, err := s.TriggerInference(ctx, tenantID, kbID, reason)
	if err != nil {
		return TriggerOutcome{}, err
	}
	if run == nil {
		// A run is already pending/running or another caller won the TaskID
		// race. Treat the intent as satisfied rather than skipped, otherwise the
		// outbox would report a false "archived" outcome.
		return TriggerOutcome{}, nil
	}
	return TriggerOutcome{Run: run}, nil
}

// ExecuteRun runs one inference run identified by runID.
func (s *inferenceService) ExecuteRun(
	ctx context.Context, tenantID uint64, kbID, runID string,
) error {
	if s.cfg == nil || s.cfg.MCTS == nil || !s.cfg.MCTS.Enabled {
		return ErrMCTSDisabled
	}
	run, err := s.repo.GetRun(ctx, kbID, runID)
	if err != nil {
		return fmt.Errorf("get inference run: %w", err)
	}
	if run.Status == types.WikiInferenceRunSucceeded || run.Status == types.WikiInferenceRunReverted {
		return nil
	}

	started := time.Now()
	run.Status = types.WikiInferenceRunRunning
	run.StartedAt = &started
	run.Error = ""
	if err := s.repo.UpdateRun(ctx, run); err != nil {
		return err
	}

	scope := decodeScope(run.Scope)
	anchors, err := s.resolveAnchors(ctx, kbID, scope)
	if err != nil {
		s.finishRun(ctx, run, types.WikiInferenceRunFailed, mcts.Stats{}, nil, err)
		return err
	}

	// Re-judge edges whose previous judge/audit call failed before generating
	// new candidates ("先捞 pending"). Disabled by default (audit_retry_max=0),
	// so the call volume is unchanged unless retries are explicitly enabled.
	retried, retryFailed := s.retryPendingAudits(ctx, kbID, runID)

	stats := mcts.Stats{}
	hypotheses := make([]types.EdgeHypothesis, 0)
	seen := map[string]bool{}
	sources := mcts.BuildSources(s.facts, mctsSourcesConfig(s.cfg))
	searchCfg := mcts.ConfigFromMCTS(kbID, s.cfg.MCTS)
	searchCfg.TenantID = run.TenantID
	anchorErrs := 0

	for _, anchor := range anchors {
		if err := ctx.Err(); err != nil {
			break
		}
		search := mcts.NewDeciderSearch(searchCfg, s.facts, sources, s.gate, s.judge)
		edges, anchorStats := search.RunWithID(ctx, runID, anchor)
		mergeMCTSStats(&stats, anchorStats)
		if anchorStats.SourceErrors > 0 {
			anchorErrs++
		}
		for _, edge := range edges {
			key := types.EdgeKey(kbID, edge.SourceSlug, edge.TargetSlug, edge.RelationType)
			if seen[key] {
				continue
			}
			seen[key] = true
			hypotheses = append(hypotheses, edge)
		}
	}
	stats.JudgeFailed += retryFailed

	links := s.toLinks(run.TenantID, kbID, runID, hypotheses)
	stored, err := s.repo.UpsertLinks(ctx, links)
	if err != nil {
		s.finishRun(ctx, run, types.WikiInferenceRunFailed, stats, links, err)
		return err
	}
	links = stored
	links = append(links, retried...)

	// Judge/audit failures are no longer dropped: keep them as pending audits
	// under the same KB-scoped unique key. The write is best-effort because a
	// bookkeeping failure must not turn an otherwise successful run into a
	// failed one; an applied edge is never downgraded by the repository.
	if pending := s.pendingAuditLinks(run.TenantID, kbID, runID, stats.FailedCandidates, seen); len(pending) > 0 {
		pendingStored, pendingErr := s.repo.UpsertPendingAudits(ctx, pending)
		if pendingErr != nil {
			logger.Warnf(ctx, "mcts infer: record %d pending audits: %v", len(pending), pendingErr)
			anchorErrs++
		} else {
			for _, link := range pendingStored {
				// A failed candidate whose edge is already applied is not
				// downgraded by the repository; keep it out of this run's edge
				// list so its stats and block sync stay accurate.
				if link.AuditStatus == types.WikiInferenceAuditStatusPending {
					links = append(links, link)
				}
			}
		}
	}

	if err := s.linkRunEdges(ctx, runID, links); err != nil {
		s.finishRun(ctx, run, types.WikiInferenceRunFailed, stats, links, err)
		return err
	}
	if s.cfg.MCTS.WriteContentBlockOrDefault() {
		for _, sourceSlug := range appliedSources(links) {
			if err := s.syncContentBlock(ctx, kbID, runID, sourceSlug); err != nil {
				logger.Warnf(ctx, "mcts infer: rebuild content block %s: %v", sourceSlug, err)
				anchorErrs++
			}
		}
	}
	// Mirror after the run is persisted: the graph is a derived index, so a
	// mirror failure must never change the run outcome.
	s.mirrorApplied(ctx, kbID, links)

	status := types.WikiInferenceRunSucceeded
	if anchorErrs > 0 {
		status = types.WikiInferenceRunPartial
	}
	s.finishRun(ctx, run, status, stats, links, nil)
	logger.Infof(
		ctx,
		"mcts infer run %s finished: status=%s anchors=%d edges=%d",
		runID, status, len(anchors), len(links),
	)
	return nil
}

func (s *inferenceService) finishRun(
	ctx context.Context,
	run *types.WikiInferenceRun,
	status string,
	stats mcts.Stats,
	links []*types.WikiInferredLink,
	runErr error,
) {
	finished := time.Now()
	run.Status = status
	run.FinishedAt = &finished
	if runErr != nil {
		run.Error = runErr.Error()
	}
	run.Stats = marshalInferenceJSON(buildRunStats(stats, links, finished.Sub(runStart(run))))
	if err := s.repo.UpdateRun(ctx, run); err != nil {
		logger.Warnf(ctx, "mcts infer: update run %s: %v", run.ID, err)
	}
	// A high failure ratio is an availability signal, not just a log line: it is
	// persisted in run.Stats (failed / failed_ratio) so the breaker and alerting
	// can consume it, and surfaced here for operators.
	if total := stats.JudgeEdges + stats.JudgeFailed; total > 0 {
		ratio := float64(stats.JudgeFailed) / float64(total)
		if ratio >= 0.5 {
			logger.Warnf(
				ctx,
				"mcts infer run %s: judge failure ratio %.2f (%d/%d) is high, check judge availability",
				run.ID, ratio, stats.JudgeFailed, total,
			)
		}
	}
}

// linkRunEdges records the run -> edge associations. The edges themselves are
// KB scoped and shared between runs, so this is the only per-run ownership
// record and the basis of an exact revert.
func (s *inferenceService) linkRunEdges(
	ctx context.Context, runID string, links []*types.WikiInferredLink,
) error {
	ids := make([]int64, 0, len(links))
	for _, link := range links {
		if link != nil && link.ID > 0 {
			ids = append(ids, link.ID)
		}
	}
	return s.repo.LinkRunEdges(ctx, runID, ids)
}

// retryPendingAudits re-judges a bounded batch of edges whose previous judge or
// audit call failed. It is the "下一轮 run 先捞 pending" half of the failure
// policy: retries are opt-in (audit_retry_max > 0), capped per run by the judge
// batch size, and never consume the current run's judge quota because they use
// their own run id.
//
// failCount reports failed retry attempts so the run stats' failed/failed_ratio
// also covers retries, not just fresh candidates.
func (s *inferenceService) retryPendingAudits(
	ctx context.Context, kbID, runID string,
) ([]*types.WikiInferredLink, int) {
	if s.judge == nil || s.cfg == nil || s.cfg.MCTS == nil {
		return nil, 0
	}
	maxRetry := s.cfg.MCTS.Judge.AuditRetryMaxOr()
	if maxRetry <= 0 {
		return nil, 0
	}
	limit := s.cfg.MCTS.Judge.BatchSizeOr()
	if limit <= 0 {
		limit = 8
	}
	now := time.Now()
	pending, err := s.repo.ListPendingAudits(ctx, kbID, maxRetry, limit, now)
	if err != nil {
		logger.Warnf(ctx, "mcts infer: list pending audits: %v", err)
		return nil, 0
	}
	if len(pending) == 0 {
		return nil, 0
	}

	candidates := make([]types.JudgeCandidate, 0, len(pending))
	targets := make([]*types.WikiInferredLink, 0, len(pending))
	for _, link := range pending {
		if link == nil {
			continue
		}
		var evidence []types.Evidence
		if len(link.Evidence) > 0 {
			if err := json.Unmarshal(link.Evidence, &evidence); err != nil {
				logger.Warnf(ctx, "mcts infer: decode pending audit %d evidence: %v", link.ID, err)
				continue
			}
		}
		candidates = append(candidates, types.JudgeCandidate{
			Edge: types.EdgeHypothesis{
				SourceSlug:   link.SourceSlug,
				TargetSlug:   link.TargetSlug,
				RelationType: link.RelationType,
				Evidence:     evidence,
				GateScore:    link.GateScore,
				Source:       link.Source,
			},
			Band:            types.GateBandBypass,
			KnowledgeBaseID: kbID,
		})
		targets = append(targets, link)
	}
	if len(candidates) == 0 {
		return nil, 0
	}

	verdicts := s.judge.JudgeBatch(
		types.WithJudgeRunID(ctx, runID+inferenceAuditRunIDSuffix), candidates,
	)
	backoff := s.cfg.MCTS.Judge.AuditRetryBackoffOr()
	retryAt := now.Add(backoff)
	updated := make([]*types.WikiInferredLink, 0, len(targets))
	applied := make([]*types.WikiInferredLink, 0, len(targets))
	failed := 0

	for i, link := range targets {
		var verdict types.JudgeVerdict
		if i < len(verdicts) {
			verdict = verdicts[i]
		}
		switch {
		case verdict.Failed:
			failed++
			link.RetryCount++
			link.NeedsAudit = true
			link.AuditStatus = types.WikiInferenceAuditStatusPending
			if link.RetryCount >= maxRetry {
				// Budget exhausted: keep needs_audit=true and leave it unapplied
				// for manual review instead of treating it as a rejection.
				link.NextRetryAt = nil
			} else {
				next := retryAt
				link.NextRetryAt = &next
			}
		case verdict.Proxy:
			// Quota exhaustion is not a candidate failure; try again later
			// without burning the retry budget.
			next := retryAt
			link.NextRetryAt = &next
		case verdict.Judged || verdict.Direct:
			score := verdict.Edge.Score
			link.Confidence = score
			link.GateScore = verdict.Edge.GateScore
			link.Status = s.inferenceStatus(score)
			link.JudgeSource = verdict.Edge.JudgeSource
			link.Rationale = verdict.Edge.JudgeReason
			if link.Rationale == "" {
				link.Rationale = verdict.Reason
			}
			link.NeedsAudit = verdict.Direct
			link.AuditStatus = types.WikiInferenceAuditStatusNone
			link.RetryCount = 0
			link.NextRetryAt = nil
			if link.Status == types.WikiInferredLinkApplied {
				appliedAt := now
				link.AppliedAt = &appliedAt
				applied = append(applied, link)
			}
		default:
			// No verdict for this slot: keep it pending for the next pass.
			next := retryAt
			link.NextRetryAt = &next
		}
		if err := s.repo.UpdateLinkAudit(ctx, kbID, link); err != nil {
			logger.Warnf(ctx, "mcts infer: update pending audit %d: %v", link.ID, err)
			continue
		}
		updated = append(updated, link)
	}

	if len(applied) > 0 {
		ids := make([]int64, 0, len(applied))
		for _, link := range applied {
			ids = append(ids, link.ID)
		}
		if err := s.repo.LinkRunEdges(ctx, runID, ids); err != nil {
			logger.Warnf(ctx, "mcts infer: link retried audits to run: %v", err)
		}
		if s.cfg.MCTS.WriteContentBlockOrDefault() {
			for _, sourceSlug := range appliedSources(applied) {
				if err := s.syncContentBlock(ctx, kbID, runID, sourceSlug); err != nil {
					logger.Warnf(ctx, "mcts infer: rebuild content block %s after retry: %v", sourceSlug, err)
				}
			}
		}
		s.mirrorApplied(ctx, kbID, applied)
	}
	logger.Infof(
		ctx,
		"mcts infer run %s: retried %d pending audits (failed=%d, applied=%d)",
		runID, len(updated), failed, len(applied),
	)
	return updated, failed
}

// pendingAuditLinks builds the pending-audit rows for candidates whose judge or
// audit call failed. seen holds the edges this run already accepted, so a
// failure reported for the same edge under another anchor cannot overwrite a
// successful result. Duplicate failures inside one run collapse to one row,
// which the KB-scoped unique key enforces again at the database level.
func (s *inferenceService) pendingAuditLinks(
	tenantID uint64, kbID, runID string,
	candidates []types.EdgeHypothesis, seen map[string]bool,
) []*types.WikiInferredLink {
	if len(candidates) == 0 {
		return nil
	}
	now := time.Now()
	var next *time.Time
	if retryMax := s.cfg.MCTS.Judge.AuditRetryMaxOr(); retryMax > 0 {
		at := now.Add(s.cfg.MCTS.Judge.AuditRetryBackoffOr())
		next = &at
	}
	links := make([]*types.WikiInferredLink, 0, len(candidates))
	dedupe := make(map[string]bool, len(candidates))
	for _, edge := range candidates {
		if edge.SourceSlug == "" || edge.TargetSlug == "" || edge.SourceSlug == edge.TargetSlug {
			continue
		}
		relation := edge.RelationType
		if relation == "" {
			relation = "related_to"
		}
		key := types.EdgeKey(kbID, edge.SourceSlug, edge.TargetSlug, relation)
		if seen[key] || dedupe[key] {
			continue
		}
		dedupe[key] = true
		links = append(links, &types.WikiInferredLink{
			RunID:           runID,
			TenantID:        tenantID,
			KnowledgeBaseID: kbID,
			SourceSlug:      edge.SourceSlug,
			TargetSlug:      edge.TargetSlug,
			RelationType:    relation,
			GateScore:       edge.GateScore,
			EvidenceHash:    evidenceHash(edge),
			Evidence:        marshalInferenceJSON(edge.Evidence),
			NeedsAudit:      true,
			AuditStatus:     types.WikiInferenceAuditStatusPending,
			Source:          edge.Source,
			Status:          types.WikiInferredLinkPendingReview,
			RetryCount:      0,
			NextRetryAt:     next,
			CreatedAt:       now,
			UpdatedAt:       now,
		})
	}
	return links
}

// ApplyInferredLink marks one edge as applied and refreshes its page block.
func (s *inferenceService) ApplyInferredLink(
	ctx context.Context, kbID, runID string, edge *types.WikiInferredLink,
) error {
	if edge == nil {
		return errors.New("edge is required")
	}
	if _, err := s.repo.MarkLinksStatus(
		ctx, kbID, []int64{edge.ID}, types.WikiInferredLinkApplied,
	); err != nil {
		return err
	}
	mirrored := *edge
	mirrored.Status = types.WikiInferredLinkApplied
	s.mirrorApplied(ctx, kbID, []*types.WikiInferredLink{&mirrored})
	if s.cfg == nil || s.cfg.MCTS == nil || !s.cfg.MCTS.WriteContentBlockOrDefault() {
		return nil
	}
	return s.syncContentBlock(ctx, kbID, runID, edge.SourceSlug)
}

// RevertInferredLink reverts the edges one run produced. Edges are knowledge
// base scoped and shared between runs, so revert drops this run's associations
// first and only deletes an edge once no run references it any more. A page
// whose inferred section was edited outside the writer is skipped and flagged
// before anything is removed, so human edits survive.
func (s *inferenceService) RevertInferredLink(
	ctx context.Context, kbID, runID string, edgeIDs []int64,
) (int64, error) {
	all, err := s.repo.ListLinksByRun(ctx, kbID, runID)
	if err != nil {
		return 0, err
	}
	wanted := make(map[int64]bool, len(edgeIDs))
	for _, id := range edgeIDs {
		wanted[id] = true
	}
	idsBySource := map[string][]int64{}
	linksBySource := map[string][]*types.WikiInferredLink{}
	shaBySource := map[string]string{}
	for _, link := range all {
		if len(wanted) > 0 && !wanted[link.ID] {
			continue
		}
		idsBySource[link.SourceSlug] = append(idsBySource[link.SourceSlug], link.ID)
		linksBySource[link.SourceSlug] = append(linksBySource[link.SourceSlug], link)
		if shaBySource[link.SourceSlug] == "" && link.ContentBlockSHA != "" {
			shaBySource[link.SourceSlug] = link.ContentBlockSHA
		}
	}
	if len(idsBySource) == 0 {
		return 0, nil
	}

	writeBlocks := s.cfg != nil && s.cfg.MCTS != nil && s.cfg.MCTS.WriteContentBlockOrDefault()
	sources := make([]string, 0, len(idsBySource))
	for slug := range idsBySource {
		sources = append(sources, slug)
	}
	sort.Strings(sources)

	var affected int64
	skipped := false
	for _, slug := range sources {
		ids := idsBySource[slug]
		// Check the hash captured before anything changes: a conflicting page
		// keeps its associations and edges so the revert can be retried after
		// the human edit is reconciled.
		if writeBlocks && s.contentBlockConflicts(ctx, kbID, slug, shaBySource[slug]) {
			skipped = true
			if _, err := s.repo.MarkContentConflict(ctx, kbID, slug); err != nil {
				logger.Warnf(ctx, "mcts infer: mark content conflict %s: %v", slug, err)
			}
			logger.Warnf(
				ctx,
				"mcts infer: skip revert block %s/%s: block was edited outside the writer",
				kbID, slug,
			)
			continue
		}
		deleted, err := s.repo.DeleteRunLinks(ctx, runID, ids)
		if err != nil {
			return affected, err
		}
		affected += deleted
		if _, err := s.repo.DeleteOrphanLinks(ctx, kbID, ids); err != nil {
			return affected, err
		}
		s.revertMirror(ctx, kbID, slug, linksBySource[slug])
		if writeBlocks {
			// The block now renders whatever the remaining runs still hold for
			// this source, which is empty when this run was the only producer.
			if err := s.syncContentBlockChecked(ctx, kbID, runID, slug, "", false); err != nil {
				logger.Warnf(ctx, "mcts infer: revert block %s: %v", slug, err)
			}
		}
	}
	if len(wanted) == 0 && !skipped {
		if run, err := s.repo.GetRun(ctx, kbID, runID); err == nil {
			run.Status = types.WikiInferenceRunReverted
			_ = s.repo.UpdateRun(ctx, run)
		}
	}
	return affected, nil
}

// contentBlockConflicts reports whether the page's inferred section no longer
// matches the stored hash. A hash written by the pre-KB-key scheme (one hash per
// run block) still matches one of the blocks, so merged pages are not reported
// as human-edited on their first write after migration 000139/000055.
func (s *inferenceService) contentBlockConflicts(
	ctx context.Context, kbID, sourceSlug, storedSHA string,
) bool {
	if storedSHA == "" {
		return false
	}
	page, err := s.wiki.GetPageBySlug(ctx, kbID, sourceSlug)
	if err != nil || page == nil {
		return false
	}
	return inferenceSectionSHA(page.Content) != storedSHA &&
		!inferenceBlockSHAMatch(page.Content, storedSHA)
}

// mirrorEnabled reports whether applied edges should be mirrored into Neo4j.
// It is opt-in and requires mcts.enabled, so turning either switch off keeps
// the previous behaviour exactly.
func (s *inferenceService) mirrorEnabled() bool {
	return s.mirror != nil && s.cfg != nil && s.cfg.MCTS != nil &&
		s.cfg.MCTS.Neo4jMirrorEnabledOr()
}

// mirrorApplied mirrors the applied subset of links. Only applied edges are
// visible to retrieval; proposed/rejected rows are left out. Replaying the
// same edge is idempotent at the graph layer.
func (s *inferenceService) mirrorApplied(
	ctx context.Context, kbID string, links []*types.WikiInferredLink,
) {
	if !s.mirrorEnabled() {
		return
	}
	edges := s.mirrorEdges(ctx, kbID, links)
	if len(edges) == 0 {
		return
	}
	if err := s.mirror.UpsertInferredEdges(ctx, kbID, edges); err != nil {
		logger.Warnf(ctx, "mcts infer: mirror inferred edges: %v", err)
	}
}

// mirrorEdges resolves the page title and cited chunks of each endpoint. The
// chunks are what lets ENTITY_SEARCH return evidence for a mirror hit; an
// unresolvable page falls back to its slug so the edge is still queryable.
func (s *inferenceService) mirrorEdges(
	ctx context.Context, kbID string, links []*types.WikiInferredLink,
) []types.InferredGraphEdge {
	nodes := make(map[string]types.InferredGraphNode, len(links)*2)
	load := func(slug string) types.InferredGraphNode {
		if node, ok := nodes[slug]; ok {
			return node
		}
		node := types.InferredGraphNode{Slug: slug, Name: slug}
		if page, err := s.wiki.GetPageBySlug(ctx, kbID, slug); err == nil && page != nil {
			if page.Title != "" {
				node.Name = page.Title
			}
			node.Chunks = append([]string(nil), page.ChunkRefs...)
		}
		nodes[slug] = node
		return node
	}
	edges := make([]types.InferredGraphEdge, 0, len(links))
	for _, link := range links {
		if link == nil || link.Status != types.WikiInferredLinkApplied {
			continue
		}
		edges = append(edges, types.InferredGraphEdge{
			Source:       load(link.SourceSlug),
			Target:       load(link.TargetSlug),
			RelationType: link.RelationType,
			RunID:        link.RunID,
			Confidence:   link.Confidence,
		})
	}
	return edges
}

// revertMirror removes mirrored edges that lost their last applied owner. The
// edges passed here belonged to the reverted run; an edge another run still
// applies stays in the graph.
func (s *inferenceService) revertMirror(
	ctx context.Context, kbID, slug string, links []*types.WikiInferredLink,
) {
	if !s.mirrorEnabled() || len(links) == 0 {
		return
	}
	applied, err := s.repo.ListAppliedForSlugs(ctx, kbID, []string{slug})
	if err != nil {
		logger.Warnf(ctx, "mcts infer: reload applied edges for %s: %v", slug, err)
		return
	}
	keep := make(map[string]bool, len(applied))
	for _, link := range applied {
		if link == nil {
			continue
		}
		keep[types.EdgeKey(
			kbID, link.SourceSlug, link.TargetSlug, link.RelationType,
		)] = true
	}
	stale := make([]types.InferredGraphEdge, 0, len(links))
	for _, link := range links {
		if link == nil || keep[types.EdgeKey(
			kbID, link.SourceSlug, link.TargetSlug, link.RelationType,
		)] {
			continue
		}
		stale = append(stale, types.InferredGraphEdge{
			Source:       types.InferredGraphNode{Slug: link.SourceSlug},
			Target:       types.InferredGraphNode{Slug: link.TargetSlug},
			RelationType: link.RelationType,
			RunID:        link.RunID,
			Confidence:   link.Confidence,
		})
	}
	if len(stale) == 0 {
		return
	}
	if err := s.mirror.DeleteInferredEdges(ctx, kbID, stale); err != nil {
		logger.Warnf(ctx, "mcts infer: delete mirrored inferred edges: %v", err)
	}
}

// Revert implements the service API.
func (s *inferenceService) Revert(
	ctx context.Context, req *types.WikiInferenceRevertRequest,
) (int64, error) {
	if req == nil || req.KnowledgeBaseID == "" || req.RunID == "" {
		return 0, errors.New("knowledge_base_id and run_id are required")
	}
	return s.RevertInferredLink(ctx, req.KnowledgeBaseID, req.RunID, req.EdgeIDs)
}

func (s *inferenceService) ListRuns(
	ctx context.Context, kbID string, limit, offset int,
) ([]*types.WikiInferenceRun, int64, error) {
	return s.repo.ListRuns(ctx, kbID, limit, offset)
}

func (s *inferenceService) GetRun(
	ctx context.Context, kbID, runID string,
) (*types.WikiInferenceRunView, error) {
	run, err := s.repo.GetRun(ctx, kbID, runID)
	if err != nil {
		return nil, err
	}
	links, err := s.repo.ListLinksByRun(ctx, kbID, runID)
	if err != nil {
		return nil, err
	}
	return &types.WikiInferenceRunView{WikiInferenceRun: run, Links: links}, nil
}

// ListAppliedLinks is used by the INFER_EXPAND retrieval plugin.
func (s *inferenceService) ListAppliedLinks(
	ctx context.Context, kbID string, slugs []string,
) ([]*types.WikiInferredLink, error) {
	return s.repo.ListAppliedForSlugs(ctx, kbID, slugs)
}

func (s *inferenceService) resolveAnchors(
	ctx context.Context, kbID string, scope types.WikiInferenceScope,
) ([]string, error) {
	limit := scope.Limit
	if limit <= 0 {
		limit = defaultAnchorLimit
		if s.cfg != nil && s.cfg.MCTS != nil {
			limit = s.cfg.MCTS.MaxAnchorsOr()
		}
	}
	if limit > maxAnchorLimit {
		limit = maxAnchorLimit
	}

	var anchors []string
	switch scope.Mode {
	case types.WikiInferenceScopeSlugs:
		for _, slug := range scope.Slugs {
			slug = strings.TrimSpace(slug)
			if slug == "" {
				continue
			}
			page, err := s.wiki.GetPageBySlug(ctx, kbID, slug)
			if err == nil && page != nil && page.Status != types.WikiPageStatusArchived {
				anchors = append(anchors, slug)
			}
		}
	case types.WikiInferenceScopeOrphans:
		if s.lint == nil {
			return nil, nil
		}
		report, err := s.lint.RunLint(ctx, kbID)
		if err != nil {
			return nil, err
		}
		for _, issue := range report.Issues {
			if issue.Type == LintIssueOrphanPage && issue.PageSlug != "" {
				anchors = append(anchors, issue.PageSlug)
			}
		}
	default:
		for _, pageType := range []string{types.WikiPageTypeEntity, types.WikiPageTypeConcept} {
			pages, err := s.wiki.ListByType(ctx, kbID, pageType)
			if err != nil {
				return nil, err
			}
			for _, page := range pages {
				if page == nil || page.Status == types.WikiPageStatusArchived {
					continue
				}
				anchors = append(anchors, page.Slug)
			}
		}
	}

	anchors = dedupeStrings(anchors)
	sort.Strings(anchors)
	if len(anchors) > limit {
		anchors = anchors[:limit]
	}
	return anchors, nil
}

func (s *inferenceService) toLinks(
	tenantID uint64, kbID, runID string, hypotheses []types.EdgeHypothesis,
) []*types.WikiInferredLink {
	now := time.Now()
	links := make([]*types.WikiInferredLink, 0, len(hypotheses))
	for _, edge := range hypotheses {
		if edge.Proxy || !edgeWritable(edge) {
			continue
		}
		if edge.SourceSlug == "" || edge.TargetSlug == "" || edge.SourceSlug == edge.TargetSlug {
			continue
		}
		relation := edge.RelationType
		if relation == "" {
			relation = "related_to"
		}
		link := &types.WikiInferredLink{
			RunID:           runID,
			TenantID:        tenantID,
			KnowledgeBaseID: kbID,
			SourceSlug:      edge.SourceSlug,
			TargetSlug:      edge.TargetSlug,
			RelationType:    relation,
			Confidence:      edge.Score,
			GateScore:       edge.GateScore,
			EvidenceHash:    evidenceHash(edge),
			Evidence:        marshalInferenceJSON(edge.Evidence),
			NeedsAudit:      edge.NeedsAudit,
			AuditStatus:     types.WikiInferenceAuditStatusNone,
			Rationale:       edge.JudgeReason,
			Source:          edge.Source,
			JudgeSource:     edge.JudgeSource,
			Status:          s.inferenceStatus(edge.Score),
		}
		if link.Status == types.WikiInferredLinkApplied {
			link.AppliedAt = &now
		}
		links = append(links, link)
	}
	return links
}

func (s *inferenceService) syncContentBlock(
	ctx context.Context, kbID, runID, sourceSlug string,
) error {
	return s.syncContentBlockChecked(ctx, kbID, runID, sourceSlug, "", true)
}

// syncContentBlockChecked is the single write path for both apply and revert.
// storedSHA is the hash recorded by the previous write; when it is non-empty
// and the page's inferred section no longer matches, a human edited inside the
// markers. The writer then skips the page instead of overwriting, and (for a
// normal write) flags the source's edges with audit_status=content_conflict so
// the page surfaces for manual review.
//
// The hash is section scoped, not block scoped: one page can carry blocks from
// several runs, and one edge row is shared by all of them, so a per-block hash
// could not be stored on the row. inferenceBlockSHAMatch keeps hashes written
// before the KB-key migration working (the recompute is on demand, at the first
// write after the upgrade, because only Go can reproduce the rendered text).
//
// Trade-off: skip-and-flag is the smallest safe policy. A three-way merge or a
// diff prompt would preserve more automation but needs the pre-edit text, which
// the page content no longer carries. Losing human edits is the one outcome we
// refuse, so the skip wins.
func (s *inferenceService) syncContentBlockChecked(
	ctx context.Context, kbID, runID, sourceSlug, storedSHA string, markConflict bool,
) error {
	if s.cfg == nil || s.cfg.MCTS == nil || !s.cfg.MCTS.WriteContentBlockOrDefault() {
		return nil
	}
	page, err := s.wiki.GetPageBySlug(ctx, kbID, sourceSlug)
	if err != nil || page == nil {
		return err
	}
	links, err := s.repo.ListAppliedByRunSource(ctx, kbID, runID, sourceSlug)
	if err != nil {
		return err
	}
	if storedSHA == "" {
		storedSHA = storedBlockSHA(links)
	}
	if storedSHA != "" &&
		inferenceSectionSHA(page.Content) != storedSHA &&
		!inferenceBlockSHAMatch(page.Content, storedSHA) {
		if markConflict {
			if _, err := s.repo.MarkContentConflict(ctx, kbID, sourceSlug); err != nil {
				logger.Warnf(ctx, "mcts infer: mark content conflict %s: %v", sourceSlug, err)
			}
		}
		logger.Warnf(
			ctx,
			"mcts infer: skip content block %s/%s: block was edited outside the writer",
			kbID, sourceSlug,
		)
		return nil
	}
	body := renderInferenceBlock(links)
	next := upsertInferenceBlock(page.Content, runID, body)
	if next != page.Content {
		page.Content = next
		if err := s.wiki.UpdateAutoLinkedContent(ctx, page); err != nil {
			return err
		}
	}
	return s.repo.UpdateContentBlockSHA(ctx, kbID, sourceSlug, inferenceSectionSHA(next))
}

// storedBlockSHA returns the section hash recorded on any applied link of the
// page. Every edge rendered into one source page shares the same section hash.
func storedBlockSHA(links []*types.WikiInferredLink) string {
	for _, link := range links {
		if link != nil && link.ContentBlockSHA != "" {
			return link.ContentBlockSHA
		}
	}
	return ""
}

func edgeWritable(edge types.EdgeHypothesis) bool {
	// Gate-only direct passes are writable, but a judge rejection must never be.
	return edge.Score > 0
}

// inferenceStatus buckets a judge score into the persisted link status. The
// bands come from mcts.accept_threshold / review_threshold / weak_threshold so
// config is the single source of truth.
func (s *inferenceService) inferenceStatus(score float64) string {
	accept := config.DefaultMCTSAcceptThreshold
	review := config.DefaultMCTSReviewThreshold
	weak := config.DefaultMCTSWeakThreshold
	if s.cfg != nil && s.cfg.MCTS != nil {
		accept = s.cfg.MCTS.AcceptThresholdOr()
		review = s.cfg.MCTS.ReviewThresholdOr()
		weak = s.cfg.MCTS.WeakThresholdOr()
	}
	switch {
	case score >= accept:
		return types.WikiInferredLinkApplied
	case score >= review:
		return types.WikiInferredLinkPendingReview
	case score >= weak:
		return types.WikiInferredLinkWeak
	default:
		return types.WikiInferredLinkRejected
	}
}

func evidenceHash(edge types.EdgeHypothesis) string {
	raw, err := json.Marshal(struct {
		Source   string           `json:"source"`
		Target   string           `json:"target"`
		Relation string           `json:"relation"`
		Evidence []types.Evidence `json:"evidence"`
	}{
		Source:   edge.SourceSlug,
		Target:   edge.TargetSlug,
		Relation: edge.RelationType,
		Evidence: edge.Evidence,
	})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func appliedSources(links []*types.WikiInferredLink) []string {
	seen := map[string]bool{}
	out := make([]string, 0)
	for _, link := range links {
		if link.Status != types.WikiInferredLinkApplied || seen[link.SourceSlug] {
			continue
		}
		seen[link.SourceSlug] = true
		out = append(out, link.SourceSlug)
	}
	sort.Strings(out)
	return out
}

func normalizeInferenceScope(scope types.WikiInferenceScope, fallbackLimit int) types.WikiInferenceScope {
	switch scope.Mode {
	case types.WikiInferenceScopeSlugs, types.WikiInferenceScopeOrphans, types.WikiInferenceScopeAll:
	default:
		scope.Mode = types.WikiInferenceScopeAll
	}
	if scope.Limit <= 0 {
		scope.Limit = fallbackLimit
	}
	return scope
}

func decodeScope(raw types.JSON) types.WikiInferenceScope {
	var scope types.WikiInferenceScope
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &scope)
	}
	return normalizeInferenceScope(scope, 0)
}

func marshalInferenceJSON(value interface{}) types.JSON {
	raw, err := json.Marshal(value)
	if err != nil {
		return types.JSON("{}")
	}
	return types.JSON(raw)
}

func mctsSourcesConfig(cfg *config.Config) *config.MCTSSourcesConfig {
	if cfg == nil || cfg.MCTS == nil {
		return nil
	}
	return cfg.MCTS.Sources
}

func mergeMCTSStats(dst *mcts.Stats, src mcts.Stats) {
	dst.Iterations += src.Iterations
	dst.Expansions += src.Expansions
	dst.Nodes += src.Nodes
	dst.CandidatesGenerated += src.CandidatesGenerated
	dst.CandidatesPruned += src.CandidatesPruned
	dst.SourceErrors += src.SourceErrors
	dst.LeafEvaluations += src.LeafEvaluations
	dst.GateCalls += src.GateCalls
	dst.GateBatches += src.GateBatches
	dst.GateDropped += src.GateDropped
	dst.GateBypassed += src.GateBypassed
	dst.GateErrors += src.GateErrors
	dst.JudgeCalls += src.JudgeCalls
	dst.JudgeEdges += src.JudgeEdges
	dst.JudgeFailed += src.JudgeFailed
	dst.FailedCandidates = append(dst.FailedCandidates, src.FailedCandidates...)
	dst.DirectPasses += src.DirectPasses
	dst.ProxyValues += src.ProxyValues
	dst.EdgesProduced += src.EdgesProduced
	dst.Duration += src.Duration
	if src.MaxDepthReached > dst.MaxDepthReached {
		dst.MaxDepthReached = src.MaxDepthReached
	}
}

func buildRunStats(stats mcts.Stats, links []*types.WikiInferredLink, duration time.Duration) map[string]interface{} {
	counts := map[string]int{}
	for _, link := range links {
		counts[link.Status]++
	}
	failedRatio := 0.0
	if judged := stats.JudgeEdges + stats.JudgeFailed; judged > 0 {
		failedRatio = float64(stats.JudgeFailed) / float64(judged)
	}
	return map[string]interface{}{
		"iterations":        stats.Iterations,
		"expansions":        stats.Expansions,
		"candidates":        stats.CandidatesGenerated,
		"candidates_pruned": stats.CandidatesPruned,
		"source_errors":     stats.SourceErrors,
		"gate_calls":        stats.GateCalls,
		"judge_calls":       stats.JudgeCalls,
		"direct_passes":     stats.DirectPasses,
		"proxy_values":      stats.ProxyValues,
		// failed counts judge/audit calls that failed and were kept as pending
		// audits. failed_ratio feeds the circuit-breaker / alerting threshold
		// instead of leaving failures visible only in logs.
		"failed":         stats.JudgeFailed,
		"failed_ratio":   failedRatio,
		"edges":          len(links),
		"applied":        counts[types.WikiInferredLinkApplied],
		"pending_review": counts[types.WikiInferredLinkPendingReview],
		"weak":           counts[types.WikiInferredLinkWeak],
		"rejected":       counts[types.WikiInferredLinkRejected],
		"duration_ms":    duration.Milliseconds(),
	}
}

func runStart(run *types.WikiInferenceRun) time.Time {
	if run.StartedAt != nil {
		return *run.StartedAt
	}
	return run.CreatedAt
}
