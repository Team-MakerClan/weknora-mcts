package decider

import (
	"strings"
	"unicode"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/types"
)

// gate turns a pointwise score into a coarse band and decides when the gate
// must abstain or translate. It never accepts an edge.
type gate struct {
	enabled           bool
	dropBelow         float64
	keepAbove         float64
	zhMode            string
	cjkRatio          float64
	questionType      string
	directPassEnabled bool
	directPassAbove   float64
	// shadow disables the Q9 shortcut: calibration needs an LLM verdict for
	// every candidate, including the ones a direct pass would have skipped.
	shadow bool
}

func newGate(cfg *config.MCTSGateConfig) *gate {
	return &gate{
		enabled:           cfg.EnabledOrDefault(),
		dropBelow:         cfg.DropBelowOr(),
		keepAbove:         cfg.KeepAboveOr(),
		zhMode:            cfg.ZhModeOr(),
		cjkRatio:          cfg.ZhCJKRatioOr(),
		questionType:      cfg.QuestionTypeOr(),
		directPassEnabled: cfg.DirectPassEnabledOrDefault(),
		directPassAbove:   cfg.DirectPassAboveOr(),
		shadow:            cfg.ShadowModeEnabled(),
	}
}

// band maps a 0..1 gate score to drop / borderline / keep. Bands are
// half-open: [0, drop) / [drop, keep) / [keep, 1].
func (g *gate) band(score float64) string {
	switch {
	case score < g.dropBelow:
		return types.GateBandDrop
	case score < g.keepAbove:
		return types.GateBandBorderline
	default:
		return types.GateBandKeep
	}
}

// directPass reports whether a keep-band score qualifies for the judge-phase
// shortcut (Q9). The gate only records the verdict; skipping the LLM judge is
// the judge phase's call.
func (g *gate) directPass(score float64) bool {
	// Shadow mode calibrates the gate; a shortcut would leave that candidate
	// without a comparable LLM verdict.
	return !g.shadow && g.directPassEnabled && score >= g.directPassAbove
}

// needsTranslation reports whether the candidate must be translated into
// English before scoring (zh_mode=translate and Chinese content).
func (g *gate) needsTranslation(req types.DeciderRequest) bool {
	return g.enabled && g.zhMode == types.DeciderZhModeTranslate && g.isChinese(req)
}

// bypassReason returns a non-empty reason when the candidate must not be sent
// to the sidecar. Chinese content bypasses under zh_mode=skip; under translate
// it is handled by needsTranslation, and a failed translation bypasses later.
//
// zh_mode=force sends Chinese anyway (offline evaluation only).
func (g *gate) bypassReason(req types.DeciderRequest) string {
	if !g.enabled {
		return "gate_disabled"
	}
	if g.zhMode == types.DeciderZhModeForce || g.zhMode == types.DeciderZhModeTranslate {
		return ""
	}
	if g.isChinese(req) {
		return "zh_" + g.zhMode
	}
	return ""
}

// isChinese reports whether the candidate is Chinese by upstream tag or by
// CJK share above the configured threshold.
func (g *gate) isChinese(req types.DeciderRequest) bool {
	if strings.EqualFold(strings.TrimSpace(req.Lang), "zh") {
		return true
	}
	return cjkRatio(req.Query+"\n"+req.Candidate) > g.cjkRatio
}

// cjkRatio is the CJK rune share over all non-space runes.
func cjkRatio(s string) float64 {
	total, cjk := 0, 0
	for _, r := range s {
		if unicode.IsSpace(r) {
			continue
		}
		total++
		if unicode.Is(unicode.Han, r) {
			cjk++
		}
	}
	if total == 0 {
		return 0
	}
	return float64(cjk) / float64(total)
}
