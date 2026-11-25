package mcpserver

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/models/rerank"
	"github.com/Tencent/WeKnora/internal/types"
)

// rerankModelCacheSize bounds how many resolved rerankers a single process
// keeps. The cache key carries the tenant and model id, so a workspace that
// switches its default rerank model starts using the new one as soon as the
// old entry expires; no cross-replica invalidation is attempted.
const rerankModelCacheSize = 64

type rerankCacheEntry struct {
	model   rerank.Reranker
	expires time.Time
	failed  bool
}

// rerankModelCache memoises model resolution, including failures. The MCP
// transport is stateless, so without it every tools/call would rebuild the
// reranker client from the model configuration.
type rerankModelCache struct {
	mu      sync.Mutex
	entries map[string]rerankCacheEntry
}

func newRerankModelCache() *rerankModelCache {
	return &rerankModelCache{entries: make(map[string]rerankCacheEntry)}
}

// lookup returns a live entry. Expired entries are dropped on read.
func (c *rerankModelCache) lookup(key string, now time.Time) (rerankCacheEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return rerankCacheEntry{}, false
	}
	if !now.Before(entry.expires) {
		delete(c.entries, key)
		return rerankCacheEntry{}, false
	}
	return entry, true
}

func (c *rerankModelCache) storeModel(key string, model rerank.Reranker, ttl time.Duration, now time.Time) {
	c.store(key, rerankCacheEntry{model: model, expires: now.Add(ttl)}, now)
}

func (c *rerankModelCache) storeFailure(key string, ttl time.Duration, now time.Time) {
	c.store(key, rerankCacheEntry{failed: true, expires: now.Add(ttl)}, now)
}

func (c *rerankModelCache) store(key string, entry rerankCacheEntry, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= rerankModelCacheSize {
		c.evictLocked(now)
	}
	c.entries[key] = entry
}

// evictLocked drops expired entries first, then the entry closest to expiry,
// which keeps the map bounded without tracking access order.
func (c *rerankModelCache) evictLocked(now time.Time) {
	var oldestKey string
	var oldest time.Time
	for key, entry := range c.entries {
		if !now.Before(entry.expires) {
			delete(c.entries, key)
			continue
		}
		if oldestKey == "" || entry.expires.Before(oldest) {
			oldestKey, oldest = key, entry.expires
		}
	}
	if oldestKey != "" && len(c.entries) >= rerankModelCacheSize {
		delete(c.entries, oldestKey)
	}
}

// rerankFor resolves the reranker the MCP search_knowledge tool should use for
// this endpoint call. Every failure path returns nil so the tool degrades to
// its rerank-less behaviour instead of failing the request.
func (s *Server) rerankFor(ctx context.Context, ep *types.MCPEndpoint) rerank.Reranker {
	if ep == nil || s.cfg == nil || !s.cfg.MCP.SearchRerankEnabledFor(ep.ID) {
		return nil
	}
	if s.tenantService == nil || s.modelService == nil {
		return nil
	}
	tenant, err := s.tenantService.GetTenantByID(ctx, ep.TenantID)
	if err != nil || tenant == nil {
		logger.Warnf(ctx, "[MCP] rerank: tenant %d unavailable: %v", ep.TenantID, err)
		return nil
	}
	modelID := tenantRerankModelID(tenant)
	if modelID == "" {
		logger.Warnf(ctx, "[MCP] rerank: tenant %d has no rerank model", ep.TenantID)
		return nil
	}

	key := fmt.Sprintf("%d|%s", ep.TenantID, modelID)
	now := time.Now()
	if entry, ok := s.rerankModels.lookup(key, now); ok {
		if entry.failed {
			return nil
		}
		return entry.model
	}

	model, err := s.modelService.GetRerankModel(ctx, modelID)
	if err != nil || model == nil {
		logger.Warnf(ctx, "[MCP] rerank: load model %q for tenant %d failed: %v", modelID, ep.TenantID, err)
		s.rerankModels.storeFailure(key, s.cfg.MCP.RerankNegativeTTL(), now)
		return nil
	}
	s.rerankModels.storeModel(key, model, s.cfg.MCP.RerankCacheTTL(), now)
	return model
}

// tenantRerankModelID mirrors the retrieval precedence: the workspace default
// rerank model first, then the retrieval-specific override.
func tenantRerankModelID(tenant *types.Tenant) string {
	if tenant == nil {
		return ""
	}
	if tenant.DefaultSettings != nil {
		if id := strings.TrimSpace(tenant.DefaultSettings.RerankModelID); id != "" {
			return id
		}
	}
	if tenant.RetrievalConfig != nil {
		return strings.TrimSpace(tenant.RetrievalConfig.RerankModelID)
	}
	return ""
}
