package tools

import (
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/config"
)

// Scheduler modes and probe policies accepted by wiki_first config.
const (
	WikiFirstModeProbeFirst = "probe_first"
	WikiFirstModeRace       = "race"

	WikiFirstProbeOncePerTurn = "once_per_turn"
	WikiFirstProbeAlways      = "always"
)

// WikiFirstPolicy is the resolved, validated form of config.WikiFirstConfig.
type WikiFirstPolicy struct {
	Enabled           bool
	ProbeOncePerTurn  bool
	Mode              string
	MaxKBs            int
	ProbeLimit        int
	MaxPages          int
	MaxInferredHops   int
	MinStrongHits     int
	CoverageThreshold float64
	IncludeWeakPages  bool
	WikiBudgetRatio   float64
	ProbeTimeout      time.Duration
	ReadTimeout       time.Duration
	DeciderVerify     bool
}

// DefaultWikiFirstPolicy returns the documented defaults. The master switch is
// off; every other value matches section 6.11 of the design doc.
func DefaultWikiFirstPolicy() WikiFirstPolicy {
	return WikiFirstPolicy{
		Enabled:           false,
		ProbeOncePerTurn:  true,
		Mode:              WikiFirstModeProbeFirst,
		MaxKBs:            8,
		ProbeLimit:        10,
		MaxPages:          2,
		MaxInferredHops:   5,
		MinStrongHits:     1,
		CoverageThreshold: 0.6,
		IncludeWeakPages:  true,
		WikiBudgetRatio:   0.5,
		ProbeTimeout:      600 * time.Millisecond,
		ReadTimeout:       800 * time.Millisecond,
	}
}

// WikiFirstPolicyFromConfig overlays the config block on the defaults. Nil
// blocks and zero/negative numbers keep the documented default, so a partial
// config cannot accidentally disable the timeout or the page cap.
func WikiFirstPolicyFromConfig(cfg *config.Config) WikiFirstPolicy {
	policy := DefaultWikiFirstPolicy()
	if cfg == nil || cfg.WikiFirst == nil {
		return policy
	}
	w := cfg.WikiFirst
	policy.Enabled = w.Enabled
	policy.IncludeWeakPages = w.IncludeWeakPagesOrDefault()
	policy.DeciderVerify = w.DeciderVerify
	if strings.EqualFold(strings.TrimSpace(w.ProbePolicy), WikiFirstProbeAlways) {
		policy.ProbeOncePerTurn = false
	}
	// "race" runs the wiki probe and the chunk search concurrently; a strong
	// wiki hit cancels the chunk lane. Unknown values keep the default
	// probe_first.
	if strings.EqualFold(strings.TrimSpace(w.Mode), WikiFirstModeRace) {
		policy.Mode = WikiFirstModeRace
	}
	if w.MaxKBs > 0 {
		policy.MaxKBs = w.MaxKBs
	}
	if w.ProbeLimit > 0 {
		policy.ProbeLimit = w.ProbeLimit
	}
	if w.MaxPages > 0 {
		policy.MaxPages = w.MaxPages
	}
	if w.MaxInferredHops > 0 {
		policy.MaxInferredHops = w.MaxInferredHops
	}
	if w.MinStrongHits > 0 {
		policy.MinStrongHits = w.MinStrongHits
	}
	if w.CoverageThreshold > 0 {
		policy.CoverageThreshold = w.CoverageThreshold
	}
	if w.WikiBudgetRatio > 0 {
		policy.WikiBudgetRatio = w.WikiBudgetRatio
	}
	if w.ProbeTimeoutMS > 0 {
		policy.ProbeTimeout = time.Duration(w.ProbeTimeoutMS) * time.Millisecond
	}
	if w.ReadTimeoutMS > 0 {
		policy.ReadTimeout = time.Duration(w.ReadTimeoutMS) * time.Millisecond
	}
	return policy
}
