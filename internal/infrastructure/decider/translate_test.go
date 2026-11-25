package decider

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

// fakeChatModel is a scripted chat.Chat; it never reaches a network.
type fakeChatModel struct {
	mu       sync.Mutex
	calls    int
	messages [][]chat.Message
	reply    string
	err      error
	delay    time.Duration
}

func (f *fakeChatModel) Chat(
	ctx context.Context, messages []chat.Message, _ *chat.ChatOptions,
) (*types.ChatResponse, error) {
	f.mu.Lock()
	f.calls++
	f.messages = append(f.messages, append([]chat.Message(nil), messages...))
	reply, err, delay := f.reply, f.err, f.delay
	f.mu.Unlock()

	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err != nil {
		return nil, err
	}
	if reply == "" {
		// Default script: echo one English marker per requested segment.
		var segments []string
		if err := json.Unmarshal([]byte(messages[len(messages)-1].Content), &segments); err != nil {
			return nil, err
		}
		out := make([]string, len(segments))
		for i, segment := range segments {
			out[i] = "en:" + segment
		}
		payload, err := json.Marshal(out)
		if err != nil {
			return nil, err
		}
		reply = string(payload)
	}
	return &types.ChatResponse{Content: reply}, nil
}

func (f *fakeChatModel) ChatStream(
	context.Context, []chat.Message, *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	return nil, errors.New("not used")
}

func (f *fakeChatModel) GetModelName() string { return "fake-utility" }

func (f *fakeChatModel) GetModelID() string { return "utility-1" }

func (f *fakeChatModel) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// fakeModelService stands in for the workspace model registry. Only the two
// methods the translator uses are implemented.
type fakeModelService struct {
	interfaces.ModelService
	mu        sync.Mutex
	models    []*types.Model
	listErr   error
	chatModel chat.Chat
	chatErr   error
	requested []string
}

func (f *fakeModelService) ListModels(context.Context) ([]*types.Model, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.models, nil
}

func (f *fakeModelService) GetChatModel(_ context.Context, id string) (chat.Chat, error) {
	f.mu.Lock()
	f.requested = append(f.requested, id)
	f.mu.Unlock()
	if f.chatErr != nil {
		return nil, f.chatErr
	}
	return f.chatModel, nil
}

func (f *fakeModelService) resolved() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requested...)
}

func utilityModel() *types.Model {
	return &types.Model{
		ID:         "utility-1",
		Type:       types.ModelTypeKnowledgeQA,
		Status:     types.ModelStatusActive,
		DefaultFor: []string{"Utility"},
	}
}

func translatorCtx() context.Context {
	return context.WithValue(context.Background(), types.TenantIDContextKey, uint64(1))
}

func newTestTranslator(t *testing.T, gateCfg *config.MCTSGateConfig) (*chatTranslator, *fakeModelService, *fakeChatModel) {
	t.Helper()
	if gateCfg == nil {
		gateCfg = &config.MCTSGateConfig{}
	}
	model := &fakeChatModel{}
	svc := &fakeModelService{models: []*types.Model{utilityModel()}, chatModel: model}
	translator := NewChatTranslator(svc, gateCfg)
	if translator == nil {
		t.Fatal("NewChatTranslator returned nil with a ModelService")
	}
	return translator.(*chatTranslator), svc, model
}

func TestChatTranslatorUsesWorkspaceDefaultModel(t *testing.T) {
	translator, svc, model := newTestTranslator(t, nil)
	model.reply = `["receivables financing","supply chain finance"]`

	out, err := translator.Translate(translatorCtx(), []string{"应收账款融资", "供应链金融"})
	if err != nil {
		t.Fatalf("Translate() error = %v", err)
	}
	want := []string{"receivables financing", "supply chain finance"}
	for i := range want {
		if out[i] != want[i] {
			t.Fatalf("segment %d = %q, want %q", i, out[i], want[i])
		}
	}
	if resolved := svc.resolved(); len(resolved) != 1 || resolved[0] != "utility-1" {
		t.Fatalf("resolved model = %v, want the workspace Utility model", resolved)
	}
	if model.callCount() != 1 {
		t.Fatalf("chat calls = %d, want 1", model.callCount())
	}
}

func TestChatTranslatorHonoursExplicitModel(t *testing.T) {
	translator, svc, _ := newTestTranslator(t, &config.MCTSGateConfig{TranslateModel: "explicit-1"})

	if _, err := translator.Translate(context.Background(), []string{"应收账款"}); err != nil {
		t.Fatalf("Translate() error = %v", err)
	}
	if resolved := svc.resolved(); len(resolved) != 1 || resolved[0] != "explicit-1" {
		t.Fatalf("resolved model = %v, want explicit-1 without a tenant lookup", resolved)
	}
}

func TestChatTranslatorCacheHitSkipsModel(t *testing.T) {
	translator, _, model := newTestTranslator(t, nil)
	texts := []string{"应收账款融资"}

	if _, err := translator.Translate(translatorCtx(), texts); err != nil {
		t.Fatalf("first Translate() error = %v", err)
	}
	if _, err := translator.Translate(translatorCtx(), texts); err != nil {
		t.Fatalf("second Translate() error = %v", err)
	}
	if model.callCount() != 1 {
		t.Fatalf("chat calls = %d, want 1 (second call must hit the cache)", model.callCount())
	}
}

func TestChatTranslatorCacheExpiresAfterTTL(t *testing.T) {
	translator, _, model := newTestTranslator(t, &config.MCTSGateConfig{TranslateCacheTTL: time.Hour})
	now := time.Now()
	translator.cache.now = func() time.Time { return now }

	if _, err := translator.Translate(translatorCtx(), []string{"应收账款融资"}); err != nil {
		t.Fatalf("first Translate() error = %v", err)
	}
	now = now.Add(time.Hour + time.Second)
	if _, err := translator.Translate(translatorCtx(), []string{"应收账款融资"}); err != nil {
		t.Fatalf("second Translate() error = %v", err)
	}
	if model.callCount() != 2 {
		t.Fatalf("chat calls = %d, want 2 after the TTL elapsed", model.callCount())
	}
}

func TestChatTranslatorModelErrors(t *testing.T) {
	translator, svc, _ := newTestTranslator(t, nil)
	svc.chatErr = errors.New("no model")
	if _, err := translator.Translate(translatorCtx(), []string{"应收账款"}); err == nil {
		t.Fatal("Translate() error = nil, want the model lookup failure")
	}

	translator, svc, model := newTestTranslator(t, nil)
	svc.listErr = errors.New("db down")
	if _, err := translator.Translate(translatorCtx(), []string{"应收账款"}); err == nil {
		t.Fatal("Translate() error = nil, want the ListModels failure")
	}

	translator, _, model = newTestTranslator(t, nil)
	model.err = errors.New("upstream 500")
	if _, err := translator.Translate(translatorCtx(), []string{"应收账款"}); err == nil {
		t.Fatal("Translate() error = nil, want the chat failure")
	}
}

func TestChatTranslatorWithoutTenantFails(t *testing.T) {
	translator, _, _ := newTestTranslator(t, nil)
	if _, err := translator.Translate(context.Background(), []string{"应收账款"}); err == nil {
		t.Fatal("Translate() error = nil, want a tenant-context failure")
	}
}

func TestChatTranslatorRejectsMalformedReply(t *testing.T) {
	cases := map[string]string{
		"not-json":      `sorry, I cannot do that`,
		"wrong-count":   `["only one"]`,
		"empty-segment": `["ok", ""]`,
	}
	for name, reply := range cases {
		t.Run(name, func(t *testing.T) {
			translator, _, model := newTestTranslator(t, nil)
			model.reply = reply
			if _, err := translator.Translate(translatorCtx(), []string{"应收账款", "供应链"}); err == nil {
				t.Fatalf("Translate() error = nil for reply %q", reply)
			}
		})
	}
}

func TestChatTranslatorTimeoutPropagates(t *testing.T) {
	translator, _, model := newTestTranslator(t, nil)
	model.reply = `["receivables"]`
	model.delay = 500 * time.Millisecond

	ctx, cancel := context.WithTimeout(translatorCtx(), 40*time.Millisecond)
	defer cancel()
	if _, err := translator.Translate(ctx, []string{"应收账款"}); err == nil {
		t.Fatal("Translate() error = nil, want the caller deadline to surface")
	}
}

func TestParseTranslationStripsCodeFence(t *testing.T) {
	out, err := parseTranslation("```json\n[\"a\",\"b\"]\n```", 2)
	if err != nil {
		t.Fatalf("parseTranslation() error = %v", err)
	}
	if strings.Join(out, ",") != "a,b" {
		t.Fatalf("parseTranslation() = %v, want [a b]", out)
	}
}

func TestTranslationCacheKeyDependsOnModel(t *testing.T) {
	if translationCacheKey("应收账款", "m1") == translationCacheKey("应收账款", "m2") {
		t.Fatal("cache keys must differ across models")
	}
	if translationCacheKey(" 应收账款 ", "m1") != translationCacheKey("应收账款", "m1") {
		t.Fatal("cache keys must ignore surrounding whitespace")
	}
}
