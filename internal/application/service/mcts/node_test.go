package mcts

import (
	"math"
	"testing"
)

func TestNodeUCT(t *testing.T) {
	root := &Node{Visits: 10}
	fresh := &Node{Parent: root}
	if got := fresh.UCT(1.2); !math.IsInf(got, 1) {
		t.Fatalf("unvisited child should be +Inf, got %v", got)
	}
	better := &Node{Parent: root, Visits: 5, WinSum: 4}
	worse := &Node{Parent: root, Visits: 5, WinSum: 1}
	if better.UCT(1.2) <= worse.UCT(1.2) {
		t.Fatalf("higher Q must win: better=%v worse=%v", better.UCT(1.2), worse.UCT(1.2))
	}
	// The exploration term must shrink as a node is visited, so the less
	// visited sibling keeps its exploration bonus.
	many := &Node{Parent: &Node{Visits: 100}, Visits: 50, WinSum: 25}
	few := &Node{Parent: &Node{Visits: 100}, Visits: 2, WinSum: 1}
	if few.UCT(1.2) <= many.UCT(1.2) {
		t.Fatalf("less visited sibling should keep exploring: many=%v few=%v", many.UCT(1.2), few.UCT(1.2))
	}
}

func TestBackpropagate(t *testing.T) {
	root := &Node{}
	child := &Node{Parent: root}
	grand := &Node{Parent: child}
	grand.Backpropagate(0.8)
	if root.Visits != 1 || child.Visits != 1 || grand.Visits != 1 {
		t.Fatalf("visits not propagated: %d %d %d", root.Visits, child.Visits, grand.Visits)
	}
	if math.Abs(root.Q()-0.8) > 1e-9 {
		t.Fatalf("root Q = %v, want 0.8", root.Q())
	}
}

func TestStateAttachAndEndpoints(t *testing.T) {
	state := NewState("anchor")
	if got := state.Endpoints(); len(got) != 1 || got[0] != "anchor" {
		t.Fatalf("root endpoints = %v", got)
	}
	next := state.Attach(VirtualEdge{SourceSlug: "a", TargetSlug: "b"}, "kb|a|b|related_to")
	if len(next.Edges) != 1 || next.Depth != 1 {
		t.Fatalf("attached state = %+v", next)
	}
	if len(state.Edges) != 0 {
		t.Fatal("Attach must not mutate the parent state")
	}
	got := next.Endpoints()
	want := []string{"anchor", "a", "b"}
	if len(got) != len(want) {
		t.Fatalf("endpoints = %v, want %v", got, want)
	}
	if !next.VisitedKey["kb|a|b|related_to"] {
		t.Fatal("edge key must be marked visited")
	}
}
