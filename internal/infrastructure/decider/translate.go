package decider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

const (
	// translatePromptVersion invalidates cached translations when the prompt
	// changes.
	translatePromptVersion = "v1"
	// translateCacheMaxEntries bounds the process-local translation cache.
	translateCacheMaxEntries = 1024
)

// Translator converts Chinese gate inputs into English before scoring. An
// error means the whole batch failed; callers bypass those candidates instead
// of retrying.
type Translator interface {
	Translate(ctx context.Context, texts []string) ([]string, error)
}

// CacheStatsProvider is implemented by translators that expose cache counters.
// The gate manager merges them into DeciderCounters, so the Translator
// interface itself stays free of stats.
type CacheStatsProvider interface {
	CacheStats() types.TranslateCacheStats
}

// scopedTranslator is implemented by translators that key the cache per
// tenant/KB. The manager only uses it when available, so test doubles and
// alternative translators keep working with the plain Translate method.
type scopedTranslator interface {
	TranslateScoped(ctx context.Context, scope TranslateScope, texts []string) ([]string, error)
}

// chatTranslator translates through the workspace default chat model (Q8).
// translate_model, when set, overrides the model; otherwise the same
// PickUtilityModel path the judge uses applies.
type chatTranslator struct {
	models        interfaces.ModelService
	model         string
	cache         *translationCache
	l2            interfaces.DeciderCacheRepository
	cacheVersion  string
	engineVersion string
	kbScope       bool
	l2TTL         time.Duration
	stats         *translateCacheCounters
}

// NewChatTranslator builds the LLM-backed translator with the default v1
// behaviour: legacy key, process-local cache only. A nil ModelService yields a
// nil translator, which makes zh_mode=translate degrade to bypass.
func NewChatTranslator(models interfaces.ModelService, gateCfg *config.MCTSGateConfig) Translator {
	return NewChatTranslatorWithCache(models, gateCfg, nil, "")
}

// NewChatTranslatorWithCache adds the optional L2 repository and the engine
// version used by the v2 key. With cacheVersion=v1 (the default) the repository
// is never touched, so passing nil is safe.
func NewChatTranslatorWithCache(
	models interfaces.ModelService,
	gateCfg *config.MCTSGateConfig,
	l2 interfaces.DeciderCacheRepository,
	engineVersion string,
) Translator {
	if models == nil {
		return nil
	}
	return &chatTranslator{
		models:        models,
		model:         gateCfg.TranslateModelOr(),
		cache:         newTranslationCache(gateCfg.TranslateCacheTTLOr(), time.Now),
		l2:            l2,
		cacheVersion:  gateCfg.TranslateCacheVersionOr(),
		engineVersion: engineVersion,
		kbScope:       gateCfg.TranslateCacheKBScopeOn(),
		l2TTL:         gateCfg.TranslateCacheL2TTLOr(),
		stats:         &translateCacheCounters{byModel: map[string]int64{}},
	}
}

// Translate keeps the v1 signature. It uses an empty scope, which is what the
// legacy key does anyway.
func (t *chatTranslator) Translate(ctx context.Context, texts []string) ([]string, error) {
	return t.translate(ctx, TranslateScope{}, texts)
}

// TranslateScoped keys the cache per tenant/KB. When kb_scope is off the KB id
// is dropped, so all knowledge bases of one tenant share entries.
func (t *chatTranslator) TranslateScoped(
	ctx context.Context, scope TranslateScope, texts []string,
) ([]string, error) {
	if !t.kbScope {
		scope.KnowledgeBaseID = ""
	}
	return t.translate(ctx, scope, texts)
}

func (t *chatTranslator) translate(
	ctx context.Context, scope TranslateScope, texts []string,
) ([]string, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	modelID, err := t.resolveModelID(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(texts))
	keys := make([]string, len(texts))
	missing := make([]int, 0, len(texts))
	for i, text := range texts {
		keys[i] = t.cacheKey(scope, text, modelID)
		if cached, ok := t.cache.get(keys[i]); ok {
			out[i] = cached
			t.stats.recordHit(modelID, false)
			continue
		}
		missing = append(missing, i)
	}
	if len(missing) == 0 {
		return out, nil
	}

	// L2 is read only in v2 and only for entries L1 missed. A read failure is a
	// miss, never a batch failure.
	if t.l2Enabled() {
		l2Keys := make([]string, 0, len(missing))
		for _, i := range missing {
			l2Keys = append(l2Keys, keys[i])
		}
		payloads, err := t.l2.GetMany(ctx, types.DeciderCacheKindTranslation, l2Keys, time.Now())
		if err != nil {
			t.stats.recordError()
			logger.Warnf(ctx, "[decider] translation L2 read: %v", err)
		} else {
			modelMissing := make([]int, 0, len(missing))
			for _, i := range missing {
				var value string
				if raw, ok := payloads[keys[i]]; ok &&
					json.Unmarshal([]byte(raw), &value) == nil && value != "" {
					out[i] = value
					t.cache.set(keys[i], value)
					t.stats.recordHit(modelID, true)
					continue
				}
				modelMissing = append(modelMissing, i)
			}
			missing = modelMissing
		}
	}
	if len(missing) == 0 {
		return out, nil
	}

	model, err := t.models.GetChatModel(ctx, modelID)
	if err != nil {
		return nil, fmt.Errorf("translate: get chat model %q: %w", modelID, err)
	}
	segments := make([]string, len(missing))
	for k, i := range missing {
		segments[k] = texts[i]
	}
	payload, err := json.Marshal(segments)
	if err != nil {
		return nil, err
	}
	thinking := false
	response, err := model.Chat(ctx, []chat.Message{
		{Role: "system", Content: translateSystemPrompt},
		{Role: "user", Content: string(payload)},
	}, &chat.ChatOptions{
		Temperature:         0, // fixed: translation must be reproducible
		MaxCompletionTokens: 256 * len(segments),
		Thinking:            &thinking,
	})
	if err != nil {
		return nil, fmt.Errorf("translate: chat: %w", err)
	}
	translated, err := parseTranslation(response.Content, len(segments))
	if err != nil {
		return nil, err
	}
	for k, i := range missing {
		out[i] = translated[k]
		t.cache.set(keys[i], translated[k])
		t.stats.recordMiss(modelID)
	}
	t.writeL2(ctx, scope, keys, missing, translated, modelID)
	return out, nil
}

func (t *chatTranslator) l2Enabled() bool {
	return t.l2 != nil && t.cacheVersion == config.GateTranslateCacheVersionV2
}

func (t *chatTranslator) cacheKey(scope TranslateScope, text, modelID string) string {
	if t.cacheVersion == config.GateTranslateCacheVersionV2 {
		return TranslateCacheKey(
			scope, text, modelID, t.engineVersion, translateTargetLang, translatePromptVersion)
	}
	return translationCacheKey(text, modelID)
}

// writeL2 persists freshly translated segments. A failure only warns: the L1
// entries and the returned translations are already valid.
func (t *chatTranslator) writeL2(
	ctx context.Context, scope TranslateScope, keys []string, indices []int,
	translated []string, modelID string,
) {
	if !t.l2Enabled() || len(indices) == 0 {
		return
	}
	now := time.Now()
	expires := now.Add(t.l2TTL)
	entries := make([]*types.DeciderCacheEntry, 0, len(indices))
	for k, i := range indices {
		raw, err := json.Marshal(translated[k])
		if err != nil {
			t.stats.recordError()
			continue
		}
		entries = append(entries, &types.DeciderCacheEntry{
			CacheKind:       types.DeciderCacheKindTranslation,
			CacheKey:        keys[i],
			CacheVersion:    t.cacheVersion,
			TenantID:        scope.TenantID,
			KnowledgeBaseID: scope.KnowledgeBaseID,
			Model:           modelID,
			EngineVersion:   t.engineVersion,
			TargetLang:      translateTargetLang,
			PromptVersion:   translatePromptVersion,
			Payload:         string(raw),
			CreatedAt:       now,
			UpdatedAt:       now,
			ExpiresAt:       expires,
		})
	}
	if len(entries) == 0 {
		return
	}
	if err := t.l2.PutMany(ctx, entries); err != nil {
		t.stats.recordError()
		logger.Warnf(ctx, "[decider] translation L2 write: %v", err)
		return
	}
	t.stats.recordWrites(int64(len(entries)))
}

// CacheStats implements CacheStatsProvider.
func (t *chatTranslator) CacheStats() types.TranslateCacheStats {
	return t.stats.snapshot()
}

// translateCacheCounters aggregates cache outcomes since process start.
type translateCacheCounters struct {
	mu      sync.Mutex
	l1Hits  int64
	l2Hits  int64
	misses  int64
	writes  int64
	errors  int64
	byModel map[string]int64
}

func (c *translateCacheCounters) recordHit(modelID string, l2 bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if l2 {
		c.l2Hits++
	} else {
		c.l1Hits++
	}
	c.byModel[modelID+"|"+translateTargetLang]++
}

func (c *translateCacheCounters) recordMiss(modelID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.misses++
	c.byModel[modelID+"|"+translateTargetLang]++
}

func (c *translateCacheCounters) recordWrites(n int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writes += n
}

func (c *translateCacheCounters) recordError() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.errors++
}

func (c *translateCacheCounters) snapshot() types.TranslateCacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	byModel := make(map[string]int64, len(c.byModel))
	for label, n := range c.byModel {
		byModel[label] = n
	}
	return types.TranslateCacheStats{
		L1Hits:  c.l1Hits,
		L2Hits:  c.l2Hits,
		Misses:  c.misses,
		Writes:  c.writes,
		Errors:  c.errors,
		ByModel: byModel,
	}
}

// resolveModelID returns the explicit translate_model, else the workspace
// default chat model — the same resolution the judge uses (Q8).
func (t *chatTranslator) resolveModelID(ctx context.Context) (string, error) {
	if t.model != "" {
		return t.model, nil
	}
	if _, ok := types.TenantIDFromContext(ctx); !ok {
		return "", fmt.Errorf("translate: tenant missing from context")
	}
	models, err := t.models.ListModels(ctx)
	if err != nil {
		return "", fmt.Errorf("translate: list models: %w", err)
	}
	picked := types.PickUtilityModel(models)
	if picked == nil {
		return "", fmt.Errorf("translate: no active chat model in workspace")
	}
	return picked.ID, nil
}

const translateSystemPrompt = `You translate short Chinese passages into English for a retrieval gate.
Reply with a JSON array of strings only: one translation per input segment, same order, no commentary.`

// parseTranslation extracts the JSON array from a model reply, tolerating code
// fences. Every segment must be non-empty.
func parseTranslation(content string, want int) ([]string, error) {
	text := strings.TrimSpace(content)
	if strings.HasPrefix(text, "```") {
		if idx := strings.Index(text, "\n"); idx >= 0 {
			text = text[idx+1:]
		}
		text = strings.TrimSuffix(strings.TrimSpace(text), "```")
	}
	var out []string
	if err := json.Unmarshal([]byte(strings.TrimSpace(text)), &out); err != nil {
		return nil, fmt.Errorf("translate: decode reply: %w", err)
	}
	if len(out) != want {
		return nil, fmt.Errorf("translate: got %d segments, want %d", len(out), want)
	}
	for i, segment := range out {
		if strings.TrimSpace(segment) == "" {
			return nil, fmt.Errorf("translate: empty segment %d", i)
		}
	}
	return out, nil
}

// translationCacheKey follows the documented scheme: a hash of the normalized
// text, the resolved model and the prompt version.
func translationCacheKey(text, modelID string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(text) + "\x00" + modelID + "\x00" + translatePromptVersion))
	return hex.EncodeToString(sum[:])
}

type translationEntry struct {
	value   string
	expires time.Time
}

// translationCache is a process-local TTL cache. It keeps the gate free of a
// Redis dependency; swapping in a shared cache is a drop-in change.
type translationCache struct {
	mu      sync.Mutex
	ttl     time.Duration
	max     int
	now     func() time.Time
	entries map[string]translationEntry
}

func newTranslationCache(ttl time.Duration, now func() time.Time) *translationCache {
	return &translationCache{
		ttl:     ttl,
		max:     translateCacheMaxEntries,
		now:     now,
		entries: make(map[string]translationEntry),
	}
}

func (c *translationCache) get(key string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return "", false
	}
	if !entry.expires.After(c.now()) {
		delete(c.entries, key)
		return "", false
	}
	return entry.value, true
}

func (c *translationCache) set(key, value string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if len(c.entries) >= c.max {
		for k, entry := range c.entries {
			if !entry.expires.After(now) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= c.max {
			return
		}
	}
	c.entries[key] = translationEntry{value: value, expires: now.Add(c.ttl)}
}
