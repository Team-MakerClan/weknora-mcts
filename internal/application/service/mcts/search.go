package mcts

import (
	"context"
	"fmt"
	"math"
	"math/rand"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/types"
)

// Default search constants (section 3.2/3.5 of the design doc).
const (
	DefaultUCTExploration  = 1.2
	DefaultTopN            = 50
	DefaultGateBatchStates = 256
	DefaultSeed            = int64(42)
)

// GateScorer is the coarse gate port. decider.Manager satisfies it as-is; the
// search never imports the decider package.
type GateScorer interface {
	ScoreBatch(ctx context.Context, reqs []types.DeciderRequest) ([]types.DeciderScore, error)
}

// JudgeRequest is one edge sent to the high-value judge.
type JudgeRequest struct {
	ID              string
	KnowledgeBaseID string
	AnchorSlug      string
	SourceSlug      string
	SourceTitle     string
	TargetSlug      string
	TargetTitle     string
	TargetSummary   string
	RelationType    string
	Evidence        []types.Evidence
	GateScore       float64
	Band            string
	Prior           float64
}

// JudgeResult is the structured verdict of the LLM judge.
type JudgeResult struct {
	ID         string
	Label      string // support | neutral | reject
	Confidence float64
	Reason     string
}

// JudgeScorer is the high-value judge port. It is implemented later by the
// inference service; tests use a deterministic fake.
type JudgeScorer interface {
	ScoreEdges(ctx context.Context, reqs []JudgeRequest) ([]JudgeResult, error)
}

// Config is the search-body configuration. It is deliberately free of
// persistence and transport concerns.
type Config struct {
	KnowledgeBaseID string
	// TenantID scopes the translation cache key. It is not used for graph
	// identity; zero simply keeps the cache un-scoped for tests.
	TenantID       uint64
	MaxDepth       int
	Branching      int
	UCTExploration float64
	TopN           int

	GateEnabled       bool
	DirectPassEnabled bool
	DirectPassAbove   float64
	GateBatchStates   int

	JudgeBatchSize int

	Budget BudgetConfig
	Policy PolicyConfig
	Seed   int64
}

// DefaultConfig returns the documented defaults.
func DefaultConfig(kbID string) Config {
	return Config{
		KnowledgeBaseID:   kbID,
		MaxDepth:          3,
		Branching:         6,
		UCTExploration:    DefaultUCTExploration,
		TopN:              DefaultTopN,
		GateEnabled:       true,
		DirectPassEnabled: true,
		DirectPassAbove:   0.90,
		GateBatchStates:   DefaultGateBatchStates,
		JudgeBatchSize:    8,
		Budget: BudgetConfig{
			MaxGateCalls:  200,
			MaxJudgeCalls: 3,
			MaxJudgeEdges: 24,
			MaxCandidates: 500,
			MaxWallClock:  20 * time.Second,
		},
		Policy: PolicyConfig{
			Branching:               6,
			MaxDepth:                3,
			MaxInferredEdgesPerPage: 15,
			MaxInferredRatio:        0.20,
			Weights:                 DefaultRewardWeights(),
		},
		Seed: DefaultSeed,
	}
}

// ConfigFromMCTS maps the repository config block onto the search config.
func ConfigFromMCTS(kbID string, cfg *config.MCTSConfig) Config {
	out := DefaultConfig(kbID)
	if cfg == nil {
		return out
	}
	out.MaxDepth = cfg.MaxDepthOr()
	out.Branching = cfg.BranchingOr()
	out.GateEnabled = cfg.Gate.EnabledOrDefault()
	out.DirectPassEnabled = cfg.Gate.DirectPassEnabledOrDefault()
	out.DirectPassAbove = cfg.Gate.DirectPassAboveOr()
	out.Budget.MaxGateCalls = cfg.Gate.MaxCallsPerRunOr()
	out.Budget.MaxJudgeCalls = cfg.Judge.MaxCallsPerRunOr()
	out.Budget.MaxJudgeEdges = cfg.Judge.MaxEdgesOr()
	out.Budget.MaxCandidates = cfg.MaxCandidatesOr()
	out.Budget.MaxWallClock = time.Duration(cfg.BudgetSecondsOr()) * time.Second
	out.JudgeBatchSize = cfg.Judge.BatchSizeOr()
	out.Policy = PolicyConfig{
		Branching:               out.Branching,
		MaxDepth:                out.MaxDepth,
		MaxInferredEdgesPerPage: cfg.MaxInferredEdgesPerPageOr(),
		MaxInferredRatio:        cfg.MaxInferredRatioOr(),
		Weights:                 DefaultRewardWeights(),
	}
	return out
}

// Stats is the run-level observability surface. Budgets are counted in model
// calls; the stop reason is always populated.
type Stats struct {
	// RunID groups every judge call of this run so the decider can accumulate
	// its run-level quota.
	RunID                string
	Anchor               string
	Iterations           int
	Expansions           int
	Nodes                int
	MaxDepthReached      int
	CandidatesGenerated  int
	CandidatesPruned     int
	SourceErrors         int
	LeafEvaluations      int
	GateCalls            int
	GateBatches          int
	GateDropped          int
	GateBypassed         int
	GateErrors           int
	JudgeCalls           int
	JudgeEdges           int
	JudgeBudgetExhausted bool
	// JudgeFailed counts candidates whose judge or audit call failed. They are
	// not dropped anymore: FailedCandidates carries them to the write layer,
	// which records them as audit_status=pending instead of losing them.
	JudgeFailed      int
	FailedCandidates []types.EdgeHypothesis
	DirectPasses     int
	ProxyValues      int
	EdgesProduced    int
	StopReason       string
	Duration         time.Duration
}

// evaluatedEdge is one scored candidate edge.
type evaluatedEdge struct {
	Candidate   Candidate
	GateScore   float64
	Score       float64
	JudgeSource string
	JudgeReason string
	Writable    bool
	Proxy       bool
}

// Search is one MCTS run for one anchor.
type Search struct {
	cfg     Config
	facts   FactStore
	sources []CandidateSource
	gate    GateScorer
	judge   JudgeScorer
	// leafScorer, when set, replaces the inline gate/judge path with the
	// decider adapter (see NewDeciderSearch).
	leafScorer LeafScorer
	// runID is attached to every judge call of this run.
	runID string

	budget *Budget
	policy *Policy
	rand   *rand.Rand
	stats  Stats

	// evaluated dedupes scored edges across the whole tree.
	evaluated map[string]*evaluatedEdge
	// scored includes dropped candidates too, so they are never re-gated.
	scored map[string]bool
}

// NewSearch builds a search. facts may be nil when the supplied candidate
// sources do not need page facts (tests).
func NewSearch(
	cfg Config, facts FactStore, sources []CandidateSource, gate GateScorer, judge JudgeScorer,
) *Search {
	if cfg.MaxDepth <= 0 {
		cfg.MaxDepth = DefaultConfig(cfg.KnowledgeBaseID).MaxDepth
	}
	if cfg.Branching <= 0 {
		cfg.Branching = DefaultConfig(cfg.KnowledgeBaseID).Branching
	}
	if cfg.UCTExploration <= 0 {
		cfg.UCTExploration = DefaultUCTExploration
	}
	if cfg.GateBatchStates <= 0 {
		cfg.GateBatchStates = DefaultGateBatchStates
	}
	if cfg.JudgeBatchSize <= 0 {
		cfg.JudgeBatchSize = 8
	}
	if cfg.TopN <= 0 {
		cfg.TopN = DefaultTopN
	}
	if cfg.Policy.Branching <= 0 {
		cfg.Policy.Branching = cfg.Branching
	}
	if cfg.Policy.MaxDepth <= 0 {
		cfg.Policy.MaxDepth = cfg.MaxDepth
	}
	return &Search{
		cfg:       cfg,
		facts:     facts,
		sources:   sources,
		gate:      gate,
		judge:     judge,
		rand:      rand.New(rand.NewSource(cfg.Seed)),
		evaluated: map[string]*evaluatedEdge{},
		scored:    map[string]bool{},
	}
}

// NewDeciderSearch wires the decider gate and judge through the leaf-scoring
// adapter. It is the production entry point; NewSearch keeps the pluggable
// GateScorer/JudgeScorer path used by tests and by future judges.
func NewDeciderSearch(
	cfg Config, facts FactStore, sources []CandidateSource, gate GateScorer, judge JudgePort,
) *Search {
	search := NewSearch(cfg, facts, sources, gate, nil)
	search.leafScorer = NewDeciderLeafScorer(gate, judge, search.cfg.GateBatchStates)
	return search
}

// WithLeafScorer replaces the leaf scorer, e.g. with a test double.
func (s *Search) WithLeafScorer(scorer LeafScorer) *Search {
	s.leafScorer = scorer
	return s
}

// Run executes the search with a generated run id.
func (s *Search) Run(ctx context.Context, anchor string) ([]types.EdgeHypothesis, Stats) {
	return s.RunWithID(ctx, "", anchor)
}

// RunWithID executes the search and returns at most TopN writable edge
// hypotheses plus run statistics. runID is propagated to every judge call so
// the decider accumulates its run-level quota; an empty id is generated when a
// leaf scorer is wired. It never mutates external state.
func (s *Search) RunWithID(ctx context.Context, runID, anchor string) ([]types.EdgeHypothesis, Stats) {
	started := time.Now()
	s.runID = runID
	if s.runID == "" && s.leafScorer != nil {
		s.runID = newRunID(s.cfg.KnowledgeBaseID, anchor)
	}
	s.stats = Stats{RunID: s.runID, Anchor: anchor}
	s.evaluated = map[string]*evaluatedEdge{}
	s.scored = map[string]bool{}
	s.budget = NewBudget(s.cfg.Budget, nil)
	s.policy = NewPolicy(s.cfg.Policy, s.facts, s.cfg.KnowledgeBaseID)

	root := &Node{State: NewState(anchor)}
	for {
		if err := ctx.Err(); err != nil {
			s.budget.Stop(StopContextCanceled)
			break
		}
		if !s.budget.OK() {
			break
		}
		if !s.hasExpandable(root) {
			if s.stats.CandidatesGenerated == 0 {
				s.budget.Stop(StopNoCandidates)
			} else {
				s.budget.Stop(StopTreeExhausted)
			}
			break
		}
		leaf := s.selectNode(ctx, root)
		if leaf == nil {
			s.budget.Stop(StopTreeExhausted)
			break
		}
		if len(leaf.Untried) == 0 {
			s.budget.Stop(StopTreeExhausted)
			break
		}
		action := leaf.Untried[0]
		leaf.Untried = leaf.Untried[1:]
		s.stats.Iterations++

		if action.Kind == ActionStop {
			leaf.Terminal = true
			leaf.Backpropagate(leaf.BaseValue)
			continue
		}
		child := s.expandNode(leaf, action)
		value := s.simulate(ctx, child)
		child.BaseValue = value
		child.Backpropagate(value)
	}

	if ctx.Err() != nil {
		s.budget.Stop(StopContextCanceled)
	}
	if s.budget.Reason() == "" {
		s.budget.Stop(StopCompleted)
	}
	s.stats.StopReason = s.budget.Reason()
	s.stats.GateCalls = s.budget.GateCalls
	s.stats.JudgeCalls = s.budget.JudgeCalls
	s.stats.JudgeEdges = s.budget.JudgeEdges
	s.stats.Duration = time.Since(started)

	edges := s.bestEdges()
	s.stats.EdgesProduced = len(edges)
	return edges, s.stats
}

// selectNode walks the tree by UCT until it finds a node with an untried
// action. Nodes whose subtrees can no longer be expanded are skipped, which
// keeps the loop terminating once every branch is closed.
func (s *Search) selectNode(ctx context.Context, root *Node) *Node {
	node := root
	for {
		if ctx.Err() != nil {
			return nil
		}
		if node.State.Depth >= s.cfg.MaxDepth {
			return nil
		}
		if !node.ActionsGenerated {
			s.generateActions(ctx, node)
		}
		if len(node.Untried) > 0 {
			return node
		}
		if len(node.Children) == 0 {
			return nil
		}
		var best *Node
		bestScore := math.Inf(-1)
		for _, child := range node.Children {
			if !s.hasExpandable(child) {
				continue
			}
			score := child.UCT(s.cfg.UCTExploration)
			if score > bestScore || (score == bestScore && (best == nil || s.rand.Intn(2) == 0)) {
				best = child
				bestScore = score
			}
		}
		if best == nil {
			return nil
		}
		node = best
	}
}

// generateActions lazily expands a node and meters candidate generation.
func (s *Search) generateActions(ctx context.Context, node *Node) {
	node.ActionsGenerated = true
	res := s.policy.ExpandActions(ctx, node.State, s.sources)
	s.stats.CandidatesGenerated += res.Generated
	s.stats.CandidatesPruned += res.Pruned
	s.stats.SourceErrors += res.Errors

	attach := make([]Action, 0, len(res.Actions))
	stop := false
	for _, action := range res.Actions {
		if action.Kind == ActionStop {
			stop = true
			continue
		}
		attach = append(attach, action)
	}
	allowed := s.budget.ReserveCandidates(len(attach))
	if allowed < len(attach) {
		attach = attach[:allowed]
	}
	if len(attach) == 0 && !stop {
		stop = true
	}
	node.Untried = append(node.Untried, attach...)
	if stop {
		node.Untried = append(node.Untried, Action{Kind: ActionStop})
	}
}

// hasExpandable reports whether any node in the subtree can still be expanded.
func (s *Search) hasExpandable(node *Node) bool {
	if node == nil || node.Terminal {
		return false
	}
	if node.State.Depth >= s.cfg.MaxDepth {
		return false
	}
	if !node.ActionsGenerated {
		return true
	}
	if len(node.Untried) > 0 {
		return true
	}
	for _, child := range node.Children {
		if s.hasExpandable(child) {
			return true
		}
	}
	return false
}

// expandNode attaches one edge and creates the child node.
func (s *Search) expandNode(parent *Node, action Action) *Node {
	cand := action.Candidate
	edge := VirtualEdge{
		SourceSlug:   cand.SourceSlug,
		TargetSlug:   cand.TargetSlug,
		RelationType: cand.RelationType,
		Direction:    cand.Direction,
		Source:       cand.Source,
		Prior:        cand.Prior,
	}
	state := parent.State.Attach(edge, cand.Key(s.cfg.KnowledgeBaseID))
	child := &Node{State: state, Parent: parent, Action: action}
	parent.Children = append(parent.Children, child)
	s.stats.Expansions++
	s.stats.Nodes++
	if state.Depth > s.stats.MaxDepthReached {
		s.stats.MaxDepthReached = state.Depth
	}
	return child
}

// simulate scores the expanded edge plus the next greedy layer (r=1). The
// coarse gate drops weak candidates, high keep scores may pass directly, and
// the rest go to the judge. Judge budget exhaustion produces proxy values that
// never become writable edges.
func (s *Search) simulate(ctx context.Context, node *Node) float64 {
	if ctx.Err() != nil {
		return 0
	}
	if !node.ActionsGenerated {
		s.generateActions(ctx, node)
	}
	s.policy.loadPages(ctx, []string{node.State.AnchorSlug})

	// Edges already scored anywhere in the tree are reused rather than sent to
	// the models again; the expanded edge is usually scored by its parent's
	// simulation.
	base := 0.0
	if node.Action.Kind == ActionAttach {
		if edge, ok := s.evaluated[node.Action.Candidate.Key(s.cfg.KnowledgeBaseID)]; ok {
			base = s.policy.Reward(ctx, node.State, edge.Candidate, edge.Score)
		}
	}
	leaf := make([]Candidate, 0, len(node.Untried)+1)
	for _, cand := range s.leafCandidates(node) {
		if s.scored[cand.Key(s.cfg.KnowledgeBaseID)] {
			continue
		}
		leaf = append(leaf, cand)
	}
	if len(leaf) == 0 {
		return base
	}
	s.stats.LeafEvaluations++
	if s.leafScorer != nil {
		return s.simulateWithLeafScorer(ctx, node, leaf, base)
	}

	direct := make([]evaluatedEdge, 0, len(leaf))
	pending := make([]pendingEdge, 0, len(leaf))

	gateScores := s.scoreGate(ctx, leaf, node.State.AnchorSlug)
	for _, cand := range leaf {
		key := cand.Key(s.cfg.KnowledgeBaseID)
		score, ok := gateScores[key]
		gateScore := 0.0
		band := types.GateBandBypass
		if ok {
			gateScore = score.Score
			band = score.Band
			if score.Band == types.GateBandBypass || score.Degraded {
				s.stats.GateBypassed++
			}
		} else if s.gateActive() {
			s.stats.GateBypassed++
		}
		switch {
		case band == types.GateBandDrop:
			s.stats.GateDropped++
			s.scored[key] = true
			continue
		case ok && scoreIsDirectPass(score, s.cfg):
			s.stats.DirectPasses++
			direct = append(direct, evaluatedEdge{
				Candidate:   cand,
				GateScore:   gateScore,
				Score:       gateScore,
				JudgeSource: types.JudgeSourceGateDirect,
				Writable:    true,
			})
		default:
			pending = append(pending, pendingEdge{cand: cand, gateScore: gateScore, band: band})
		}
	}

	judged := s.scoreJudge(ctx, pending)
	all := append(direct, judged...)

	best := base
	for _, edge := range all {
		s.record(edge)
		reward := s.policy.Reward(ctx, node.State, edge.Candidate, edge.Score)
		if reward > best {
			best = reward
		}
	}
	return best
}

type pendingEdge struct {
	cand      Candidate
	gateScore float64
	band      string
}

// simulateWithLeafScorer delegates the whole leaf to the configured scorer
// (normally the decider adapter), then records its verdicts. The decider owns
// the judge quota; this side only meters gate states and observes the outcome.
func (s *Search) simulateWithLeafScorer(ctx context.Context, node *Node, leaf []Candidate, base float64) float64 {
	if !s.budget.CanGate(len(leaf)) {
		s.budget.Stop(StopGateBudget)
		return s.recordProxies(ctx, node.State, leaf, base)
	}

	inputs := make([]LeafInput, 0, len(leaf))
	for _, cand := range leaf {
		req := s.gateRequest(cand, node.State.AnchorSlug)
		inputs = append(inputs, LeafInput{
			ID:              req.ID,
			Candidate:       cand,
			Query:           req.Query,
			CandidateText:   req.Candidate,
			KnowledgeBaseID: s.cfg.KnowledgeBaseID,
		})
	}
	result := s.leafScorer.ScoreLeaf(ctx, s.runID, inputs)

	s.budget.ConsumeGate(result.GateCalls)
	s.budget.JudgeCalls += result.JudgeCalls
	s.budget.JudgeEdges += result.JudgeEdges
	s.stats.GateBatches += result.GateBatches
	s.stats.GateErrors += result.GateErrors
	s.stats.GateBypassed += result.GateBypassed

	best := base
	for _, score := range result.Scores {
		key := score.Candidate.Key(s.cfg.KnowledgeBaseID)
		if score.Dropped {
			s.stats.GateDropped++
			s.scored[key] = true
			continue
		}
		if score.Failed {
			// A failed judge/audit call is never written and never drives the
			// tree, but it is reported upward so the write layer can keep it as
			// audit_status=pending for a later retry instead of losing it.
			s.stats.JudgeFailed++
			s.stats.FailedCandidates = append(s.stats.FailedCandidates, types.EdgeHypothesis{
				SourceSlug:   score.Candidate.SourceSlug,
				TargetSlug:   score.Candidate.TargetSlug,
				RelationType: score.Candidate.RelationType,
				Direction:    score.Candidate.Direction,
				Evidence:     score.Candidate.Evidence,
				GateScore:    score.GateScore,
				Source:       score.Candidate.Source,
			})
			s.scored[key] = true
			continue
		}
		edge := evaluatedEdge{
			Candidate:   score.Candidate,
			GateScore:   score.GateScore,
			Score:       score.Score,
			JudgeSource: score.JudgeSource,
			JudgeReason: score.JudgeReason,
			Writable:    score.Writable,
			Proxy:       score.Proxy,
		}
		if score.Proxy {
			s.stats.ProxyValues++
			s.stats.JudgeBudgetExhausted = true
		}
		if score.JudgeSource == types.JudgeSourceGateDirect {
			s.stats.DirectPasses++
		}
		s.record(edge)
		if reward := s.policy.Reward(ctx, node.State, edge.Candidate, edge.Score); reward > best {
			best = reward
		}
	}

	// Defensive: a scorer that returns fewer scores than inputs would leave
	// those candidates re-scored forever.
	for i := len(result.Scores); i < len(leaf); i++ {
		cand := leaf[i]
		edge := evaluatedEdge{
			Candidate: cand,
			Score:     proxyValue(0, cand.Prior),
			Proxy:     true,
		}
		s.stats.ProxyValues++
		s.stats.JudgeBudgetExhausted = true
		s.record(edge)
		if reward := s.policy.Reward(ctx, node.State, cand, edge.Score); reward > best {
			best = reward
		}
	}
	return best
}

// recordProxies marks every candidate of a leaf as a non-writable proxy value.
// It is used when the gate budget is already spent and no model call is made.
func (s *Search) recordProxies(ctx context.Context, state State, leaf []Candidate, base float64) float64 {
	best := base
	for _, cand := range leaf {
		edge := evaluatedEdge{
			Candidate: cand,
			Score:     proxyValue(0, cand.Prior),
			Proxy:     true,
		}
		s.stats.ProxyValues++
		s.record(edge)
		if reward := s.policy.Reward(ctx, state, cand, edge.Score); reward > best {
			best = reward
		}
	}
	return best
}

func (s *Search) gateActive() bool {
	return s.cfg.GateEnabled && s.gate != nil
}

func scoreIsDirectPass(score types.DeciderScore, cfg Config) bool {
	if !cfg.DirectPassEnabled || !score.DirectPass {
		return false
	}
	return score.Score >= cfg.DirectPassAbove
}

// scoreGate sends the leaf candidates to the coarse gate in model-sized
// batches. Any failure degrades to bypass: candidates still reach the judge.
func (s *Search) scoreGate(ctx context.Context, leaf []Candidate, anchorSlug string) map[string]types.DeciderScore {
	out := map[string]types.DeciderScore{}
	if !s.gateActive() {
		return out
	}
	for start := 0; start < len(leaf); start += s.cfg.GateBatchStates {
		end := start + s.cfg.GateBatchStates
		if end > len(leaf) {
			end = len(leaf)
		}
		batch := leaf[start:end]
		reqs := make([]types.DeciderRequest, 0, len(batch))
		for _, cand := range batch {
			reqs = append(reqs, s.gateRequest(cand, anchorSlug))
		}
		if !s.budget.CanGate(len(reqs)) {
			s.budget.Stop(StopGateBudget)
			continue
		}
		scores, err := s.gate.ScoreBatch(ctx, reqs)
		s.stats.GateBatches++
		s.budget.ConsumeGate(len(reqs))
		if err != nil {
			s.stats.GateErrors++
			continue
		}
		for _, score := range scores {
			out[score.ID] = score
		}
	}
	return out
}

// gateRequest builds the pointwise state (anchor + candidate + evidence).
func (s *Search) gateRequest(cand Candidate, anchorSlug string) types.DeciderRequest {
	dst := s.policy.page(cand.TargetSlug)
	anchor := s.policy.page(anchorSlug)
	query := strings.TrimSpace(anchorText(anchor, anchorSlug))
	candidate := strings.TrimSpace(candidateText(dst, cand))
	return types.DeciderRequest{
		ID:              cand.Key(s.cfg.KnowledgeBaseID),
		Query:           truncateRunes(query, 400),
		Candidate:       truncateRunes(candidate, 1200),
		RelationType:    cand.RelationType,
		TenantID:        s.cfg.TenantID,
		KnowledgeBaseID: s.cfg.KnowledgeBaseID,
	}
}

func anchorText(page *PageFact, fallbackSlug string) string {
	if page == nil {
		return fallbackSlug
	}
	return page.TitleOrSlug() + "\n" + page.Summary
}

func candidateText(page *PageFact, cand Candidate) string {
	var b strings.Builder
	if page != nil {
		b.WriteString(page.TitleOrSlug())
		b.WriteString("\n")
		b.WriteString(page.Summary)
	} else {
		b.WriteString(cand.TargetSlug)
	}
	count := 0
	for _, ev := range cand.Evidence {
		if count >= 2 {
			break
		}
		b.WriteString("\n")
		b.WriteString(truncateRunes(ev.Text, 300))
		count++
	}
	return b.String()
}

// scoreJudge runs the pending candidates through the judge within budget.
// Everything not judged becomes a proxy edge with no write permission.
func (s *Search) scoreJudge(ctx context.Context, pending []pendingEdge) []evaluatedEdge {
	out := make([]evaluatedEdge, 0, len(pending))
	if len(pending) == 0 {
		return out
	}
	sort.SliceStable(pending, func(i, j int) bool {
		a, b := pending[i], pending[j]
		rankA, rankB := bandRank(a.band), bandRank(b.band)
		if rankA != rankB {
			return rankA < rankB
		}
		if a.gateScore != b.gateScore {
			return a.gateScore > b.gateScore
		}
		return a.cand.Key(s.cfg.KnowledgeBaseID) < b.cand.Key(s.cfg.KnowledgeBaseID)
	})

	batchSize := s.cfg.JudgeBatchSize
	if batchSize <= 0 {
		batchSize = 8
	}
	index := 0
	for index < len(pending) {
		end := index + batchSize
		if end > len(pending) {
			end = len(pending)
		}
		batch := pending[index:end]
		index = end
		if s.judge == nil || !s.budget.CanJudge(len(batch)) {
			s.stats.JudgeBudgetExhausted = true
			for _, item := range batch {
				out = append(out, s.proxyEdge(item))
			}
			continue
		}
		reqs := make([]JudgeRequest, 0, len(batch))
		for _, item := range batch {
			reqs = append(reqs, s.judgeRequest(item))
		}
		results, err := s.judge.ScoreEdges(ctx, reqs)
		s.budget.ConsumeJudge(len(reqs))
		if err != nil {
			for _, item := range batch {
				out = append(out, s.proxyEdge(item))
			}
			continue
		}
		byID := make(map[string]JudgeResult, len(results))
		for _, result := range results {
			byID[result.ID] = result
		}
		for _, item := range batch {
			result, ok := byID[item.cand.Key(s.cfg.KnowledgeBaseID)]
			if !ok {
				out = append(out, s.proxyEdge(item))
				continue
			}
			out = append(out, evaluatedEdge{
				Candidate:   item.cand,
				GateScore:   item.gateScore,
				Score:       judgeValue(result),
				JudgeSource: types.JudgeSourceLLM,
				JudgeReason: result.Reason,
				Writable:    true,
			})
		}
	}
	return out
}

func (s *Search) judgeRequest(item pendingEdge) JudgeRequest {
	src := s.policy.page(item.cand.SourceSlug)
	dst := s.policy.page(item.cand.TargetSlug)
	return JudgeRequest{
		ID:              item.cand.Key(s.cfg.KnowledgeBaseID),
		KnowledgeBaseID: s.cfg.KnowledgeBaseID,
		AnchorSlug:      item.cand.OriginSlug,
		SourceSlug:      item.cand.SourceSlug,
		SourceTitle:     pageTitle(src, item.cand.SourceSlug),
		TargetSlug:      item.cand.TargetSlug,
		TargetTitle:     pageTitle(dst, item.cand.TargetSlug),
		TargetSummary:   pageSummary(dst),
		RelationType:    item.cand.RelationType,
		Evidence:        item.cand.Evidence,
		GateScore:       item.gateScore,
		Band:            item.band,
		Prior:           item.cand.Prior,
	}
}

// proxyEdge is the documented 0.6x fallback. It drives UCT but is never
// written back.
func (s *Search) proxyEdge(item pendingEdge) evaluatedEdge {
	base := item.gateScore
	if base <= 0 {
		base = item.cand.Prior
	}
	s.stats.ProxyValues++
	return evaluatedEdge{
		Candidate: item.cand,
		GateScore: item.gateScore,
		Score:     0.6 * clamp01(base),
		Proxy:     true,
	}
}

// record keeps the best evaluation per edge across the run.
func (s *Search) record(edge evaluatedEdge) {
	key := edge.Candidate.Key(s.cfg.KnowledgeBaseID)
	s.scored[key] = true
	existing, ok := s.evaluated[key]
	if !ok {
		copyEdge := edge
		s.evaluated[key] = &copyEdge
		return
	}
	if existing.Writable && !edge.Writable {
		return
	}
	if edge.Writable && !existing.Writable {
		copyEdge := edge
		s.evaluated[key] = &copyEdge
		return
	}
	if edge.Score > existing.Score {
		copyEdge := edge
		s.evaluated[key] = &copyEdge
	}
}

// leafCandidates is the expanded edge plus its unexpanded greedy children.
func (s *Search) leafCandidates(node *Node) []Candidate {
	seen := map[string]bool{}
	out := make([]Candidate, 0, 1+len(node.Untried))
	if node.Action.Kind == ActionAttach {
		cand := node.Action.Candidate
		seen[cand.Key(s.cfg.KnowledgeBaseID)] = true
		out = append(out, cand)
	}
	for _, action := range node.Untried {
		if action.Kind != ActionAttach {
			continue
		}
		cand := action.Candidate
		key := cand.Key(s.cfg.KnowledgeBaseID)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, cand)
	}
	return out
}

// bestEdges converts the best writable evaluations into hypotheses, applying
// the per-page quota before admitting them to the run output.
func (s *Search) bestEdges() []types.EdgeHypothesis {
	edges := make([]*evaluatedEdge, 0, len(s.evaluated))
	for _, edge := range s.evaluated {
		if !edge.Writable || edge.Proxy {
			continue
		}
		edges = append(edges, edge)
	}
	sort.SliceStable(edges, func(i, j int) bool {
		a, b := edges[i], edges[j]
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		return a.Candidate.Key(s.cfg.KnowledgeBaseID) < b.Candidate.Key(s.cfg.KnowledgeBaseID)
	})

	out := make([]types.EdgeHypothesis, 0, len(edges))
	for _, edge := range edges {
		if len(out) >= s.cfg.TopN {
			break
		}
		if !s.policy.CanAdmitOutput(edge.Candidate) {
			continue
		}
		s.policy.ObserveProduced(edge.Candidate)
		out = append(out, types.EdgeHypothesis{
			SourceSlug:   edge.Candidate.SourceSlug,
			TargetSlug:   edge.Candidate.TargetSlug,
			RelationType: edge.Candidate.RelationType,
			Direction:    edge.Candidate.Direction,
			Evidence:     edge.Candidate.Evidence,
			GateScore:    edge.GateScore,
			Score:        edge.Score,
			JudgeSource:  edge.JudgeSource,
			JudgeReason:  edge.JudgeReason,
			NeedsAudit:   edge.JudgeSource == types.JudgeSourceGateDirect,
			Source:       edge.Candidate.Source,
		})
	}
	return out
}

// nodeKey gives selection a deterministic tie-breaker.
func (s *Search) nodeKey(node *Node) string {
	if node == nil {
		return ""
	}
	if node.Action.Kind != ActionAttach {
		return "stop"
	}
	return node.Action.Candidate.Key(s.cfg.KnowledgeBaseID)
}

func bandRank(band string) int {
	switch band {
	case types.GateBandKeep:
		return 0
	case types.GateBandBorderline:
		return 1
	default:
		return 2
	}
}

func judgeValue(result JudgeResult) float64 {
	switch strings.ToLower(strings.TrimSpace(result.Label)) {
	case "reject":
		return 0
	case "neutral":
		return 0.5
	default:
		return clamp01(result.Confidence)
	}
}

func pageTitle(page *PageFact, fallback string) string {
	if page == nil {
		return fallback
	}
	return page.TitleOrSlug()
}

func pageSummary(page *PageFact) string {
	if page == nil {
		return ""
	}
	return page.Summary
}

// String renders a short debug line; useful in tests and logs.
func (s Stats) String() string {
	return fmt.Sprintf("anchor=%s run=%s iters=%d edges=%d gate=%d judge=%d stop=%s",
		s.Anchor, s.RunID, s.Iterations, s.EdgesProduced, s.GateCalls, s.JudgeCalls, s.StopReason)
}

var runSeq atomic.Uint64

// newRunID builds a run identifier that is unique per process invocation so
// concurrent searches never share a judge quota.
func newRunID(kbID, anchor string) string {
	return fmt.Sprintf("mcts:%s:%s:%d:%d", kbID, anchor, time.Now().UnixNano(), runSeq.Add(1))
}
