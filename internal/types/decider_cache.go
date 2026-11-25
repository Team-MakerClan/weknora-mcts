package types

import "time"

// Decider cache kinds written to decider_cache_entries. Only translation is
// written in this round; the rerank score cache is designed but not enabled.
const (
	DeciderCacheKindTranslation = "translation"
)

// DeciderCacheEntry is one L2 cache row. CacheKey is the sha256 hex of the
// versioned key material, so the source text itself is never stored here.
type DeciderCacheEntry struct {
	ID              int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	CacheKind       string    `gorm:"column:cache_kind;type:varchar(16);uniqueIndex:uq_decider_cache_entries_key,priority:1" json:"cache_kind"`
	CacheKey        string    `gorm:"column:cache_key;type:varchar(64);uniqueIndex:uq_decider_cache_entries_key,priority:2" json:"cache_key"`
	CacheVersion    string    `gorm:"column:cache_version;type:varchar(16)" json:"cache_version"`
	TenantID        uint64    `gorm:"column:tenant_id" json:"tenant_id"`
	KnowledgeBaseID string    `gorm:"column:knowledge_base_id;type:varchar(36)" json:"knowledge_base_id"`
	Model           string    `gorm:"column:model;type:varchar(128)" json:"model"`
	EngineVersion   string    `gorm:"column:engine_version;type:varchar(64)" json:"engine_version"`
	TargetLang      string    `gorm:"column:target_lang;type:varchar(16)" json:"target_lang"`
	PromptVersion   string    `gorm:"column:prompt_version;type:varchar(16)" json:"prompt_version"`
	Payload         string    `gorm:"column:payload;type:text" json:"payload"`
	HitCount        int64     `gorm:"column:hit_count" json:"hit_count"`
	CreatedAt       time.Time `gorm:"column:created_at" json:"created_at"`
	UpdatedAt       time.Time `gorm:"column:updated_at" json:"updated_at"`
	ExpiresAt       time.Time `gorm:"column:expires_at" json:"expires_at"`
}

// TableName implements gorm.
func (DeciderCacheEntry) TableName() string { return "decider_cache_entries" }

// TranslateCacheStats is the translator's cache distribution, merged into
// DeciderCounters by the gate manager.
type TranslateCacheStats struct {
	L1Hits  int64
	L2Hits  int64
	Misses  int64
	Writes  int64
	Errors  int64
	ByModel map[string]int64 // model|target_lang -> lookups (hits + misses)
}
