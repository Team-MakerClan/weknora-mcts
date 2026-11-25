package mcpserver

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/models/rerank"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

type stubReranker struct {
	id string
}

func (s *stubReranker) Rerank(context.Context, string, []string) ([]rerank.RankResult, error) {
	return nil, nil
}

func (s *stubReranker) GetModelName() string { return "stub" }

func (s *stubReranker) GetModelID() string { return s.id }

type stubRerankTenantService struct {
	interfaces.TenantService
	tenant *types.Tenant
	err    error
}

func (s *stubRerankTenantService) GetTenantByID(context.Context, uint64) (*types.Tenant, error) {
	return s.tenant, s.err
}

type stubModelService struct {
	interfaces.ModelService
	calls int
	model rerank.Reranker
	err   error
}

func (s *stubModelService) GetRerankModel(context.Context, string) (rerank.Reranker, error) {
	s.calls++
	return s.model, s.err
}

func newRerankTestServer(cfg *config.Config, tenants interfaces.TenantService,
	models interfaces.ModelService) *Server {
	return &Server{
		cfg:           cfg,
		tenantService: tenants,
		modelService:  models,
		rerankModels:  newRerankModelCache(),
	}
}

func rerankEnabledConfig() *config.Config {
	return &config.Config{MCP: &config.MCPConfig{SearchRerankEnabled: true}}
}

func tenantWithRerank(defaultModel, retrievalModel string) *types.Tenant {
	tenant := &types.Tenant{ID: 7}
	if defaultModel != "" {
		tenant.DefaultSettings = &types.DefaultSettings{RerankModelID: defaultModel}
	}
	if retrievalModel != "" {
		tenant.RetrievalConfig = &types.RetrievalConfig{RerankModelID: retrievalModel}
	}
	return tenant
}

func TestRerankForDisabledByDefault(t *testing.T) {
	models := &stubModelService{model: &stubReranker{id: "m"}}
	server := newRerankTestServer(&config.Config{}, &stubRerankTenantService{}, models)

	if got := server.rerankFor(context.Background(), &types.MCPEndpoint{ID: "ep", TenantID: 7}); got != nil {
		t.Fatalf("expected nil reranker when MCP config is absent, got %v", got)
	}
	if models.calls != 0 {
		t.Fatalf("expected no model resolution, got %d calls", models.calls)
	}
}

func TestRerankForEndpointAllowlist(t *testing.T) {
	cfg := rerankEnabledConfig()
	cfg.MCP.SearchRerankEndpoints = []string{"ep-a"}
	models := &stubModelService{model: &stubReranker{id: "m"}}
	server := newRerankTestServer(cfg, &stubRerankTenantService{tenant: tenantWithRerank("r1", "")}, models)

	if got := server.rerankFor(context.Background(), &types.MCPEndpoint{ID: "ep-b", TenantID: 7}); got != nil {
		t.Fatalf("expected endpoint outside the allowlist to stay disabled, got %v", got)
	}
	if models.calls != 0 {
		t.Fatalf("expected no model resolution for a disabled endpoint, got %d calls", models.calls)
	}

	if got := server.rerankFor(context.Background(), &types.MCPEndpoint{ID: "ep-a", TenantID: 7}); got == nil {
		t.Fatal("expected the allowlisted endpoint to resolve a reranker")
	}
}

func TestRerankForEmptyAllowlistEnablesEveryEndpoint(t *testing.T) {
	models := &stubModelService{model: &stubReranker{id: "m"}}
	server := newRerankTestServer(rerankEnabledConfig(),
		&stubRerankTenantService{tenant: tenantWithRerank("r1", "")}, models)

	if got := server.rerankFor(context.Background(), &types.MCPEndpoint{ID: "anything", TenantID: 7}); got == nil {
		t.Fatal("expected an empty allowlist to enable every endpoint")
	}
}

func TestTenantRerankModelIDPrecedence(t *testing.T) {
	tests := []struct {
		name string
		// DefaultSettings first, RetrievalConfig as the fallback.
		tenant *types.Tenant
		want   string
	}{
		{name: "default settings win", tenant: tenantWithRerank("default-model", "retrieval-model"), want: "default-model"},
		{name: "retrieval fallback", tenant: tenantWithRerank("", "retrieval-model"), want: "retrieval-model"},
		{name: "none configured", tenant: tenantWithRerank("", ""), want: ""},
		{name: "nil tenant", tenant: nil, want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tenantRerankModelID(tc.tenant); got != tc.want {
				t.Fatalf("tenantRerankModelID() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRerankForNoConfiguredModel(t *testing.T) {
	models := &stubModelService{model: &stubReranker{id: "m"}}
	server := newRerankTestServer(rerankEnabledConfig(),
		&stubRerankTenantService{tenant: tenantWithRerank("", "")}, models)

	if got := server.rerankFor(context.Background(), &types.MCPEndpoint{ID: "ep", TenantID: 7}); got != nil {
		t.Fatalf("expected nil when the tenant has no rerank model, got %v", got)
	}
	if models.calls != 0 {
		t.Fatalf("expected no model resolution, got %d calls", models.calls)
	}
}

func TestRerankForTenantUnavailable(t *testing.T) {
	models := &stubModelService{model: &stubReranker{id: "m"}}
	server := newRerankTestServer(rerankEnabledConfig(),
		&stubRerankTenantService{err: errors.New("db down")}, models)

	if got := server.rerankFor(context.Background(), &types.MCPEndpoint{ID: "ep", TenantID: 7}); got != nil {
		t.Fatalf("expected nil when the tenant lookup fails, got %v", got)
	}
}

func TestRerankForCachesResolvedModel(t *testing.T) {
	models := &stubModelService{model: &stubReranker{id: "m"}}
	server := newRerankTestServer(rerankEnabledConfig(),
		&stubRerankTenantService{tenant: tenantWithRerank("r1", "")}, models)
	ep := &types.MCPEndpoint{ID: "ep", TenantID: 7}

	if got := server.rerankFor(context.Background(), ep); got == nil {
		t.Fatal("expected a reranker on the first call")
	}
	if got := server.rerankFor(context.Background(), ep); got == nil {
		t.Fatal("expected the cached reranker on the second call")
	}
	if models.calls != 1 {
		t.Fatalf("expected one model resolution for a cache hit, got %d", models.calls)
	}
}

func TestRerankForNegativeCache(t *testing.T) {
	models := &stubModelService{err: errors.New("model missing")}
	server := newRerankTestServer(rerankEnabledConfig(),
		&stubRerankTenantService{tenant: tenantWithRerank("r1", "")}, models)
	ep := &types.MCPEndpoint{ID: "ep", TenantID: 7}

	if got := server.rerankFor(context.Background(), ep); got != nil {
		t.Fatalf("expected nil when model resolution fails, got %v", got)
	}
	if got := server.rerankFor(context.Background(), ep); got != nil {
		t.Fatalf("expected nil while the failure is cached, got %v", got)
	}
	if models.calls != 1 {
		t.Fatalf("expected the failure to be cached, got %d model calls", models.calls)
	}
}

func TestRerankModelCacheEntriesExpire(t *testing.T) {
	cache := newRerankModelCache()
	key := "7|r1"
	cache.storeModel(key, &stubReranker{id: "r1"}, time.Millisecond, time.Now())
	time.Sleep(5 * time.Millisecond)

	if _, ok := cache.lookup(key, time.Now()); ok {
		t.Fatal("expected the cached model to expire")
	}

	cache.storeFailure(key, time.Millisecond, time.Now())
	time.Sleep(5 * time.Millisecond)
	if _, ok := cache.lookup(key, time.Now()); ok {
		t.Fatal("expected the cached failure to expire")
	}
}

func TestMCPConfigRerankDefaults(t *testing.T) {
	var cfg *config.MCPConfig
	if cfg.SearchRerankEnabledFor("ep") {
		t.Fatal("nil config must keep rerank disabled")
	}
	if got := cfg.RerankCacheTTL(); got != config.DefaultMCPRerankCacheTTL {
		t.Fatalf("RerankCacheTTL() = %v, want %v", got, config.DefaultMCPRerankCacheTTL)
	}
	if got := cfg.RerankNegativeTTL(); got != config.DefaultMCPRerankNegativeTTL {
		t.Fatalf("RerankNegativeTTL() = %v, want %v", got, config.DefaultMCPRerankNegativeTTL)
	}
}
