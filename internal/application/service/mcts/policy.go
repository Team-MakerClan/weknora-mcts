package mcts

import (
	"context"
	"math"
	"sort"
	"strings"

	"github.com/Tencent/WeKnora/internal/types"
)

// ActionKind distinguishes the two MCTS actions: attach one candidate edge or
// stop expanding the branch.
type ActionKind int

const (
	ActionAttach ActionKind = iota
	ActionStop
)

// Action is one MCTS action.
type Action struct {
	Kind      ActionKind
	Candidate Candidate
}

// RewardWeights are the documented section 3.2 defaults.
type RewardWeights struct {
	Judge      float64
	Structural float64
	Evidence   float64
	TypePrior  float64
	Redundancy float64
	Degree     float64
}

// DefaultRewardWeights returns 0.55/0.20/0.15/0.10/0.20/0.10.
func DefaultRewardWeights() RewardWeights {
	return RewardWeights{
		Judge:      0.55,
		Structural: 0.20,
		Evidence:   0.15,
		TypePrior:  0.10,
		Redundancy: 0.20,
		Degree:     0.10,
	}
}

// PolicyConfig controls pruning, the type prior and reward shaping.
type PolicyConfig struct {
	Branching               int
	MaxDepth                int
	MaxInferredEdgesPerPage int
	MaxInferredRatio        float64
	Weights                 RewardWeights
}

// ExpandResult is the output of one ExpandActions call.
type ExpandResult struct {
	Actions   []Action
	Generated int // candidates returned by the sources
	Pruned    int // candidates removed by dedupe/pruning/Top-K
	Errors    int // sources that failed (fail-open: skipped)
}

// Policy implements expansion, pruning and reward for the search body.
type Policy struct {
	cfg      PolicyConfig
	facts    FactStore
	kbID     string
	weights  RewardWeights
	pages    map[string]*PageFact
	missing  map[string]bool
	produced map[string]bool
	// inferredOut counts accepted/produced inferred edges per page.
	inferredOut map[string]int
}

// NewPolicy creates a per-run policy. The policy caches page facts and tracks
// the per-page inferred quota for the run.
func NewPolicy(cfg PolicyConfig, facts FactStore, kbID string) *Policy {
	if cfg.Branching <= 0 {
		cfg.Branching = 6
	}
	if cfg.MaxDepth <= 0 {
		cfg.MaxDepth = 3
	}
	if cfg.MaxInferredEdgesPerPage <= 0 {
		cfg.MaxInferredEdgesPerPage = 15
	}
	if cfg.MaxInferredRatio <= 0 {
		cfg.MaxInferredRatio = 0.20
	}
	weights := cfg.Weights
	if weights == (RewardWeights{}) {
		weights = DefaultRewardWeights()
	}
	return &Policy{
		cfg:         cfg,
		facts:       facts,
		kbID:        kbID,
		weights:     weights,
		pages:       map[string]*PageFact{},
		missing:     map[string]bool{},
		produced:    map[string]bool{},
		inferredOut: map[string]int{},
	}
}

// ExpandActions collects, prunes and ranks candidates from every endpoint of
// the state. Only the attach actions are returned; a Stop action is appended
// when the state has no viable candidate so the branch can be evaluated and
// closed.
func (p *Policy) ExpandActions(ctx context.Context, state State, sources []CandidateSource) ExpandResult {
	res := ExpandResult{}
	if state.Depth >= p.cfg.MaxDepth {
		return res
	}

	var collected []Candidate
	for _, endpoint := range state.Endpoints() {
		req := CandidateRequest{
			KnowledgeBaseID: p.kbID,
			AnchorSlug:      state.AnchorSlug,
			EndpointSlug:    endpoint,
			Limit:           p.cfg.Branching,
		}
		for _, source := range sources {
			cands, err := source.Collect(ctx, req)
			if err != nil {
				res.Errors++
				continue
			}
			for _, cand := range cands {
				if cand.SourceSlug == "" || cand.TargetSlug == "" {
					continue
				}
				if cand.RelationType == "" {
					cand.RelationType = "related_to"
				}
				if cand.Direction == "" {
					cand.Direction = "out"
				}
				cand.OriginSlug = endpoint
				collected = append(collected, cand)
			}
		}
	}
	res.Generated = len(collected)
	if len(collected) == 0 {
		res.Actions = stopActions()
		return res
	}

	candidates := p.pruneAndRank(ctx, state, collected)
	res.Pruned = res.Generated - len(candidates)
	for _, cand := range candidates {
		res.Actions = append(res.Actions, Action{Kind: ActionAttach, Candidate: cand})
	}
	if len(res.Actions) == 0 {
		res.Actions = stopActions()
	}
	return res
}

func stopActions() []Action {
	return []Action{{Kind: ActionStop}}
}

// pruneAndRank applies the section 3.4 pipeline: normalization/dedup, hard
// exclusions, degree/ratio caps, type prior, then Top-K per expanded endpoint.
func (p *Policy) pruneAndRank(ctx context.Context, state State, collected []Candidate) []Candidate {
	merged := map[string]Candidate{}
	order := make([]string, 0, len(collected))
	for _, cand := range collected {
		key := cand.Key(p.kbID)
		existing, ok := merged[key]
		if !ok {
			merged[key] = cand
			order = append(order, key)
			continue
		}
		merged[key] = mergeCandidate(existing, cand)
	}
	sort.Strings(order)

	// Load every page referenced by the candidates in one batch.
	slugs := make([]string, 0, len(order)*2)
	for _, key := range order {
		cand := merged[key]
		slugs = append(slugs, cand.SourceSlug, cand.TargetSlug)
	}
	p.loadPages(ctx, slugs)

	kept := make([]Candidate, 0, len(order))
	for _, key := range order {
		cand := merged[key]
		if !p.passHardFilters(state, cand) {
			continue
		}
		kept = append(kept, cand)
	}

	// Top-K per expanded endpoint.
	byOrigin := map[string][]Candidate{}
	for _, cand := range kept {
		byOrigin[cand.OriginSlug] = append(byOrigin[cand.OriginSlug], cand)
	}
	origins := make([]string, 0, len(byOrigin))
	for origin := range byOrigin {
		origins = append(origins, origin)
	}
	sort.Strings(origins)

	out := make([]Candidate, 0, len(kept))
	for _, origin := range origins {
		group := byOrigin[origin]
		sortCandidates(group)
		if len(group) > p.cfg.Branching {
			group = group[:p.cfg.Branching]
		}
		out = append(out, group...)
	}
	sortCandidates(out)
	return out
}

// passHardFilters covers steps 1-4 of the pruning pipeline.
func (p *Policy) passHardFilters(state State, cand Candidate) bool {
	if cand.SourceSlug == cand.TargetSlug {
		return false
	}
	key := cand.Key(p.kbID)
	if state.VisitedKey[key] {
		return false
	}
	src := p.page(cand.SourceSlug)
	dst := p.page(cand.TargetSlug)
	if p.facts != nil && (src == nil || dst == nil) {
		// With a real fact store a missing page cannot be linked.
		return false
	}
	if src != nil && dst != nil {
		if src.Archived() || dst.Archived() {
			return false
		}
		if !allowedTypePair(src.PageType, dst.PageType, cand.Source) {
			return false
		}
		if hasExistingEdge(src, dst) {
			return false
		}
	}
	if !p.withinDegree(cand.SourceSlug) {
		return false
	}
	return true
}

// withinDegree enforces the per-page inferred out-edge cap and the inferred
// ratio. The ratio only applies when the page already has out-edges.
func (p *Policy) withinDegree(slug string) bool {
	if p.inferredOut[slug] >= p.cfg.MaxInferredEdgesPerPage {
		return false
	}
	src := p.page(slug)
	if src == nil || len(src.OutLinks) == 0 {
		return true
	}
	proposed := p.inferredOut[slug] + 1
	total := len(src.OutLinks) + proposed
	return float64(proposed) <= p.cfg.MaxInferredRatio*float64(total)
}

// allowTypePair reports whether the page-type combination is permitted.
func allowedTypePair(srcType, dstType, source string) bool {
	if srcType == types.WikiPageTypeIndex || dstType == types.WikiPageTypeIndex {
		return false
	}
	if dstType == types.WikiPageTypeSummary {
		// Only the orphan source may point at a document summary.
		return source == SourceLintOrphan
	}
	if srcType == types.WikiPageTypeSummary {
		return true
	}
	switch srcType {
	case types.WikiPageTypeEntity, types.WikiPageTypeConcept:
		return dstType == types.WikiPageTypeEntity || dstType == types.WikiPageTypeConcept
	case types.WikiPageTypeComparison, types.WikiPageTypeSynthesis:
		return true
	case "":
		return true
	default:
		return true
	}
}

// typePrior scores how natural the relation type is for the page types.
func typePrior(srcType, dstType string) float64 {
	switch {
	case srcType == types.WikiPageTypeEntity && dstType == types.WikiPageTypeEntity:
		return 1.0
	case srcType == types.WikiPageTypeEntity && dstType == types.WikiPageTypeConcept:
		return 0.8
	case srcType == types.WikiPageTypeConcept && dstType == types.WikiPageTypeEntity:
		return 0.8
	case srcType == types.WikiPageTypeConcept && dstType == types.WikiPageTypeConcept:
		return 0.7
	case srcType == types.WikiPageTypeSummary || dstType == types.WikiPageTypeSummary:
		return 0.6
	default:
		return 0.5
	}
}

// Reward computes the backpropagated edge reward (section 3.2).
func (p *Policy) Reward(ctx context.Context, state State, cand Candidate, score float64) float64 {
	src := p.page(cand.SourceSlug)
	dst := p.page(cand.TargetSlug)
	structural := p.structuralGain(src, dst)
	evidence := evidenceStrength(cand.Evidence)
	prior := 0.5
	if src != nil && dst != nil {
		prior = typePrior(src.PageType, dst.PageType)
	}
	redundancy := 0.0
	if state.VisitedKey[cand.Key(p.kbID)] || (src != nil && dst != nil && hasExistingEdge(src, dst)) {
		redundancy = 1
	}
	degree := 0.0
	if p.inferredOut[cand.SourceSlug] >= p.cfg.MaxInferredEdgesPerPage {
		degree = 1
	}
	reward := p.weights.Judge*clamp01(score) +
		p.weights.Structural*structural +
		p.weights.Evidence*evidence +
		p.weights.TypePrior*prior -
		p.weights.Redundancy*redundancy -
		p.weights.Degree*degree
	return clamp01(reward)
}

// structuralGain quantifies whether the edge removes an orphan or joins two
// previously disconnected neighbourhoods.
func (p *Policy) structuralGain(src, dst *PageFact) float64 {
	if src == nil || dst == nil {
		return 0
	}
	gain := 0.0
	if isOrphan(src) {
		gain += 1.0
	}
	if isOrphan(dst) {
		gain += 0.8
	}
	if gain == 0 && !hasExistingEdge(src, dst) && !shareNeighbor(src, dst) {
		gain = 0.6
	}
	return math.Min(gain, 1.0)
}

func isOrphan(page *PageFact) bool {
	return page != nil && len(page.InLinks) == 0 && page.PageType != types.WikiPageTypeIndex
}

func shareNeighbor(a, b *PageFact) bool {
	neighbors := map[string]bool{}
	for _, slug := range append(append([]string{}, a.OutLinks...), a.InLinks...) {
		neighbors[slug] = true
	}
	for _, slug := range append(append([]string{}, b.OutLinks...), b.InLinks...) {
		if neighbors[slug] {
			return true
		}
	}
	return false
}

func hasExistingEdge(src, dst *PageFact) bool {
	return containsString(src.OutLinks, dst.Slug) ||
		containsString(dst.OutLinks, src.Slug) ||
		containsString(src.InLinks, dst.Slug) ||
		containsString(dst.InLinks, src.Slug)
}

// ObserveProduced records an edge admitted to the run output and consumes one
// slot of the source page's inferred quota.
func (p *Policy) ObserveProduced(cand Candidate) {
	key := cand.Key(p.kbID)
	if p.produced[key] {
		return
	}
	p.produced[key] = true
	p.inferredOut[cand.SourceSlug]++
}

// CanAdmitOutput reports whether one more produced edge fits the quota.
func (p *Policy) CanAdmitOutput(cand Candidate) bool {
	if p.produced[cand.Key(p.kbID)] {
		return false
	}
	return p.withinDegree(cand.SourceSlug)
}

// page returns the cached page fact, loading it on demand.
func (p *Policy) page(slug string) *PageFact {
	if page, ok := p.pages[slug]; ok {
		return page
	}
	return nil
}

func (p *Policy) loadPages(ctx context.Context, slugs []string) {
	wanted := make([]string, 0, len(slugs))
	seen := map[string]bool{}
	for _, slug := range slugs {
		if slug == "" || seen[slug] {
			continue
		}
		if _, ok := p.pages[slug]; ok {
			continue
		}
		if p.missing[slug] {
			continue
		}
		seen[slug] = true
		wanted = append(wanted, slug)
	}
	if len(wanted) == 0 || p.facts == nil {
		return
	}
	sort.Strings(wanted)
	pages, err := p.facts.Pages(ctx, p.kbID, wanted)
	if err != nil {
		return
	}
	for _, page := range pages {
		if page != nil {
			p.pages[page.Slug] = page
		}
	}
	for _, slug := range wanted {
		if _, ok := p.pages[slug]; !ok {
			p.missing[slug] = true
		}
	}
}

// mergeCandidate folds two candidates for the same edge. The higher prior wins;
// evidence is unioned so the judge sees every signal that proposed the edge.
func mergeCandidate(a, b Candidate) Candidate {
	winner := a
	if b.Prior > a.Prior || (b.Prior == a.Prior && len(b.Evidence) > len(a.Evidence)) {
		winner = b
	}
	winner.Evidence = mergeEvidence(a.Evidence, b.Evidence)
	return winner
}

func mergeEvidence(a, b []types.Evidence) []types.Evidence {
	seen := map[string]bool{}
	out := make([]types.Evidence, 0, len(a)+len(b))
	for _, list := range [][]types.Evidence{a, b} {
		for _, ev := range list {
			key := ev.Kind + "|" + ev.RefID + "|" + ev.Text
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, ev)
		}
	}
	return out
}

func sortCandidates(cands []Candidate) {
	sort.SliceStable(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		if a.Prior != b.Prior {
			return a.Prior > b.Prior
		}
		if len(a.Evidence) != len(b.Evidence) {
			return len(a.Evidence) > len(b.Evidence)
		}
		if a.Source != b.Source {
			return a.Source < b.Source
		}
		return a.SourceSlug+"|"+a.TargetSlug < b.SourceSlug+"|"+b.TargetSlug
	})
}

func evidenceStrength(evidence []types.Evidence) float64 {
	if len(evidence) == 0 {
		return 0
	}
	kinds := map[string]bool{}
	for _, ev := range evidence {
		kinds[ev.Kind] = true
	}
	count := math.Min(1, float64(len(evidence))/3)
	diversity := math.Min(1, float64(len(kinds))/2)
	return 0.6*count + 0.4*diversity
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if strings.EqualFold(value, target) {
			return true
		}
	}
	return false
}

func clamp01(value float64) float64 {
	if value < 0 {
		return 0
	}
	if value > 1 {
		return 1
	}
	return value
}
