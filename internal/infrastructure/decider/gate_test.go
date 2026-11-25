package decider

import (
	"testing"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/types"
)

func TestGateBandBoundaries(t *testing.T) {
	g := newGate(&config.MCTSGateConfig{})
	cases := []struct {
		score float64
		want  string
	}{
		{0, types.GateBandDrop},
		{0.2999, types.GateBandDrop},
		{0.30, types.GateBandBorderline},
		{0.5499, types.GateBandBorderline},
		{0.55, types.GateBandKeep},
		{1, types.GateBandKeep},
	}
	for _, tc := range cases {
		if got := g.band(tc.score); got != tc.want {
			t.Errorf("band(%v) = %q, want %q", tc.score, got, tc.want)
		}
	}
}

func TestGateBypassChinese(t *testing.T) {
	req := types.DeciderRequest{
		Query:     "应收账款融资流程",
		Candidate: "供应链金融为买卖双方延长账期。",
	}

	skip := newGate(&config.MCTSGateConfig{ZhMode: types.DeciderZhModeSkip})
	if reason := skip.bypassReason(req); reason != "zh_skip" {
		t.Fatalf("zh_mode=skip bypassReason() = %q, want zh_skip", reason)
	}
	if skip.needsTranslation(req) {
		t.Fatal("zh_mode=skip must not translate")
	}

	force := newGate(&config.MCTSGateConfig{ZhMode: types.DeciderZhModeForce})
	if reason := force.bypassReason(req); reason != "" {
		t.Fatalf("zh_mode=force bypassReason() = %q, want empty", reason)
	}
	if force.needsTranslation(req) {
		t.Fatal("zh_mode=force must not translate")
	}

	translate := newGate(&config.MCTSGateConfig{ZhMode: types.DeciderZhModeTranslate})
	if reason := translate.bypassReason(req); reason != "" {
		t.Fatalf("zh_mode=translate bypassReason() = %q, want empty", reason)
	}
	if !translate.needsTranslation(req) {
		t.Fatal("zh_mode=translate must translate Chinese input")
	}
	if translate.needsTranslation(types.DeciderRequest{Query: "supply chain finance", Lang: "en"}) {
		t.Fatal("zh_mode=translate must not translate English input")
	}
}

func TestGateTranslationThresholdAndLangTag(t *testing.T) {
	translate := newGate(&config.MCTSGateConfig{ZhMode: types.DeciderZhModeTranslate})

	// Exactly at the threshold is not Chinese (ratio must exceed 0.20).
	atThreshold := types.DeciderRequest{Query: "abcd 世", Candidate: ""}
	if got := cjkRatio(atThreshold.Query); got != 0.2 {
		t.Fatalf("cjkRatio = %v, want exactly 0.2", got)
	}
	if translate.needsTranslation(atThreshold) {
		t.Fatal("ratio == threshold must not trigger translation")
	}

	above := types.DeciderRequest{Query: "abcd 世界", Candidate: ""}
	if !translate.needsTranslation(above) {
		t.Fatal("ratio > threshold must trigger translation")
	}

	// The upstream language tag wins regardless of character content.
	tagged := types.DeciderRequest{Query: "english text", Lang: "zh"}
	if !translate.needsTranslation(tagged) {
		t.Fatal("lang=zh must trigger translation")
	}

	// gate disabled never translates.
	off := false
	disabled := newGate(&config.MCTSGateConfig{ZhMode: types.DeciderZhModeTranslate, Enabled: &off})
	if disabled.needsTranslation(above) {
		t.Fatal("disabled gate must not translate")
	}
}

func TestGateDirectPass(t *testing.T) {
	g := newGate(&config.MCTSGateConfig{})
	if !g.directPass(0.90) || !g.directPass(0.95) {
		t.Fatal("keep score at/above direct_pass_above must be marked direct pass")
	}
	if g.directPass(0.89) {
		t.Fatal("score below direct_pass_above must not be marked direct pass")
	}

	off := false
	disabled := newGate(&config.MCTSGateConfig{DirectPassEnabled: &off})
	if disabled.directPass(0.99) {
		t.Fatal("direct_pass_enabled=false must disable the shortcut")
	}
}

func TestGateBypassDisabled(t *testing.T) {
	off := false
	g := newGate(&config.MCTSGateConfig{Enabled: &off})
	if reason := g.bypassReason(types.DeciderRequest{Query: "english only"}); reason != "gate_disabled" {
		t.Fatalf("bypassReason() = %q, want gate_disabled", reason)
	}
}

func TestCJKRatio(t *testing.T) {
	if got := cjkRatio("hello world"); got != 0 {
		t.Fatalf("cjkRatio(ascii) = %v, want 0", got)
	}
	if got := cjkRatio("hello 世界"); got <= 0.2 {
		t.Fatalf("cjkRatio(mixed) = %v, want > 0.2", got)
	}
	if got := cjkRatio("   "); got != 0 {
		t.Fatalf("cjkRatio(blank) = %v, want 0", got)
	}
}
