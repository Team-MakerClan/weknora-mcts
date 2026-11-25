-- L2 cache for decider inputs shared across replicas. It is written only when
-- mcts.gate.translate_cache_version=v2; the default v1 keeps the process-local
-- cache and never touches this table.
--
-- cache_kind currently only carries 'translation'. The rerank score cache is
-- designed but not implemented in this round, so no 'rerank' rows are written.
-- cache_key is the sha256 hex of the versioned key material, so the row itself
-- never stores the source text. payload is the JSON-encoded value kept as TEXT
-- (not JSONB): it is never queried internally and TEXT avoids driver-side
-- jsonb parameter casting differences.

CREATE TABLE IF NOT EXISTS decider_cache_entries (
    id                BIGSERIAL PRIMARY KEY,
    cache_kind        VARCHAR(16)  NOT NULL,
    cache_key         VARCHAR(64)  NOT NULL,
    cache_version     VARCHAR(16)  NOT NULL DEFAULT 'v1',
    tenant_id         BIGINT       NOT NULL DEFAULT 0,
    knowledge_base_id VARCHAR(36)  NOT NULL DEFAULT '',
    model             VARCHAR(128) NOT NULL DEFAULT '',
    engine_version    VARCHAR(64)  NOT NULL DEFAULT '',
    target_lang       VARCHAR(16)  NOT NULL DEFAULT '',
    prompt_version    VARCHAR(16)  NOT NULL DEFAULT '',
    payload           TEXT         NOT NULL,
    hit_count         BIGINT       NOT NULL DEFAULT 0,
    created_at        TIMESTAMPTZ  NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ  NOT NULL DEFAULT now(),
    expires_at        TIMESTAMPTZ  NOT NULL,
    CONSTRAINT uq_decider_cache_entries_key UNIQUE (cache_kind, cache_key)
);

CREATE INDEX IF NOT EXISTS idx_decider_cache_entries_expires
    ON decider_cache_entries (expires_at);
CREATE INDEX IF NOT EXISTS idx_decider_cache_entries_tenant
    ON decider_cache_entries (tenant_id);
