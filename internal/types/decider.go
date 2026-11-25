package types

import "context"

// Gate bands. The band is assigned by the gate layer and only decides whether
// a candidate is worth an LLM judge call — it never accepts an edge by itself.
const (
	GateBandDrop       = "drop"
	GateBandBorderline = "borderline"
	GateBandKeep       = "keep"
	GateBandBypass     = "bypass"
)

// Decider lifecycle states reported by DeciderHealth.State.
const (
	DeciderStateBooting  = "booting"
	DeciderStateReady    = "ready"
	DeciderStateDegraded = "degraded"
	DeciderStateStopped  = "stopped"
)

// Gate score levels. They are the ordered options sent to /v1/systemone.
const (
	DeciderLevelReject  = "reject"
	DeciderLevelWeak    = "weak"
	DeciderLevelSupport = "support"
	DeciderLevelStrong  = "strong"
)

// Question types accepted by the sidecar protocol.
const (
	DeciderQuestionTypeScore = "score"
	DeciderQuestionTypeNoul  = "noul"
)

// Chinese handling modes (mcts.gate.zh_mode).
const (
	DeciderZhModeSkip      = "skip"
	DeciderZhModeTranslate = "translate"
	DeciderZhModeForce     = "force"
)

// DeciderRequest is one pointwise gate candidate.
type DeciderRequest struct {
	ID           string `json:"id"`
	Query        string `json:"query"`     // anchor title + summary, <=400 chars
	Candidate    string `json:"candidate"` // target title + summary + evidence
	RelationType string `json:"relation_type"`
	Lang         string `json:"lang"` // en | zh | other

	// TenantID and KnowledgeBaseID scope the translation cache key. They are
	// never sent to the sidecar; an empty KB keeps the cache tenant scoped.
	TenantID        uint64 `json:"-"`
	KnowledgeBaseID string `json:"-"`
}

// DeciderScore is the gate verdict for one candidate.
type DeciderScore struct {
	ID        string             `json:"id"`
	Score     float64            `json:"score"` // expected level value, 0..1
	Level     string             `json:"level"` // reject | weak | support | strong
	Band      string             `json:"band"`  // drop | borderline | keep | bypass
	Probs     map[string]float64 `json:"probs"`
	LatencyMS int                `json:"latency_ms"`
	// DirectPass marks a keep-band score at or above gate.direct_pass_above
	// while gate.direct_pass_enabled=true. The gate only records it; skipping
	// the LLM judge belongs to the judge phase (Q9).
	DirectPass bool `json:"direct_pass"`
	// NeedsAudit mirrors DirectPass: a direct pass must be sampled by the
	// judge phase before it is trusted (Q9).
	NeedsAudit bool `json:"needs_audit"`
	// Degraded marks a score produced without a usable model answer
	// (timeout, parse failure, bypass). Degraded candidates are escalated to
	// the LLM judge, never dropped.
	Degraded bool `json:"degraded"`
	// ShadowDrop marks a true drop-band score that shadow mode (gate
	// calibration) keeps instead of pruning. Band is rewritten to borderline so
	// no downstream layer drops it; the judge restores the real band from this
	// flag. Always false while mcts.gate.shadow_mode=false.
	ShadowDrop bool `json:"shadow_drop,omitempty"`
}

// DeciderHealth is the externally visible gate state.
type DeciderHealth struct {
	State      string `json:"state"` // booting | ready | degraded | stopped
	Model      string `json:"model"`
	Device     string `json:"device"` // cuda | cpu
	LoadMS     int64  `json:"load_ms"`
	WarmupP50  int64  `json:"warmup_p50_ms"`
	QueueDepth int    `json:"queue_depth"`
	// Bypass is true when the gate is not usable and callers must fall back
	// to the pure LLM judge path.
	Bypass    bool   `json:"bypass"`
	LastError string `json:"last_error,omitempty"`
}

// DeciderCounters aggregates gate outcomes since process start.
type DeciderCounters struct {
	Requests int64 `json:"requests_total"`
	Errors   int64 `json:"errors_total"`
	Timeouts int64 `json:"timeouts_total"`
	Bypass   int64 `json:"bypass_total"`
	// TranslateCalls counts candidates routed through zh_mode=translate
	// (cache hits included); TranslateFailed counts those that fell back to
	// bypass because translation failed or timed out.
	TranslateCalls  int64 `json:"translate_calls"`
	TranslateFailed int64 `json:"translate_failed"`
	// Translation cache distribution. L1 is the process-local TTL cache; L2 is
	// the decider_cache_entries table used only when translate_cache_version=v2.
	// ByModel is keyed by "model|target_lang" to keep cardinality low.
	TranslateCacheL1Hits  int64            `json:"translate_cache_l1_hits_total"`
	TranslateCacheL2Hits  int64            `json:"translate_cache_l2_hits_total"`
	TranslateCacheMisses  int64            `json:"translate_cache_misses_total"`
	TranslateCacheWrites  int64            `json:"translate_cache_writes_total"`
	TranslateCacheErrors  int64            `json:"translate_cache_errors_total"`
	TranslateCacheByModel map[string]int64 `json:"translate_cache_by_model,omitempty"`
	// Bands counts assigned bands: drop / borderline / keep / bypass.
	Bands map[string]int64 `json:"bands_total"`
}

type judgeRunIDKey struct{}

// WithJudgeRunID attaches the MCTS run identifier so the judge quota
// (judge.max_calls_per_run / judge.max_edges) accumulates across JudgeBatch
// calls of the same run. Without it the judge keeps per-batch quota, which is
// what callers that invoke JudgeBatch once per run already get.
func WithJudgeRunID(ctx context.Context, runID string) context.Context {
	if runID == "" {
		return ctx
	}
	return context.WithValue(ctx, judgeRunIDKey{}, runID)
}

// JudgeRunIDFromContext returns the run identifier attached by WithJudgeRunID.
func JudgeRunIDFromContext(ctx context.Context) (string, bool) {
	runID, ok := ctx.Value(judgeRunIDKey{}).(string)
	return runID, ok && runID != ""
}

// JudgeCounters aggregates LLM judge outcomes since process start.
type JudgeCounters struct {
	// Calls counts chat API calls issued to the judge model.
	Calls int64 `json:"calls_total"`
	// Judged counts edges whose score came from the model.
	Judged int64 `json:"judged_total"`
	// Failed counts edges whose call or structured reply failed; they are
	// never written.
	Failed int64 `json:"failed_total"`
	// Direct counts Q9 gate_direct shortcuts; Sampled counts those selected
	// for the audit sample.
	Direct  int64 `json:"direct_total"`
	Sampled int64 `json:"sampled_total"`
	// Proxied counts edges that fell back to 0.6 × gate_score because the run
	// quota was exhausted.
	Proxied int64 `json:"proxied_total"`
	// Audited counts sampled direct passes that were actually re-judged.
	// Audited ⊆ Sampled ⊆ Direct; the audit never turns the edge into Judged.
	Audited int64 `json:"audited_total"`
	// AuditRejected is the confusion-matrix cell "direct keep judged reject":
	// the re-judge score fell below judge.audit_reject_below.
	AuditRejected int64 `json:"audit_rejected_total"`
	// AuditDisagree counts audited direct passes recorded as inconsistent:
	// rejected, or gate_score − audit_score at/above judge.audit_gap_threshold.
	// AuditRejected ⊆ AuditDisagree ⊆ Audited.
	AuditDisagree int64 `json:"audit_disagree_total"`
	// AuditSkipped counts sampled direct passes whose audit could not run
	// because the run quota was exhausted. The direct edge itself stays valid.
	AuditSkipped int64 `json:"audit_skipped_total"`
	// AuditGapBuckets is the gate_score − audit_score distribution of audited
	// edges: judge_higher, 0.00-0.10, 0.10-0.20, 0.20-0.30, >=0.30.
	AuditGapBuckets map[string]int64 `json:"audit_gap_buckets,omitempty"`
	// Breaker is the audit-miss circuit breaker snapshot. It is nil while
	// mcts.gate.audit_breaker_enabled=false, so the response is unchanged when
	// the breaker is off.
	Breaker *AuditBreakerStatus `json:"audit_breaker,omitempty"`
	// Shadow is the shadow-mode calibration summary. It is nil while
	// mcts.gate.shadow_mode=false, so the response is unchanged when shadow
	// mode is off.
	Shadow *ShadowCounters `json:"shadow,omitempty"`
}

// ShadowCounters aggregates shadow-mode calibration samples by gate band.
// Each sample pairs the gate band with the LLM verdict, so the rates the
// calibration is after are direct divisions:
//
//	drop pass rate      = Bands["drop"].Accepted   / Bands["drop"].Judged
//	keep false-admit    = Bands["keep"].Rejected   / Bands["keep"].Judged
//	positive retention  = sum(Accepted) / sum(Judged)
type ShadowCounters struct {
	// Samples counts every band/verdict pair recorded since process start.
	Samples int64 `json:"samples_total"`
	// Bands holds the per-band distribution.
	Bands map[string]ShadowBandCounters `json:"bands"`
	// JudgeSources counts how each verdict was produced: llm | failed | proxy |
	// none. In shadow mode it is normally llm, with failed marking call/parse
	// errors.
	JudgeSources map[string]int64 `json:"judge_sources,omitempty"`
}

// ShadowBandCounters is the verdict distribution of one gate band.
type ShadowBandCounters struct {
	// Candidates counts the samples seen in this band.
	Candidates int64 `json:"candidates_total"`
	// Judged counts samples with an LLM score; Accepted means the score reached
	// judge.audit_reject_below (the judge's own keep boundary), Rejected means
	// it fell below. Judged = Accepted + Rejected.
	Judged   int64 `json:"judged_total"`
	Accepted int64 `json:"accepted_total"`
	Rejected int64 `json:"rejected_total"`
	// Failed counts samples the model call or structured reply lost.
	Failed int64 `json:"failed_total"`
}

// Audit breaker states. The breaker is fed by the sampled audits: while open
// the gate bypasses every candidate (Chinese and English alike) and
// direct_pass is off, so edges always reach the LLM judge.
const (
	AuditBreakerStateClosed   = "closed"
	AuditBreakerStateOpen     = "open"
	AuditBreakerStateHalfOpen = "half_open"
)

// AuditBreakerStatus is the audit-miss breaker snapshot exposed by
// GET /api/v1/system/decider (data.judge.audit_breaker).
type AuditBreakerStatus struct {
	Enabled bool   `json:"enabled"`
	State   string `json:"state"`            // closed | open | half_open
	Reason  string `json:"reason,omitempty"` // trip / recovery reason
	// Since is when the current state was entered, OpenedAt the last trip.
	Since    string `json:"since,omitempty"`
	OpenedAt string `json:"opened_at,omitempty"`
	// Window is the rolling audit window. Time and sample caps apply together:
	// whichever is reached first drops the oldest audits.
	WindowSamples     int     `json:"window_samples"`
	WindowRejected    int64   `json:"window_rejected"`
	WindowDisagree    int64   `json:"window_disagree"`
	RejectRatio       float64 `json:"reject_ratio"`
	DisagreeRatio     float64 `json:"disagree_ratio"`
	RejectThreshold   float64 `json:"reject_threshold"`
	DisagreeThreshold float64 `json:"disagree_threshold"`
	MinSamples        int     `json:"min_samples"`
	WindowMaxSamples  int     `json:"window_max_samples"`
	WindowSeconds     int64   `json:"window_seconds"`
	CooldownMS        int64   `json:"cooldown_ms"`
	HalfOpenProbes    int     `json:"half_open_probes"`
	// RecentWindow* is the optional fresher sub-window
	// (mcts.gate.audit_breaker_recent_window). All zero when it is disabled.
	RecentWindowSamples  int     `json:"recent_window_samples"`
	RecentWindowRejected int64   `json:"recent_window_rejected"`
	RecentWindowDisagree int64   `json:"recent_window_disagree"`
	RecentRejectRatio    float64 `json:"recent_reject_ratio"`
	RecentDisagreeRatio  float64 `json:"recent_disagree_ratio"`
	RecentWindowSeconds  int64   `json:"recent_window_seconds"`
}

// MCTSEffective is the resolved switch state of the MCTS layer: the preset
// expanded into the switches, then single-item and env overrides applied. It is
// logged once at startup and exposed under data.effective of
// GET /api/v1/system/decider so "configured" and "actually on" can be compared.
type MCTSEffective struct {
	Preset    string `json:"preset"`     // off | shadow | assist | full
	Enabled   bool   `json:"enabled"`    // mcts.enabled
	Gate      bool   `json:"gate"`       // enabled + gate.enabled + decider.enabled
	Shadow    bool   `json:"shadow"`     // gate on and gate.shadow_mode on
	WikiFirst bool   `json:"wiki_first"` // wiki_first.enabled
	Mirror    bool   `json:"mirror"`     // mcts.neo4j_mirror_enabled
	Schedule  bool   `json:"schedule"`   // mcts.periodic_enabled
}

// DeciderStatus is DeciderHealth plus counters, exposed by
// GET /api/v1/system/decider.
type DeciderStatus struct {
	DeciderHealth
	Counters DeciderCounters `json:"counters"`
	// Judge is present when the LLM judge is wired into the process.
	Judge *JudgeCounters `json:"judge,omitempty"`
	// Effective is the resolved MCTS switch state. It is additive: existing
	// fields keep their shape.
	Effective *MCTSEffective `json:"effective,omitempty"`
}
