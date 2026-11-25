package service

import (
	"testing"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/types"
)

func TestEvidenceHashIsStableAndSensitive(t *testing.T) {
	edge := types.EdgeHypothesis{
		SourceSlug:   "concept/rag",
		TargetSlug:   "concept/embedding",
		RelationType: "depends_on",
		Evidence: []types.Evidence{{
			Kind: "chunk", RefID: "chunk-1", Text: "RAG uses embeddings.", Weight: 1,
		}},
	}

	first := evidenceHash(edge)
	if first == "" {
		t.Fatal("hash must not be empty")
	}
	if second := evidenceHash(edge); second != first {
		t.Fatalf("hash not stable: %q != %q", first, second)
	}

	changed := edge
	changed.Evidence = append([]types.Evidence(nil), edge.Evidence...)
	changed.Evidence[0].Text = "Different support."
	if evidenceHash(changed) == first {
		t.Fatal("hash must change with evidence")
	}
}

func TestInferenceStatusThresholds(t *testing.T) {
	s := &inferenceService{cfg: &config.Config{MCTS: &config.MCTSConfig{
		AcceptThreshold: 0.85,
		ReviewThreshold: 0.65,
		WeakThreshold:   0.45,
	}}}

	cases := []struct {
		score float64
		want  string
	}{
		{0.85, types.WikiInferredLinkApplied},
		{0.9, types.WikiInferredLinkApplied},
		{0.849, types.WikiInferredLinkPendingReview},
		{0.65, types.WikiInferredLinkPendingReview},
		{0.649, types.WikiInferredLinkWeak},
		{0.45, types.WikiInferredLinkWeak},
		{0.449, types.WikiInferredLinkRejected},
	}
	for _, tc := range cases {
		if got := s.inferenceStatus(tc.score); got != tc.want {
			t.Errorf("inferenceStatus(%v) = %q, want %q", tc.score, got, tc.want)
		}
	}
}

func TestAppliedSourcesSortedUnique(t *testing.T) {
	links := []*types.WikiInferredLink{
		{SourceSlug: "b", Status: types.WikiInferredLinkApplied},
		{SourceSlug: "a", Status: types.WikiInferredLinkApplied},
		{SourceSlug: "b", Status: types.WikiInferredLinkApplied},
		{SourceSlug: "c", Status: types.WikiInferredLinkPendingReview},
	}

	got := appliedSources(links)
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("appliedSources = %v", got)
	}
}
