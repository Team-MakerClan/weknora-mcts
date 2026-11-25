package decider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/types"
)

const (
	// maxResponseBytes caps a sidecar response body.
	maxResponseBytes = 16 << 20
	// probabilitySumTolerance accepts probabilities summing to 1 within this
	// delta before normalisation; anything further off is a protocol error.
	probabilitySumTolerance = 1e-3
)

var (
	scoreLevels = []string{
		types.DeciderLevelReject,
		types.DeciderLevelWeak,
		types.DeciderLevelSupport,
		types.DeciderLevelStrong,
	}
	noulLevels = []string{"no", "yes"}
)

const systemoneQuestionName = "relation"

// systemoneQuestion follows OpenDecider's public HTTP protocol.
type systemoneQuestion struct {
	Type         string   `json:"type"`
	Instructions string   `json:"instructions"`
	Criteria     []string `json:"criteria"`
}

// systemoneState is one pointwise state with its (single) named question.
type systemoneState struct {
	State     string                       `json:"state"`
	Questions map[string]systemoneQuestion `json:"questions"`
}

type systemoneRequest struct {
	Model     string                       `json:"model"`
	State     string                       `json:"state"`
	Questions map[string]systemoneQuestion `json:"questions"`
}

// The official batch endpoint accepts one shared question set per request.
// scoreBatch groups states by question before using this structure.
type batchRequest struct {
	States    []string                     `json:"states"`
	Questions map[string]systemoneQuestion `json:"questions"`
}

type systemoneResult struct {
	Type          string             `json:"type"`
	Probabilities map[string]float64 `json:"probabilities"`
}

type systemoneUsage struct {
	OutputTokens int `json:"output_tokens"`
}

type systemoneResponse struct {
	Answers map[string]systemoneResult `json:"answers"`
	Usage   systemoneUsage             `json:"usage"`
}

// batchResponse decodes one systemone response per submitted state.
// nano never generates tokens, so output_tokens must stay 0 — a non-zero value
// means we are talking to the wrong service.
type batchResponse struct {
	Results    []systemoneResponse `json:"results"`
	TotalUsage systemoneUsage      `json:"total_usage"`
}

// systemoneClient is the thin protocol client for /health, /v1/systemone and
// /v1/systemone/batch. Only this file should know the wire format.
type systemoneClient struct {
	baseURL      string
	healthPath   string
	scorePath    string
	batchPath    string
	model        string
	questionType string
	maxTokens    int
	http         *http.Client
}

func newSystemoneClient(dc *config.DeciderConfig, gateCfg *config.MCTSGateConfig) *systemoneClient {
	return &systemoneClient{
		baseURL:      dc.BaseURLOr(),
		healthPath:   dc.HealthPathOr(),
		scorePath:    dc.ScorePathOr(),
		batchPath:    dc.BatchPathOr(),
		model:        dc.ModelOr(),
		questionType: gateCfg.QuestionTypeOr(),
		maxTokens:    dc.MaxStateTokensOr(),
		http: &http.Client{
			Timeout: dc.RequestTimeout(),
		},
	}
}

// health only proves that the process is alive; readiness needs a real
// inference (see probe).
func (c *systemoneClient) health(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+c.healthPath, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBytes))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("health returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// probe sends the smallest real inference the model supports (one noul
// question). A 200 from /health is NOT enough to declare the gate ready.
func (c *systemoneClient) probe(ctx context.Context) error {
	state := systemoneState{
		State: "ping",
		Questions: map[string]systemoneQuestion{
			systemoneQuestionName: {
				Type:         types.DeciderQuestionTypeNoul,
				Instructions: "Is the service able to score states?",
				Criteria:     noulLevels,
			},
		},
	}
	resp, err := c.postScore(ctx, state)
	if err != nil {
		return err
	}
	if len(resp.Answers) != 1 {
		return fmt.Errorf("probe returned %d answers, want 1", len(resp.Answers))
	}
	result, ok := resp.Answers[systemoneQuestionName]
	if !ok {
		return fmt.Errorf("probe omitted answer %q", systemoneQuestionName)
	}
	probs, ok := orderedProbabilities(result, noulLevels)
	if !ok {
		return fmt.Errorf("probe returned an incomplete probability map")
	}
	for _, p := range probs {
		if math.IsNaN(p) || math.IsInf(p, 0) {
			return fmt.Errorf("probe returned a non-finite probability")
		}
	}
	return nil
}

// warmup submits `samples` fixed English states one at a time and returns the
// median latency in milliseconds.
func (c *systemoneClient) warmup(ctx context.Context, samples int) (int64, error) {
	if samples <= 0 {
		samples = 1
	}
	latencies := make([]int64, 0, samples)
	for i := 0; i < samples; i++ {
		state := c.buildState(types.DeciderRequest{
			ID:           fmt.Sprintf("warmup-%d", i),
			Query:        "Accounts receivable financing workflow",
			Candidate:    "Supply chain finance extends payment terms between buyers and suppliers.",
			RelationType: "related_to",
		})
		started := time.Now()
		if _, err := c.postScore(ctx, state); err != nil {
			return 0, err
		}
		latencies = append(latencies, time.Since(started).Milliseconds())
	}
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	return latencies[len(latencies)/2], nil
}

// scoreBatch groups states that share a question, then uses the official
// /v1/systemone/batch protocol. A protocol-level failure fails the whole call
// so the caller can bypass it; a single corrupt item only marks it degraded.
func (c *systemoneClient) scoreBatch(
	ctx context.Context, reqs []types.DeciderRequest,
) ([]types.DeciderScore, error) {
	if len(reqs) == 0 {
		return nil, nil
	}
	type questionBatch struct {
		questions map[string]systemoneQuestion
		states    []string
		indexes   []int
	}
	groups := make([]questionBatch, 0, 1)
	groupIndexes := make(map[string]int)
	for i, req := range reqs {
		state := c.buildState(req)
		question := state.Questions[systemoneQuestionName]
		key := question.Type + "\x00" + question.Instructions + "\x00" + strings.Join(question.Criteria, "\x00")
		groupIndex, ok := groupIndexes[key]
		if !ok {
			groupIndex = len(groups)
			groupIndexes[key] = groupIndex
			groups = append(groups, questionBatch{questions: state.Questions})
		}
		groups[groupIndex].states = append(groups[groupIndex].states, state.State)
		groups[groupIndex].indexes = append(groups[groupIndex].indexes, i)
	}

	scores := make([]types.DeciderScore, len(reqs))
	for _, group := range groups {
		body := batchRequest{States: group.states, Questions: group.questions}
		var decoded batchResponse
		if err := c.postJSON(ctx, c.batchPath, body, &decoded); err != nil {
			return nil, err
		}
		if decoded.TotalUsage.OutputTokens != 0 {
			return nil, fmt.Errorf("batch output_tokens=%d, want 0 (wrong service?)", decoded.TotalUsage.OutputTokens)
		}
		if len(decoded.Results) != len(group.states) {
			return nil, fmt.Errorf("batch returned %d results for %d states", len(decoded.Results), len(group.states))
		}
		for i, reqIndex := range group.indexes {
			scores[reqIndex] = c.decodeScore(reqs[reqIndex], decoded.Results[i])
		}
	}
	return scores, nil
}

// decodeScore validates one result against its request. Invalid answers are
// degraded (escalated to the LLM judge), never dropped.
func (c *systemoneClient) decodeScore(req types.DeciderRequest, resp systemoneResponse) types.DeciderScore {
	score := types.DeciderScore{ID: req.ID, Degraded: true}
	result, ok := resp.Answers[systemoneQuestionName]
	if !ok || result.Type != c.questionType {
		return score
	}
	options := scoreLevels
	if c.questionType == types.DeciderQuestionTypeNoul {
		options = noulLevels
	}
	ordered, ok := orderedProbabilities(result, options)
	if !ok {
		return score
	}
	expected, best, err := expectedLevel(ordered)
	if err != nil {
		return score
	}
	probs := make(map[string]float64, len(options))
	for i, p := range ordered {
		probs[options[i]] = p
	}
	return types.DeciderScore{
		ID:       req.ID,
		Score:    expected,
		Level:    options[best],
		Probs:    probs,
		Degraded: false,
	}
}

func orderedProbabilities(result systemoneResult, options []string) ([]float64, bool) {
	keys := options
	if result.Type == types.DeciderQuestionTypeNoul {
		keys = []string{"false", "true"}
	}
	probs := make([]float64, len(options))
	for i, key := range keys {
		value, ok := result.Probabilities[key]
		if !ok {
			return nil, false
		}
		probs[i] = value
	}
	return probs, true
}

// expectedLevel validates the probability vector and returns the expected
// 0..1 level value plus the argmax index. There is no sigmoid: the four
// ordered options already span the unit interval.
func expectedLevel(probs []float64) (float64, int, error) {
	if len(probs) < 2 {
		return 0, 0, fmt.Errorf("need at least two probabilities")
	}
	sum := 0.0
	best := 0
	for i, p := range probs {
		if math.IsNaN(p) || math.IsInf(p, 0) || p < 0 {
			return 0, 0, fmt.Errorf("invalid probability %v", p)
		}
		sum += p
		if p > probs[best] {
			best = i
		}
	}
	if math.Abs(sum-1) > probabilitySumTolerance {
		return 0, 0, fmt.Errorf("probabilities sum to %v, want 1±%v", sum, probabilitySumTolerance)
	}
	denom := float64(len(probs) - 1)
	expected := 0.0
	for i, p := range probs {
		expected += float64(i) * (p / sum) / denom
	}
	return expected, best, nil
}

// buildState renders the pointwise state documented in 4.2.2 and trims the
// candidate when the estimated token count exceeds max_state_tokens.
func (c *systemoneClient) buildState(req types.DeciderRequest) systemoneState {
	state := c.trimState(req.Query, req.RelationType, req.Candidate)
	questionType := c.questionType
	options := scoreLevels
	text := fmt.Sprintf(
		`Does the candidate support the relation %q between the source and the target? Pick one level.`,
		req.RelationType,
	)
	if questionType == types.DeciderQuestionTypeNoul {
		options = noulLevels
		text = fmt.Sprintf(
			`Does the candidate support the relation %q between the source and the target? Answer yes or no.`,
			req.RelationType,
		)
	}
	return systemoneState{
		State: state,
		Questions: map[string]systemoneQuestion{
			systemoneQuestionName: {Type: questionType, Instructions: text, Criteria: options},
		},
	}
}

// trimState applies the documented trimming order as far as this layer can:
// the MCTS judge supplies evidence separately, so only the candidate summary
// can be shortened here.
func (c *systemoneClient) trimState(query, relation, candidate string) string {
	prefix := "query: " + query + "\nrelation: " + relation + "\ncandidate: "
	if c.maxTokens <= 0 || estimateTokens(prefix+candidate) <= c.maxTokens {
		return prefix + candidate
	}
	runes := []rune(candidate)
	lo, hi := 0, len(runes)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if estimateTokens(prefix+string(runes[:mid])+"…") <= c.maxTokens {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return prefix + string(runes[:lo]) + "…"
}

// estimateTokens is a cheap conservative estimate: four ASCII runes per token,
// one token per non-ASCII rune.
func estimateTokens(s string) int {
	ascii, other := 0, 0
	for _, r := range s {
		if r < 128 {
			ascii++
		} else {
			other++
		}
	}
	tokens := other + (ascii+3)/4
	if tokens == 0 && len(s) > 0 {
		return 1
	}
	return tokens
}

func (c *systemoneClient) postScore(ctx context.Context, state systemoneState) (*systemoneResponse, error) {
	body := systemoneRequest{
		Model:     c.model,
		State:     state.State,
		Questions: state.Questions,
	}
	var decoded systemoneResponse
	if err := c.postJSON(ctx, c.scorePath, body, &decoded); err != nil {
		return nil, err
	}
	if decoded.Usage.OutputTokens != 0 {
		return nil, fmt.Errorf("systemone output_tokens=%d, want 0 (wrong service?)", decoded.Usage.OutputTokens)
	}
	return &decoded, nil
}

func (c *systemoneClient) postJSON(ctx context.Context, path string, payload, out any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if readErr != nil {
		return readErr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		preview := strings.TrimSpace(string(body))
		if len(preview) > 200 {
			preview = preview[:200]
		}
		return fmt.Errorf("%s returned HTTP %d: %s", path, resp.StatusCode, preview)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("%s decode failed: %w", path, err)
	}
	return nil
}
