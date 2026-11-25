package decider

import (
	"sync"
	"time"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/types"
)

// Audit breaker states.
const (
	auditBreakerClosed   = types.AuditBreakerStateClosed
	auditBreakerOpen     = types.AuditBreakerStateOpen
	auditBreakerHalfOpen = types.AuditBreakerStateHalfOpen
)

// Audit breaker transition reasons reported in AuditBreakerStatus.Reason.
const (
	auditBreakerReasonRejectRatio       = "audit_reject_ratio"
	auditBreakerReasonDisagreeRatio     = "audit_disagree_ratio"
	auditBreakerReasonRecentRejectRatio = "recent_audit_reject_ratio"
	auditBreakerReasonRecentDisagree    = "recent_audit_disagree_ratio"
	auditBreakerReasonCooldown          = "cooldown_elapsed"
	auditBreakerReasonProbeOK           = "probe_recovered"
	auditBreakerReasonProbeFail         = "probe_disagreed"
)

// auditSample is one audited direct pass. rejected means the audit scored the
// edge below judge.audit_reject_below; disagree is the broader inconsistent
// verdict (rejected, or a gap at/above judge.audit_gap_threshold).
type auditSample struct {
	at       time.Time
	rejected bool
	disagree bool
}

// auditBreaker is the audit-miss circuit breaker. Sampled direct passes feed
// it; when they keep disagreeing the gate degrades to a full bypass and
// direct_pass is disabled, so every candidate still reaches the LLM judge.
//
// The breaker is shared between the gate (Manager) and the judge because only
// the judge sees the audit outcomes while only the gate can bypass candidates.
// Both are built from the same mcts.gate config object.
type auditBreaker struct {
	cfg *config.MCTSGateConfig
	now func() time.Time

	mu        sync.Mutex
	state     string
	reason    string
	changedAt time.Time
	openedAt  time.Time
	probesOK  int
	samples   []auditSample
}

var (
	auditBreakersMu sync.Mutex
	auditBreakers   = make(map[*config.MCTSGateConfig]*auditBreaker)
)

// auditBreakerFor returns the breaker shared by the gate and judge built from
// the same gate config. Keying on the config pointer keeps every process-wide
// gate/judge pair in sync without extra wiring, and keeps tests isolated since
// each test config is a distinct object.
func auditBreakerFor(cfg *config.MCTSGateConfig) *auditBreaker {
	auditBreakersMu.Lock()
	defer auditBreakersMu.Unlock()
	breaker, ok := auditBreakers[cfg]
	if !ok {
		breaker = newAuditBreaker(cfg)
		auditBreakers[cfg] = breaker
	}
	return breaker
}

func newAuditBreaker(cfg *config.MCTSGateConfig) *auditBreaker {
	return &auditBreaker{
		cfg:   cfg,
		now:   time.Now,
		state: auditBreakerClosed,
	}
}

// enabled reports whether the breaker is configured. A disabled breaker never
// changes gate or judge behavior.
func (b *auditBreaker) enabled() bool {
	return b != nil && b.cfg.AuditBreakerEnabledOr()
}

// ForceBypass reports whether the gate must bypass every candidate. Only the
// open state bypasses; the half-open state runs the gate normally so a probe
// direct pass can be audited.
//
// Shadow mode never bypasses: a forced bypass would replace the gate's real
// band with bypass and mix it into the calibration samples.
func (b *auditBreaker) ForceBypass() bool {
	if !b.enabled() || b.cfg.ShadowModeEnabled() {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refreshLocked(b.now())
	return b.state == auditBreakerOpen
}

// AllowDirectPass reports whether the judge may still shortcut a keep-band
// candidate. The open state disables direct_pass entirely.
//
// Shadow mode does not restrict it either: the gate and judge disable the Q9
// shortcut on their own, and the breaker has no audit samples to react to
// while shadow mode runs.
func (b *auditBreaker) AllowDirectPass() bool {
	if !b.enabled() || b.cfg.ShadowModeEnabled() {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refreshLocked(b.now())
	return b.state != auditBreakerOpen
}

// Observe records one audited direct pass. It is a no-op while the breaker is
// disabled or open (no audits are produced in the open state anyway), and
// while shadow mode runs: direct passes are off there, so any observation
// would be spurious and must not move the audit window.
func (b *auditBreaker) Observe(rejected, disagree bool) {
	if !b.enabled() || b.cfg.ShadowModeEnabled() {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	b.refreshLocked(now)
	switch b.state {
	case auditBreakerOpen:
		return
	case auditBreakerHalfOpen:
		if disagree {
			b.openLocked(now, auditBreakerReasonProbeFail)
			return
		}
		b.probesOK++
		if b.probesOK >= b.cfg.AuditBreakerHalfOpenProbesOr() {
			b.state = auditBreakerClosed
			b.reason = auditBreakerReasonProbeOK
			b.changedAt = now
			b.probesOK = 0
			// Start the next window clean: the samples that tripped the breaker
			// are stale evidence after a successful probe.
			b.samples = b.samples[:0]
		}
	default:
		b.samples = append(b.samples, auditSample{at: now, rejected: rejected, disagree: disagree})
		b.pruneLocked(now)
		b.evaluateLocked(now)
	}
}

// Status returns the breaker snapshot, or nil when the breaker is disabled so
// the /system/decider response stays byte-identical.
func (b *auditBreaker) Status() *types.AuditBreakerStatus {
	if !b.enabled() {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	b.refreshLocked(now)
	b.pruneLocked(now)

	var rejected, disagreed int
	for _, sample := range b.samples {
		if sample.rejected {
			rejected++
		}
		if sample.disagree {
			disagreed++
		}
	}
	samples := len(b.samples)
	recentSamples, recentRejected, recentDisagreed := 0, 0, 0
	if recent := b.cfg.AuditBreakerRecentWindowOr(); recent > 0 {
		cutoff := now.Add(-recent)
		for _, sample := range b.samples {
			if sample.at.Before(cutoff) {
				continue
			}
			recentSamples++
			if sample.rejected {
				recentRejected++
			}
			if sample.disagree {
				recentDisagreed++
			}
		}
	}
	return &types.AuditBreakerStatus{
		Enabled:           true,
		State:             b.state,
		Reason:            b.reason,
		Since:             formatBreakerTime(b.changedAt),
		OpenedAt:          formatBreakerTime(b.openedAt),
		WindowSamples:     samples,
		WindowRejected:    int64(rejected),
		WindowDisagree:    int64(disagreed),
		RejectRatio:       breakerRatio(rejected, samples),
		DisagreeRatio:     breakerRatio(disagreed, samples),
		RejectThreshold:   b.cfg.AuditBreakerRejectRatioOr(),
		DisagreeThreshold: b.cfg.AuditBreakerDisagreeRatioOr(),
		MinSamples:        b.cfg.AuditBreakerMinSamplesOr(),
		WindowMaxSamples:  b.cfg.AuditBreakerWindowSamplesOr(),
		WindowSeconds:     int64(b.cfg.AuditBreakerWindowOr().Seconds()),
		CooldownMS:        b.cfg.AuditBreakerCooldownOr().Milliseconds(),
		HalfOpenProbes:    b.cfg.AuditBreakerHalfOpenProbesOr(),

		RecentWindowSamples:  recentSamples,
		RecentWindowRejected: int64(recentRejected),
		RecentWindowDisagree: int64(recentDisagreed),
		RecentRejectRatio:    breakerRatio(recentRejected, recentSamples),
		RecentDisagreeRatio:  breakerRatio(recentDisagreed, recentSamples),
		RecentWindowSeconds:  int64(b.cfg.AuditBreakerRecentWindowOr().Seconds()),
	}
}

// refreshLocked promotes an open breaker to half-open once the cooldown
// elapsed. Callers must hold mu.
func (b *auditBreaker) refreshLocked(now time.Time) {
	if b.state != auditBreakerOpen {
		return
	}
	if now.Sub(b.openedAt) < b.cfg.AuditBreakerCooldownOr() {
		return
	}
	b.state = auditBreakerHalfOpen
	b.reason = auditBreakerReasonCooldown
	b.changedAt = now
	b.probesOK = 0
}

// pruneLocked drops samples outside the time window and then the oldest ones
// beyond the sample cap, so the two limits apply together. Callers must hold
// mu.
func (b *auditBreaker) pruneLocked(now time.Time) {
	cutoff := now.Add(-b.cfg.AuditBreakerWindowOr())
	drop := 0
	for drop < len(b.samples) && b.samples[drop].at.Before(cutoff) {
		drop++
	}
	if drop > 0 {
		b.samples = b.samples[drop:]
	}
	if max := b.cfg.AuditBreakerWindowSamplesOr(); len(b.samples) > max {
		b.samples = b.samples[len(b.samples)-max:]
	}
}

// evaluateLocked trips the breaker when the window is full enough and either
// ratio exceeds its threshold. When audit_breaker_recent_window is set, the
// fresher sub-window is evaluated too, so a late degradation is not diluted by
// healthy history. Callers must hold mu.
func (b *auditBreaker) evaluateLocked(now time.Time) {
	if b.evaluateSpanLocked(now, now.Add(-b.cfg.AuditBreakerWindowOr()), false) {
		return
	}
	if recent := b.cfg.AuditBreakerRecentWindowOr(); recent > 0 {
		b.evaluateSpanLocked(now, now.Add(-recent), true)
	}
}

// evaluateSpanLocked evaluates the ratios over the samples inside cutoff. It
// reports whether it tripped the breaker. Callers must hold mu.
func (b *auditBreaker) evaluateSpanLocked(now, cutoff time.Time, recent bool) bool {
	var rejected, disagreed, samples int
	for _, sample := range b.samples {
		if sample.at.Before(cutoff) {
			continue
		}
		samples++
		if sample.rejected {
			rejected++
		}
		if sample.disagree {
			disagreed++
		}
	}
	if samples < b.cfg.AuditBreakerMinSamplesOr() {
		return false
	}
	rejectReason, disagreeReason := auditBreakerReasonRejectRatio, auditBreakerReasonDisagreeRatio
	if recent {
		rejectReason, disagreeReason = auditBreakerReasonRecentRejectRatio, auditBreakerReasonRecentDisagree
	}
	if breakerRatio(rejected, samples) > b.cfg.AuditBreakerRejectRatioOr() {
		b.openLocked(now, rejectReason)
		return true
	}
	if breakerRatio(disagreed, samples) > b.cfg.AuditBreakerDisagreeRatioOr() {
		b.openLocked(now, disagreeReason)
		return true
	}
	return false
}

func (b *auditBreaker) openLocked(now time.Time, reason string) {
	b.state = auditBreakerOpen
	b.reason = reason
	b.changedAt = now
	b.openedAt = now
	b.probesOK = 0
}

func breakerRatio(part, total int) float64 {
	if total == 0 {
		return 0
	}
	return float64(part) / float64(total)
}

func formatBreakerTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(time.RFC3339)
}
