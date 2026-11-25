package config

import (
	"strings"
	"testing"
	"time"

	"github.com/go-viper/mapstructure/v2"
	"github.com/spf13/viper"
)

func TestDeciderDefaults(t *testing.T) {
	d := &DeciderConfig{}
	if got := d.BaseURLOr(); got != DefaultDeciderBaseURL {
		t.Fatalf("BaseURLOr() = %q, want %q", got, DefaultDeciderBaseURL)
	}
	if got := d.BatchSizeOr(); got != DefaultDeciderBatchSize {
		t.Fatalf("BatchSizeOr() = %d, want %d", got, DefaultDeciderBatchSize)
	}
	if got := d.RequestTimeout(); got != 3*time.Second {
		t.Fatalf("RequestTimeout() = %s, want 3s", got)
	}
	if got := len(d.RestartBackoffOr()); got != len(DefaultDeciderRestartBackoff) {
		t.Fatalf("RestartBackoffOr() has %d entries, want %d", got, len(DefaultDeciderRestartBackoff))
	}
	if !d.ManageProcessEnabled() {
		t.Fatal("ManageProcessEnabled() = false, want true by default")
	}
	if !d.WarmupEnabled() {
		t.Fatal("WarmupEnabled() = false, want true by default")
	}
}

func TestGateDefaults(t *testing.T) {
	g := &MCTSGateConfig{}
	if !g.EnabledOrDefault() {
		t.Fatal("gate.enabled default must be true")
	}
	if got := g.DropBelowOr(); got != 0.30 {
		t.Fatalf("DropBelowOr() = %v, want 0.30", got)
	}
	if got := g.KeepAboveOr(); got != 0.55 {
		t.Fatalf("KeepAboveOr() = %v, want 0.55", got)
	}
	if got := g.ZhModeOr(); got != "translate" {
		t.Fatalf("ZhModeOr() = %q, want translate (v1.5 default)", got)
	}
	if got := g.ZhCJKRatioOr(); got != 0.20 {
		t.Fatalf("ZhCJKRatioOr() = %v, want 0.20", got)
	}
	if got := g.TranslateCacheTTLOr(); got != 168*time.Hour {
		t.Fatalf("TranslateCacheTTLOr() = %s, want 168h", got)
	}
	if got := g.TranslateTimeoutOr(); got != 10*time.Second {
		t.Fatalf("TranslateTimeoutOr() = %s, want 10s", got)
	}
	if got := g.TranslateModelOr(); got != "" {
		t.Fatalf("TranslateModelOr() = %q, want empty (workspace default)", got)
	}
	if !g.DirectPassEnabledOrDefault() {
		t.Fatal("direct_pass_enabled default must be true")
	}
	if got := g.DirectPassAboveOr(); got != 0.90 {
		t.Fatalf("DirectPassAboveOr() = %v, want 0.90", got)
	}
	if got := g.DirectPassSampleRatioOr(); got != 0.10 {
		t.Fatalf("DirectPassSampleRatioOr() = %v, want 0.10", got)
	}
	// An explicit 0 disables audit sampling; it must not fall back to 0.10.
	zero := 0.0
	if got := (&MCTSGateConfig{DirectPassSampleRatio: &zero}).DirectPassSampleRatioOr(); got != 0 {
		t.Fatalf("DirectPassSampleRatioOr() = %v, want 0 for an explicit zero", got)
	}
	if got := g.QuestionTypeOr(); got != "score" {
		t.Fatalf("QuestionTypeOr() = %q, want score", got)
	}
}

func TestJudgeAuditDefaults(t *testing.T) {
	j := &MCTSJudgeConfig{}
	if got := j.AuditGapThresholdOr(); got != 0.30 {
		t.Fatalf("AuditGapThresholdOr() = %v, want 0.30", got)
	}
	if got := j.AuditRejectBelowOr(); got != 0.30 {
		t.Fatalf("AuditRejectBelowOr() = %v, want 0.30", got)
	}
}

func TestGateAuditBreakerDefaults(t *testing.T) {
	g := &MCTSGateConfig{}
	if g.AuditBreakerEnabledOr() {
		t.Fatal("audit_breaker_enabled must default to false")
	}
	if got := g.AuditBreakerWindowSamplesOr(); got != 200 {
		t.Fatalf("AuditBreakerWindowSamplesOr() = %d, want 200", got)
	}
	if got := g.AuditBreakerWindowOr(); got != 336*time.Hour {
		t.Fatalf("AuditBreakerWindowOr() = %s, want 336h", got)
	}
	if got := g.AuditBreakerRecentWindowOr(); got != 0 {
		t.Fatalf("AuditBreakerRecentWindowOr() = %s, want 0 (disabled)", got)
	}
	if got := g.AuditBreakerMinSamplesOr(); got != 50 {
		t.Fatalf("AuditBreakerMinSamplesOr() = %d, want 50", got)
	}
	if got := g.AuditBreakerRejectRatioOr(); got != 0.20 {
		t.Fatalf("AuditBreakerRejectRatioOr() = %v, want 0.20", got)
	}
	if got := g.AuditBreakerDisagreeRatioOr(); got != 0.35 {
		t.Fatalf("AuditBreakerDisagreeRatioOr() = %v, want 0.35", got)
	}
	if got := g.AuditBreakerCooldownOr(); got != 10*time.Minute {
		t.Fatalf("AuditBreakerCooldownOr() = %s, want 10m", got)
	}
	if got := g.AuditBreakerHalfOpenProbesOr(); got != 1 {
		t.Fatalf("AuditBreakerHalfOpenProbesOr() = %d, want 1", got)
	}
}

// TestAuditBreakerWindowParsesLongDuration pins the yaml decoding of the
// multi-day window through the same viper path the loader uses, since "336h"
// is the value the default relies on.
func TestAuditBreakerWindowParsesLongDuration(t *testing.T) {
	v := viper.New()
	v.SetConfigType("yaml")
	if err := v.ReadConfig(strings.NewReader(
		"mcts:\n  gate:\n    audit_breaker_window: 336h\n    audit_breaker_recent_window: 48h\n")); err != nil {
		t.Fatalf("ReadConfig() error = %v", err)
	}
	var cfg Config
	if err := v.Unmarshal(&cfg, func(dc *mapstructure.DecoderConfig) { dc.TagName = "yaml" }); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if cfg.MCTS == nil || cfg.MCTS.Gate == nil {
		t.Fatal("mcts.gate was not decoded")
	}
	if got := cfg.MCTS.Gate.AuditBreakerWindow; got != 336*time.Hour {
		t.Fatalf("audit_breaker_window = %s, want 336h", got)
	}
	if got := cfg.MCTS.Gate.AuditBreakerRecentWindow; got != 48*time.Hour {
		t.Fatalf("audit_breaker_recent_window = %s, want 48h", got)
	}
}

// TestGateShadowModeParsing pins shadow_mode off by default and reachable
// through the yaml loader.
func TestGateShadowModeParsing(t *testing.T) {
	if (&MCTSGateConfig{}).ShadowModeEnabled() {
		t.Fatal("shadow_mode must default to false")
	}
	v := viper.New()
	v.SetConfigType("yaml")
	if err := v.ReadConfig(strings.NewReader("mcts:\n  gate:\n    shadow_mode: true\n")); err != nil {
		t.Fatalf("ReadConfig() error = %v", err)
	}
	var cfg Config
	if err := v.Unmarshal(&cfg, func(dc *mapstructure.DecoderConfig) { dc.TagName = "yaml" }); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if cfg.MCTS == nil || cfg.MCTS.Gate == nil {
		t.Fatal("mcts.gate was not decoded")
	}
	if !cfg.MCTS.Gate.ShadowModeEnabled() {
		t.Fatal("shadow_mode = false, want true")
	}
}

func TestValidateDeciderConfig(t *testing.T) {
	cases := []struct {
		name    string
		cfg     *Config
		wantErr string
	}{
		{
			name: "defaults are valid",
			cfg:  &Config{},
		},
		{
			name: "inverted gate thresholds",
			cfg: &Config{MCTS: &MCTSConfig{Gate: &MCTSGateConfig{
				DropBelow: 0.6,
				KeepAbove: 0.5,
			}}},
			wantErr: "must be <",
		},
		{
			name: "unknown zh mode",
			cfg: &Config{MCTS: &MCTSConfig{Gate: &MCTSGateConfig{
				ZhMode: "bogus",
			}}},
			wantErr: "zh_mode",
		},
		{
			name: "direct pass below keep threshold",
			cfg: &Config{MCTS: &MCTSConfig{Gate: &MCTSGateConfig{
				DirectPassAbove: 0.50,
			}}},
			wantErr: "direct_pass_above",
		},
		{
			name: "non positive translation timeout",
			cfg: &Config{MCTS: &MCTSConfig{Gate: &MCTSGateConfig{
				TranslateTimeout: -1,
			}}},
			wantErr: "translate_timeout",
		},
		{
			name: "audit gap threshold out of range",
			cfg: &Config{MCTS: &MCTSConfig{Judge: &MCTSJudgeConfig{
				AuditGapThreshold: 1.5,
			}}},
			wantErr: "audit_gap_threshold",
		},
		{
			name: "audit reject threshold out of range",
			cfg: &Config{MCTS: &MCTSConfig{Judge: &MCTSJudgeConfig{
				AuditRejectBelow: 1.5,
			}}},
			wantErr: "audit_reject_below",
		},
		{
			name: "audit breaker window out of range",
			cfg: &Config{MCTS: &MCTSConfig{Gate: &MCTSGateConfig{
				AuditBreakerWindow: -time.Second,
			}}},
			wantErr: "audit_breaker_window",
		},
		{
			name: "audit breaker reject ratio out of range",
			cfg: &Config{MCTS: &MCTSConfig{Gate: &MCTSGateConfig{
				AuditBreakerRejectRatio: 1.5,
			}}},
			wantErr: "audit_breaker_reject_ratio",
		},
		{
			name: "audit breaker disagree ratio out of range",
			cfg: &Config{MCTS: &MCTSConfig{Gate: &MCTSGateConfig{
				AuditBreakerDisagreeRatio: -0.1,
			}}},
			wantErr: "audit_breaker_disagree_ratio",
		},
		{
			name: "audit breaker sample cap negative",
			cfg: &Config{MCTS: &MCTSConfig{Gate: &MCTSGateConfig{
				AuditBreakerWindowSamples: -1,
			}}},
			wantErr: "audit_breaker_window_samples",
		},
		{
			name: "audit breaker sample cap below min samples",
			cfg: &Config{MCTS: &MCTSConfig{Gate: &MCTSGateConfig{
				AuditBreakerWindowSamples: 10,
				AuditBreakerMinSamples:    20,
			}}},
			wantErr: "must not exceed",
		},
		{
			name: "audit breaker recent window negative",
			cfg: &Config{MCTS: &MCTSConfig{Gate: &MCTSGateConfig{
				AuditBreakerRecentWindow: -time.Second,
			}}},
			wantErr: "audit_breaker_recent_window",
		},
		{
			name: "audit breaker recent window not shorter than full window",
			cfg: &Config{MCTS: &MCTSConfig{Gate: &MCTSGateConfig{
				AuditBreakerWindow:       time.Hour,
				AuditBreakerRecentWindow: 2 * time.Hour,
			}}},
			wantErr: "must be shorter",
		},
		{
			name: "required without enabled",
			cfg: &Config{Decider: &DeciderConfig{
				Required: true,
			}},
			wantErr: "decider.required",
		},
		{
			name: "state budget above context",
			cfg: &Config{Decider: &DeciderConfig{
				MaxStateTokens: 4096,
				MaxSeqTokens:   2048,
			}},
			wantErr: "max_state_tokens",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateConfig(tc.cfg)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("ValidateConfig() error = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ValidateConfig() error = %v, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}
