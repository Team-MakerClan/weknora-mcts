package decider

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
)

// targetLang is the only translation target today. It still participates in the
// key so adding languages later cannot collide.
const translateTargetLang = "en"

// TranslateScope identifies the isolation dimensions of one translation batch.
// KnowledgeBaseID is only honoured when mcts.gate.translate_cache_kb_scope is
// on; otherwise the caller blanks it so the cache is tenant scoped.
type TranslateScope struct {
	TenantID        uint64
	KnowledgeBaseID string
}

// TranslateCacheKey returns the v2 key:
//
//	sha256(tenant \0 kb \0 textSha \0 model \0 engine \0 lang \0 prompt)
//
// Every segment is joined with NUL so values cannot bleed into each other. An
// empty engine version is normalized to "unknown" rather than dropped, keeping
// the segment count stable.
func TranslateCacheKey(
	scope TranslateScope, text, model, engineVersion, targetLang, promptVersion string,
) string {
	textSum := sha256.Sum256([]byte(strings.TrimSpace(text)))
	engine := strings.TrimSpace(engineVersion)
	if engine == "" {
		engine = "unknown"
	}
	parts := []string{
		strconv.FormatUint(scope.TenantID, 10),
		scope.KnowledgeBaseID,
		hex.EncodeToString(textSum[:]),
		model,
		engine,
		targetLang,
		promptVersion,
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}
