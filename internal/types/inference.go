package types

import "time"

// Judge sources recorded on an inferred edge. The coarse gate never accepts an
// edge by itself; gate_direct only exists for the Q9 high-score shortcut.
const (
	JudgeSourceLLM        = "llm"
	JudgeSourceGateDirect = "gate_direct"
)

// Evidence kinds carried by an edge hypothesis.
const (
	EvidenceKindPageSnippet = "page_snippet"
	EvidenceKindChunk       = "chunk"
	EvidenceKindGraphPath   = "graph_path"
)

// Evidence is one piece of support for an inferred edge. Text is truncated to
// 300 characters before it is handed to the gate or the judge.
type Evidence struct {
	Kind   string  `json:"kind"`   // page_snippet | chunk | graph_path
	RefID  string  `json:"ref_id"` // chunk id / page slug
	Text   string  `json:"text"`
	Weight float64 `json:"weight"`
}

// EdgeHypothesis is the unit of inference produced by one MCTS run. It is a
// pure in-memory value: nothing in this package writes it to the database.
type EdgeHypothesis struct {
	SourceSlug   string     `json:"source_slug"`
	TargetSlug   string     `json:"target_slug"`
	RelationType string     `json:"relation_type"`
	Direction    string     `json:"direction"` // out | in | both (rendering only)
	Evidence     []Evidence `json:"evidence"`
	GateScore    float64    `json:"gate_score"`   // coarse gate score, 0..1; pruning only
	Score        float64    `json:"score"`        // judge score, or gate score for gate_direct
	JudgeSource  string     `json:"judge_source"` // llm | gate_direct
	NeedsAudit   bool       `json:"needs_audit"`
	// JudgeReason is the one-line rationale returned by the judge; empty for
	// gate_direct and proxy edges.
	JudgeReason string `json:"judge_reason,omitempty"`
	// AuditScore is the re-judge score of a sampled gate_direct edge. It never
	// replaces Score.
	AuditScore float64 `json:"audit_score,omitempty"`
	// AuditDisagree marks a sampled direct pass that the audit judged rejected
	// or far below the gate score. Recording only: Score and JudgeSource stay
	// untouched, the write layer decides whether to block the edge.
	AuditDisagree bool `json:"audit_disagree,omitempty"`
	// Proxy marks a value inferred from 0.6 × gate_score because the judge
	// quota was exhausted. Proxy edges are never written to the wiki.
	Proxy  bool   `json:"proxy"`
	Source string `json:"source"` // lint_orphan | lint_missing_ref | ...
}

// JudgeCandidate is one gate-scored hypothesis waiting for a judge verdict.
type JudgeCandidate struct {
	Edge EdgeHypothesis `json:"edge"`
	Band string         `json:"band"` // drop | borderline | keep | bypass
	// KnowledgeBaseID is the calibration label written to shadow samples. Empty
	// outside shadow mode, where nothing consumes it.
	KnowledgeBaseID string `json:"knowledge_base_id,omitempty"`
	// ShadowDrop marks a drop-band candidate that shadow mode forwarded instead
	// of pruning. Band is then borderline (so no layer drops it); the judge uses
	// this flag to restore the real band for calibration.
	ShadowDrop bool `json:"shadow_drop,omitempty"`
}

// JudgeVerdict is the judge outcome for one candidate. The edge carries the
// final score (judge score, gate score for a direct pass, or the proxy value);
// the flags say how it was produced.
type JudgeVerdict struct {
	Edge    EdgeHypothesis `json:"edge"`
	Judged  bool           `json:"judged"`  // an LLM call scored this edge
	Direct  bool           `json:"direct"`  // Q9 gate_direct shortcut
	Proxy   bool           `json:"proxy"`   // quota exhausted, never written
	Sampled bool           `json:"sampled"` // direct edge picked for audit
	Failed  bool           `json:"failed"`  // call or parse failed, never written
	Reason  string         `json:"reason,omitempty"`
	// Audited marks a sampled direct edge that was actually re-judged. The
	// verdict keeps Score = gate_score; AuditScore never replaces it.
	Audited    bool    `json:"audited"`
	AuditScore float64 `json:"audit_score,omitempty"`
	// AuditDisagree mirrors Edge.AuditDisagree: the re-judge rejected the edge
	// or scored it far below the gate score. Recording only.
	AuditDisagree bool `json:"audit_disagree"`
}

// EdgeKey is the normalized identity of an edge inside one knowledge base.
// Undirected relations are canonicalised by sorting the two slugs, so
// A→B and B→A share one key.
func EdgeKey(kbID, sourceSlug, targetSlug, relationType string) string {
	a, b := sourceSlug, targetSlug
	if b < a {
		a, b = b, a
	}
	return kbID + "|" + a + "|" + b + "|" + relationType
}

// Wiki inference trigger reasons. They only gate the entry point; the run
// itself does not record them.
const (
	InferenceReasonManual   = "manual"
	InferenceReasonIngest   = "ingest"
	InferenceReasonPeriodic = "periodic"
)

// Wiki inference run statuses.
const (
	WikiInferenceRunPending   = "pending"
	WikiInferenceRunRunning   = "running"
	WikiInferenceRunSucceeded = "succeeded"
	WikiInferenceRunPartial   = "partial"
	WikiInferenceRunFailed    = "failed"
	WikiInferenceRunReverted  = "reverted"
)

// Wiki inferred link statuses. applied means the edge is effective for the
// knowledge base (optionally rendered into page content); reverted means it was
// rolled back by run_id and must never be re-applied implicitly.
const (
	WikiInferredLinkProposed      = "proposed"
	WikiInferredLinkApplied       = "applied"
	WikiInferredLinkPendingReview = "pending_review"
	WikiInferredLinkWeak          = "weak"
	WikiInferredLinkRejected      = "rejected"
	WikiInferredLinkReverted      = "reverted"
)

// Wiki inferred link audit statuses. content_conflict means the page block no
// longer matches content_block_sha (a human edited inside the markers), so the
// write layer skipped the page and left it for manual review. pending means the
// judge or audit call failed and the edge is waiting for a retry; it is never
// applied while pending.
const (
	WikiInferenceAuditStatusNone            = ""
	WikiInferenceAuditStatusContentConflict = "content_conflict"
	WikiInferenceAuditStatusPending         = "pending"
)

// Wiki inference scope modes.
const (
	WikiInferenceScopeAll     = "all"
	WikiInferenceScopeOrphans = "orphans"
	WikiInferenceScopeSlugs   = "slugs"
)

// WikiInferenceScope selects the anchor pages of one inference run.
type WikiInferenceScope struct {
	Mode  string   `json:"mode,omitempty"` // all | orphans | slugs (default all)
	Slugs []string `json:"slugs,omitempty"`
	Limit int      `json:"limit,omitempty"`
}

// WikiInferenceRequest is the service-level request to start a run.
type WikiInferenceRequest struct {
	TenantID        uint64             `json:"-"`
	KnowledgeBaseID string             `json:"knowledge_base_id"`
	Scope           WikiInferenceScope `json:"scope"`
	DryRun          bool               `json:"dry_run"`
	Async           bool               `json:"async"`
	Limit           int                `json:"limit,omitempty"`
}

// WikiInferenceRevertRequest reverts inferred links produced by one run. When
// EdgeIDs is empty the whole run is reverted.
type WikiInferenceRevertRequest struct {
	TenantID        uint64  `json:"-"`
	KnowledgeBaseID string  `json:"knowledge_base_id"`
	RunID           string  `json:"run_id"`
	EdgeIDs         []int64 `json:"edge_ids,omitempty"`
}

// WikiInferenceRun is one inference execution.
type WikiInferenceRun struct {
	ID              string     `gorm:"column:id;type:varchar(36);primaryKey" json:"id"`
	TenantID        uint64     `gorm:"column:tenant_id;index" json:"tenant_id"`
	KnowledgeBaseID string     `gorm:"column:knowledge_base_id;type:varchar(36);index" json:"knowledge_base_id"`
	Status          string     `gorm:"column:status;type:varchar(32);index" json:"status"`
	Scope           JSON       `gorm:"column:scope;type:json" json:"scope"`
	Stats           JSON       `gorm:"column:stats;type:json" json:"stats"`
	Error           string     `gorm:"column:error;type:text" json:"error,omitempty"`
	StartedAt       *time.Time `gorm:"column:started_at" json:"started_at,omitempty"`
	FinishedAt      *time.Time `gorm:"column:finished_at" json:"finished_at,omitempty"`
	CreatedAt       time.Time  `gorm:"column:created_at" json:"created_at"`
	UpdatedAt       time.Time  `gorm:"column:updated_at" json:"updated_at"`
}

// TableName implements gorm.
func (WikiInferenceRun) TableName() string { return "wiki_inference_runs" }

// WikiInferredLink is one inferred candidate edge plus its review state. It is
// deliberately stored outside wiki_links so a run can be reverted atomically
// without touching human-authored links.
//
// The unique key is knowledge-base scoped, not run scoped: one edge exists once
// per KB and every run that produced it is recorded in
// wiki_inference_run_links. RunID keeps the run that first created the row.
type WikiInferredLink struct {
	ID              int64   `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	RunID           string  `gorm:"column:run_id;type:varchar(36);index" json:"run_id"`
	TenantID        uint64  `gorm:"column:tenant_id;index" json:"tenant_id"`
	KnowledgeBaseID string  `gorm:"column:knowledge_base_id;type:varchar(36);uniqueIndex:uq_wiki_inferred_links_edge,priority:1" json:"knowledge_base_id"`
	SourceSlug      string  `gorm:"column:source_slug;type:varchar(255);uniqueIndex:uq_wiki_inferred_links_edge,priority:2" json:"source_slug"`
	TargetSlug      string  `gorm:"column:target_slug;type:varchar(255);uniqueIndex:uq_wiki_inferred_links_edge,priority:3" json:"target_slug"`
	RelationType    string  `gorm:"column:relation_type;type:varchar(64);uniqueIndex:uq_wiki_inferred_links_edge,priority:4" json:"relation_type"`
	Confidence      float64 `gorm:"column:confidence" json:"confidence"`
	GateScore       float64 `gorm:"column:gate_score" json:"gate_score"`
	EvidenceHash    string  `gorm:"column:evidence_hash;type:varchar(64)" json:"evidence_hash"`
	// Evidence is the full support payload behind the edge; evidence_hash stays
	// the cheap idempotency key.
	Evidence    JSON   `gorm:"column:evidence;type:json" json:"evidence,omitempty"`
	NeedsAudit  bool   `gorm:"column:needs_audit" json:"needs_audit"`
	AuditStatus string `gorm:"column:audit_status;type:varchar(32)" json:"audit_status,omitempty"`
	// RetryCount counts failed judge/audit attempts for an edge whose
	// audit_status is pending. NextRetryAt is the earliest time the next attempt
	// may run; nil means "now" (or "no further retry" once the cap is reached).
	RetryCount  int        `gorm:"column:retry_count" json:"retry_count,omitempty"`
	NextRetryAt *time.Time `gorm:"column:next_retry_at" json:"next_retry_at,omitempty"`
	// ContentBlockSHA is the hash of the "mcts:inferred" block body written to
	// the source page. A mismatch on the next write means a human edited inside
	// the markers, so the write layer refuses to overwrite.
	ContentBlockSHA string     `gorm:"column:content_block_sha;type:varchar(64)" json:"content_block_sha,omitempty"`
	Rationale       string     `gorm:"column:rationale;type:text" json:"rationale,omitempty"`
	Source          string     `gorm:"column:source;type:varchar(32)" json:"source,omitempty"`
	JudgeSource     string     `gorm:"column:judge_source;type:varchar(32)" json:"judge_source,omitempty"`
	Status          string     `gorm:"column:status;type:varchar(32);index" json:"status"`
	AppliedAt       *time.Time `gorm:"column:applied_at" json:"applied_at,omitempty"`
	RevertedAt      *time.Time `gorm:"column:reverted_at" json:"reverted_at,omitempty"`
	CreatedAt       time.Time  `gorm:"column:created_at" json:"created_at"`
	UpdatedAt       time.Time  `gorm:"column:updated_at" json:"updated_at"`
}

// TableName implements gorm.
func (WikiInferredLink) TableName() string { return "wiki_inferred_links" }

// WikiInferenceRunLink records that one run produced one KB-scoped edge. The
// edge row is shared between runs, so deleting this association (and only
// deleting the edge when it has none left) is what makes revert run-exact.
type WikiInferenceRunLink struct {
	RunID     string    `gorm:"column:run_id;type:varchar(36);primaryKey" json:"run_id"`
	LinkID    int64     `gorm:"column:link_id;primaryKey" json:"link_id"`
	CreatedAt time.Time `gorm:"column:created_at" json:"created_at"`
}

// TableName implements gorm.
func (WikiInferenceRunLink) TableName() string { return "wiki_inference_run_links" }

// WikiInferenceRunView is a run plus its edges, used by the read API.
type WikiInferenceRunView struct {
	*WikiInferenceRun
	Links []*WikiInferredLink `json:"links,omitempty"`
}

// InferredGraphNode is one endpoint of an inferred edge mirrored into the
// retrieval graph. Mirror nodes live in their own KB-level namespace, so the
// slug (not the page title) is the stable identity.
type InferredGraphNode struct {
	Slug   string
	Name   string
	Chunks []string
}

// InferredGraphEdge is one applied inferred edge in the shape the graph mirror
// consumes. Only applied edges are ever mirrored.
type InferredGraphEdge struct {
	Source       InferredGraphNode
	Target       InferredGraphNode
	RelationType string
	RunID        string
	Confidence   float64
}
