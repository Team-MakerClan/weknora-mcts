package decider

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

const (
	// circuitFailureThreshold is the number of consecutive batch failures
	// after which the gate is bypassed without trying.
	circuitFailureThreshold = 3
	// circuitCooldown is how long the gate stays bypassed once the circuit
	// opens (4.3.2).
	circuitCooldown = 5 * time.Minute

	healthPollInitial    = 200 * time.Millisecond
	healthPollFactor     = 1.5
	healthPollMax        = 2 * time.Second
	healthRequestTimeout = time.Second
	warmupTimeout        = 5 * time.Second
)

// Manager owns the OpenDecider-nano sidecar and implements the coarse gate.
// It fails open: every failure degrades to band=bypass, so the MCTS run keeps
// going on the pure LLM path.
type Manager struct {
	cfg    *config.DeciderConfig
	gate   *gate
	client *systemoneClient
	batch  *batcher
	spawn  spawnFunc
	now    func() time.Time
	// breaker is shared with the judge: while open the gate bypasses every
	// candidate so the LLM judge decides.
	breaker *auditBreaker
	// translator converts Chinese candidates under zh_mode=translate. Nil
	// means translation is unavailable and those candidates bypass.
	translator       Translator
	translateTimeout time.Duration

	procMu sync.Mutex
	proc   *sidecarProcess

	stateMu  sync.RWMutex
	state    string
	lastErr  string
	loadMS   int64
	warmupMS int64

	bootMu sync.Mutex

	retrying atomic.Bool
	stopping atomic.Bool
	stopOnce sync.Once
	stopCh   chan struct{}
	lifeCtx  context.Context
	lifeStop context.CancelFunc

	circuitMu    sync.Mutex
	failures     int
	circuitUntil time.Time

	counterMu sync.Mutex
	counters  types.DeciderCounters
}

var _ interfaces.KnowledgeDecider = (*Manager)(nil)

// NewManager builds the gate from configuration. Construction only validates
// and stores settings; the expensive work happens in Boot.
func NewManager(cfg *config.Config, translator Translator) *Manager {
	var deciderCfg *config.DeciderConfig
	var gateCfg *config.MCTSGateConfig
	if cfg != nil {
		deciderCfg = cfg.Decider
		if cfg.MCTS != nil {
			gateCfg = cfg.MCTS.Gate
		}
	}
	if deciderCfg == nil {
		deciderCfg = &config.DeciderConfig{}
	}
	lifeCtx, lifeStop := context.WithCancel(context.Background())
	return &Manager{
		cfg:              deciderCfg,
		gate:             newGate(gateCfg),
		client:           newSystemoneClient(deciderCfg, gateCfg),
		batch:            newBatcher(deciderCfg),
		spawn:            exec.Command,
		now:              time.Now,
		breaker:          auditBreakerFor(gateCfg),
		translator:       translator,
		translateTimeout: gateCfg.TranslateTimeoutOr(),
		state:            types.DeciderStateStopped,
		stopCh:           make(chan struct{}),
		lifeCtx:          lifeCtx,
		lifeStop:         lifeStop,
		counters:         types.DeciderCounters{Bands: map[string]int64{}},
	}
}

// Boot runs spawn → /health → /v1/systemone probe → /batch warmup. With
// required=false a failure only degrades the gate (and schedules a background
// retry); the returned error is reserved for required=true deployments.
func (m *Manager) Boot(ctx context.Context) error {
	if !m.cfg.IsEnabled() {
		m.setState(types.DeciderStateStopped, "")
		return nil
	}
	m.bootMu.Lock()
	defer m.bootMu.Unlock()
	if m.currentState() == types.DeciderStateReady {
		return nil
	}
	m.setState(types.DeciderStateBooting, "")
	if err := m.bootSteps(ctx); err != nil {
		m.setState(types.DeciderStateDegraded, err.Error())
		logger.Warnf(ctx, "[decider] gate unavailable, bypassing: %v", err)
		if m.cfg.Required {
			return err
		}
		m.startRetryLoop()
		return nil
	}
	logger.Infof(ctx, "[decider] gate ready model=%s load_ms=%d", m.client.model, m.loadMSValue())
	return nil
}

func (m *Manager) bootSteps(ctx context.Context) error {
	bootCtx, cancel := context.WithTimeout(ctx, m.cfg.BootTimeoutOr())
	defer cancel()
	started := m.now()

	if err := m.ensureProcess(); err != nil {
		return err
	}
	if err := m.waitHealth(bootCtx); err != nil {
		return err
	}
	m.setLoadMS(m.now().Sub(started).Milliseconds())
	if err := m.probe(ctx); err != nil {
		return err
	}
	if m.cfg.WarmupEnabled() {
		m.warmup(ctx)
	}
	m.setState(types.DeciderStateReady, "")
	return nil
}

// ensureProcess spawns the sidecar when manage_process=true. The command is
// fully configurable (process_bin/process_args), and m.spawn is a field so a
// test can replace it.
func (m *Manager) ensureProcess() error {
	if !m.cfg.ManageProcessEnabled() {
		return nil
	}
	if m.cfg.ModeOr() != config.DeciderModeSidecar {
		return fmt.Errorf("decider mode %q is not available in this build", m.cfg.ModeOr())
	}
	m.procMu.Lock()
	defer m.procMu.Unlock()
	if m.proc != nil && m.proc.running() {
		return nil
	}
	proc := newSidecarProcess(m.cfg.ProcessBinOr(), m.cfg.ProcessArgsOr(), m.spawn)
	if err := proc.start(); err != nil {
		return fmt.Errorf("spawn sidecar %q: %w", m.cfg.ProcessBinOr(), err)
	}
	m.proc = proc
	go m.watchProcess(proc)
	return nil
}

func (m *Manager) watchProcess(proc *sidecarProcess) {
	<-proc.wait()
	if proc.wasStopped() || m.stopping.Load() {
		return
	}
	msg := "sidecar exited unexpectedly"
	if err := proc.exitError(); err != nil {
		msg = fmt.Sprintf("sidecar exited: %v", err)
	}
	if tail := proc.outputTail(); len(tail) > 0 {
		logger.Warnf(context.Background(), "[decider] sidecar output tail: %s", strings.Join(tail, " | "))
	}
	logger.Warnf(context.Background(), "[decider] %s; gate degraded (bypass)", msg)
	m.setState(types.DeciderStateDegraded, msg)
	m.startRetryLoop()
}

// waitHealth polls GET /health with 200ms → 2s exponential backoff until the
// boot deadline. It only proves the process is alive.
func (m *Manager) waitHealth(ctx context.Context) error {
	delay := healthPollInitial
	var lastErr error
	for {
		reqCtx, cancel := context.WithTimeout(ctx, healthRequestTimeout)
		err := m.client.health(reqCtx)
		cancel()
		if err == nil {
			return nil
		}
		lastErr = err
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("sidecar health check timed out after %s: %w", m.cfg.BootTimeoutOr(), lastErr)
		case <-timer.C:
		}
		delay = time.Duration(float64(delay) * healthPollFactor)
		if delay > healthPollMax {
			delay = healthPollMax
		}
	}
}

// probe is the readiness criterion: a real /v1/systemone inference, not just
// a live /health.
func (m *Manager) probe(ctx context.Context) error {
	var lastErr error
	for i := 0; i < m.cfg.ProbeRetriesOr(); i++ {
		probeCtx, cancel := context.WithTimeout(ctx, m.cfg.ProbeTimeoutOr())
		err := m.client.probe(probeCtx)
		cancel()
		if err == nil {
			return nil
		}
		lastErr = err
	}
	return fmt.Errorf("systemone probe failed after %d attempts: %w", m.cfg.ProbeRetriesOr(), lastErr)
}

// warmup measures p50 on a few English samples. A warmup failure is only a
// warning: the probe already proved the service can infer.
func (m *Manager) warmup(ctx context.Context) {
	wctx, cancel := context.WithTimeout(ctx, warmupTimeout)
	defer cancel()
	p50, err := m.client.warmup(wctx, m.cfg.WarmupSamplesOr())
	if err != nil {
		logger.Warnf(ctx, "[decider] warmup failed (gate stays ready): %v", err)
		return
	}
	m.setWarmupMS(p50)
	logger.Infof(ctx, "[decider] warmup p50_ms=%d", p50)
}

// startRetryLoop retries boot in the background with the configured backoff.
// required=true deployments exit instead of retrying.
func (m *Manager) startRetryLoop() {
	if m.cfg.Required || !m.cfg.IsEnabled() {
		return
	}
	if !m.retrying.CompareAndSwap(false, true) {
		return
	}
	go m.retryLoop()
}

func (m *Manager) retryLoop() {
	defer m.retrying.Store(false)
	backoffs := m.cfg.RestartBackoffOr()
	for attempt, backoff := range backoffs {
		select {
		case <-m.stopCh:
			return
		case <-time.After(backoff):
		}
		if m.stopping.Load() || m.currentState() == types.DeciderStateReady {
			return
		}
		m.bootMu.Lock()
		err := m.bootSteps(m.lifeCtx)
		m.bootMu.Unlock()
		if err == nil {
			logger.Infof(context.Background(), "[decider] sidecar recovered on attempt %d", attempt+1)
			return
		}
		m.setState(types.DeciderStateDegraded, err.Error())
		logger.Warnf(context.Background(), "[decider] restart attempt %d/%d failed: %v",
			attempt+1, len(backoffs), err)
	}
}

// ScoreBatch classifies candidates into gate bands. It never returns an error
// for sidecar failures: those are reported as band=bypass so the caller keeps
// running the LLM judge.
func (m *Manager) ScoreBatch(
	ctx context.Context, reqs []types.DeciderRequest,
) ([]types.DeciderScore, error) {
	if len(reqs) == 0 {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.recordRequests(len(reqs))

	// Audit-miss breaker open: the gate is untrusted, so every candidate is
	// bypassed (Chinese included) and left to the LLM judge.
	if m.breaker.ForceBypass() {
		logger.Warnf(ctx, "[decider] audit breaker open, bypassing %d candidates", len(reqs))
		return m.bypassAll(reqs, 0), nil
	}

	if !m.usable() {
		return m.bypassAll(reqs, 0), nil
	}

	// Work on a copy: zh_mode=translate rewrites query/candidate, and the
	// caller's slice is read-only.
	working := make([]types.DeciderRequest, len(reqs))
	copy(working, reqs)

	scores := make([]types.DeciderScore, len(reqs))
	pending := make([]int, 0, len(reqs))
	translateIdx := make([]int, 0)
	for i, req := range working {
		if reason := m.gate.bypassReason(req); reason != "" {
			logger.Debugf(ctx, "[decider] gate bypass id=%s reason=%s", req.ID, reason)
			scores[i] = types.DeciderScore{ID: req.ID, Band: types.GateBandBypass, Degraded: true}
			m.recordBypass(1)
			continue
		}
		if m.gate.needsTranslation(req) {
			translateIdx = append(translateIdx, i)
		}
		pending = append(pending, i)
	}
	if len(pending) == 0 {
		return scores, nil
	}
	if len(translateIdx) > 0 {
		m.translateCandidates(ctx, working, translateIdx, scores)
		kept := pending[:0]
		for _, i := range pending {
			if scores[i].Band != types.GateBandBypass {
				kept = append(kept, i)
			}
		}
		pending = kept
		if len(pending) == 0 {
			return scores, nil
		}
	}

	if !m.batch.reserve(len(pending)) {
		for _, i := range pending {
			scores[i] = types.DeciderScore{ID: reqs[i].ID, Band: types.GateBandBypass, Degraded: true}
			m.recordBypass(1)
		}
		logger.Warnf(ctx, "[decider] gate queue overloaded, bypassing %d candidates", len(pending))
		return scores, nil
	}
	defer m.batch.release(len(pending))

	type chunkResult struct {
		idx    []int
		scores []types.DeciderScore
	}
	chunks := m.batch.chunks(len(pending))
	results := make(chan chunkResult, len(chunks))
	var wg sync.WaitGroup
	for _, bounds := range chunks {
		start, end := bounds[0], bounds[1]
		if !m.batch.acquire(ctx) {
			for k := start; k < end; k++ {
				scores[pending[k]] = types.DeciderScore{
					ID: reqs[pending[k]].ID, Band: types.GateBandBypass, Degraded: true,
				}
				m.recordBypass(1)
			}
			continue
		}
		idx := append([]int(nil), pending[start:end]...)
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer m.batch.releaseSlot()
			scoredIdx, scored := m.scoreChunk(ctx, idx, working)
			results <- chunkResult{idx: scoredIdx, scores: scored}
		}()
	}
	wg.Wait()
	close(results)
	for res := range results {
		for k, i := range res.idx {
			scores[i] = res.scores[k]
		}
	}
	return scores, nil
}

func (m *Manager) scoreChunk(
	ctx context.Context, idx []int, reqs []types.DeciderRequest,
) ([]int, []types.DeciderScore) {
	sub := make([]types.DeciderRequest, len(idx))
	for k, i := range idx {
		sub[k] = reqs[i]
	}
	reqCtx, cancel := context.WithTimeout(ctx, m.cfg.RequestTimeout())
	defer cancel()

	started := m.now()
	raw, err := m.client.scoreBatch(reqCtx, sub)
	latency := int(m.now().Sub(started).Milliseconds())

	if err != nil || len(raw) != len(sub) {
		if err == nil {
			err = fmt.Errorf("gate returned %d scores for %d candidates", len(raw), len(sub))
		}
		m.recordBatchFailure(ctx, err)
		out := make([]types.DeciderScore, len(sub))
		for k, req := range sub {
			out[k] = types.DeciderScore{
				ID: req.ID, Band: types.GateBandBypass, Degraded: true, LatencyMS: latency,
			}
		}
		m.recordBypass(len(sub))
		return idx, out
	}

	m.recordBatchSuccess()
	out := make([]types.DeciderScore, len(sub))
	for k := range sub {
		score := raw[k]
		score.ID = sub[k].ID
		score.LatencyMS = latency
		var trueBand string
		if score.Degraded {
			// Escalate, never drop: the LLM judge still sees this candidate.
			trueBand = types.GateBandBorderline
			score.Band = types.GateBandBorderline
		} else {
			trueBand = m.gate.band(score.Score)
			score.Band = trueBand
			if m.gate.shadow && trueBand == types.GateBandDrop {
				// Shadow mode keeps the gate's real band in the counter but hands
				// the candidate on as borderline: neither the leaf adapter nor the
				// bypass pool may prune it, it has to reach the LLM judge.
				score.ShadowDrop = true
				score.Band = types.GateBandBorderline
			} else if trueBand == types.GateBandKeep && m.gate.directPass(score.Score) && m.breaker.AllowDirectPass() {
				// Q9: record the shortcut for the judge phase; the gate still
				// only says "worth an LLM call".
				score.DirectPass = true
				score.NeedsAudit = true
			}
		}
		m.recordBand(trueBand)
		out[k] = score
	}
	return idx, out
}

// translateCandidates rewrites Chinese query/candidate text into English for
// zh_mode=translate. Translating never blocks the run: a missing translator,
// an error or a timeout marks those candidates band=bypass so the original
// Chinese text reaches the LLM judge.
func (m *Manager) translateCandidates(
	ctx context.Context, reqs []types.DeciderRequest, idxs []int, scores []types.DeciderScore,
) {
	m.recordTranslate(len(idxs), 0)

	type target struct {
		req   int
		query bool
	}
	targets := make([]target, 0, len(idxs)*2)
	texts := make([]string, 0, len(idxs)*2)
	scopes := make([]TranslateScope, 0, len(idxs)*2)
	for _, i := range idxs {
		scope := TranslateScope{TenantID: reqs[i].TenantID, KnowledgeBaseID: reqs[i].KnowledgeBaseID}
		if strings.TrimSpace(reqs[i].Query) != "" {
			targets = append(targets, target{req: i, query: true})
			texts = append(texts, reqs[i].Query)
			scopes = append(scopes, scope)
		}
		if strings.TrimSpace(reqs[i].Candidate) != "" {
			targets = append(targets, target{req: i})
			texts = append(texts, reqs[i].Candidate)
			scopes = append(scopes, scope)
		}
	}
	if len(texts) == 0 || m.translator == nil {
		m.failTranslation(reqs, idxs, scores)
		return
	}

	tctx, cancel := context.WithTimeout(ctx, m.translateTimeout)
	translated, err := m.translateBatch(tctx, scopes, texts)
	cancel()
	if err != nil || len(translated) != len(texts) {
		if err == nil {
			err = fmt.Errorf("translator returned %d segments for %d", len(translated), len(texts))
		}
		logger.Warnf(ctx, "[decider] zh translation failed, bypassing %d candidates: %v", len(idxs), err)
		m.failTranslation(reqs, idxs, scores)
		return
	}
	for k, t := range targets {
		if t.query {
			reqs[t.req].Query = translated[k]
		} else {
			reqs[t.req].Candidate = translated[k]
		}
	}
	logger.Debugf(ctx, "[decider] translated %d segments for %d candidates", len(texts), len(idxs))
}

// translateBatch calls the translator with the per-candidate scope. When the
// translator supports scoping, a batch that mixes tenants/KBs is split so one
// cache key never spans scopes; otherwise the plain Translate path is used.
func (m *Manager) translateBatch(
	ctx context.Context, scopes []TranslateScope, texts []string,
) ([]string, error) {
	scoped, ok := m.translator.(scopedTranslator)
	if !ok {
		return m.translator.Translate(ctx, texts)
	}
	out := make([]string, len(texts))
	groups := make(map[TranslateScope][]int, 1)
	order := make([]TranslateScope, 0, 1)
	for i, scope := range scopes {
		if _, seen := groups[scope]; !seen {
			order = append(order, scope)
		}
		groups[scope] = append(groups[scope], i)
	}
	for _, scope := range order {
		idxs := groups[scope]
		sub := make([]string, len(idxs))
		for k, i := range idxs {
			sub[k] = texts[i]
		}
		got, err := scoped.TranslateScoped(ctx, scope, sub)
		if err != nil {
			return nil, err
		}
		if len(got) != len(sub) {
			return got, fmt.Errorf("translator returned %d segments for %d", len(got), len(sub))
		}
		for k, i := range idxs {
			out[i] = got[k]
		}
	}
	return out, nil
}

func (m *Manager) failTranslation(
	reqs []types.DeciderRequest, idxs []int, scores []types.DeciderScore,
) {
	for _, i := range idxs {
		scores[i] = types.DeciderScore{ID: reqs[i].ID, Band: types.GateBandBypass, Degraded: true}
		m.recordBypass(1)
	}
	m.recordTranslate(0, len(idxs))
}

// usable reports whether the gate can take work right now.
func (m *Manager) usable() bool {
	if !m.cfg.IsEnabled() || !m.gate.enabled {
		return false
	}
	if m.circuitOpen() {
		return false
	}
	return m.currentState() == types.DeciderStateReady
}

// Health returns the externally visible gate state.
func (m *Manager) Health(_ context.Context) types.DeciderHealth {
	m.stateMu.RLock()
	state, lastErr, loadMS, warmupMS := m.state, m.lastErr, m.loadMS, m.warmupMS
	m.stateMu.RUnlock()
	return types.DeciderHealth{
		State:      state,
		Model:      m.client.model,
		Device:     "cpu",
		LoadMS:     loadMS,
		WarmupP50:  warmupMS,
		QueueDepth: m.batch.depth(),
		Bypass:     state != types.DeciderStateReady || !m.cfg.IsEnabled() || !m.gate.enabled || m.circuitOpen() || m.breaker.ForceBypass(),
		LastError:  lastErr,
	}
}

// Status is Health plus cumulative counters.
func (m *Manager) Status(ctx context.Context) types.DeciderStatus {
	health := m.Health(ctx)
	m.counterMu.Lock()
	counters := m.counters
	counters.Bands = make(map[string]int64, len(m.counters.Bands))
	for band, n := range m.counters.Bands {
		counters.Bands[band] = n
	}
	m.counterMu.Unlock()
	if provider, ok := m.translator.(CacheStatsProvider); ok {
		stats := provider.CacheStats()
		counters.TranslateCacheL1Hits = stats.L1Hits
		counters.TranslateCacheL2Hits = stats.L2Hits
		counters.TranslateCacheMisses = stats.Misses
		counters.TranslateCacheWrites = stats.Writes
		counters.TranslateCacheErrors = stats.Errors
		counters.TranslateCacheByModel = stats.ByModel
	}
	return types.DeciderStatus{DeciderHealth: health, Counters: counters}
}

// Close stops the sidecar: SIGTERM first, then SIGKILL after the shutdown
// budget.
func (m *Manager) Close(ctx context.Context) error {
	m.stopOnce.Do(func() {
		m.stopping.Store(true)
		m.lifeStop()
		close(m.stopCh)
	})
	m.procMu.Lock()
	proc := m.proc
	m.procMu.Unlock()
	if proc == nil {
		m.setState(types.DeciderStateStopped, "")
		return nil
	}
	stopCtx, cancel := context.WithTimeout(ctx, m.cfg.ShutdownTimeout())
	defer cancel()
	err := proc.stop(stopCtx)
	m.setState(types.DeciderStateStopped, "")
	return err
}

func (m *Manager) bypassAll(reqs []types.DeciderRequest, latencyMS int) []types.DeciderScore {
	out := make([]types.DeciderScore, len(reqs))
	for i, req := range reqs {
		out[i] = types.DeciderScore{
			ID: req.ID, Band: types.GateBandBypass, Degraded: true, LatencyMS: latencyMS,
		}
	}
	m.recordBypass(len(reqs))
	return out
}

func (m *Manager) recordRequests(n int) {
	m.counterMu.Lock()
	m.counters.Requests += int64(n)
	m.counterMu.Unlock()
}

func (m *Manager) recordBypass(n int) {
	if n <= 0 {
		return
	}
	m.counterMu.Lock()
	m.counters.Bypass += int64(n)
	m.counters.Bands[types.GateBandBypass] += int64(n)
	m.counterMu.Unlock()
}

func (m *Manager) recordTranslate(calls, failed int) {
	if calls <= 0 && failed <= 0 {
		return
	}
	m.counterMu.Lock()
	m.counters.TranslateCalls += int64(calls)
	m.counters.TranslateFailed += int64(failed)
	m.counterMu.Unlock()
}

func (m *Manager) recordBand(band string) {
	m.counterMu.Lock()
	m.counters.Bands[band]++
	m.counterMu.Unlock()
}

func (m *Manager) recordBatchFailure(ctx context.Context, err error) {
	timedOut := errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
	m.counterMu.Lock()
	m.counters.Errors++
	if timedOut {
		m.counters.Timeouts++
	}
	m.counterMu.Unlock()

	m.circuitMu.Lock()
	m.failures++
	opened := false
	if m.failures >= circuitFailureThreshold {
		m.circuitUntil = m.now().Add(circuitCooldown)
		m.failures = 0
		opened = true
	}
	m.circuitMu.Unlock()
	if opened {
		logger.Warnf(ctx, "[decider] gate circuit open for %s after repeated failures: %v",
			circuitCooldown, err)
	}
}

func (m *Manager) recordBatchSuccess() {
	m.circuitMu.Lock()
	m.failures = 0
	m.circuitUntil = time.Time{}
	m.circuitMu.Unlock()
}

func (m *Manager) circuitOpen() bool {
	m.circuitMu.Lock()
	defer m.circuitMu.Unlock()
	return !m.circuitUntil.IsZero() && m.now().Before(m.circuitUntil)
}

func (m *Manager) currentState() string {
	m.stateMu.RLock()
	defer m.stateMu.RUnlock()
	return m.state
}

func (m *Manager) setState(state, errMsg string) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	m.state = state
	m.lastErr = errMsg
}

func (m *Manager) setLoadMS(ms int64) {
	m.stateMu.Lock()
	m.loadMS = ms
	m.stateMu.Unlock()
}

func (m *Manager) setWarmupMS(ms int64) {
	m.stateMu.Lock()
	m.warmupMS = ms
	m.stateMu.Unlock()
}

func (m *Manager) loadMSValue() int64 {
	m.stateMu.RLock()
	defer m.stateMu.RUnlock()
	return m.loadMS
}
