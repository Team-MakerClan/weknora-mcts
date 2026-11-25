package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/utils"
	"github.com/go-viper/mapstructure/v2"
	"github.com/spf13/viper"
	"gopkg.in/yaml.v3"
)

// Config 应用程序总配置
type Config struct {
	Conversation    *ConversationConfig    `yaml:"conversation"     json:"conversation"`
	Server          *ServerConfig          `yaml:"server"           json:"server"`
	KnowledgeBase   *KnowledgeBaseConfig   `yaml:"knowledge_base"   json:"knowledge_base"`
	Tenant          *TenantConfig          `yaml:"tenant"           json:"tenant"`
	Auth            *AuthConfig            `yaml:"auth"             json:"auth"`
	Audit           *AuditConfig           `yaml:"audit"            json:"audit"`
	OIDCAuth        *OIDCAuthConfig        `yaml:"oidc_auth"        json:"oidc_auth"`
	Models          []ModelConfig          `yaml:"models"           json:"models"`
	VectorDatabase  *VectorDatabaseConfig  `yaml:"vector_database"  json:"vector_database"`
	DocReader       *DocReaderConfig       `yaml:"docreader"        json:"docreader"`
	StreamManager   *StreamManagerConfig   `yaml:"stream_manager"   json:"stream_manager"`
	ExtractManager  *ExtractManagerConfig  `yaml:"extract"          json:"extract"`
	WebSearch       *WebSearchConfig       `yaml:"web_search"       json:"web_search"`
	PromptTemplates *PromptTemplatesConfig `yaml:"prompt_templates" json:"prompt_templates"`
	IM              *IMConfig              `yaml:"im"               json:"im"`
	Agent           *AgentConfig           `yaml:"agent"            json:"agent"`
	MCP             *MCPConfig             `yaml:"mcp"              json:"mcp"`
	WikiFirst       *WikiFirstConfig       `yaml:"wiki_first"       json:"wiki_first"`
	MCTS            *MCTSConfig            `yaml:"mcts"             json:"mcts"`
	Decider         *DeciderConfig         `yaml:"decider"          json:"decider"`
	// FrontendBaseURL is the externally-visible origin of the SPA, used
	// to compose absolute share-link URLs. Empty falls back to a host-
	// relative URL ("/register?token=…") which the SPA then resolves
	// against window.location.origin — fine for typical single-origin
	// deployments. Sourced from FRONTEND_BASE_URL env at startup.
	FrontendBaseURL string `yaml:"frontend_base_url" json:"frontend_base_url"`
}

// AgentConfig represents the global agent settings.
type AgentConfig struct {
	// LLMCallTimeout is the default timeout for a single LLM call in seconds.
	// Default: 120 (standard agents) or 300 (can be overridden by Env).
	LLMCallTimeout int `yaml:"llm_call_timeout" json:"llm_call_timeout"`
	// ToolApprovalTimeoutSeconds is how long the agent waits for human approval on a flagged MCP tool.
	// 0 means default 600 (10 minutes).
	ToolApprovalTimeoutSeconds int `yaml:"tool_approval_timeout_seconds" json:"tool_approval_timeout_seconds"`
	// PromptSuspendEnabled lets a run that waits on a suspendable prompt (tool
	// approval) end after PromptHotWaitSeconds and persist its state instead of
	// blocking up to ToolApprovalTimeoutSeconds. Unset means enabled.
	PromptSuspendEnabled *bool `yaml:"prompt_suspend_enabled" json:"prompt_suspend_enabled"`
	// PromptHotWaitSeconds is how long a suspendable prompt waits in memory
	// before the run is suspended. 0 means default 120.
	PromptHotWaitSeconds int `yaml:"prompt_hot_wait_seconds" json:"prompt_hot_wait_seconds"`
	// PromptExpireSeconds is how long a suspended prompt stays answerable.
	// 0 means default 604800 (7 days); a negative value never expires.
	PromptExpireSeconds int `yaml:"prompt_expire_seconds" json:"prompt_expire_seconds"`
}

// Defaults for suspendable agent prompts.
const (
	DefaultPromptHotWait = 120 * time.Second
	DefaultPromptExpire  = 7 * 24 * time.Hour
)

// PromptSuspend reports whether suspendable prompts may suspend their run.
func (c *AgentConfig) PromptSuspend() bool {
	return c == nil || c.PromptSuspendEnabled == nil || *c.PromptSuspendEnabled
}

// PromptHotWait returns the in-memory wait before a run is suspended.
func (c *AgentConfig) PromptHotWait() time.Duration {
	if c == nil || c.PromptHotWaitSeconds <= 0 {
		return DefaultPromptHotWait
	}
	return time.Duration(c.PromptHotWaitSeconds) * time.Second
}

// PromptExpiry returns how long a suspended prompt stays answerable; zero
// means it never expires.
func (c *AgentConfig) PromptExpiry() time.Duration {
	switch {
	case c == nil || c.PromptExpireSeconds == 0:
		return DefaultPromptExpire
	case c.PromptExpireSeconds < 0:
		return 0
	default:
		return time.Duration(c.PromptExpireSeconds) * time.Second
	}
}

// MCPConfig configures the workspace MCP server surface. Every field is
// optional: the zero value keeps the historical behaviour (search_knowledge
// ranks without a rerank model).
type MCPConfig struct {
	// SearchRerankEnabled turns on reranking for the MCP search_knowledge tool.
	// Off by default because enabling it changes both the order and the number
	// of returned passages (the rerank threshold now filters).
	SearchRerankEnabled bool `yaml:"search_rerank_enabled" json:"search_rerank_enabled"`
	// SearchRerankEndpoints optionally restricts the rollout to the listed
	// endpoint ids. Empty means every endpoint once SearchRerankEnabled is on.
	SearchRerankEndpoints []string `yaml:"search_rerank_endpoints" json:"search_rerank_endpoints"`
	// SearchRerankCacheTTL bounds how long a resolved reranker is reused.
	// Unset means the default (10 minutes).
	SearchRerankCacheTTL time.Duration `yaml:"search_rerank_cache_ttl" json:"search_rerank_cache_ttl"`
	// SearchRerankNegativeTTL bounds how long a failed model resolution is
	// remembered before another attempt. Unset means the default (1 minute).
	SearchRerankNegativeTTL time.Duration `yaml:"search_rerank_negative_ttl" json:"search_rerank_negative_ttl"`
}

// Defaults for the MCP rerank model cache.
const (
	DefaultMCPRerankCacheTTL    = 10 * time.Minute
	DefaultMCPRerankNegativeTTL = time.Minute
)

// SearchRerankEnabledFor reports whether the MCP search_knowledge tool should
// rerank for this endpoint. An empty endpoint list admits every endpoint.
func (c *MCPConfig) SearchRerankEnabledFor(endpointID string) bool {
	if c == nil || !c.SearchRerankEnabled {
		return false
	}
	if len(c.SearchRerankEndpoints) == 0 {
		return true
	}
	endpointID = strings.TrimSpace(endpointID)
	for _, id := range c.SearchRerankEndpoints {
		if strings.TrimSpace(id) == endpointID {
			return true
		}
	}
	return false
}

// RerankCacheTTL returns how long a resolved reranker is reused.
func (c *MCPConfig) RerankCacheTTL() time.Duration {
	if c == nil || c.SearchRerankCacheTTL <= 0 {
		return DefaultMCPRerankCacheTTL
	}
	return c.SearchRerankCacheTTL
}

// RerankNegativeTTL returns how long a failed model resolution is remembered.
func (c *MCPConfig) RerankNegativeTTL() time.Duration {
	if c == nil || c.SearchRerankNegativeTTL <= 0 {
		return DefaultMCPRerankNegativeTTL
	}
	return c.SearchRerankNegativeTTL
}

// WikiFirstConfig configures the wiki-first retrieval scheduler (design doc
// section 6). It is off by default: with Enabled false the agent decorator is
// never mounted, MCP grep suggestions are not added, and every retrieval path
// keeps its historical behaviour.
type WikiFirstConfig struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	// AgentEnabled mounts the scheduler on the agent's search_knowledge tool.
	// Unset means true once Enabled is on.
	AgentEnabled *bool `yaml:"agent_enabled" json:"agent_enabled"`
	// MCPEnabled enables the wiki lane for the MCP surface; MCPMergedTool
	// decides whether the merged `search` entry is registered at all. Unset
	// means true.
	MCPEnabled    *bool `yaml:"mcp_enabled" json:"mcp_enabled"`
	MCPMergedTool *bool `yaml:"mcp_merged_tool" json:"mcp_merged_tool"`
	// ProbePolicy is "once_per_turn" (default) or "always".
	ProbePolicy string `yaml:"probe_policy" json:"probe_policy"`
	// Mode is "probe_first" (default) or "race". race runs the wiki probe and
	// the chunk search concurrently and keeps the wiki lane only on a strong
	// probe; unknown values fall back to probe_first.
	Mode              string  `yaml:"mode" json:"mode"`
	MaxKBs            int     `yaml:"max_kbs" json:"max_kbs"`
	ProbeLimit        int     `yaml:"probe_limit" json:"probe_limit"`
	MaxPages          int     `yaml:"max_pages" json:"max_pages"`
	MaxInferredHops   int     `yaml:"max_inferred_hops" json:"max_inferred_hops"`
	MinStrongHits     int     `yaml:"min_strong_hits" json:"min_strong_hits"`
	CoverageThreshold float64 `yaml:"coverage_threshold" json:"coverage_threshold"`
	IncludeWeakPages  *bool   `yaml:"include_weak_pages" json:"include_weak_pages"`
	WikiBudgetRatio   float64 `yaml:"wiki_budget_ratio" json:"wiki_budget_ratio"`
	ProbeTimeoutMS    int     `yaml:"probe_timeout_ms" json:"probe_timeout_ms"`
	ReadTimeoutMS     int     `yaml:"read_timeout_ms" json:"read_timeout_ms"`
	DeciderVerify     bool    `yaml:"decider_verify" json:"decider_verify"`
	// GrepWikiSuggestions adds related wiki pages to grep_chunks results.
	// Unset means true once Enabled is on.
	GrepWikiSuggestions *bool `yaml:"grep_wiki_suggestions" json:"grep_wiki_suggestions"`
}

// IsAgentEnabled reports whether the agent decorator should be mounted.
func (c *WikiFirstConfig) IsAgentEnabled() bool {
	return c != nil && c.Enabled && (c.AgentEnabled == nil || *c.AgentEnabled)
}

// IsMCPEnabled reports whether MCP retrieval should consult the wiki lane.
func (c *WikiFirstConfig) IsMCPEnabled() bool {
	return c != nil && c.Enabled && (c.MCPEnabled == nil || *c.MCPEnabled)
}

// IsMCPMergedTool reports whether the merged `search` entry is exposed. When
// false the tool is not registered, so it is absent from tools/list and from
// the endpoint catalog alike; search_knowledge and wiki_search stay available.
func (c *WikiFirstConfig) IsMCPMergedTool() bool {
	return c.IsMCPEnabled() && (c.MCPMergedTool == nil || *c.MCPMergedTool)
}

// IncludeWeakPagesOrDefault reports whether weak pages ride along with a chunk
// fallback. Unset means true.
func (c *WikiFirstConfig) IncludeWeakPagesOrDefault() bool {
	return c == nil || c.IncludeWeakPages == nil || *c.IncludeWeakPages
}

// GrepWikiSuggestionsOrDefault reports whether grep_chunks appends related
// wiki pages. Unset means true (only meaningful while Enabled is on).
func (c *WikiFirstConfig) GrepWikiSuggestionsOrDefault() bool {
	return c == nil || c.GrepWikiSuggestions == nil || *c.GrepWikiSuggestions
}

// MCTSConfig configures the knowledge-inference layer: the edge-hypothesis
// search body, the coarse gate and the LLM judge.
type MCTSConfig struct {
	// Preset expands one bundle of the switches below so "I turned it on" and
	// "it is actually on" cannot drift apart. Accepted values: off | shadow |
	// assist | full. Empty defaults to assist; use off to disable the layer.
	//
	// Precedence: the preset is applied first, then an explicitly configured
	// single item overrides it, then env overrides win, then validation runs.
	// A pointer switch (gate.enabled, neo4j_mirror_enabled, periodic_enabled,
	// trigger_on_ingest, expand_enabled) overrides when it is present; a plain
	// bool switch (enabled, gate.shadow_mode, wiki_first.enabled,
	// decider.enabled) can only express an override with an explicit true,
	// because a false value is indistinguishable from the historical default.
	// preset=off combined with a switch that resolves to on is a startup error
	// rather than a silent pick; the message names the conflicting keys.
	Preset  string           `yaml:"preset" json:"preset"`
	Enabled bool             `yaml:"enabled" json:"enabled"`
	Gate    *MCTSGateConfig  `yaml:"gate" json:"gate"`
	Judge   *MCTSJudgeConfig `yaml:"judge" json:"judge"`

	// Search body knobs (section 3.5 of the design doc).
	MaxDepth      int `yaml:"max_depth" json:"max_depth"`
	Branching     int `yaml:"branching" json:"branching"`
	MaxAnchors    int `yaml:"max_anchors" json:"max_anchors"`
	MaxCandidates int `yaml:"max_candidates" json:"max_candidates"`
	// BudgetSeconds caps one run's wall clock. The call budgets live in
	// gate.max_calls_per_run and judge.max_calls_per_run.
	BudgetSeconds int `yaml:"budget_seconds" json:"budget_seconds"`
	// Value bands (section 5.1); judge scores only, gate scores never bucket.
	AcceptThreshold float64 `yaml:"accept_threshold" json:"accept_threshold"`
	ReviewThreshold float64 `yaml:"review_threshold" json:"review_threshold"`
	WeakThreshold   float64 `yaml:"weak_threshold" json:"weak_threshold"`
	// Per-page quota and inferred-edge ratio cap (section 3.4).
	MaxInferredEdgesPerPage int     `yaml:"max_inferred_edges_per_page" json:"max_inferred_edges_per_page"`
	MaxInferredRatio        float64 `yaml:"max_inferred_ratio" json:"max_inferred_ratio"`
	// WriteContentBlock is Q3: false keeps the edge as metadata only.
	WriteContentBlock *bool `yaml:"write_content_block" json:"write_content_block"`
	// ExpandEnabled is the INFER_EXPAND retrieval-stage switch. It requires
	// Enabled and is off by default so the chat pipeline is unchanged unless
	// explicitly turned on.
	ExpandEnabled *bool `yaml:"expand_enabled" json:"expand_enabled"`
	// Neo4jMirrorEnabled mirrors applied inferred edges into Neo4j as their own
	// KB-level entity namespace so ENTITY_SEARCH can expand over them. It
	// requires Enabled and is off by default.
	Neo4jMirrorEnabled *bool `yaml:"neo4j_mirror_enabled" json:"neo4j_mirror_enabled"`
	// MirrorExpandHops is the read-side expansion depth of graph entity search
	// over the mirror layer. 1 (the default) is the historical single hop and
	// changes nothing; 2-3 walk additional hops strictly inside the mirror layer
	// (mirror nodes and inferred edges only). It is deliberately independent of
	// Neo4jMirrorEnabled: turning mirror writes off leaves the mirrored nodes in
	// the graph, so retrieval must not change shape implicitly.
	MirrorExpandHops *int `yaml:"mirror_expand_hops" json:"mirror_expand_hops"`
	// TriggerOnIngest enqueues one KB-scoped inference run after a wiki ingest
	// finalizes. Requires Enabled and is off by default.
	TriggerOnIngest *bool `yaml:"trigger_on_ingest" json:"trigger_on_ingest"`
	// PeriodicEnabled turns on the cron-driven re-inference sweep. Requires
	// Enabled and is off by default.
	PeriodicEnabled *bool `yaml:"periodic_enabled" json:"periodic_enabled"`
	// PeriodicCron is a six-field (with seconds) cron expression.
	PeriodicCron string `yaml:"periodic_cron" json:"periodic_cron"`
	// Sources toggles each candidate source individually; a missing section
	// leaves every source on.
	Sources *MCTSSourcesConfig `yaml:"sources" json:"sources"`
}

// MCTSSourcesConfig switches the seven candidate classes on or off. nil means
// the documented default (on).
type MCTSSourcesConfig struct {
	LintMissingRef *bool `yaml:"lint_missing_ref" json:"lint_missing_ref"`
	LintOrphan     *bool `yaml:"lint_orphan" json:"lint_orphan"`
	GraphNeighbor  *bool `yaml:"graph_neighbor" json:"graph_neighbor"`
	ChunkCooccur   *bool `yaml:"chunk_cooccur" json:"chunk_cooccur"`
	SameDocument   *bool `yaml:"same_document" json:"same_document"`
	SemanticTitle  *bool `yaml:"semantic_title" json:"semantic_title"`
	Taxonomy       *bool `yaml:"taxonomy" json:"taxonomy"`
}

// Defaults for the MCTS search body (appendix B of the design doc).
const (
	DefaultMCTSMaxDepth                = 3
	DefaultMCTSBranching               = 6
	DefaultMCTSMaxAnchors              = 50
	DefaultMCTSMaxCandidates           = 500
	DefaultMCTSBudgetSeconds           = 20
	DefaultMCTSAcceptThreshold         = 0.85
	DefaultMCTSReviewThreshold         = 0.65
	DefaultMCTSWeakThreshold           = 0.45
	DefaultMCTSMaxInferredEdgesPerPage = 15
	DefaultMCTSMaxInferredRatio        = 0.20
	// DefaultMCTSPeriodicCron runs the sweep once a day at 03:00.
	DefaultMCTSPeriodicCron = "0 0 3 * * *"
)

// MCTS preset names (mcts.preset).
const (
	MCTSPresetOff    = "off"
	MCTSPresetShadow = "shadow"
	MCTSPresetAssist = "assist"
	MCTSPresetFull   = "full"

	// DefaultMCTSPreset enables the assist bundle when no preset is configured.
	DefaultMCTSPreset = MCTSPresetAssist
)

// PresetOr returns the normalized mcts.preset value, empty when unset.
func (c *MCTSConfig) PresetOr() string {
	if c == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(c.Preset))
}

// ValidMCTSPreset reports whether name is a supported preset.
func ValidMCTSPreset(name string) bool {
	switch name {
	case MCTSPresetOff, MCTSPresetShadow, MCTSPresetAssist, MCTSPresetFull:
		return true
	}
	return false
}

// mctsPresetBundle is the switch vector one preset expands to.
type mctsPresetBundle struct {
	enabled         bool
	decider         bool
	gate            bool
	shadow          bool
	wikiFirst       bool
	mirror          bool
	schedule        bool
	triggerOnIngest bool
	expand          bool
}

// presetBundle returns the switch vector for name. ok is false for an unknown
// preset so validation can report it without guessing.
func presetBundle(name string) (mctsPresetBundle, bool) {
	switch name {
	case MCTSPresetOff:
		return mctsPresetBundle{}, true
	case MCTSPresetShadow:
		return mctsPresetBundle{enabled: true, decider: true, gate: true, shadow: true}, true
	case MCTSPresetAssist:
		return mctsPresetBundle{
			enabled:   true,
			decider:   true,
			gate:      true,
			wikiFirst: true,
		}, true
	case MCTSPresetFull:
		return mctsPresetBundle{
			enabled:         true,
			decider:         true,
			gate:            true,
			wikiFirst:       true,
			mirror:          true,
			schedule:        true,
			triggerOnIngest: true,
			expand:          true,
		}, true
	}
	return mctsPresetBundle{}, false
}

// ApplyMCTSPreset expands mcts.preset into the individual switches. It must run
// before applyDeciderEnvOverrides so an unset pointer stays nil (and therefore
// "not overridden") and env overrides can still win.
//
// A plain bool can only express an override with an explicit true; an explicit
// false is indistinguishable from the historical default and is left to the
// preset. Pointer switches override whenever they are non-nil.
func ApplyMCTSPreset(cfg *Config) {
	if cfg == nil {
		return
	}
	if cfg.MCTS == nil {
		cfg.MCTS = &MCTSConfig{}
	}
	if cfg.MCTS.PresetOr() == "" {
		cfg.MCTS.Preset = DefaultMCTSPreset
	}
	bundle, ok := presetBundle(cfg.MCTS.PresetOr())
	if !ok {
		return // ValidateConfig reports the bad value.
	}
	if cfg.MCTS.Gate == nil {
		cfg.MCTS.Gate = &MCTSGateConfig{}
	}
	if cfg.Decider == nil {
		cfg.Decider = &DeciderConfig{}
	}

	// mcts.enabled: plain bool. A preset that switches the layer on wins over
	// the historical false. preset=off leaves the value alone on purpose: an
	// explicit true then reaches validation as a conflict instead of being
	// silently overwritten.
	if bundle.enabled {
		cfg.MCTS.Enabled = true
	}

	// decider.enabled: plain bool, explicit true wins.
	if bundle.decider {
		cfg.Decider.Enabled = true
	}

	// gate.enabled: pointer, present wins.
	if cfg.MCTS.Gate.Enabled == nil {
		cfg.MCTS.Gate.Enabled = boolPtr(bundle.gate)
	}
	if bundle.shadow {
		cfg.MCTS.Gate.ShadowMode = true
	}

	// wiki_first.enabled: plain bool, explicit true wins.
	if bundle.wikiFirst {
		if cfg.WikiFirst == nil {
			cfg.WikiFirst = &WikiFirstConfig{}
		}
		cfg.WikiFirst.Enabled = true
	}

	if cfg.MCTS.Neo4jMirrorEnabled == nil {
		cfg.MCTS.Neo4jMirrorEnabled = boolPtr(bundle.mirror)
	}
	if cfg.MCTS.PeriodicEnabled == nil {
		cfg.MCTS.PeriodicEnabled = boolPtr(bundle.schedule)
	}
	if cfg.MCTS.TriggerOnIngest == nil {
		cfg.MCTS.TriggerOnIngest = boolPtr(bundle.triggerOnIngest)
	}
	if cfg.MCTS.ExpandEnabled == nil {
		cfg.MCTS.ExpandEnabled = boolPtr(bundle.expand)
	}
}

func boolPtr(v bool) *bool { return &v }

// EffectiveMCTS resolves the MCTS switch state that actually takes effect. The
// gate is only reported on when the master switch, gate.enabled and
// decider.enabled are all on, which is exactly when the gate can run.
func (c *Config) EffectiveMCTS() types.MCTSEffective {
	eff := types.MCTSEffective{Preset: MCTSPresetOff}
	if c == nil || c.MCTS == nil {
		return eff
	}
	if preset := c.MCTS.PresetOr(); preset != "" {
		eff.Preset = preset
	}
	eff.Enabled = c.MCTS.Enabled
	deciderOn := c.Decider != nil && c.Decider.IsEnabled()
	eff.Gate = c.MCTS.Enabled && c.MCTS.Gate.EnabledOrDefault() && deciderOn
	eff.Shadow = eff.Gate && c.MCTS.Gate.ShadowModeEnabled()
	eff.WikiFirst = c.WikiFirst != nil && c.WikiFirst.Enabled
	eff.Mirror = c.MCTS.Neo4jMirrorEnabledOr()
	eff.Schedule = c.MCTS.PeriodicEnabledOr()
	return eff
}

// FormatMCTSEffective renders the one-line startup summary, e.g.
// "[mcts] preset=shadow gate=on shadow=on wiki_first=off mirror=off schedule=off".
func FormatMCTSEffective(eff types.MCTSEffective) string {
	onOff := func(v bool) string {
		if v {
			return "on"
		}
		return "off"
	}
	preset := eff.Preset
	if preset == "" {
		preset = MCTSPresetOff
	}
	return fmt.Sprintf(
		"[mcts] preset=%s gate=%s shadow=%s wiki_first=%s mirror=%s schedule=%s",
		preset, onOff(eff.Gate), onOff(eff.Shadow), onOff(eff.WikiFirst),
		onOff(eff.Mirror), onOff(eff.Schedule),
	)
}

// TriggerOnIngestEnabled reports whether wiki ingestion should enqueue an
// inference run. Both the master switch and the sub-switch must be on.
func (c *MCTSConfig) TriggerOnIngestEnabled() bool {
	return c != nil && c.Enabled && c.TriggerOnIngest != nil && *c.TriggerOnIngest
}

// PeriodicEnabledOr reports whether the cron sweep is on.
func (c *MCTSConfig) PeriodicEnabledOr() bool {
	return c != nil && c.Enabled && c.PeriodicEnabled != nil && *c.PeriodicEnabled
}

// PeriodicCronOr returns the configured cron expression or the daily default.
func (c *MCTSConfig) PeriodicCronOr() string {
	if c == nil || strings.TrimSpace(c.PeriodicCron) == "" {
		return DefaultMCTSPeriodicCron
	}
	return strings.TrimSpace(c.PeriodicCron)
}

// MaxDepthOr returns the search depth cap.
func (c *MCTSConfig) MaxDepthOr() int {
	if c == nil || c.MaxDepth <= 0 {
		return DefaultMCTSMaxDepth
	}
	return c.MaxDepth
}

// BranchingOr returns the per-endpoint top-K width.
func (c *MCTSConfig) BranchingOr() int {
	if c == nil || c.Branching <= 0 {
		return DefaultMCTSBranching
	}
	return c.Branching
}

// MaxAnchorsOr returns the number of anchors one run may start from.
func (c *MCTSConfig) MaxAnchorsOr() int {
	if c == nil || c.MaxAnchors <= 0 {
		return DefaultMCTSMaxAnchors
	}
	return c.MaxAnchors
}

// MaxCandidatesOr returns the per-run candidate generation cap.
func (c *MCTSConfig) MaxCandidatesOr() int {
	if c == nil || c.MaxCandidates <= 0 {
		return DefaultMCTSMaxCandidates
	}
	return c.MaxCandidates
}

// BudgetSecondsOr returns the per-run wall clock budget.
func (c *MCTSConfig) BudgetSecondsOr() int {
	if c == nil || c.BudgetSeconds <= 0 {
		return DefaultMCTSBudgetSeconds
	}
	return c.BudgetSeconds
}

// AcceptThresholdOr returns the auto-accept judge score.
func (c *MCTSConfig) AcceptThresholdOr() float64 {
	if c == nil || c.AcceptThreshold <= 0 {
		return DefaultMCTSAcceptThreshold
	}
	return c.AcceptThreshold
}

// ReviewThresholdOr returns the pending-review judge score.
func (c *MCTSConfig) ReviewThresholdOr() float64 {
	if c == nil || c.ReviewThreshold <= 0 {
		return DefaultMCTSReviewThreshold
	}
	return c.ReviewThreshold
}

// WeakThresholdOr returns the weak-signal judge score.
func (c *MCTSConfig) WeakThresholdOr() float64 {
	if c == nil || c.WeakThreshold <= 0 {
		return DefaultMCTSWeakThreshold
	}
	return c.WeakThreshold
}

// MaxInferredEdgesPerPageOr returns the per-page inferred out-edge cap.
func (c *MCTSConfig) MaxInferredEdgesPerPageOr() int {
	if c == nil || c.MaxInferredEdgesPerPage <= 0 {
		return DefaultMCTSMaxInferredEdgesPerPage
	}
	return c.MaxInferredEdgesPerPage
}

// MaxInferredRatioOr returns the inferred share of a page's out-edges.
func (c *MCTSConfig) MaxInferredRatioOr() float64 {
	if c == nil || c.MaxInferredRatio <= 0 {
		return DefaultMCTSMaxInferredRatio
	}
	return c.MaxInferredRatio
}

// WriteContentBlockOrDefault reports whether inferred edges also get a body
// block (Q3). A nil section keeps the documented default (on).
func (c *MCTSConfig) WriteContentBlockOrDefault() bool {
	return c == nil || c.WriteContentBlock == nil || *c.WriteContentBlock
}

// ExpandEnabledOrDefault reports whether the INFER_EXPAND retrieval stage is
// active. Unlike WriteContentBlock it is off by default and never active while
// the inference layer itself is disabled.
func (c *MCTSConfig) ExpandEnabledOrDefault() bool {
	return c != nil && c.Enabled && c.ExpandEnabled != nil && *c.ExpandEnabled
}

// Neo4jMirrorEnabledOr reports whether applied inferred edges are mirrored
// into the retrieval graph. Off by default and never active while the
// inference layer itself is disabled.
func (c *MCTSConfig) Neo4jMirrorEnabledOr() bool {
	return c != nil && c.Enabled && c.Neo4jMirrorEnabled != nil && *c.Neo4jMirrorEnabled
}

// MirrorExpandHopsOr returns the mirror expansion depth, clamped to the
// supported 1..3 range. Unset or invalid values fall back to the historical
// single hop; ValidateConfig rejects an explicit out-of-range value instead.
func (c *MCTSConfig) MirrorExpandHopsOr() int {
	if c == nil || c.MirrorExpandHops == nil {
		return 1
	}
	switch hops := *c.MirrorExpandHops; {
	case hops < 1:
		return 1
	case hops > 3:
		return 3
	default:
		return hops
	}
}

// SourceEnabled reports whether a named candidate source is on. Unknown names
// default to on.
func (c *MCTSSourcesConfig) SourceEnabled(name string) bool {
	if c == nil {
		return true
	}
	var flag *bool
	switch name {
	case "lint_missing_ref":
		flag = c.LintMissingRef
	case "lint_orphan":
		flag = c.LintOrphan
	case "graph_neighbor":
		flag = c.GraphNeighbor
	case "chunk_cooccur":
		flag = c.ChunkCooccur
	case "same_document":
		flag = c.SameDocument
	case "semantic_title":
		flag = c.SemanticTitle
	case "taxonomy":
		flag = c.Taxonomy
	}
	return flag == nil || *flag
}

// MCTSGateConfig holds the OpenDecider-nano coarse-gate thresholds. The gate
// only decides which candidates reach the LLM judge.
type MCTSGateConfig struct {
	// Enabled defaults to true; the gate is still inert while
	// decider.enabled=false.
	Enabled *bool `yaml:"enabled" json:"enabled"`
	// DropBelow is the upper bound (exclusive) of the drop band.
	DropBelow float64 `yaml:"drop_below" json:"drop_below"`
	// KeepAbove is the lower bound (inclusive) of the keep band.
	KeepAbove float64 `yaml:"keep_above" json:"keep_above"`
	// ZhMode is translate | skip | force.
	ZhMode string `yaml:"zh_mode" json:"zh_mode"`
	// ZhCJKRatio is the CJK share of a state above which zh_mode applies.
	ZhCJKRatio float64 `yaml:"zh_cjk_ratio" json:"zh_cjk_ratio"`
	// TranslateModel is empty to reuse the workspace default chat model
	// (the same one the judge resolves), matching Q8.
	TranslateModel string `yaml:"translate_model" json:"translate_model"`
	// TranslateCacheTTL is how long a translated state is reused.
	TranslateCacheTTL time.Duration `yaml:"translate_cache_ttl" json:"translate_cache_ttl"`
	// TranslateTimeout bounds one translation call; a failure bypasses.
	TranslateTimeout time.Duration `yaml:"translate_timeout" json:"translate_timeout"`
	// TranslateCacheVersion selects the cache key scheme: v1 (default) keeps the
	// legacy key and the process-local cache only, so behaviour is unchanged;
	// v2 uses the tenant-scoped key and reads/writes the decider_cache_entries
	// L2 table.
	TranslateCacheVersion string `yaml:"translate_cache_version" json:"translate_cache_version"`
	// TranslateCacheKBScope adds knowledge_base_id to the v2 key. Off by
	// default: translations are shared per tenant, not per KB.
	TranslateCacheKBScope bool `yaml:"translate_cache_kb_scope" json:"translate_cache_kb_scope"`
	// TranslateCacheL2TTL is how long an L2 row lives. Only used by v2.
	TranslateCacheL2TTL time.Duration `yaml:"translate_cache_l2_ttl" json:"translate_cache_l2_ttl"`
	// DirectPassEnabled lets a keep-band score at or above DirectPassAbove
	// skip the LLM judge. The gate only records the decision; the judge phase
	// owns enforcement. Unset means enabled.
	DirectPassEnabled *bool `yaml:"direct_pass_enabled" json:"direct_pass_enabled"`
	// DirectPassAbove is the gate score that qualifies for a direct pass.
	DirectPassAbove float64 `yaml:"direct_pass_above" json:"direct_pass_above"`
	// DirectPassSampleRatio is the audit sampling rate for direct passes. Nil
	// falls back to DefaultGateDirectPassRatio; an explicit 0 disables sampling.
	DirectPassSampleRatio *float64 `yaml:"direct_pass_sample_ratio" json:"direct_pass_sample_ratio"`
	// QuestionType is score (4 levels) or noul (yes/no).
	QuestionType string `yaml:"question_type" json:"question_type"`
	// AcceptWithoutJudge is fixed to false in practice: a gate keep still has
	// to be judged by the LLM before an edge is written.
	AcceptWithoutJudge bool `yaml:"accept_without_judge" json:"accept_without_judge"`
	// MaxCallsPerRun bounds the per-run gate calls (consumed by the MCTS
	// search, not by the gate layer itself).
	MaxCallsPerRun int `yaml:"max_calls_per_run" json:"max_calls_per_run"`

	// ShadowMode turns the gate into a calibration instrument: it still scores
	// and bands every candidate, but nothing is pruned. Drop-band candidates are
	// not discarded (they all reach the LLM judge) and direct_pass is off, so
	// every candidate has a verdict that can be compared with its band. Each
	// band/verdict pair is written as a structured "shadow_sample" log line and
	// aggregated under JudgeCounters.Shadow. Off by default; while off the gate
	// and judge behave exactly as before.
	//
	// Cost: every candidate is judged, and the drop band is usually the bulk of
	// them, so LLM calls rise sharply. Shadow mode also ignores the judge run
	// quota (max_edges / max_calls_per_run / bypass_max_edges) because a proxied
	// candidate would have no verdict to calibrate against. Enable it for a
	// bounded calibration period only.
	//
	// Breaker: the audit-miss breaker does not participate in shadow mode. It is
	// fed by sampled direct passes, which do not exist here, and its bypass
	// would mix gate-forced bypasses into the calibration set. Keeping it inert
	// leaves the samples clean and the audit window frozen.
	ShadowMode bool `yaml:"shadow_mode" json:"shadow_mode"`

	// The audit-miss breaker watches the sampled direct-pass audits. When the
	// direct passes keep disagreeing it forces the gate to bypass every
	// candidate (Chinese and English alike) and disables direct_pass, so edges
	// still reach the LLM judge. Off by default: while
	// AuditBreakerEnabled=false the gate and judge behave exactly as before.
	AuditBreakerEnabled bool `yaml:"audit_breaker_enabled" json:"audit_breaker_enabled"`
	// AuditBreakerWindowSamples caps how many audits the window keeps.
	AuditBreakerWindowSamples int `yaml:"audit_breaker_window_samples" json:"audit_breaker_window_samples"`
	// AuditBreakerWindow caps the window age. Samples and time define the
	// window together: whichever is hit first drops the oldest audits. The
	// default is 14 days because low-traffic knowledge bases cannot fill a
	// shorter window, and an age cap that expires first would keep the breaker
	// from ever tripping.
	AuditBreakerWindow time.Duration `yaml:"audit_breaker_window" json:"audit_breaker_window"`
	// AuditBreakerRecentWindow optionally evaluates a second, fresher ratio
	// over the most recent span inside the window (e.g. 48h). With a 14-day
	// window a late degradation is diluted by healthy history; the recent
	// sub-window catches it sooner. Zero disables it, which is the default.
	AuditBreakerRecentWindow time.Duration `yaml:"audit_breaker_recent_window" json:"audit_breaker_recent_window"`
	// AuditBreakerMinSamples is how many audits the window needs before the
	// ratios are evaluated.
	AuditBreakerMinSamples int `yaml:"audit_breaker_min_samples" json:"audit_breaker_min_samples"`
	// AuditBreakerRejectRatio is the direct-pass rejection ratio (audit score
	// below judge.audit_reject_below) that trips the breaker.
	AuditBreakerRejectRatio float64 `yaml:"audit_breaker_reject_ratio" json:"audit_breaker_reject_ratio"`
	// AuditBreakerDisagreeRatio is the audit miss ratio (audit disagrees with
	// the direct pass) that trips the breaker.
	AuditBreakerDisagreeRatio float64 `yaml:"audit_breaker_disagree_ratio" json:"audit_breaker_disagree_ratio"`
	// AuditBreakerCooldown is how long the gate stays bypassed before it
	// switches to half-open and probes one direct pass.
	AuditBreakerCooldown time.Duration `yaml:"audit_breaker_cooldown" json:"audit_breaker_cooldown"`
	// AuditBreakerHalfOpenProbes is how many consecutive agreeing audits the
	// half-open state needs before it closes again.
	AuditBreakerHalfOpenProbes int `yaml:"audit_breaker_half_open_probes" json:"audit_breaker_half_open_probes"`
}

// Defaults for the coarse gate.
const (
	DefaultGateDropBelow           = 0.30
	DefaultGateKeepAbove           = 0.55
	DefaultGateMaxCallsRun         = 200
	DefaultGateZhMode              = "translate"
	DefaultGateZhCJKRatio          = 0.20
	DefaultGateTranslateCacheTTL   = 168 * time.Hour
	DefaultGateTranslateTimeout    = 10 * time.Second
	DefaultGateTranslateCacheL2TTL = 168 * time.Hour
	DefaultGateDirectPassAbove     = 0.90
	DefaultGateDirectPassRatio     = 0.10
	DefaultGateQuestionType        = "score"
	// Audit-miss breaker defaults (mcts.gate.audit_breaker_*). The breaker is
	// off by default; the remaining values only apply once it is enabled.
	DefaultGateAuditBreakerWindowSamples  = 200
	DefaultGateAuditBreakerWindow         = 336 * time.Hour
	DefaultGateAuditBreakerMinSamples     = 50
	DefaultGateAuditBreakerRejectRatio    = 0.20
	DefaultGateAuditBreakerDisagreeRatio  = 0.35
	DefaultGateAuditBreakerCooldown       = 10 * time.Minute
	DefaultGateAuditBreakerHalfOpenProbes = 1
)

// Translation cache key schemes selected by mcts.gate.translate_cache_version.
const (
	GateTranslateCacheVersionV1 = "v1"
	GateTranslateCacheVersionV2 = "v2"
	// DefaultGateTranslateCacheVersion keeps the v1 key scheme unless v2 is
	// configured, so an unknown value never silently enables the L2 path.
	DefaultGateTranslateCacheVersion = GateTranslateCacheVersionV1
)

// Chinese handling modes accepted by mcts.gate.zh_mode.
const (
	GateZhModeSkip      = "skip"
	GateZhModeTranslate = "translate"
	GateZhModeForce     = "force"
)

// EnabledOrDefault reports whether the gate should run. A nil section keeps
// the documented default (on).
func (c *MCTSGateConfig) EnabledOrDefault() bool {
	return c == nil || c.Enabled == nil || *c.Enabled
}

// DropBelowOr returns the drop threshold.
func (c *MCTSGateConfig) DropBelowOr() float64 {
	if c == nil || c.DropBelow <= 0 {
		return DefaultGateDropBelow
	}
	return c.DropBelow
}

// KeepAboveOr returns the keep threshold.
func (c *MCTSGateConfig) KeepAboveOr() float64 {
	if c == nil || c.KeepAbove <= 0 {
		return DefaultGateKeepAbove
	}
	return c.KeepAbove
}

// ZhModeOr returns the Chinese handling mode.
func (c *MCTSGateConfig) ZhModeOr() string {
	if c == nil || strings.TrimSpace(c.ZhMode) == "" {
		return DefaultGateZhMode
	}
	return strings.ToLower(strings.TrimSpace(c.ZhMode))
}

// ZhCJKRatioOr returns the CJK share that triggers zh_mode handling.
func (c *MCTSGateConfig) ZhCJKRatioOr() float64 {
	if c == nil || c.ZhCJKRatio <= 0 {
		return DefaultGateZhCJKRatio
	}
	return c.ZhCJKRatio
}

// TranslateModelOr returns the explicit translation model, empty meaning the
// workspace default chat model.
func (c *MCTSGateConfig) TranslateModelOr() string {
	if c == nil {
		return ""
	}
	return strings.TrimSpace(c.TranslateModel)
}

// TranslateCacheTTLOr returns how long translated states are reused.
func (c *MCTSGateConfig) TranslateCacheTTLOr() time.Duration {
	if c == nil || c.TranslateCacheTTL <= 0 {
		return DefaultGateTranslateCacheTTL
	}
	return c.TranslateCacheTTL
}

// TranslateTimeoutOr bounds one translation call.
func (c *MCTSGateConfig) TranslateTimeoutOr() time.Duration {
	if c == nil || c.TranslateTimeout <= 0 {
		return DefaultGateTranslateTimeout
	}
	return c.TranslateTimeout
}

// TranslateCacheVersionOr returns the cache key scheme. Unknown values fall
// back to v1 so a typo can never silently enable the L2 path.
func (c *MCTSGateConfig) TranslateCacheVersionOr() string {
	if c == nil {
		return DefaultGateTranslateCacheVersion
	}
	switch strings.TrimSpace(c.TranslateCacheVersion) {
	case GateTranslateCacheVersionV2:
		return GateTranslateCacheVersionV2
	case GateTranslateCacheVersionV1:
		return GateTranslateCacheVersionV1
	default:
		return DefaultGateTranslateCacheVersion
	}
}

// TranslateCacheKBScopeOn reports whether knowledge_base_id participates in
// the v2 cache key.
func (c *MCTSGateConfig) TranslateCacheKBScopeOn() bool {
	return c != nil && c.TranslateCacheKBScope
}

// TranslateCacheL2TTLOr returns the L2 row lifetime used by v2.
func (c *MCTSGateConfig) TranslateCacheL2TTLOr() time.Duration {
	if c == nil || c.TranslateCacheL2TTL <= 0 {
		return DefaultGateTranslateCacheL2TTL
	}
	return c.TranslateCacheL2TTL
}

// DirectPassEnabledOrDefault reports whether high keep scores may skip the
// judge. A nil section keeps the documented default (on).
func (c *MCTSGateConfig) DirectPassEnabledOrDefault() bool {
	return c == nil || c.DirectPassEnabled == nil || *c.DirectPassEnabled
}

// DirectPassAboveOr returns the direct-pass gate score threshold.
func (c *MCTSGateConfig) DirectPassAboveOr() float64 {
	if c == nil || c.DirectPassAbove <= 0 {
		return DefaultGateDirectPassAbove
	}
	return c.DirectPassAbove
}

// DirectPassSampleRatioOr returns the audit sampling rate of direct passes.
// Nil falls back to the default; an explicit 0 disables sampling.
func (c *MCTSGateConfig) DirectPassSampleRatioOr() float64 {
	if c == nil || c.DirectPassSampleRatio == nil {
		return DefaultGateDirectPassRatio
	}
	return *c.DirectPassSampleRatio
}

// QuestionTypeOr returns the systemone question type.
func (c *MCTSGateConfig) QuestionTypeOr() string {
	if c == nil || strings.TrimSpace(c.QuestionType) == "" {
		return DefaultGateQuestionType
	}
	return strings.ToLower(strings.TrimSpace(c.QuestionType))
}

// MaxCallsPerRunOr returns the per-run gate call budget.
func (c *MCTSGateConfig) MaxCallsPerRunOr() int {
	if c == nil || c.MaxCallsPerRun <= 0 {
		return DefaultGateMaxCallsRun
	}
	return c.MaxCallsPerRun
}

// ShadowModeEnabled reports whether shadow (gate calibration) mode is on.
func (c *MCTSGateConfig) ShadowModeEnabled() bool {
	return c != nil && c.ShadowMode
}

// AuditBreakerEnabledOr reports whether the audit-miss breaker is on. It is
// off by default: a nil section or false keeps the gate and judge behavior
// unchanged.
func (c *MCTSGateConfig) AuditBreakerEnabledOr() bool {
	return c != nil && c.AuditBreakerEnabled
}

// AuditBreakerWindowSamplesOr returns the sample cap of the audit window.
func (c *MCTSGateConfig) AuditBreakerWindowSamplesOr() int {
	if c == nil || c.AuditBreakerWindowSamples <= 0 {
		return DefaultGateAuditBreakerWindowSamples
	}
	return c.AuditBreakerWindowSamples
}

// AuditBreakerWindowOr returns the time cap of the audit window.
func (c *MCTSGateConfig) AuditBreakerWindowOr() time.Duration {
	if c == nil || c.AuditBreakerWindow <= 0 {
		return DefaultGateAuditBreakerWindow
	}
	return c.AuditBreakerWindow
}

// AuditBreakerRecentWindowOr returns the optional fresher sub-window. Zero
// (the default) disables it, so only the full window decides.
func (c *MCTSGateConfig) AuditBreakerRecentWindowOr() time.Duration {
	if c == nil || c.AuditBreakerRecentWindow <= 0 {
		return 0
	}
	return c.AuditBreakerRecentWindow
}

// AuditBreakerMinSamplesOr returns how many audits the window needs before it
// is evaluated.
func (c *MCTSGateConfig) AuditBreakerMinSamplesOr() int {
	if c == nil || c.AuditBreakerMinSamples <= 0 {
		return DefaultGateAuditBreakerMinSamples
	}
	return c.AuditBreakerMinSamples
}

// AuditBreakerRejectRatioOr returns the direct-pass rejection ratio that trips
// the breaker.
func (c *MCTSGateConfig) AuditBreakerRejectRatioOr() float64 {
	if c == nil || c.AuditBreakerRejectRatio <= 0 {
		return DefaultGateAuditBreakerRejectRatio
	}
	return c.AuditBreakerRejectRatio
}

// AuditBreakerDisagreeRatioOr returns the audit miss ratio that trips the
// breaker.
func (c *MCTSGateConfig) AuditBreakerDisagreeRatioOr() float64 {
	if c == nil || c.AuditBreakerDisagreeRatio <= 0 {
		return DefaultGateAuditBreakerDisagreeRatio
	}
	return c.AuditBreakerDisagreeRatio
}

// AuditBreakerCooldownOr returns how long the open state lasts before the
// half-open probe.
func (c *MCTSGateConfig) AuditBreakerCooldownOr() time.Duration {
	if c == nil || c.AuditBreakerCooldown <= 0 {
		return DefaultGateAuditBreakerCooldown
	}
	return c.AuditBreakerCooldown
}

// AuditBreakerHalfOpenProbesOr returns how many consecutive agreeing audits
// the half-open state needs before closing.
func (c *MCTSGateConfig) AuditBreakerHalfOpenProbesOr() int {
	if c == nil || c.AuditBreakerHalfOpenProbes <= 0 {
		return DefaultGateAuditBreakerHalfOpenProbes
	}
	return c.AuditBreakerHalfOpenProbes
}

// MCTSJudgeConfig configures the LLM judge that makes the real
// high-value decision after the gate.
type MCTSJudgeConfig struct {
	// Enabled defaults to true.
	Enabled *bool `yaml:"enabled" json:"enabled"`
	// Model is empty for the tenant default chat model.
	Model string `yaml:"model" json:"model"`
	// MaxEdges is the number of candidates sent to the judge per run.
	MaxEdges int `yaml:"max_edges" json:"max_edges"`
	// BypassMaxEdges truncates the pool when the gate is off/degraded.
	BypassMaxEdges int           `yaml:"bypass_max_edges" json:"bypass_max_edges"`
	BatchSize      int           `yaml:"batch_size" json:"batch_size"`
	Concurrency    int           `yaml:"concurrency" json:"concurrency"`
	Timeout        time.Duration `yaml:"timeout" json:"timeout"`
	Explain        bool          `yaml:"explain" json:"explain"`
	// SampleSeed seeds direct-pass sampling so the same input samples the same
	// way. 0 is a valid, deterministic seed.
	SampleSeed int64 `yaml:"sample_seed" json:"sample_seed"`
	// AuditGapThreshold is the gate_score − audit_score gap at or above which a
	// sampled direct pass is recorded as inconsistent ("明显偏低").
	AuditGapThreshold float64 `yaml:"audit_gap_threshold" json:"audit_gap_threshold"`
	// AuditRejectBelow is the audit score below which a sampled direct pass is
	// recorded as rejected ("否决"/误连).
	AuditRejectBelow float64 `yaml:"audit_reject_below" json:"audit_reject_below"`
	// AuditRetryMax is how many times one failed judge/audit candidate is
	// re-judged before it is left for manual review (needs_audit=true, not
	// applied). 0 disables retries, which keeps the call volume unchanged.
	AuditRetryMax int `yaml:"audit_retry_max" json:"audit_retry_max"`
	// AuditRetryBackoff is the delay before the next retry of a pending audit.
	// Only used when AuditRetryMax > 0.
	AuditRetryBackoff time.Duration `yaml:"audit_retry_backoff" json:"audit_retry_backoff"`
	// MaxCallsPerRun caps judge API calls per run (Q8), counted in batches.
	// It is combined with MaxEdges: whichever is smaller wins.
	MaxCallsPerRun int `yaml:"max_calls_per_run" json:"max_calls_per_run"`
}

// Defaults for the LLM judge.
const (
	DefaultJudgeMaxEdges       = 24
	DefaultJudgeMaxCallsPerRun = 3
	DefaultJudgeBypassMaxEdges = 64
	DefaultJudgeBatchSize      = 8
	DefaultJudgeConcurrency    = 2
	DefaultJudgeTimeout        = 30 * time.Second
	// DefaultJudgeAuditGapThreshold marks a sampled direct pass inconsistent
	// when the audit scores it this much lower than the gate.
	DefaultJudgeAuditGapThreshold = 0.30
	// DefaultJudgeAuditRejectBelow treats an audit score below this as a
	// rejected direct pass (误连).
	DefaultJudgeAuditRejectBelow = 0.30
	// DefaultJudgeAuditRetryBackoff is the conservative delay before retrying a
	// failed judge/audit call. Retries are opt-in (audit_retry_max > 0).
	DefaultJudgeAuditRetryBackoff = 30 * time.Minute
)

// EnabledOrDefault reports whether the LLM judge runs. Default: on.
func (c *MCTSJudgeConfig) EnabledOrDefault() bool {
	return c == nil || c.Enabled == nil || *c.Enabled
}

// ModelOr returns the explicit judge model, empty meaning the workspace
// default chat model (Q8).
func (c *MCTSJudgeConfig) ModelOr() string {
	if c == nil {
		return ""
	}
	return strings.TrimSpace(c.Model)
}

// MaxEdgesOr returns how many candidates may be judged per run.
func (c *MCTSJudgeConfig) MaxEdgesOr() int {
	if c == nil || c.MaxEdges <= 0 {
		return DefaultJudgeMaxEdges
	}
	return c.MaxEdges
}

// MaxCallsPerRunOr returns how many judge API calls one run may spend.
func (c *MCTSJudgeConfig) MaxCallsPerRunOr() int {
	if c == nil || c.MaxCallsPerRun <= 0 {
		return DefaultJudgeMaxCallsPerRun
	}
	return c.MaxCallsPerRun
}

// AuditGapThresholdOr returns the gate−judge gap that marks a sampled direct
// pass as inconsistent. Default: 0.30.
func (c *MCTSJudgeConfig) AuditGapThresholdOr() float64 {
	if c == nil || c.AuditGapThreshold <= 0 {
		return DefaultJudgeAuditGapThreshold
	}
	return c.AuditGapThreshold
}

// AuditRejectBelowOr returns the audit score below which a sampled direct pass
// counts as rejected. Default: 0.30.
func (c *MCTSJudgeConfig) AuditRejectBelowOr() float64 {
	if c == nil || c.AuditRejectBelow <= 0 {
		return DefaultJudgeAuditRejectBelow
	}
	return c.AuditRejectBelow
}

// AuditRetryMaxOr returns how many retries a pending audit gets. 0 (the
// default) disables retries so call volume stays unchanged.
func (c *MCTSJudgeConfig) AuditRetryMaxOr() int {
	if c == nil || c.AuditRetryMax <= 0 {
		return 0
	}
	return c.AuditRetryMax
}

// AuditRetryBackoffOr returns the delay before the next retry.
func (c *MCTSJudgeConfig) AuditRetryBackoffOr() time.Duration {
	if c == nil || c.AuditRetryBackoff <= 0 {
		return DefaultJudgeAuditRetryBackoff
	}
	return c.AuditRetryBackoff
}

// BypassMaxEdgesOr returns the truncation used when the gate is unavailable.
func (c *MCTSJudgeConfig) BypassMaxEdgesOr() int {
	if c == nil || c.BypassMaxEdges <= 0 {
		return DefaultJudgeBypassMaxEdges
	}
	return c.BypassMaxEdges
}

// BatchSizeOr returns the judge batch size.
func (c *MCTSJudgeConfig) BatchSizeOr() int {
	if c == nil || c.BatchSize <= 0 {
		return DefaultJudgeBatchSize
	}
	return c.BatchSize
}

// ConcurrencyOr returns the judge concurrency.
func (c *MCTSJudgeConfig) ConcurrencyOr() int {
	if c == nil || c.Concurrency <= 0 {
		return DefaultJudgeConcurrency
	}
	return c.Concurrency
}

// TimeoutOr returns one judge call's timeout.
func (c *MCTSJudgeConfig) TimeoutOr() time.Duration {
	if c == nil || c.Timeout <= 0 {
		return DefaultJudgeTimeout
	}
	return c.Timeout
}

// DeciderConfig configures the OpenDecider-nano sidecar and the gate client.
type DeciderConfig struct {
	// Enabled turns the coarse gate on. Off by default: the gate is an
	// optional cost saver, not a dependency of the inference path.
	Enabled bool `yaml:"enabled" json:"enabled"`
	// Mode is sidecar (default) or inproc.
	Mode string `yaml:"mode" json:"mode"`
	// Required makes a gate boot failure fatal for the main process.
	Required bool   `yaml:"required" json:"required"`
	BaseURL  string `yaml:"base_url" json:"base_url"`
	Model    string `yaml:"model" json:"model"`
	// EngineVersion identifies the sidecar engine/model build. It only feeds the
	// v2 translation cache key; empty is normalized to "unknown". Bump it when
	// the model weights or engine change so old translations stop hitting.
	EngineVersion string `yaml:"engine_version" json:"engine_version"`

	HealthPath string `yaml:"health_path" json:"health_path"`
	ScorePath  string `yaml:"score_path" json:"score_path"`
	BatchPath  string `yaml:"batch_path" json:"batch_path"`

	// ManageProcess lets the main process spawn the sidecar. Defaults to true.
	ManageProcess *bool    `yaml:"manage_process" json:"manage_process"`
	ProcessBin    string   `yaml:"process_bin" json:"process_bin"`
	ProcessArgs   []string `yaml:"process_args" json:"process_args"`

	BootTimeout  time.Duration `yaml:"boot_timeout" json:"boot_timeout"`
	BootBlocking bool          `yaml:"boot_blocking" json:"boot_blocking"`
	ProbeTimeout time.Duration `yaml:"probe_timeout" json:"probe_timeout"`
	ProbeRetries int           `yaml:"probe_retries" json:"probe_retries"`
	// Warmup defaults to true.
	Warmup        *bool `yaml:"warmup" json:"warmup"`
	WarmupSamples int   `yaml:"warmup_samples" json:"warmup_samples"`

	MaxConcurrency   int `yaml:"max_concurrency" json:"max_concurrency"`
	BatchSize        int `yaml:"batch_size" json:"batch_size"`
	MaxBatchStates   int `yaml:"max_batch_states" json:"max_batch_states"`
	BatchWaitMS      int `yaml:"batch_wait_ms" json:"batch_wait_ms"`
	RequestTimeoutMS int `yaml:"request_timeout_ms" json:"request_timeout_ms"`
	QueueCapacity    int `yaml:"queue_capacity" json:"queue_capacity"`
	MaxStateTokens   int `yaml:"max_state_tokens" json:"max_state_tokens"`
	MaxSeqTokens     int `yaml:"max_seq_tokens" json:"max_seq_tokens"`
	MaxOptions       int `yaml:"max_options" json:"max_options"`

	ShutdownTimeoutMS int      `yaml:"shutdown_timeout_ms" json:"shutdown_timeout_ms"`
	RestartBackoff    []string `yaml:"restart_backoff" json:"restart_backoff"`
}

// Defaults for the decider sidecar.
const (
	DefaultDeciderMode           = "sidecar"
	DefaultDeciderBaseURL        = "http://127.0.0.1:8000"
	DefaultDeciderModel          = "opendecider-nano"
	DefaultDeciderHealthPath     = "/health"
	DefaultDeciderScorePath      = "/v1/systemone"
	DefaultDeciderBatchPath      = "/v1/systemone/batch"
	DefaultDeciderBootTimeout    = 30 * time.Minute
	DefaultDeciderProbeTimeout   = 2 * time.Second
	DefaultDeciderProbeRetries   = 3
	DefaultDeciderWarmupSamples  = 3
	DefaultDeciderMaxConcurrency = 2
	DefaultDeciderBatchSize      = 32
	DefaultDeciderMaxBatchStates = 256
	DefaultDeciderBatchWaitMS    = 10
	DefaultDeciderRequestTimeout = 3000
	DefaultDeciderQueueCapacity  = 512
	DefaultDeciderMaxStateTokens = 1500
	DefaultDeciderMaxSeqTokens   = 2048
	DefaultDeciderMaxOptions     = 4
	DefaultDeciderShutdownMS     = 5000
)

// DefaultDeciderRestartBackoff is the documented sidecar restart schedule.
var DefaultDeciderRestartBackoff = []string{"1s", "2s", "5s", "10s", "30s"}

// Enabled decider mode constants.
const (
	DeciderModeSidecar = "sidecar"
	DeciderModeInproc  = "inproc"
)

// IsEnabled reports whether the gate is configured on.
func (c *DeciderConfig) IsEnabled() bool { return c != nil && c.Enabled }

// ModeOr returns the decider mode.
func (c *DeciderConfig) ModeOr() string {
	if c == nil || strings.TrimSpace(c.Mode) == "" {
		return DefaultDeciderMode
	}
	return strings.ToLower(strings.TrimSpace(c.Mode))
}

// BaseURLOr returns the sidecar base URL without a trailing slash.
func (c *DeciderConfig) BaseURLOr() string {
	base := DefaultDeciderBaseURL
	if c != nil && strings.TrimSpace(c.BaseURL) != "" {
		base = strings.TrimSpace(c.BaseURL)
	}
	return strings.TrimRight(base, "/")
}

// ModelOr returns the systemone model name.
func (c *DeciderConfig) ModelOr() string {
	if c == nil || strings.TrimSpace(c.Model) == "" {
		return DefaultDeciderModel
	}
	return strings.TrimSpace(c.Model)
}

// HealthPathOr returns the /health path.
func (c *DeciderConfig) HealthPathOr() string {
	return pathOr(c, func(d *DeciderConfig) string { return d.HealthPath }, DefaultDeciderHealthPath)
}

// ScorePathOr returns the pointwise scoring path.
func (c *DeciderConfig) ScorePathOr() string {
	return pathOr(c, func(d *DeciderConfig) string { return d.ScorePath }, DefaultDeciderScorePath)
}

// BatchPathOr returns the batch scoring path.
func (c *DeciderConfig) BatchPathOr() string {
	return pathOr(c, func(d *DeciderConfig) string { return d.BatchPath }, DefaultDeciderBatchPath)
}

func pathOr(c *DeciderConfig, get func(*DeciderConfig) string, def string) string {
	if c == nil {
		return def
	}
	if v := strings.TrimSpace(get(c)); v != "" {
		return v
	}
	return def
}

// ManageProcessEnabled reports whether the main process spawns the sidecar.
func (c *DeciderConfig) ManageProcessEnabled() bool {
	return c == nil || c.ManageProcess == nil || *c.ManageProcess
}

// ProcessBinOr returns the sidecar binary name.
func (c *DeciderConfig) ProcessBinOr() string {
	if c == nil || strings.TrimSpace(c.ProcessBin) == "" {
		return "opendecider"
	}
	return strings.TrimSpace(c.ProcessBin)
}

// ProcessArgsOr returns the sidecar arguments.
func (c *DeciderConfig) ProcessArgsOr() []string {
	if c == nil || len(c.ProcessArgs) == 0 {
		return []string{"serve", "--model", "manjunathshiva/opendecider-nano"}
	}
	return c.ProcessArgs
}

// BootTimeoutOr returns the boot deadline.
func (c *DeciderConfig) BootTimeoutOr() time.Duration {
	return durationOr(c, func(d *DeciderConfig) time.Duration { return d.BootTimeout }, DefaultDeciderBootTimeout)
}

// ProbeTimeoutOr returns the readiness probe timeout.
func (c *DeciderConfig) ProbeTimeoutOr() time.Duration {
	return durationOr(c, func(d *DeciderConfig) time.Duration { return d.ProbeTimeout }, DefaultDeciderProbeTimeout)
}

func durationOr(c *DeciderConfig, get func(*DeciderConfig) time.Duration, def time.Duration) time.Duration {
	if c == nil || get(c) <= 0 {
		return def
	}
	return get(c)
}

// ProbeRetriesOr returns the readiness probe attempts.
func (c *DeciderConfig) ProbeRetriesOr() int {
	if c == nil || c.ProbeRetries <= 0 {
		return DefaultDeciderProbeRetries
	}
	return c.ProbeRetries
}

// WarmupEnabled reports whether warmup runs after a successful probe.
func (c *DeciderConfig) WarmupEnabled() bool {
	return c == nil || c.Warmup == nil || *c.Warmup
}

// WarmupSamplesOr returns the warmup sample count.
func (c *DeciderConfig) WarmupSamplesOr() int {
	if c == nil || c.WarmupSamples <= 0 {
		return DefaultDeciderWarmupSamples
	}
	return c.WarmupSamples
}

// MaxConcurrencyOr returns the concurrent batch limit.
func (c *DeciderConfig) MaxConcurrencyOr() int {
	if c == nil || c.MaxConcurrency <= 0 {
		return DefaultDeciderMaxConcurrency
	}
	return c.MaxConcurrency
}

// BatchSizeOr returns the preferred states per batch.
func (c *DeciderConfig) BatchSizeOr() int {
	if c == nil || c.BatchSize <= 0 {
		return DefaultDeciderBatchSize
	}
	return c.BatchSize
}

// MaxBatchStatesOr returns the model hard limit per batch.
func (c *DeciderConfig) MaxBatchStatesOr() int {
	if c == nil || c.MaxBatchStates <= 0 {
		return DefaultDeciderMaxBatchStates
	}
	return c.MaxBatchStates
}

// RequestTimeout returns the per-batch HTTP timeout.
func (c *DeciderConfig) RequestTimeout() time.Duration {
	ms := DefaultDeciderRequestTimeout
	if c != nil && c.RequestTimeoutMS > 0 {
		ms = c.RequestTimeoutMS
	}
	return time.Duration(ms) * time.Millisecond
}

// QueueCapacityOr returns the internal queue capacity in states.
func (c *DeciderConfig) QueueCapacityOr() int {
	if c == nil || c.QueueCapacity <= 0 {
		return DefaultDeciderQueueCapacity
	}
	return c.QueueCapacity
}

// MaxStateTokensOr returns the per-state trimming target.
func (c *DeciderConfig) MaxStateTokensOr() int {
	if c == nil || c.MaxStateTokens <= 0 {
		return DefaultDeciderMaxStateTokens
	}
	return c.MaxStateTokens
}

// MaxSeqTokensOr returns the model context limit.
func (c *DeciderConfig) MaxSeqTokensOr() int {
	if c == nil || c.MaxSeqTokens <= 0 {
		return DefaultDeciderMaxSeqTokens
	}
	return c.MaxSeqTokens
}

// MaxOptionsOr returns the per-question option limit.
func (c *DeciderConfig) MaxOptionsOr() int {
	if c == nil || c.MaxOptions <= 0 {
		return DefaultDeciderMaxOptions
	}
	return c.MaxOptions
}

// ShutdownTimeout returns how long Close waits for the sidecar to exit.
func (c *DeciderConfig) ShutdownTimeout() time.Duration {
	ms := DefaultDeciderShutdownMS
	if c != nil && c.ShutdownTimeoutMS > 0 {
		ms = c.ShutdownTimeoutMS
	}
	return time.Duration(ms) * time.Millisecond
}

// RestartBackoffOr parses the restart schedule, falling back to the default
// when the list is empty or unparseable.
func (c *DeciderConfig) RestartBackoffOr() []time.Duration {
	raw := DefaultDeciderRestartBackoff
	if c != nil && len(c.RestartBackoff) > 0 {
		raw = c.RestartBackoff
	}
	out := make([]time.Duration, 0, len(raw))
	for _, item := range raw {
		d, err := time.ParseDuration(strings.TrimSpace(item))
		if err != nil || d <= 0 {
			continue
		}
		out = append(out, d)
	}
	if len(out) == 0 {
		for _, item := range DefaultDeciderRestartBackoff {
			d, _ := time.ParseDuration(item)
			out = append(out, d)
		}
	}
	return out
}

// IMConfig configures the IM integration service.
// All fields are optional — zero values fall back to built-in defaults so
// existing deployments need no config changes.
type IMConfig struct {
	// Workers is the number of concurrent QA worker goroutines per instance.
	// Default: 5.
	Workers int `yaml:"workers" json:"workers"`
	// GlobalMaxWorkers is the maximum number of QA requests that can execute
	// concurrently across ALL instances. Enforced via a Redis counter; when the
	// global limit is reached, local workers wait until a slot opens.
	// Requires Redis — ignored in single-instance mode.
	// 0 (default) means no global limit.
	GlobalMaxWorkers int `yaml:"global_max_workers" json:"global_max_workers"`
	// MaxQueueSize is the maximum number of pending QA requests per instance.
	// Default: 50.
	MaxQueueSize int `yaml:"max_queue_size" json:"max_queue_size"`
	// MaxPerUser limits how many requests a single user can have queued globally.
	// Default: 3.
	MaxPerUser int `yaml:"max_per_user" json:"max_per_user"`
	// RateLimitWindow is the sliding window duration for per-user rate limiting.
	// Default: 60s.
	RateLimitWindow time.Duration `yaml:"rate_limit_window" json:"rate_limit_window"`
	// RateLimitMax is the maximum number of requests allowed per window per user.
	// Default: 10.
	RateLimitMax int `yaml:"rate_limit_max" json:"rate_limit_max"`
}

// DocReaderConfig configures the document parser client (gRPC or HTTP).
type DocReaderConfig struct {
	// Addr: for gRPC it is the server address (e.g. "localhost:50051"); for HTTP it is the base URL (e.g. "http://localhost:8080").
	Addr string `yaml:"addr" json:"addr"`
	// Transport: "grpc" (default) or "http"
	Transport string `yaml:"transport" json:"transport"`
}

type VectorDatabaseConfig struct {
	Driver string `yaml:"driver" json:"driver"`
}

// ConversationConfig 对话服务配置
type ConversationConfig struct {
	MaxRounds            int            `yaml:"max_rounds"                       json:"max_rounds"`
	KeywordThreshold     float64        `yaml:"keyword_threshold"                json:"keyword_threshold"`
	EmbeddingTopK        int            `yaml:"embedding_top_k"                  json:"embedding_top_k"`
	VectorThreshold      float64        `yaml:"vector_threshold"                 json:"vector_threshold"`
	RerankTopK           int            `yaml:"rerank_top_k"                     json:"rerank_top_k"`
	RerankThreshold      float64        `yaml:"rerank_threshold"                 json:"rerank_threshold"`
	FallbackStrategy     string         `yaml:"fallback_strategy"                json:"fallback_strategy"`
	FallbackResponse     string         `yaml:"fallback_response"                json:"fallback_response"`
	EnableRewrite        bool           `yaml:"enable_rewrite"                   json:"enable_rewrite"`
	EnableQueryExpansion bool           `yaml:"enable_query_expansion"           json:"enable_query_expansion"`
	EnableRerank         bool           `yaml:"enable_rerank"                    json:"enable_rerank"`
	Summary              *SummaryConfig `yaml:"summary"                          json:"summary"`

	// Prompt template ID fields — resolved to text by backfillConversationDefaults
	FallbackPromptID             string `yaml:"fallback_prompt_id"                json:"fallback_prompt_id"`
	RewritePromptID              string `yaml:"rewrite_prompt_id"                 json:"rewrite_prompt_id"`
	GenerateSessionTitlePromptID string `yaml:"generate_session_title_prompt_id"  json:"generate_session_title_prompt_id"`
	GenerateSummaryPromptID      string `yaml:"generate_summary_prompt_id"        json:"generate_summary_prompt_id"`
	ExtractEntitiesPromptID      string `yaml:"extract_entities_prompt_id"        json:"extract_entities_prompt_id"`
	ExtractRelationshipsPromptID string `yaml:"extract_relationships_prompt_id"   json:"extract_relationships_prompt_id"`
	GenerateQuestionsPromptID    string `yaml:"generate_questions_prompt_id"      json:"generate_questions_prompt_id"`

	// GenerateKBDescriptionPromptID selects the knowledge-base description template.
	GenerateKBDescriptionPromptID string `yaml:"generate_kb_description_prompt_id" json:"generate_kb_description_prompt_id"` //nolint:lll // one-line struct tag

	// Resolved prompt text fields (populated by backfill, not from YAML)
	FallbackPrompt             string `yaml:"-" json:"fallback_prompt"`
	RewritePromptSystem        string `yaml:"-" json:"rewrite_prompt_system"`
	RewritePromptUser          string `yaml:"-" json:"rewrite_prompt_user"`
	GenerateSessionTitlePrompt string `yaml:"-" json:"generate_session_title_prompt"`
	GenerateSummaryPrompt      string `yaml:"-" json:"generate_summary_prompt"`
	ExtractEntitiesPrompt      string `yaml:"-" json:"extract_entities_prompt"`
	ExtractRelationshipsPrompt string `yaml:"-" json:"extract_relationships_prompt"`
	GenerateQuestionsPrompt    string `yaml:"-" json:"generate_questions_prompt"`

	// GenerateKBDescriptionPrompt is the resolved knowledge-base description template text.
	GenerateKBDescriptionPrompt string `yaml:"-" json:"generate_kb_description_prompt"`

	// IntentSystemPrompts maps intent values (e.g. "greeting", "chitchat") to
	// system prompt text. Populated by backfill from IntentPrompts templates.
	IntentSystemPrompts map[string]string `yaml:"-" json:"-"`
}

// SummaryConfig 摘要配置
type SummaryConfig struct {
	MaxInputChars       int     `yaml:"max_input_chars"       json:"max_input_chars"` // Max input characters for summary generation (default: 16384)
	MaxTokens           int     `yaml:"max_tokens"            json:"max_tokens"`
	RepeatPenalty       float64 `yaml:"repeat_penalty"        json:"repeat_penalty"`
	TopK                int     `yaml:"top_k"                 json:"top_k"`
	TopP                float64 `yaml:"top_p"                 json:"top_p"`
	FrequencyPenalty    float64 `yaml:"frequency_penalty"     json:"frequency_penalty"`
	PresencePenalty     float64 `yaml:"presence_penalty"      json:"presence_penalty"`
	Temperature         float64 `yaml:"temperature"           json:"temperature"`
	Seed                int     `yaml:"seed"                  json:"seed"`
	MaxCompletionTokens int     `yaml:"max_completion_tokens" json:"max_completion_tokens"`
	NoMatchPrefix       string  `yaml:"no_match_prefix"       json:"no_match_prefix"`
	Thinking            *bool   `yaml:"thinking"              json:"thinking"`

	// Prompt template ID fields — resolved to text by backfillConversationDefaults
	PromptID          string `yaml:"prompt_id"           json:"prompt_id"`
	ContextTemplateID string `yaml:"context_template_id" json:"context_template_id"`

	// Resolved prompt text fields (populated by backfill, not from YAML)
	Prompt          string `yaml:"-" json:"prompt"`
	ContextTemplate string `yaml:"-" json:"context_template"`
}

// ServerConfig 服务器配置
type ServerConfig struct {
	Port            int           `yaml:"port"             json:"port"`
	Host            string        `yaml:"host"             json:"host"`
	LogPath         string        `yaml:"log_path"         json:"log_path"`
	ShutdownTimeout time.Duration `yaml:"shutdown_timeout" json:"shutdown_timeout" default:"30s"`
}

// KnowledgeBaseConfig 知识库配置
type KnowledgeBaseConfig struct {
	ChunkSize              int                    `yaml:"chunk_size"       json:"chunk_size"`
	ChunkOverlap           int                    `yaml:"chunk_overlap"    json:"chunk_overlap"`
	SplitMarkers           []string               `yaml:"split_markers"    json:"split_markers"`
	KeepSeparator          bool                   `yaml:"keep_separator"   json:"keep_separator"`
	ImageProcessing        *ImageProcessingConfig `yaml:"image_processing" json:"image_processing"`
	DocumentProcessTimeout time.Duration          `yaml:"document_process_timeout"  json:"document_process_timeout"`
	// DocReaderCallTimeout caps a single DocReader RPC. Without this the
	// gRPC call inherits the asynq task context (whole DocumentProcessTimeout,
	// default 2h+), so a hung docreader would block a worker for hours and
	// leave knowledge in "processing". Default 30 minutes is generous enough
	// for OCR-heavy large PDFs while ensuring forward progress.
	DocReaderCallTimeout time.Duration `yaml:"docreader_call_timeout"   json:"docreader_call_timeout"`
}

// DefaultDocumentProcessTimeout is the ceiling for a single document:process
// Asynq task when document_process_timeout is unset or non-positive.
const DefaultDocumentProcessTimeout = 2 * time.Hour

// DocumentProcessTimeout returns the effective document-process task timeout.
// Partial configs (e.g. unit tests) receive the default when unset.
func DocumentProcessTimeout(cfg *Config) time.Duration {
	if cfg != nil && cfg.KnowledgeBase != nil && cfg.KnowledgeBase.DocumentProcessTimeout > 0 {
		return cfg.KnowledgeBase.DocumentProcessTimeout
	}
	return DefaultDocumentProcessTimeout
}

// ImageProcessingConfig 图像处理配置
type ImageProcessingConfig struct {
	EnableMultimodal bool `yaml:"enable_multimodal" json:"enable_multimodal"`
}

// TenantConfig 空间配置
type TenantConfig struct {
	DefaultSessionName        string `yaml:"default_session_name"        json:"default_session_name"`
	DefaultSessionTitle       string `yaml:"default_session_title"       json:"default_session_title"`
	DefaultSessionDescription string `yaml:"default_session_description" json:"default_session_description"`
	// EnableCrossTenantAccess enables cross-tenant access for users with permission
	EnableCrossTenantAccess bool `yaml:"enable_cross_tenant_access" json:"enable_cross_tenant_access"`
	// EnableRBAC turns on tenant-level role enforcement (issue #1303).
	// Pointer so we can distinguish "unset" from "explicit false":
	//   nil           — fall back to the built-in default (true) applied
	//                   by applyAuthAndTenantDefaults.
	//   pointer false — operators opted into the logging-only rollout
	//                   window (set via config.yaml `enable_rbac: false`
	//                   or env `WEKNORA_TENANT_ENABLE_RBAC=false`).
	//   pointer true  — enforcement on (the new default).
	// Read through IsRBACEnforced so callers stay nil-safe.
	EnableRBAC *bool `yaml:"enable_rbac" json:"enable_rbac"`
	// MaxOwnedPerUser caps how many tenants a single non-superuser can
	// create (and Own) via self-service POST /tenants. Counts only Owner
	// memberships so being invited as Admin/Editor/Viewer in another
	// tenant doesn't burn quota. Cross-tenant superusers
	// (CanAccessAllTenants) are exempt.
	//   > 0 — enforce the cap (handler returns 429 when reached).
	//   = 0 — fall back to defaultMaxOwnedTenantsPerUser in the handler.
	//   < 0 — disable the cap entirely (not recommended in shared deployments).
	//
	// Env override: WEKNORA_TENANT_MAX_OWNED_PER_USER (integer). When set
	// and parseable it always wins over config.yaml so operators can
	// loosen / tighten the quota without a redeploy. See
	// applyAuthAndTenantDefaults for the semantics of <0 / 0 / >0.
	MaxOwnedPerUser int `yaml:"max_owned_per_user" json:"max_owned_per_user" mapstructure:"max_owned_per_user"`
	// SelfServiceCreationEnabled controls whether ordinary authenticated
	// users may create a workspace for themselves. Nil preserves the
	// historical default (enabled); cross-tenant superusers are exempt.
	SelfServiceCreationEnabled *bool `yaml:"self_service_creation_enabled" json:"self_service_creation_enabled" mapstructure:"self_service_creation_enabled"`
}

// IsRBACEnforced reports whether tenant-level role enforcement is
// active. Nil receiver or nil EnableRBAC pointer means "operator did
// not opt out", which after applyAuthAndTenantDefaults is the new
// default (true). Callers that need to treat a nil *Config as
// fail-open (legacy behaviour) should keep their own `cfg != nil`
// short-circuit before invoking this helper.
func (t *TenantConfig) IsRBACEnforced() bool {
	if t == nil || t.EnableRBAC == nil {
		return true
	}
	return *t.EnableRBAC
}

// IsSelfServiceCreationEnabled reports whether ordinary users may create
// tenants. Nil keeps the historical behaviour enabled.
func (t *TenantConfig) IsSelfServiceCreationEnabled() bool {
	return t == nil || t.SelfServiceCreationEnabled == nil || *t.SelfServiceCreationEnabled
}

// AuditConfig governs durable audit log behaviour. Writes happen on
// every member-management mutation and on RBAC denials (when
// EnableRBAC is true); the table grows monotonically unless this
// section turns on retention.
type AuditConfig struct {
	// RetentionDays is how many days of audit history to keep. Older
	// rows are deleted by a daily background sweep.
	//   > 0 — purge rows whose created_at < NOW() - retention_days.
	//   = 0 — disable purge entirely (the pre-rollout default).
	//   < 0 — invalid; ValidateConfig rejects it.
	// Default: 90 (set by applyAuditDefaults when the section is omitted).
	RetentionDays int `yaml:"retention_days" json:"retention_days"`
}

// AuthConfig governs the user authentication entry points.
type AuthConfig struct {
	// RegistrationMode controls public and invitation password registration.
	//   "self_serve" (default) — anyone may register; a new tenant is
	//                            auto-created and the registrant becomes
	//                            its Owner. Preserves existing behaviour.
	//   "invite_register"      — new users need a valid invitation link.
	//   "invite_only"          — no password registration; invitations can
	//                            only be accepted by existing accounts.
	//                            Kept as the legacy disabled mode.
	RegistrationMode string `yaml:"registration_mode" json:"registration_mode"`
	// DefaultTenantMode controls public password-registration provisioning.
	// create_personal preserves the historical one-user-one-workspace default;
	// tenantless creates only the identity and waits for an invitation or an
	// explicit self-service tenant creation.
	DefaultTenantMode      string `yaml:"default_tenant_mode" json:"default_tenant_mode"`
	ComplexPasswordEnabled bool   `yaml:"complex_password_enabled" json:"complex_password_enabled"`
}

// AuthRegistrationMode constants used by handlers and middleware.
const (
	AuthRegistrationModeSelfServe       = "self_serve"
	AuthRegistrationModeInviteOnly      = "invite_only"
	AuthRegistrationModeInviteRegister  = "invite_register"
	AuthDefaultTenantModeCreatePersonal = "create_personal"
	AuthDefaultTenantModeTenantless     = "tenantless"
)

// IsInviteOnly identifies the legacy disabled-registration mode.
// It does not identify the invite_register mode, which permits new accounts.
func (c *AuthConfig) IsInviteOnly() bool {
	if c == nil {
		return false
	}
	return c.RegistrationMode == AuthRegistrationModeInviteOnly
}

type OIDCUserInfoMapping struct {
	Username string `yaml:"username" json:"username"`
	Email    string `yaml:"email"    json:"email"`
}

type OIDCAuthConfig struct {
	Enable                bool                 `yaml:"enable"                 json:"enable"`
	PKCEEnabled           bool                 `yaml:"pkce_enabled"           json:"pkce_enabled"`
	IssuerURL             string               `yaml:"issuer_url"             json:"issuer_url"`
	DiscoveryURL          string               `yaml:"discovery_url"          json:"discovery_url"`
	ProviderDisplayName   string               `yaml:"provider_display_name"  json:"provider_display_name"`
	ClientID              string               `yaml:"client_id"              json:"client_id"`
	ClientSecret          string               `yaml:"client_secret"          json:"-"`
	AuthorizationEndpoint string               `yaml:"authorization_endpoint" json:"authorization_endpoint"`
	TokenEndpoint         string               `yaml:"token_endpoint"         json:"token_endpoint"`
	UserInfoEndpoint      string               `yaml:"user_info_endpoint"     json:"user_info_endpoint"`
	JwksURI               string               `yaml:"jwks_uri"               json:"jwks_uri"`
	Scopes                []string             `yaml:"scopes"                 json:"scopes"`
	UserInfoMapping       *OIDCUserInfoMapping `yaml:"user_info_mapping"      json:"user_info_mapping"`
}

// PromptTemplateI18n holds localized name and description for a prompt template.
type PromptTemplateI18n struct {
	Name        string `yaml:"name"        json:"name"`
	Description string `yaml:"description" json:"description"`
}

// PromptTemplate 提示词模板
//
// 字段设计：每个模板最多由两部分组成 —— 系统侧 (content) 和用户侧 (user)。
//   - content: 主要内容 / 系统 Prompt（所有模板都使用此字段）
//   - user:    用户侧 Prompt（仅在需要 system+user 配对的模板中使用，如 rewrite、keywords_extraction）
//   - i18n:    多语言 name/description，键为 locale（如 "zh-CN"、"en-US"、"ko-KR"），后端根据请求语言替换 Name/Description 再返回
type PromptTemplate struct {
	ID               string                        `yaml:"id"                 json:"id"`
	Name             string                        `yaml:"name"               json:"name"`
	Description      string                        `yaml:"description"        json:"description"`
	Content          string                        `yaml:"content"            json:"content"`
	User             string                        `yaml:"user"               json:"user,omitempty"`
	HasKnowledgeBase bool                          `yaml:"has_knowledge_base" json:"has_knowledge_base,omitempty"`
	HasWebSearch     bool                          `yaml:"has_web_search"     json:"has_web_search,omitempty"`
	Default          bool                          `yaml:"default"            json:"default,omitempty"`
	Mode             string                        `yaml:"mode"               json:"mode,omitempty"`
	I18n             map[string]PromptTemplateI18n `yaml:"i18n"               json:"-"`
}

// PromptTemplatesConfig 提示词模板配置
//
// 每种 Prompt 类型对应一个 YAML 文件，所有模板都在同一个字段（文件）中管理。
// 每个模板使用 content (system prompt) + user (user prompt) 两个字段。
type PromptTemplatesConfig struct {
	SystemPrompt    []PromptTemplate `yaml:"system_prompt"    json:"system_prompt"`
	ContextTemplate []PromptTemplate `yaml:"context_template" json:"context_template"`
	// Rewrite 合并了前端可选模板和运行时默认模板，每个模板同时包含 content + user
	Rewrite []PromptTemplate `yaml:"rewrite" json:"rewrite"`
	// Fallback 合并了固定回复模板和模型兜底 prompt（通过 mode:"model" 区分）
	Fallback []PromptTemplate `yaml:"fallback" json:"fallback"`

	GenerateSessionTitle []PromptTemplate `yaml:"generate_session_title" json:"generate_session_title,omitempty"`
	GenerateSummary      []PromptTemplate `yaml:"generate_summary"       json:"generate_summary,omitempty"`
	// GenerateKBDescription writes the knowledge-base gist from the document profile aggregate.
	GenerateKBDescription []PromptTemplate `yaml:"generate_kb_description" json:"generate_kb_description,omitempty"` //nolint:lll // one-line struct tag
	KeywordsExtraction    []PromptTemplate `yaml:"keywords_extraction"    json:"keywords_extraction,omitempty"`
	AgentSystemPrompt     []PromptTemplate `yaml:"agent_system_prompt"    json:"agent_system_prompt,omitempty"`
	GraphExtraction       []PromptTemplate `yaml:"graph_extraction"       json:"graph_extraction,omitempty"`
	GenerateQuestions     []PromptTemplate `yaml:"generate_questions"     json:"generate_questions,omitempty"`
	// IntentPrompts holds per-intent system prompt overrides (template ID = intent value).
	IntentPrompts []PromptTemplate `yaml:"intent_prompts" json:"intent_prompts,omitempty"`
}

// DefaultTemplate returns the first template marked as default in the list,
// or the first template if none is marked, or nil if the list is empty.
func DefaultTemplate(templates []PromptTemplate) *PromptTemplate {
	for i := range templates {
		if templates[i].Default {
			return &templates[i]
		}
	}
	if len(templates) > 0 {
		return &templates[0]
	}
	return nil
}

// DefaultTemplateByMode returns the default template filtered by mode.
func DefaultTemplateByMode(templates []PromptTemplate, mode string) *PromptTemplate {
	for i := range templates {
		if templates[i].Mode == mode && templates[i].Default {
			return &templates[i]
		}
	}
	for i := range templates {
		if templates[i].Mode == mode {
			return &templates[i]
		}
	}
	return DefaultTemplate(templates)
}

// LocalizeTemplates returns a deep copy of the template list with Name and
// Description replaced according to the given locale.  Fallback chain:
//
//	locale → primary language (e.g. "zh" from "zh-CN") → original Name/Description.
//
// The returned slice is safe to serialise directly; it never mutates the original.
func LocalizeTemplates(templates []PromptTemplate, locale string) []PromptTemplate {
	if len(templates) == 0 {
		return templates
	}
	out := make([]PromptTemplate, len(templates))
	copy(out, templates)
	for i := range out {
		if len(out[i].I18n) == 0 {
			continue
		}
		// Try exact match first (e.g. "zh-CN"), then primary subtag (e.g. "zh")
		l10n, ok := out[i].I18n[locale]
		if !ok {
			if idx := strings.IndexByte(locale, '-'); idx > 0 {
				l10n, ok = out[i].I18n[locale[:idx]]
			}
		}
		if !ok {
			continue
		}
		if l10n.Name != "" {
			out[i].Name = l10n.Name
		}
		if l10n.Description != "" {
			out[i].Description = l10n.Description
		}
	}
	return out
}

// ModelConfig 模型配置
type ModelConfig struct {
	Type       string                 `yaml:"type"       json:"type"`
	Source     string                 `yaml:"source"     json:"source"`
	ModelName  string                 `yaml:"model_name" json:"model_name"`
	Parameters map[string]interface{} `yaml:"parameters" json:"parameters"`
}

// StreamManagerConfig 流管理器配置
type StreamManagerConfig struct {
	Type           string        `yaml:"type"            json:"type"`            // 类型: "memory" 或 "redis"
	Redis          RedisConfig   `yaml:"redis"           json:"redis"`           // Redis配置
	CleanupTimeout time.Duration `yaml:"cleanup_timeout" json:"cleanup_timeout"` // 清理超时，单位秒
}

// RedisConfig Redis配置
type RedisConfig struct {
	Address  string        `yaml:"address"  json:"address"`  // Redis地址
	Username string        `yaml:"username" json:"username"` // Redis用户名
	Password string        `yaml:"password" json:"password"` // Redis密码
	DB       int           `yaml:"db"       json:"db"`       // Redis数据库
	Prefix   string        `yaml:"prefix"   json:"prefix"`   // 键前缀
	TTL      time.Duration `yaml:"ttl"      json:"ttl"`      // 过期时间(小时)
}

// ExtractManagerConfig 抽取管理器配置
type ExtractManagerConfig struct {
	ExtractGraph  *types.PromptTemplateStructured `yaml:"extract_graph"  json:"extract_graph"`
	ExtractEntity *types.PromptTemplateStructured `yaml:"extract_entity" json:"extract_entity"`
	FabriText     *FebriText                      `yaml:"fabri_text"     json:"fabri_text"`
}

type FebriText struct {
	WithTag   string `yaml:"with_tag"    json:"with_tag"`
	WithNoTag string `yaml:"with_no_tag" json:"with_no_tag"`
}

// resolvedConfigDir holds the directory of the loaded config file. Populated by
// LoadConfig and read by ConfigDir(); empty until LoadConfig has run.
var resolvedConfigDir string

// ConfigDir returns the directory containing the loaded config.yaml. Other
// startup code (e.g. builtin model loader) uses this to locate sibling config
// files like builtin_models.yaml without re-implementing viper search rules.
// Falls back to "./config" when LoadConfig has not been called yet.
func ConfigDir() string {
	if resolvedConfigDir != "" {
		return resolvedConfigDir
	}
	if f := viper.ConfigFileUsed(); f != "" {
		return filepath.Dir(f)
	}
	return "./config"
}

// LoadConfig 从配置文件加载配置
func LoadConfig() (*Config, error) {
	// 设置配置文件名和路径
	viper.SetConfigName("config")         // 配置文件名称(不带扩展名)
	viper.SetConfigType("yaml")           // 配置文件类型
	viper.AddConfigPath(".")              // 当前目录
	viper.AddConfigPath("./config")       // config子目录
	viper.AddConfigPath("$HOME/.appname") // 用户目录
	viper.AddConfigPath("/etc/appname/")  // etc目录

	// 启用环境变量替换
	viper.AutomaticEnv()
	viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))

	// 读取配置文件
	if err := viper.ReadInConfig(); err != nil {
		return nil, fmt.Errorf("error reading config file: %w", err)
	}

	// 替换配置中的环境变量引用
	configFileContent, err := os.ReadFile(viper.ConfigFileUsed())
	if err != nil {
		return nil, fmt.Errorf("error reading config file content: %w", err)
	}

	// 替换${ENV_VAR}格式的环境变量引用
	re := regexp.MustCompile(`\${([^}]+)}`)
	result := re.ReplaceAllStringFunc(string(configFileContent), func(match string) string {
		// 提取环境变量名称（去掉${}部分）
		envVar := match[2 : len(match)-1]
		// 获取环境变量值，如果不存在则保持原样
		if value := os.Getenv(envVar); value != "" {
			return value
		}
		return match
	})

	// 使用处理后的配置内容
	if err := viper.ReadConfig(strings.NewReader(result)); err != nil {
		return nil, fmt.Errorf("error parsing expanded config: %w", err)
	}

	// 解析配置到结构体
	var cfg Config
	if err := viper.Unmarshal(&cfg, func(dc *mapstructure.DecoderConfig) {
		dc.TagName = "yaml"
	}); err != nil {
		return nil, fmt.Errorf("unable to decode config into struct: %w", err)
	}
	fmt.Printf("Using configuration file: %s\n", viper.ConfigFileUsed())

	// 加载提示词模板（从目录或配置文件）
	configDir := filepath.Dir(viper.ConfigFileUsed())
	resolvedConfigDir = configDir
	promptTemplates, err := loadPromptTemplates(configDir)
	if err != nil {
		fmt.Printf("Warning: failed to load prompt templates from directory: %v\n", err)
		// 如果目录加载失败，使用配置文件中的模板（如果有）
	} else if promptTemplates != nil {
		cfg.PromptTemplates = promptTemplates
	}

	// Back-fill conversation config from prompt templates defaults
	// (so config.yaml can omit large prompt blocks and rely on template files)
	if cfg.PromptTemplates != nil && cfg.Conversation != nil {
		backfillConversationDefaults(&cfg)
	}

	// Load built-in agent definitions (i18n-aware) from builtin_agents.yaml
	if err := types.LoadBuiltinAgentsConfig(configDir); err != nil {
		fmt.Printf("Warning: failed to load builtin agents config: %v\n", err)
	}

	// Load smart-reasoning agent type presets (rag-qa / wiki-qa / hybrid / custom).
	if err := types.LoadAgentTypePresetsConfig(configDir); err != nil {
		fmt.Printf("Warning: failed to load agent type presets: %v\n", err)
	}

	// Resolve prompt template ID references in builtin agent configs
	// (e.g. system_prompt_id -> actual content from agent_system_prompt.yaml)
	if cfg.PromptTemplates != nil {
		resolveBuiltinAgentPromptIDs(cfg.PromptTemplates)
		// Validate that every preset references an existing prompt template.
		types.ResolveAgentTypePresetPromptRefs(func(id string) string {
			if t := FindTemplateByID(cfg.PromptTemplates, id); t != nil {
				return t.Content
			}
			return ""
		})
	}

	// Validate configuration values
	applyOIDCEnvOverrides(&cfg)
	applyAgentEnvOverrides(&cfg)
	applyMCPEnvOverrides(&cfg)
	// Expand mcts.preset before the env overrides so an unset pointer stays nil
	// (not overridden) and WEKNORA_* switches can still win.
	ApplyMCTSPreset(&cfg)
	applyDeciderEnvOverrides(&cfg)
	applyKnowledgeBaseEnvOverrides(&cfg)
	applyNetworkEnvOverrides()
	applyAuthAndTenantDefaults(&cfg)
	applyAuditDefaults(&cfg)

	if err := ValidateConfig(&cfg); err != nil {
		return nil, err
	}

	// Surface the resolved MCTS switch state. The preset exists precisely to
	// stop "I set preset=shadow but the gate is still off" from being invisible;
	// printing the resolved vector (including decider.enabled) makes the first
	// line say which switches are actually on. Printf for the same reason as the
	// RBAC line below: LoadConfig runs before the logger sink exists.
	fmt.Println(FormatMCTSEffective(cfg.EffectiveMCTS()))

	// Surface RBAC enforcement state at startup. air's hot-reload only
	// rebuilds the binary on Go-source changes; it does NOT re-source
	// .env, so a `WEKNORA_TENANT_ENABLE_RBAC=true` flip while the dev
	// loop is already running silently has no effect until the dev
	// script restarts. Logging this once at startup makes the
	// "I edited .env but the gates still aren't firing" trap obvious
	// from the first console line. Printf rather than logger because
	// LoadConfig runs before the logger sink is wired in the dig graph.
	rbacOn := cfg.Tenant.IsRBACEnforced()
	xtAccess := cfg.Tenant != nil && cfg.Tenant.EnableCrossTenantAccess
	fmt.Printf(
		"[config] tenant RBAC enforcement: enable_rbac=%v cross_tenant_access=%v "+
			"(env: WEKNORA_TENANT_ENABLE_RBAC=%q WEKNORA_TENANT_ENABLE_CROSS_TENANT_ACCESS=%q)\n",
		rbacOn, xtAccess,
		os.Getenv("WEKNORA_TENANT_ENABLE_RBAC"),
		os.Getenv("WEKNORA_TENANT_ENABLE_CROSS_TENANT_ACCESS"),
	)

	return &cfg, nil
}

// mctsPresetConflicts reports preset/switch combinations that cannot be honored
// coherently. Single-item settings are allowed to override a preset (that is
// the documented precedence), but a combination where the preset says "off"
// while a switch says "on", or where the preset requires a master switch that
// was explicitly turned off, is reported instead of silently resolved.
func mctsPresetConflicts(cfg *Config) []string {
	if cfg == nil || cfg.MCTS == nil {
		return nil
	}
	preset := cfg.MCTS.PresetOr()
	if preset == "" || !ValidMCTSPreset(preset) {
		return nil
	}
	var errs []string
	conflict := func(key string, want bool) {
		errs = append(errs, fmt.Sprintf(
			"mcts.preset=%s conflicts with %s=%t; single-item settings override the preset, "+
				"so change the preset or remove the explicit setting",
			preset, key, want))
	}

	if preset == MCTSPresetOff {
		if cfg.MCTS.Enabled {
			conflict("mcts.enabled", true)
		}
		if cfg.Decider != nil && cfg.Decider.Enabled {
			conflict("decider.enabled", true)
		}
		if cfg.MCTS.Gate != nil && cfg.MCTS.Gate.Enabled != nil && *cfg.MCTS.Gate.Enabled {
			conflict("mcts.gate.enabled", true)
		}
		if cfg.MCTS.Gate != nil && cfg.MCTS.Gate.ShadowMode {
			conflict("mcts.gate.shadow_mode", true)
		}
		if cfg.WikiFirst != nil && cfg.WikiFirst.Enabled {
			conflict("wiki_first.enabled", true)
		}
		for key, flag := range map[string]*bool{
			"mcts.neo4j_mirror_enabled": cfg.MCTS.Neo4jMirrorEnabled,
			"mcts.periodic_enabled":     cfg.MCTS.PeriodicEnabled,
			"mcts.trigger_on_ingest":    cfg.MCTS.TriggerOnIngest,
			"mcts.expand_enabled":       cfg.MCTS.ExpandEnabled,
		} {
			if flag != nil && *flag {
				conflict(key, true)
			}
		}
		return errs
	}

	if !cfg.MCTS.Enabled {
		errs = append(errs, fmt.Sprintf(
			"mcts.preset=%s requires mcts.enabled=true (got false); "+
				"the preset is a base layer and explicit false cannot override it, so use preset=off instead",
			preset))
	}
	if cfg.MCTS.Gate != nil && !cfg.MCTS.Gate.EnabledOrDefault() {
		errs = append(errs, fmt.Sprintf(
			"mcts.preset=%s requires mcts.gate.enabled=true (got false); "+
				"single-item settings override the preset, so drop the override or change the preset",
			preset))
	}
	if preset == MCTSPresetShadow && cfg.MCTS.Gate != nil && !cfg.MCTS.Gate.ShadowMode {
		errs = append(errs, "mcts.preset=shadow requires mcts.gate.shadow_mode=true (got false)")
	}
	if cfg.Decider != nil && !cfg.Decider.Enabled {
		errs = append(errs, fmt.Sprintf(
			"mcts.preset=%s requires decider.enabled=true because the gate is inert without the decider",
			preset))
	}
	return errs
}

// ValidateConfig performs basic validation of the loaded configuration.
// It checks for obviously invalid or missing values that would cause runtime failures.
func ValidateConfig(cfg *Config) error {
	var errs []string

	if cfg.OIDCAuth != nil && cfg.OIDCAuth.Enable {
		if strings.TrimSpace(cfg.OIDCAuth.ClientID) == "" {
			errs = append(errs, "oidc_auth.client_id is required when OIDC is enabled")
		}
		if strings.TrimSpace(cfg.OIDCAuth.ClientSecret) == "" {
			errs = append(errs, "oidc_auth.client_secret is required when OIDC is enabled")
		}
		if strings.TrimSpace(cfg.OIDCAuth.DiscoveryURL) == "" &&
			(strings.TrimSpace(cfg.OIDCAuth.AuthorizationEndpoint) == "" || strings.TrimSpace(cfg.OIDCAuth.TokenEndpoint) == "") {
			errs = append(errs, "oidc_auth.discovery_url or both oidc_auth.authorization_endpoint and oidc_auth.token_endpoint are required when OIDC is enabled")
		}
	}

	if cfg.Auth != nil {
		mode := strings.TrimSpace(cfg.Auth.RegistrationMode)
		if mode != "" && mode != AuthRegistrationModeSelfServe &&
			mode != AuthRegistrationModeInviteOnly && mode != AuthRegistrationModeInviteRegister {
			errs = append(errs, fmt.Sprintf("auth.registration_mode must be %q, %q or %q, got %q",
				AuthRegistrationModeSelfServe, AuthRegistrationModeInviteOnly,
				AuthRegistrationModeInviteRegister, mode))
		}

		tenantMode := strings.TrimSpace(cfg.Auth.DefaultTenantMode)
		if tenantMode != "" && tenantMode != AuthDefaultTenantModeCreatePersonal && tenantMode != AuthDefaultTenantModeTenantless {
			errs = append(errs, fmt.Sprintf("auth.default_tenant_mode must be %q or %q, got %q",
				AuthDefaultTenantModeCreatePersonal, AuthDefaultTenantModeTenantless, tenantMode))
		}
	}

	if cfg.Audit != nil && cfg.Audit.RetentionDays < 0 {
		errs = append(errs, fmt.Sprintf("audit.retention_days must be >= 0 (got %d); use 0 to disable purge",
			cfg.Audit.RetentionDays))
	}

	if cfg.MCTS != nil && cfg.MCTS.Gate != nil {
		gate := cfg.MCTS.Gate
		drop, keep := gate.DropBelowOr(), gate.KeepAboveOr()
		if drop < 0 || drop >= 1 {
			errs = append(errs, fmt.Sprintf("mcts.gate.drop_below must be in [0,1) (got %v)", drop))
		}
		if keep <= 0 || keep > 1 {
			errs = append(errs, fmt.Sprintf("mcts.gate.keep_above must be in (0,1] (got %v)", keep))
		}
		if drop >= keep {
			errs = append(errs, fmt.Sprintf("mcts.gate.drop_below (%v) must be < mcts.gate.keep_above (%v)", drop, keep))
		}
		switch gate.ZhModeOr() {
		case GateZhModeSkip, GateZhModeTranslate, GateZhModeForce:
		default:
			errs = append(errs, fmt.Sprintf("mcts.gate.zh_mode must be skip, translate or force (got %q)", gate.ZhModeOr()))
		}
		switch gate.QuestionTypeOr() {
		case "score", "noul":
		default:
			errs = append(errs, fmt.Sprintf("mcts.gate.question_type must be score or noul (got %q)", gate.QuestionTypeOr()))
		}
		if ratio := gate.ZhCJKRatioOr(); ratio <= 0 || ratio > 1 {
			errs = append(errs, fmt.Sprintf("mcts.gate.zh_cjk_ratio must be in (0,1] (got %v)", ratio))
		}
		if gate.TranslateTimeout < 0 || gate.TranslateCacheTTL < 0 {
			errs = append(errs, fmt.Sprintf(
				"mcts.gate.translate_timeout (%s) and mcts.gate.translate_cache_ttl (%s) must be > 0 when set",
				gate.TranslateTimeout, gate.TranslateCacheTTL))
		}
		if v := strings.TrimSpace(gate.TranslateCacheVersion); v != "" &&
			v != GateTranslateCacheVersionV1 && v != GateTranslateCacheVersionV2 {
			errs = append(errs, fmt.Sprintf(
				"mcts.gate.translate_cache_version must be v1 or v2 (got %q)", v))
		}
		if gate.TranslateCacheL2TTL < 0 {
			errs = append(errs, fmt.Sprintf(
				"mcts.gate.translate_cache_l2_ttl must be > 0 when set (got %s)", gate.TranslateCacheL2TTL))
		}
		if above := gate.DirectPassAboveOr(); above <= keep || above > 1 {
			errs = append(errs, fmt.Sprintf(
				"mcts.gate.direct_pass_above must be in (%v,1] (got %v)", keep, above))
		}
		if ratio := gate.DirectPassSampleRatioOr(); ratio < 0 || ratio > 1 {
			errs = append(errs, fmt.Sprintf("mcts.gate.direct_pass_sample_ratio must be in [0,1] (got %v)", ratio))
		}
		if gate.AuditBreakerWindowSamples < 0 {
			errs = append(errs, fmt.Sprintf(
				"mcts.gate.audit_breaker_window_samples must be >= 0 (got %d)", gate.AuditBreakerWindowSamples))
		}
		if gate.AuditBreakerWindow < 0 {
			errs = append(errs, fmt.Sprintf(
				"mcts.gate.audit_breaker_window must be >= 0 (got %s)", gate.AuditBreakerWindow))
		}
		if gate.AuditBreakerRecentWindow < 0 {
			errs = append(errs, fmt.Sprintf(
				"mcts.gate.audit_breaker_recent_window must be >= 0 (got %s)", gate.AuditBreakerRecentWindow))
		}
		if recent := gate.AuditBreakerRecentWindowOr(); recent > 0 && recent >= gate.AuditBreakerWindowOr() {
			errs = append(errs, fmt.Sprintf(
				"mcts.gate.audit_breaker_recent_window (%s) must be shorter than audit_breaker_window (%s)",
				recent, gate.AuditBreakerWindowOr()))
		}
		if gate.AuditBreakerMinSamples < 0 {
			errs = append(errs, fmt.Sprintf(
				"mcts.gate.audit_breaker_min_samples must be >= 0 (got %d)", gate.AuditBreakerMinSamples))
		}
		// A sample cap below min_samples would fill the window at most to the cap,
		// so the breaker could never trip: fail at startup instead of silently
		// disabling it.
		if minSamples, maxSamples := gate.AuditBreakerMinSamplesOr(), gate.AuditBreakerWindowSamplesOr(); minSamples > maxSamples {
			errs = append(errs, fmt.Sprintf(
				"mcts.gate.audit_breaker_min_samples (%d) must not exceed audit_breaker_window_samples (%d)",
				minSamples, maxSamples))
		}
		if gate.AuditBreakerCooldown < 0 {
			errs = append(errs, fmt.Sprintf(
				"mcts.gate.audit_breaker_cooldown must be >= 0 (got %s)", gate.AuditBreakerCooldown))
		}
		if gate.AuditBreakerHalfOpenProbes < 0 {
			errs = append(errs, fmt.Sprintf(
				"mcts.gate.audit_breaker_half_open_probes must be >= 0 (got %d)",
				gate.AuditBreakerHalfOpenProbes))
		}
		if ratio := gate.AuditBreakerRejectRatio; ratio < 0 || ratio > 1 {
			errs = append(errs, fmt.Sprintf(
				"mcts.gate.audit_breaker_reject_ratio must be in [0,1] (got %v)", ratio))
		}
		if ratio := gate.AuditBreakerDisagreeRatio; ratio < 0 || ratio > 1 {
			errs = append(errs, fmt.Sprintf(
				"mcts.gate.audit_breaker_disagree_ratio must be in [0,1] (got %v)", ratio))
		}
	}

	if cfg.MCTS != nil {
		if preset := cfg.MCTS.PresetOr(); preset != "" && !ValidMCTSPreset(preset) {
			errs = append(errs, fmt.Sprintf(
				"mcts.preset must be off, shadow, assist or full (got %q); "+
					"explicit single-item settings override the preset, but the preset name itself must be one of the four",
				cfg.MCTS.Preset))
		}
		errs = append(errs, mctsPresetConflicts(cfg)...)
		if cfg.MCTS.MaxDepthOr() < 1 || cfg.MCTS.MaxDepthOr() > 10 {
			errs = append(errs, fmt.Sprintf("mcts.max_depth must be in [1,10] (got %d)", cfg.MCTS.MaxDepthOr()))
		}
		if cfg.MCTS.BranchingOr() < 1 {
			errs = append(errs, fmt.Sprintf("mcts.branching must be >= 1 (got %d)", cfg.MCTS.BranchingOr()))
		}
		if cfg.MCTS.MaxCandidatesOr() < 1 {
			errs = append(errs, fmt.Sprintf("mcts.max_candidates must be >= 1 (got %d)", cfg.MCTS.MaxCandidatesOr()))
		}
		if ratio := cfg.MCTS.MaxInferredRatioOr(); ratio <= 0 || ratio > 1 {
			errs = append(errs, fmt.Sprintf("mcts.max_inferred_ratio must be in (0,1] (got %v)", ratio))
		}
		accept, review, weak := cfg.MCTS.AcceptThresholdOr(), cfg.MCTS.ReviewThresholdOr(), cfg.MCTS.WeakThresholdOr()
		if !(accept > review && review > weak && weak > 0 && accept <= 1) {
			errs = append(errs, fmt.Sprintf(
				"mcts thresholds must satisfy 1 >= accept_threshold (%v) > review_threshold (%v) > weak_threshold (%v) > 0",
				accept, review, weak))
		}
		if cfg.MCTS.Judge != nil {
			judge := cfg.MCTS.Judge
			if judge.MaxCallsPerRunOr() < 1 {
				errs = append(errs, fmt.Sprintf(
					"mcts.judge.max_calls_per_run must be >= 1 (got %d)", judge.MaxCallsPerRunOr()))
			}
			if gap := judge.AuditGapThresholdOr(); gap <= 0 || gap > 1 {
				errs = append(errs, fmt.Sprintf(
					"mcts.judge.audit_gap_threshold must be in (0,1] (got %v)", gap))
			}
			if below := judge.AuditRejectBelowOr(); below <= 0 || below > 1 {
				errs = append(errs, fmt.Sprintf(
					"mcts.judge.audit_reject_below must be in (0,1] (got %v)", below))
			}
			if judge.AuditRetryMax < 0 {
				errs = append(errs, fmt.Sprintf(
					"mcts.judge.audit_retry_max must be >= 0 (got %d); 0 disables retries", judge.AuditRetryMax))
			}
			if judge.AuditRetryBackoff < 0 {
				errs = append(errs, fmt.Sprintf(
					"mcts.judge.audit_retry_backoff must be >= 0 (got %s)", judge.AuditRetryBackoff))
			}
		}
		// A read-side hop count outside the supported range would silently change
		// retrieval shape, so reject it rather than clamping at runtime.
		if hops := cfg.MCTS.MirrorExpandHops; hops != nil && (*hops < 1 || *hops > 3) {
			errs = append(errs, fmt.Sprintf(
				"mcts.mirror_expand_hops must be in [1,3] (got %d); 1 keeps the historical single hop",
				*hops))
		}
	}

	if cfg.Decider != nil {
		d := cfg.Decider
		switch d.ModeOr() {
		case DeciderModeSidecar, DeciderModeInproc:
		default:
			errs = append(errs, fmt.Sprintf("decider.mode must be sidecar or inproc (got %q)", d.ModeOr()))
		}
		if d.Required && !d.Enabled {
			errs = append(errs, "decider.required=true requires decider.enabled=true")
		}
		if d.BootTimeoutOr() <= 0 || d.ProbeTimeoutOr() <= 0 {
			errs = append(errs, "decider.boot_timeout and decider.probe_timeout must be > 0")
		}
		if d.BatchSize < 0 || d.MaxBatchStates < 0 || d.MaxConcurrency < 0 ||
			d.QueueCapacity < 0 || d.MaxStateTokens < 0 || d.RequestTimeoutMS < 0 {
			errs = append(errs, "decider batch/queue/token/timeout values must be >= 0")
		}
		if d.MaxStateTokensOr() >= d.MaxSeqTokensOr() {
			errs = append(errs, "decider.max_state_tokens must be < decider.max_seq_tokens")
		}
	}

	if cfg.Conversation != nil {
		if cfg.Conversation.EmbeddingTopK < 0 {
			errs = append(errs, "conversation.embedding_top_k must be >= 0")
		}
		if cfg.Conversation.RerankTopK < 0 {
			errs = append(errs, "conversation.rerank_top_k must be >= 0")
		}
		if cfg.Conversation.VectorThreshold < 0 || cfg.Conversation.VectorThreshold > 1 {
			errs = append(errs, "conversation.vector_threshold must be between 0 and 1")
		}
		if cfg.Conversation.RerankThreshold < -10 || cfg.Conversation.RerankThreshold > 10 {
			errs = append(errs, "conversation.rerank_threshold must be between -10 and 10")
		}
	}

	if cfg.KnowledgeBase != nil {
		if cfg.KnowledgeBase.ChunkSize <= 0 {
			errs = append(errs, "knowledge_base.chunk_size must be > 0")
		}
		if cfg.KnowledgeBase.ChunkOverlap < 0 {
			errs = append(errs, "knowledge_base.chunk_overlap must be >= 0")
		}
		if cfg.KnowledgeBase.ChunkOverlap >= cfg.KnowledgeBase.ChunkSize {
			errs = append(errs, "knowledge_base.chunk_overlap must be less than chunk_size")
		}
	}

	if cfg.Server != nil {
		if cfg.Server.Port <= 0 || cfg.Server.Port > 65535 {
			errs = append(errs, "server.port must be between 1 and 65535")
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("config validation errors: %s", strings.Join(errs, "; "))
	}
	return nil
}

func applyOIDCEnvOverrides(cfg *Config) {
	if cfg.OIDCAuth == nil {
		cfg.OIDCAuth = &OIDCAuthConfig{}
	}
	if cfg.OIDCAuth.UserInfoMapping == nil {
		cfg.OIDCAuth.UserInfoMapping = &OIDCUserInfoMapping{}
	}

	if value := strings.TrimSpace(os.Getenv("OIDC_AUTH_ENABLE")); value != "" {
		cfg.OIDCAuth.Enable = strings.EqualFold(value, "true")
	}
	if value := strings.TrimSpace(os.Getenv("OIDC_AUTH_PKCE_ENABLED")); value != "" {
		cfg.OIDCAuth.PKCEEnabled = strings.EqualFold(value, "true")
	}
	if value := strings.TrimSpace(os.Getenv("OIDC_AUTH_ISSUER_URL")); value != "" {
		cfg.OIDCAuth.IssuerURL = value
	}
	if value := strings.TrimSpace(os.Getenv("OIDC_AUTH_DISCOVERY_URL")); value != "" {
		cfg.OIDCAuth.DiscoveryURL = value
	}
	if value := strings.TrimSpace(os.Getenv("OIDC_AUTH_PROVIDER_DISPLAY_NAME")); value != "" {
		cfg.OIDCAuth.ProviderDisplayName = value
	}
	if value := strings.TrimSpace(os.Getenv("OIDC_AUTH_CLIENT_ID")); value != "" {
		cfg.OIDCAuth.ClientID = value
	}
	if value := strings.TrimSpace(os.Getenv("OIDC_AUTH_CLIENT_SECRET")); value != "" {
		cfg.OIDCAuth.ClientSecret = value
	}
	if value := strings.TrimSpace(os.Getenv("OIDC_AUTH_AUTHORIZATION_ENDPOINT")); value != "" {
		cfg.OIDCAuth.AuthorizationEndpoint = value
	}
	if value := strings.TrimSpace(os.Getenv("OIDC_AUTH_TOKEN_ENDPOINT")); value != "" {
		cfg.OIDCAuth.TokenEndpoint = value
	}
	if value := strings.TrimSpace(os.Getenv("OIDC_AUTH_USER_INFO_ENDPOINT")); value != "" {
		cfg.OIDCAuth.UserInfoEndpoint = value
	}
	if value := strings.TrimSpace(os.Getenv("OIDC_AUTH_JWKS_URI")); value != "" {
		cfg.OIDCAuth.JwksURI = value
	}
	if value := strings.TrimSpace(os.Getenv("OIDC_AUTH_SCOPES")); value != "" {
		cfg.OIDCAuth.Scopes = strings.Fields(strings.ReplaceAll(value, ",", " "))
	}
	if value := strings.TrimSpace(os.Getenv("OIDC_USER_INFO_MAPPING_USER_NAME")); value != "" {
		cfg.OIDCAuth.UserInfoMapping.Username = value
	}
	if value := strings.TrimSpace(os.Getenv("OIDC_USER_INFO_MAPPING_EMAIL")); value != "" {
		cfg.OIDCAuth.UserInfoMapping.Email = value
	}

	if cfg.OIDCAuth.ProviderDisplayName == "" {
		cfg.OIDCAuth.ProviderDisplayName = "OIDC"
	}
	if len(cfg.OIDCAuth.Scopes) == 0 {
		cfg.OIDCAuth.Scopes = []string{"openid", "profile", "email"}
	}
	if cfg.OIDCAuth.UserInfoMapping.Username == "" {
		cfg.OIDCAuth.UserInfoMapping.Username = "name"
	}
	if cfg.OIDCAuth.UserInfoMapping.Email == "" {
		cfg.OIDCAuth.UserInfoMapping.Email = "email"
	}
	if cfg.OIDCAuth.DiscoveryURL == "" && cfg.OIDCAuth.IssuerURL != "" {
		cfg.OIDCAuth.DiscoveryURL = strings.TrimRight(cfg.OIDCAuth.IssuerURL, "/") + "/.well-known/openid-configuration"
	}
}

func applyKnowledgeBaseEnvOverrides(cfg *Config) {
	if cfg.KnowledgeBase == nil {
		cfg.KnowledgeBase = &KnowledgeBaseConfig{}
	}
	if cfg.KnowledgeBase.DocumentProcessTimeout <= 0 {
		cfg.KnowledgeBase.DocumentProcessTimeout = DefaultDocumentProcessTimeout
	}
	if value := strings.TrimSpace(os.Getenv("WEKNORA_DOCUMENT_PROCESS_TIMEOUT")); value != "" {
		if d, err := time.ParseDuration(value); err == nil {
			cfg.KnowledgeBase.DocumentProcessTimeout = d
		}
	}
	if cfg.KnowledgeBase.DocReaderCallTimeout <= 0 {
		cfg.KnowledgeBase.DocReaderCallTimeout = 30 * time.Minute
	}
	if value := strings.TrimSpace(os.Getenv("WEKNORA_DOCREADER_CALL_TIMEOUT")); value != "" {
		if d, err := time.ParseDuration(value); err == nil && d > 0 {
			cfg.KnowledgeBase.DocReaderCallTimeout = d
		}
	}
}

// applyNetworkEnvOverrides configures global network timeouts that are not
// scoped to a single config section. The outbound (SSRF-safe) dial timeout
// governs how quickly an unreachable model/connector endpoint fails; it
// defaults to 5s and can be raised via WEKNORA_OUTBOUND_DIAL_TIMEOUT for
// slow-to-connect serverless endpoints.
func applyNetworkEnvOverrides() {
	dialTimeout := 5 * time.Second
	if value := strings.TrimSpace(os.Getenv("WEKNORA_OUTBOUND_DIAL_TIMEOUT")); value != "" {
		if d, err := time.ParseDuration(value); err == nil && d > 0 {
			dialTimeout = d
		}
	}
	utils.SetOutboundDialTimeout(dialTimeout)
}

func applyAgentEnvOverrides(cfg *Config) {
	if cfg.Agent == nil {
		cfg.Agent = &AgentConfig{}
	}
	if value := strings.TrimSpace(os.Getenv("WEKNORA_AGENT_LLM_TIMEOUT")); value != "" {
		if timeout, err := time.ParseDuration(value); err == nil {
			cfg.Agent.LLMCallTimeout = int(timeout.Seconds())
		} else if sec, err := time.ParseDuration(value + "s"); err == nil {
			// Handle case where user just provides a number like "300"
			cfg.Agent.LLMCallTimeout = int(sec.Seconds())
		}
	}
	// MCP tool human-approval wait timeout (issue #1173). Accepts Go duration
	// (e.g. "10m", "30s") or a bare number interpreted as seconds.
	if value := strings.TrimSpace(os.Getenv("WEKNORA_AGENT_TOOL_APPROVAL_TIMEOUT")); value != "" {
		if d, err := time.ParseDuration(value); err == nil {
			cfg.Agent.ToolApprovalTimeoutSeconds = int(d.Seconds())
		} else if d, err := time.ParseDuration(value + "s"); err == nil {
			cfg.Agent.ToolApprovalTimeoutSeconds = int(d.Seconds())
		}
	}
	if value := strings.TrimSpace(os.Getenv("WEKNORA_AGENT_PROMPT_SUSPEND")); value != "" {
		enabled := strings.EqualFold(value, "true")
		cfg.Agent.PromptSuspendEnabled = &enabled
	}
}

// applyMCPEnvOverrides fills the MCP section defaults and applies the env-var
// overrides operators use to roll out search rerank without editing YAML.
func applyMCPEnvOverrides(cfg *Config) {
	if cfg.MCP == nil {
		cfg.MCP = &MCPConfig{}
	}
	if value := strings.TrimSpace(os.Getenv("WEKNORA_MCP_SEARCH_RERANK_ENABLED")); value != "" {
		cfg.MCP.SearchRerankEnabled = strings.EqualFold(value, "true") || value == "1"
	}
	if value := strings.TrimSpace(os.Getenv("WEKNORA_MCP_SEARCH_RERANK_ENDPOINTS")); value != "" {
		endpoints := make([]string, 0, 4)
		for _, part := range strings.Split(value, ",") {
			if part = strings.TrimSpace(part); part != "" {
				endpoints = append(endpoints, part)
			}
		}
		cfg.MCP.SearchRerankEndpoints = endpoints
	}
	if value := strings.TrimSpace(os.Getenv("WEKNORA_MCP_SEARCH_RERANK_CACHE_TTL")); value != "" {
		if d, err := time.ParseDuration(value); err == nil && d > 0 {
			cfg.MCP.SearchRerankCacheTTL = d
		}
	}
	if value := strings.TrimSpace(os.Getenv("WEKNORA_MCP_SEARCH_RERANK_NEGATIVE_TTL")); value != "" {
		if d, err := time.ParseDuration(value); err == nil && d > 0 {
			cfg.MCP.SearchRerankNegativeTTL = d
		}
	}
}

// applyDeciderEnvOverrides materialises the mcts/decider sections and applies
// the env vars operators use to toggle the coarse gate without editing YAML.
// Defaults themselves live in the *Or getters so a partially-populated section
// still resolves to the documented values.
func applyDeciderEnvOverrides(cfg *Config) {
	if cfg.MCTS == nil {
		cfg.MCTS = &MCTSConfig{}
	}
	if cfg.MCTS.Gate == nil {
		cfg.MCTS.Gate = &MCTSGateConfig{}
	}
	if cfg.MCTS.Judge == nil {
		cfg.MCTS.Judge = &MCTSJudgeConfig{}
	}
	if cfg.Decider == nil {
		cfg.Decider = &DeciderConfig{}
	}

	envBool := func(name string, dst *bool) {
		if value := strings.TrimSpace(os.Getenv(name)); value != "" {
			*dst = strings.EqualFold(value, "true") || value == "1"
		}
	}
	envBool("WEKNORA_MCTS_GATE_ENABLED", boolPtrTarget(&cfg.MCTS.Gate.Enabled))
	envBool("WEKNORA_DECIDER_ENABLED", &cfg.Decider.Enabled)
	envBool("WEKNORA_DECIDER_REQUIRED", &cfg.Decider.Required)
	envBool("WEKNORA_DECIDER_BOOT_BLOCKING", &cfg.Decider.BootBlocking)

	if value := strings.TrimSpace(os.Getenv("WEKNORA_DECIDER_MODE")); value != "" {
		cfg.Decider.Mode = value
	}
	if value := strings.TrimSpace(os.Getenv("WEKNORA_DECIDER_BASE_URL")); value != "" {
		cfg.Decider.BaseURL = value
	}
	if value := strings.TrimSpace(os.Getenv("WEKNORA_DECIDER_MODEL")); value != "" {
		cfg.Decider.Model = value
	}
	if value := strings.TrimSpace(os.Getenv("WEKNORA_MCTS_GATE_ZH_MODE")); value != "" {
		cfg.MCTS.Gate.ZhMode = value
	}
	if value := strings.TrimSpace(os.Getenv("WEKNORA_DECIDER_PROCESS_BIN")); value != "" {
		cfg.Decider.ProcessBin = value
	}
	if value := strings.TrimSpace(os.Getenv("WEKNORA_DECIDER_PROCESS_ARGS")); value != "" {
		args := make([]string, 0, 4)
		for _, part := range strings.Split(value, ",") {
			if part = strings.TrimSpace(part); part != "" {
				args = append(args, part)
			}
		}
		cfg.Decider.ProcessArgs = args
	}
}

// boolPtrTarget returns the address of a *bool field, allocating it first so
// env overrides work even when the key was absent from config.yaml.
func boolPtrTarget(field **bool) *bool {
	if *field == nil {
		*field = new(bool)
	}
	return *field
}

// applyAuthAndTenantDefaults fills in defaults for the Auth and Tenant
// config sections and applies env-var overrides that operators commonly use
// to enable RBAC or switch registration mode without editing config.yaml.
//
// Defaults:
//   - auth.registration_mode  -> "self_serve" (preserves pre-RBAC behaviour)
//   - auth.default_tenant_mode -> "create_personal" (preserves the
//     historical registration behaviour)
//   - tenant.enable_rbac      -> true (enforce role checks unless an
//     operator explicitly opts into the logging-only rollout window via
//     config.yaml `enable_rbac: false` or `WEKNORA_TENANT_ENABLE_RBAC=false`).
//   - tenant.self_service_creation_enabled -> true (preserves ordinary
//     authenticated users' ability to create workspaces).
//
// Env overrides (when set and non-empty):
//   - WEKNORA_AUTH_DEFAULT_TENANT_MODE ("create_personal"/"tenantless")
//   - WEKNORA_AUTH_COMPLEX_PASSWORD_ENABLED (boolean)
//   - WEKNORA_TENANT_SELF_SERVICE_CREATION_ENABLED (boolean)
//   - WEKNORA_TENANT_ENABLE_RBAC      ("true"/"false", case-insensitive)
//   - WEKNORA_TENANT_ENABLE_CROSS_TENANT_ACCESS ("true"/"false", case-insensitive).
//     Read explicitly because viper.AutomaticEnv has no SetEnvPrefix, so the
//     WEKNORA_-prefixed var is not bound to the nested struct automatically.
//   - WEKNORA_TENANT_MAX_OWNED_PER_USER (integer; <0 disables the cap,
//     0 falls back to the handler default, >0 enforces that exact cap).
//     Unparseable / empty values are ignored so a stale shell variable
//     can't silently disable the quota for a future deployment.
//
// Note: auth.registration_mode has no dedicated env override. The
// long-standing DISABLE_REGISTRATION=true env var is the single env-layer
// knob and, when set, coerces registration_mode to invite_only here. That
// way both the API gate (handler) and the /auth/config-driven UI gate
// (frontend hides the register entry) stay consistent — without needing
// two parallel env vars.
func applyAuthAndTenantDefaults(cfg *Config) {
	if cfg.Auth == nil {
		cfg.Auth = &AuthConfig{}
	}
	if cfg.Tenant == nil {
		cfg.Tenant = &TenantConfig{}
	}

	if legacy := strings.TrimSpace(os.Getenv("DISABLE_REGISTRATION")); strings.EqualFold(legacy, "true") {
		prev := strings.TrimSpace(cfg.Auth.RegistrationMode)
		cfg.Auth.RegistrationMode = AuthRegistrationModeInviteOnly
		if prev != "" && prev != AuthRegistrationModeInviteOnly {
			fmt.Printf(
				"[config] DISABLE_REGISTRATION=true overrides auth.registration_mode=%q -> %q\n",
				prev, AuthRegistrationModeInviteOnly,
			)
		}
	}

	if strings.TrimSpace(cfg.Auth.RegistrationMode) == "" {
		cfg.Auth.RegistrationMode = AuthRegistrationModeSelfServe
	}

	if value := strings.TrimSpace(os.Getenv("WEKNORA_AUTH_COMPLEX_PASSWORD_ENABLED")); value != "" {
		if parsed, err := strconv.ParseBool(value); err == nil {
			cfg.Auth.ComplexPasswordEnabled = parsed
		}
	}

	if value := strings.TrimSpace(os.Getenv("WEKNORA_AUTH_DEFAULT_TENANT_MODE")); value != "" {
		cfg.Auth.DefaultTenantMode = value
	}
	if strings.TrimSpace(cfg.Auth.DefaultTenantMode) == "" {
		cfg.Auth.DefaultTenantMode = AuthDefaultTenantModeCreatePersonal
	}

	if value := strings.TrimSpace(os.Getenv("WEKNORA_TENANT_ENABLE_RBAC")); value != "" {
		v := strings.EqualFold(value, "true")
		cfg.Tenant.EnableRBAC = &v
	}
	if cfg.Tenant.EnableRBAC == nil {
		// Default: enforce. Operators opt out of enforcement explicitly
		// via config.yaml `enable_rbac: false` or the env override.
		on := true
		cfg.Tenant.EnableRBAC = &on
	}

	// WEKNORA_TENANT_ENABLE_CROSS_TENANT_ACCESS mirrors the RBAC switch above.
	// It must be read explicitly: viper.AutomaticEnv has no SetEnvPrefix, so the
	// WEKNORA_-prefixed env var is never bound to the nested struct field —
	// without this block, only config.yaml's enable_cross_tenant_access takes
	// effect and the documented env override is silently ignored. The default
	// stays whatever config.yaml provides (false unless set there).
	if value := strings.TrimSpace(os.Getenv("WEKNORA_TENANT_ENABLE_CROSS_TENANT_ACCESS")); value != "" {
		cfg.Tenant.EnableCrossTenantAccess = strings.EqualFold(value, "true")
	}

	if value := strings.TrimSpace(os.Getenv("WEKNORA_TENANT_SELF_SERVICE_CREATION_ENABLED")); value != "" {
		if enabled, err := strconv.ParseBool(value); err == nil {
			cfg.Tenant.SelfServiceCreationEnabled = &enabled
		} else {
			fmt.Printf(
				"[config] WEKNORA_TENANT_SELF_SERVICE_CREATION_ENABLED=%q is not a boolean, ignoring\n",
				value,
			)
		}
	}
	if cfg.Tenant.SelfServiceCreationEnabled == nil {
		on := true
		cfg.Tenant.SelfServiceCreationEnabled = &on
	}

	if value := strings.TrimSpace(os.Getenv("WEKNORA_TENANT_MAX_OWNED_PER_USER")); value != "" {
		if n, err := strconv.Atoi(value); err == nil {
			cfg.Tenant.MaxOwnedPerUser = n
		} else {
			fmt.Printf(
				"[config] WEKNORA_TENANT_MAX_OWNED_PER_USER=%q is not an integer, ignoring\n",
				value,
			)
		}
	}
}

// applyAuditDefaults fills in defaults for the Audit config section
// and applies the env override commonly used to extend or disable
// retention without editing config.yaml.
//
// Defaults:
//   - When the `audit:` section is omitted entirely from YAML,
//     RetentionDays = 90 (purge rows older than 90 days).
//
// Operator intent is otherwise preserved: an explicit
// `audit.retention_days: 0` in YAML means "disable the purge", which
// is a supported posture for compliance use cases that handle archival
// off-database.
//
// Env overrides (when set and parseable; out-of-range is ignored):
//   - WEKNORA_AUDIT_RETENTION_DAYS (non-negative integer)
func applyAuditDefaults(cfg *Config) {
	// Section omitted entirely -> apply the default and no env wiring
	// is needed for the most common path.
	if cfg.Audit == nil {
		cfg.Audit = &AuditConfig{RetentionDays: 90}
	}

	// Env override always wins, but only when explicitly set so a
	// stale shell variable doesn't suddenly disable the purge for a
	// future deployment that committed a real value.
	if value := strings.TrimSpace(os.Getenv("WEKNORA_AUDIT_RETENTION_DAYS")); value != "" {
		if n, err := strconv.Atoi(value); err == nil && n >= 0 {
			cfg.Audit.RetentionDays = n
		}
	}
}

// into actual prompt text content. Only xxx_id fields are used;
// no fallback to default templates.
func backfillConversationDefaults(cfg *Config) {
	pt := cfg.PromptTemplates
	conv := cfg.Conversation

	if conv.FallbackPromptID != "" {
		if t := FindTemplateByID(pt, conv.FallbackPromptID); t != nil {
			conv.FallbackPrompt = t.Content
		} else {
			fmt.Printf("Warning: fallback_prompt_id %q not found\n", conv.FallbackPromptID)
		}
	}
	if conv.RewritePromptID != "" {
		if t := FindTemplateByID(pt, conv.RewritePromptID); t != nil {
			conv.RewritePromptSystem = t.Content
			conv.RewritePromptUser = t.User
		} else {
			fmt.Printf("Warning: rewrite_prompt_id %q not found\n", conv.RewritePromptID)
		}
	}
	if conv.GenerateSessionTitlePromptID != "" {
		if t := FindTemplateByID(pt, conv.GenerateSessionTitlePromptID); t != nil {
			conv.GenerateSessionTitlePrompt = t.Content
		} else {
			fmt.Printf("Warning: generate_session_title_prompt_id %q not found\n", conv.GenerateSessionTitlePromptID)
		}
	}
	if conv.GenerateSummaryPromptID != "" {
		if t := FindTemplateByID(pt, conv.GenerateSummaryPromptID); t != nil {
			conv.GenerateSummaryPrompt = t.Content
		} else {
			fmt.Printf("Warning: generate_summary_prompt_id %q not found\n", conv.GenerateSummaryPromptID)
		}
	}
	if conv.GenerateKBDescriptionPromptID != "" {
		if t := FindTemplateByID(pt, conv.GenerateKBDescriptionPromptID); t != nil {
			conv.GenerateKBDescriptionPrompt = t.Content
		} else {
			fmt.Printf("Warning: generate_kb_description_prompt_id %q not found\n", conv.GenerateKBDescriptionPromptID)
		}
	}
	if conv.ExtractEntitiesPromptID != "" {
		if t := FindTemplateByID(pt, conv.ExtractEntitiesPromptID); t != nil {
			conv.ExtractEntitiesPrompt = t.Content
		} else {
			fmt.Printf("Warning: extract_entities_prompt_id %q not found\n", conv.ExtractEntitiesPromptID)
		}
	}
	if conv.ExtractRelationshipsPromptID != "" {
		if t := FindTemplateByID(pt, conv.ExtractRelationshipsPromptID); t != nil {
			conv.ExtractRelationshipsPrompt = t.Content
		} else {
			fmt.Printf("Warning: extract_relationships_prompt_id %q not found\n", conv.ExtractRelationshipsPromptID)
		}
	}
	if conv.GenerateQuestionsPromptID != "" {
		if t := FindTemplateByID(pt, conv.GenerateQuestionsPromptID); t != nil {
			conv.GenerateQuestionsPrompt = t.Content
		} else {
			fmt.Printf("Warning: generate_questions_prompt_id %q not found\n", conv.GenerateQuestionsPromptID)
		}
	}
	if conv.Summary != nil {
		if conv.Summary.PromptID != "" {
			if t := FindTemplateByID(pt, conv.Summary.PromptID); t != nil {
				conv.Summary.Prompt = t.Content
			} else {
				fmt.Printf("Warning: summary.prompt_id %q not found\n", conv.Summary.PromptID)
			}
		}
		if conv.Summary.ContextTemplateID != "" {
			if t := FindTemplateByID(pt, conv.Summary.ContextTemplateID); t != nil {
				conv.Summary.ContextTemplate = t.Content
			} else {
				fmt.Printf("Warning: summary.context_template_id %q not found\n", conv.Summary.ContextTemplateID)
			}
		}
	}

	// Build intent→system-prompt map from IntentPrompts templates.
	// Template ID must equal the QueryIntent string value (e.g. "greeting").
	if len(pt.IntentPrompts) > 0 {
		conv.IntentSystemPrompts = make(map[string]string, len(pt.IntentPrompts))
		for _, t := range pt.IntentPrompts {
			if t.ID != "" && t.Content != "" {
				conv.IntentSystemPrompts[t.ID] = t.Content
			}
		}
	}
}

// FindTemplateByID searches across all template lists for a template with the given ID.
// It returns the template if found, or nil otherwise.
func FindTemplateByID(pt *PromptTemplatesConfig, id string) *PromptTemplate {
	if pt == nil || id == "" {
		return nil
	}
	// Search all template collections
	for _, list := range [][]PromptTemplate{
		pt.SystemPrompt,
		pt.ContextTemplate,
		pt.Rewrite,
		pt.Fallback,
		pt.GenerateSessionTitle,
		pt.GenerateSummary,
		pt.GenerateKBDescription,
		pt.KeywordsExtraction,
		pt.AgentSystemPrompt,
		pt.GraphExtraction,
		pt.GenerateQuestions,
		pt.IntentPrompts,
	} {
		for i := range list {
			if list[i].ID == id {
				return &list[i]
			}
		}
	}
	return nil
}

// resolveBuiltinAgentPromptIDs resolves system_prompt_id and context_template_id
// references in builtin agent configs by looking up the actual content from
// prompt template YAML files.
func resolveBuiltinAgentPromptIDs(pt *PromptTemplatesConfig) {
	types.ResolveBuiltinAgentPromptRefs(func(id string) string {
		if t := FindTemplateByID(pt, id); t != nil {
			return t.Content
		}
		return ""
	})
}

// promptTemplateFile 用于解析模板文件
type promptTemplateFile struct {
	Templates []PromptTemplate `yaml:"templates"`
}

// loadPromptTemplates 从目录加载提示词模板
func loadPromptTemplates(configDir string) (*PromptTemplatesConfig, error) {
	templatesDir := filepath.Join(configDir, "prompt_templates")

	// 检查目录是否存在
	if _, err := os.Stat(templatesDir); os.IsNotExist(err) {
		return nil, nil // 目录不存在，返回nil让调用者使用配置文件中的模板
	}

	config := &PromptTemplatesConfig{}

	// 定义模板文件映射
	templateFiles := map[string]*[]PromptTemplate{
		"system_prompt.yaml":           &config.SystemPrompt,
		"context_template.yaml":        &config.ContextTemplate,
		"rewrite.yaml":                 &config.Rewrite,
		"fallback.yaml":                &config.Fallback,
		"generate_session_title.yaml":  &config.GenerateSessionTitle,
		"generate_summary.yaml":        &config.GenerateSummary,
		"generate_kb_description.yaml": &config.GenerateKBDescription,
		"keywords_extraction.yaml":     &config.KeywordsExtraction,
		"agent_system_prompt.yaml":     &config.AgentSystemPrompt,
		"graph_extraction.yaml":        &config.GraphExtraction,
		"generate_questions.yaml":      &config.GenerateQuestions,
		"intent_prompts.yaml":          &config.IntentPrompts,
	}

	// 加载每个模板文件
	for filename, target := range templateFiles {
		filePath := filepath.Join(templatesDir, filename)
		if _, err := os.Stat(filePath); os.IsNotExist(err) {
			continue // 文件不存在，跳过
		}

		data, err := os.ReadFile(filePath)
		if err != nil {
			return nil, fmt.Errorf("failed to read %s: %w", filename, err)
		}

		var file promptTemplateFile
		if err := yaml.Unmarshal(data, &file); err != nil {
			return nil, fmt.Errorf("failed to parse %s: %w", filename, err)
		}

		*target = file.Templates
	}

	return config, nil
}

// WebSearchConfig represents the web search configuration
type WebSearchConfig struct {
	Timeout int `yaml:"timeout" json:"timeout"` // 超时时间（秒）
}
