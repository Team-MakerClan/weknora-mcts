package config

import (
	"strings"
	"testing"
	"time"
)

func TestMCTSPresetShadowExpands(t *testing.T) {
	cfg := &Config{
		MCTS:    &MCTSConfig{Preset: "shadow"},
		Decider: &DeciderConfig{},
	}
	ApplyMCTSPreset(cfg)

	if !cfg.MCTS.Enabled {
		t.Fatal("preset=shadow must enable mcts")
	}
	if !cfg.MCTS.Gate.EnabledOrDefault() {
		t.Fatal("preset=shadow must enable the gate")
	}
	if !cfg.MCTS.Gate.ShadowModeEnabled() {
		t.Fatal("preset=shadow must enable shadow mode")
	}
	if cfg.WikiFirst != nil {
		t.Fatal("preset=shadow must leave wiki_first off")
	}
	if cfg.MCTS.Neo4jMirrorEnabledOr() || cfg.MCTS.PeriodicEnabledOr() {
		t.Fatal("preset=shadow must leave mirror and schedule off")
	}
	if err := ValidateConfig(cfg); err != nil {
		t.Fatalf("ValidateConfig() = %v, want nil", err)
	}

	eff := cfg.EffectiveMCTS()
	if !eff.Gate || !eff.Shadow || eff.WikiFirst || eff.Mirror || eff.Schedule {
		t.Fatalf("effective = %+v, want gate+shadow on and the rest off", eff)
	}
	want := "[mcts] preset=shadow gate=on shadow=on wiki_first=off mirror=off schedule=off"
	if got := FormatMCTSEffective(eff); got != want {
		t.Fatalf("FormatMCTSEffective() = %q, want %q", got, want)
	}
}

func TestMCTSPresetFullExpands(t *testing.T) {
	cfg := &Config{MCTS: &MCTSConfig{Preset: "full"}}
	ApplyMCTSPreset(cfg)

	if !cfg.MCTS.Enabled || !cfg.MCTS.Gate.EnabledOrDefault() || cfg.MCTS.Gate.ShadowMode {
		t.Fatal("preset=full must enable mcts and the gate without shadow mode")
	}
	if cfg.WikiFirst == nil || !cfg.WikiFirst.Enabled {
		t.Fatal("preset=full must enable wiki_first")
	}
	if !cfg.MCTS.Neo4jMirrorEnabledOr() || !cfg.MCTS.PeriodicEnabledOr() {
		t.Fatal("preset=full must enable mirror and schedule")
	}
	if !cfg.MCTS.TriggerOnIngestEnabled() || !cfg.MCTS.ExpandEnabledOrDefault() {
		t.Fatal("preset=full must enable ingest trigger and expand")
	}
	if err := ValidateConfig(cfg); err != nil {
		t.Fatalf("ValidateConfig() = %v, want nil", err)
	}
}

func TestMCTSPresetSingleItemOverrides(t *testing.T) {
	cfg := &Config{MCTS: &MCTSConfig{
		Preset:             "full",
		Neo4jMirrorEnabled: boolPtr(false),
		PeriodicEnabled:    boolPtr(false),
		TriggerOnIngest:    boolPtr(false),
		ExpandEnabled:      boolPtr(false),
	}}
	ApplyMCTSPreset(cfg)

	if cfg.MCTS.Neo4jMirrorEnabledOr() || cfg.MCTS.PeriodicEnabledOr() {
		t.Fatal("explicit pointer false must override preset=full for mirror/schedule")
	}
	if cfg.MCTS.TriggerOnIngestEnabled() || cfg.MCTS.ExpandEnabledOrDefault() {
		t.Fatal("explicit pointer false must override preset=full for trigger/expand")
	}
	if !cfg.MCTS.Enabled || cfg.WikiFirst == nil || !cfg.WikiFirst.Enabled {
		t.Fatal("unset switches must still follow the preset")
	}
}

func TestMCTSPresetOffConflictIsReported(t *testing.T) {
	cfg := &Config{
		MCTS:    &MCTSConfig{Preset: "off", Enabled: true},
		Decider: &DeciderConfig{},
	}
	ApplyMCTSPreset(cfg)

	err := ValidateConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "mcts.preset=off conflicts with mcts.enabled=true") {
		t.Fatalf("ValidateConfig() = %v, want a preset=off conflict", err)
	}
}

func TestMCTSPresetShadowRequiresGate(t *testing.T) {
	cfg := &Config{
		MCTS: &MCTSConfig{
			Preset: "shadow",
			Gate:   &MCTSGateConfig{Enabled: boolPtr(false)},
		},
		Decider: &DeciderConfig{},
	}
	ApplyMCTSPreset(cfg)

	err := ValidateConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "requires mcts.gate.enabled=true") {
		t.Fatalf("ValidateConfig() = %v, want a gate override conflict", err)
	}
}

func TestMCTSPresetUnknownIsRejected(t *testing.T) {
	cfg := &Config{MCTS: &MCTSConfig{Preset: "turbo"}}
	ApplyMCTSPreset(cfg)

	err := ValidateConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "mcts.preset must be off, shadow, assist or full") {
		t.Fatalf("ValidateConfig() = %v, want an unknown preset error", err)
	}
}

func TestMCTSPresetUnsetDefaultsToAssist(t *testing.T) {
	cfg := &Config{}
	ApplyMCTSPreset(cfg)

	if cfg.MCTS == nil || cfg.Decider == nil || cfg.WikiFirst == nil {
		t.Fatal("an unset preset must materialize the default MCTS sections")
	}
	eff := cfg.EffectiveMCTS()
	if eff.Preset != MCTSPresetAssist || !eff.Enabled || !eff.Gate || eff.Shadow ||
		!eff.WikiFirst || eff.Mirror || eff.Schedule {
		t.Fatalf("effective = %+v, want the assist preset", eff)
	}
	if err := ValidateConfig(cfg); err != nil {
		t.Fatalf("ValidateConfig() = %v, want nil", err)
	}
}

func TestMCTSPresetOffDisablesDefault(t *testing.T) {
	cfg := &Config{MCTS: &MCTSConfig{Preset: MCTSPresetOff}}
	ApplyMCTSPreset(cfg)

	eff := cfg.EffectiveMCTS()
	if eff.Preset != MCTSPresetOff || eff.Enabled || eff.Gate || eff.Shadow ||
		eff.WikiFirst || eff.Mirror || eff.Schedule {
		t.Fatalf("effective = %+v, want everything off", eff)
	}
	if err := ValidateConfig(cfg); err != nil {
		t.Fatalf("ValidateConfig() = %v, want nil", err)
	}
}

func TestMCTSJudgeAuditRetryDefaults(t *testing.T) {
	judge := &MCTSJudgeConfig{}
	if got := judge.AuditRetryMaxOr(); got != 0 {
		t.Fatalf("AuditRetryMaxOr() = %d, want 0 (retries off)", got)
	}
	if got := judge.AuditRetryBackoffOr(); got != DefaultJudgeAuditRetryBackoff {
		t.Fatalf("AuditRetryBackoffOr() = %s, want %s", got, DefaultJudgeAuditRetryBackoff)
	}

	bad := &Config{MCTS: &MCTSConfig{Judge: &MCTSJudgeConfig{AuditRetryMax: -1}}}
	err := ValidateConfig(bad)
	if err == nil || !strings.Contains(err.Error(), "audit_retry_max") {
		t.Fatalf("ValidateConfig() = %v, want an audit_retry_max error", err)
	}

	badBackoff := &Config{MCTS: &MCTSConfig{Judge: &MCTSJudgeConfig{
		AuditRetryMax: 2, AuditRetryBackoff: -time.Second,
	}}}
	err = ValidateConfig(badBackoff)
	if err == nil || !strings.Contains(err.Error(), "audit_retry_backoff") {
		t.Fatalf("ValidateConfig() = %v, want an audit_retry_backoff error", err)
	}
}
