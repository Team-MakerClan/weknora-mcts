package decider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/types"
)

func testClient(t *testing.T, handler http.HandlerFunc) *systemoneClient {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return newSystemoneClient(
		&config.DeciderConfig{BaseURL: server.URL, RequestTimeoutMS: 1000},
		&config.MCTSGateConfig{},
	)
}

func TestExpectedLevel(t *testing.T) {
	cases := []struct {
		name  string
		probs []float64
		want  float64
		level int
		isErr bool
	}{
		{"uniform", []float64{0.25, 0.25, 0.25, 0.25}, 0.5, 0, false},
		{"top", []float64{0.1, 0.2, 0.3, 0.4}, 2.0 / 3.0, 3, false},
		{"bottom", []float64{0.7, 0.2, 0.1, 0.0}, 0.4 / 3.0, 0, false},
		{"unnormalised", []float64{0.4, 0.6}, 0.6, 1, false},
		{"badSum", []float64{0.5, 0.5, 0.5}, 0, 0, true},
		{"negative", []float64{-0.1, 1.1}, 0, 0, true},
		{"single", []float64{1}, 0, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, level, err := expectedLevel(tc.probs)
			if tc.isErr {
				if err == nil {
					t.Fatalf("expectedLevel(%v) error = nil, want error", tc.probs)
				}
				return
			}
			if err != nil {
				t.Fatalf("expectedLevel(%v) error = %v", tc.probs, err)
			}
			if level != tc.level {
				t.Fatalf("level = %d, want %d", level, tc.level)
			}
			if diff := got - tc.want; diff > 1e-9 || diff < -1e-9 {
				t.Fatalf("expected = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestScoreBatchParsesProbabilities(t *testing.T) {
	var got batchRequest
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/systemone/batch" {
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode batch request: %v", err)
		}
		_, _ = w.Write([]byte(`{"results":[
			{"answers":{"relation":{"type":"score","probabilities":{"reject":0.1,"weak":0.2,"support":0.3,"strong":0.4}}},"usage":{"output_tokens":0}},
			{"answers":{"relation":{"type":"score","probabilities":{"reject":0.7,"weak":0.2,"support":0.1,"strong":0.0}}},"usage":{"output_tokens":0}}
		],"total_usage":{"output_tokens":0}}`))
	})

	scores, err := client.scoreBatch(context.Background(), []types.DeciderRequest{
		{ID: "a", Query: "alpha", RelationType: "related_to", Candidate: "candidate a"},
		{ID: "b", Query: "beta", RelationType: "related_to", Candidate: "candidate b"},
	})
	if err != nil {
		t.Fatalf("scoreBatch() error = %v", err)
	}
	if len(got.States) != 2 {
		t.Fatalf("server saw %d states, want 2", len(got.States))
	}
	if got.Questions[systemoneQuestionName].Type != types.DeciderQuestionTypeScore {
		t.Fatalf("question type = %q, want score", got.Questions[systemoneQuestionName].Type)
	}
	if !strings.Contains(got.States[0], "query: alpha") {
		t.Fatalf("state = %q, want it to contain the query", got.States[0])
	}
	if len(scores) != 2 {
		t.Fatalf("scores = %d, want 2", len(scores))
	}
	if scores[0].Degraded {
		t.Fatal("first score should not be degraded")
	}
	if scores[0].Level != types.DeciderLevelStrong {
		t.Fatalf("level = %q, want strong", scores[0].Level)
	}
	if scores[1].Level != types.DeciderLevelReject {
		t.Fatalf("level = %q, want reject", scores[1].Level)
	}
	if len(scores[0].Probs) != 4 {
		t.Fatalf("probs = %v, want four entries", scores[0].Probs)
	}
}

func TestScoreBatchRejectsNonZeroOutputTokens(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"results":[{"answers":{"relation":{"type":"score","probabilities":{"reject":0.25,"weak":0.25,"support":0.25,"strong":0.25}}},"usage":{"output_tokens":0}}],"total_usage":{"output_tokens":7}}`))
	})
	_, err := client.scoreBatch(context.Background(), []types.DeciderRequest{{ID: "a"}})
	if err == nil {
		t.Fatal("scoreBatch() error = nil, want an output_tokens protocol error")
	}
}

func TestScoreBatchDegradesInvalidItem(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"results":[{"answers":{"relation":{"type":"score","probabilities":{"reject":0.5,"weak":0.5,"support":0.5,"strong":0.0}}},"usage":{"output_tokens":0}}],"total_usage":{"output_tokens":0}}`))
	})
	scores, err := client.scoreBatch(context.Background(), []types.DeciderRequest{{ID: "a"}})
	if err != nil {
		t.Fatalf("scoreBatch() error = %v", err)
	}
	if !scores[0].Degraded {
		t.Fatal("invalid probabilities must be degraded")
	}
}

func TestNoulQuestion(t *testing.T) {
	client := newSystemoneClient(
		&config.DeciderConfig{BaseURL: "http://127.0.0.1:1", RequestTimeoutMS: 100},
		&config.MCTSGateConfig{QuestionType: types.DeciderQuestionTypeNoul},
	)
	score := client.decodeScore(types.DeciderRequest{ID: "a"}, systemoneResponse{
		Answers: map[string]systemoneResult{
			systemoneQuestionName: {
				Type:          types.DeciderQuestionTypeNoul,
				Probabilities: map[string]float64{"false": 0.2, "true": 0.8},
			},
		},
	})
	if score.Degraded {
		t.Fatal("noul score should not be degraded")
	}
	if score.Score < 0.79 || score.Score > 0.81 {
		t.Fatalf("score = %v, want ~0.8", score.Score)
	}
	if score.Level != "yes" {
		t.Fatalf("level = %q, want yes", score.Level)
	}
}

func TestTrimStateBudget(t *testing.T) {
	client := newSystemoneClient(
		&config.DeciderConfig{BaseURL: "http://127.0.0.1:1", MaxStateTokens: 40},
		&config.MCTSGateConfig{},
	)
	state := client.buildState(types.DeciderRequest{
		Query:        strings.Repeat("query ", 8),
		RelationType: "related_to",
		Candidate:    strings.Repeat("candidate ", 200),
	})
	if got := estimateTokens(state.State); got > 40 {
		t.Fatalf("state uses %d tokens, want <= 40", got)
	}
	if !strings.HasSuffix(state.State, "…") {
		t.Fatalf("trimmed state should end with an ellipsis: %q", state.State)
	}
}

func TestProbeRequiresRealInference(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/systemone" {
			http.Error(w, "model not loaded", http.StatusServiceUnavailable)
			return
		}
		http.NotFound(w, r)
	})
	if err := client.probe(context.Background()); err == nil {
		t.Fatal("probe() error = nil, want a failure from /v1/systemone")
	}
}
