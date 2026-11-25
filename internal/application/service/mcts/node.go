package mcts

import (
	"math"
	"sort"
)

// VirtualEdge is an edge that is assumed to hold for the duration of one
// search branch. It only exists in memory and is never persisted.
type VirtualEdge struct {
	SourceSlug   string
	TargetSlug   string
	RelationType string
	Direction    string
	Source       string
	Prior        float64
}

// State is the MCTS state: an anchor plus the set of virtual edges assumed on
// the path from the root. Candidate collection is cached at run level in the
// policy, so the state itself stays immutable and cheap to clone.
type State struct {
	AnchorSlug string
	Edges      []VirtualEdge
	VisitedKey map[string]bool
	Depth      int
}

// NewState creates the root state for one anchor.
func NewState(anchor string) State {
	return State{
		AnchorSlug: anchor,
		VisitedKey: make(map[string]bool),
	}
}

// Endpoints returns the anchor plus every endpoint of the virtual edges, in a
// deterministic order.
func (s State) Endpoints() []string {
	seen := map[string]bool{s.AnchorSlug: true}
	out := []string{s.AnchorSlug}
	for _, e := range s.Edges {
		for _, slug := range []string{e.SourceSlug, e.TargetSlug} {
			if slug == "" || seen[slug] {
				continue
			}
			seen[slug] = true
			out = append(out, slug)
		}
	}
	// Keep the slice deterministic for tests and reproducible runs, with the
	// anchor first.
	sort.Strings(out)
	for i, slug := range out {
		if slug == s.AnchorSlug && i > 0 {
			out[0], out[i] = out[i], out[0]
			break
		}
	}
	return out
}

// Attach returns a child state with the edge added. The caller must have
// checked the edge key against the current state.
func (s State) Attach(edge VirtualEdge, key string) State {
	next := State{
		AnchorSlug: s.AnchorSlug,
		Edges:      make([]VirtualEdge, len(s.Edges)+1),
		VisitedKey: make(map[string]bool, len(s.VisitedKey)+1),
		Depth:      s.Depth + 1,
	}
	copy(next.Edges, s.Edges)
	next.Edges[len(s.Edges)] = edge
	for k, v := range s.VisitedKey {
		next.VisitedKey[k] = v
	}
	next.VisitedKey[key] = true
	return next
}

// Node is one node of the edge-hypothesis tree.
type Node struct {
	State  State
	Parent *Node
	// Action is the edge that led from Parent to this node.
	Action Action

	Children []*Node
	// Untried holds actions that have not been expanded yet.
	Untried []Action
	// ActionsGenerated guards against re-collecting candidates for a node.
	ActionsGenerated bool
	// Terminal marks a node whose Stop action was expanded.
	Terminal bool

	// BaseValue is the leaf value produced by simulation. It is replayed when
	// the depth limit forces the search to stop at this node instead of
	// spending another round of scoring calls.
	BaseValue float64

	Visits int
	WinSum float64
}

// Q returns the mean backpropagated value.
func (n *Node) Q() float64 {
	if n == nil || n.Visits == 0 {
		return 0
	}
	return n.WinSum / float64(n.Visits)
}

// UCT returns the upper confidence bound used for selection (c is 1.2 by
// default, per section 3.2 of the design doc).
func (n *Node) UCT(c float64) float64 {
	if n == nil || n.Parent == nil {
		return math.Inf(1)
	}
	if n.Visits == 0 {
		return math.Inf(1)
	}
	exploration := c * math.Sqrt(math.Log(float64(max(n.Parent.Visits, 1)))/float64(n.Visits))
	return n.Q() + exploration
}

// Backpropagate updates visits/winSum from this node up to the root.
func (n *Node) Backpropagate(value float64) {
	for cur := n; cur != nil; cur = cur.Parent {
		cur.Visits++
		cur.WinSum += value
	}
}
