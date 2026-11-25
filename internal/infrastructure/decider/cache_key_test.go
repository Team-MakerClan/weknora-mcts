package decider

import "testing"

func TestTranslateCacheKeyIsolatesEverySegment(t *testing.T) {
	base := TranslateScope{TenantID: 7, KnowledgeBaseID: "kb-1"}
	key := TranslateCacheKey(base, "你好 世界", "model-a", "engine-1", "en", "v1")

	same := TranslateCacheKey(base, "  你好 世界  ", "model-a", "engine-1", "en", "v1")
	if key != same {
		t.Fatalf("whitespace should not change the key: %s != %s", key, same)
	}

	cases := map[string]string{
		"tenant": TranslateCacheKey(TranslateScope{TenantID: 8, KnowledgeBaseID: "kb-1"}, "你好 世界", "model-a", "engine-1", "en", "v1"),
		"kb":     TranslateCacheKey(TranslateScope{TenantID: 7, KnowledgeBaseID: "kb-2"}, "你好 世界", "model-a", "engine-1", "en", "v1"),
		"text":   TranslateCacheKey(base, "你好 世界！", "model-a", "engine-1", "en", "v1"),
		"model":  TranslateCacheKey(base, "你好 世界", "model-b", "engine-1", "en", "v1"),
		"engine": TranslateCacheKey(base, "你好 世界", "model-a", "engine-2", "en", "v1"),
		"lang":   TranslateCacheKey(base, "你好 世界", "model-a", "engine-1", "ja", "v1"),
		"prompt": TranslateCacheKey(base, "你好 世界", "model-a", "engine-1", "en", "v2"),
	}
	for name, other := range cases {
		if other == key {
			t.Errorf("%s change must produce a different key", name)
		}
	}
}

func TestTranslateCacheKeyNormalizesEmptyEngine(t *testing.T) {
	scope := TranslateScope{TenantID: 1}
	if TranslateCacheKey(scope, "x", "m", "", "en", "v1") !=
		TranslateCacheKey(scope, "x", "m", "unknown", "en", "v1") {
		t.Fatal("empty engine version must normalize to unknown")
	}
}
