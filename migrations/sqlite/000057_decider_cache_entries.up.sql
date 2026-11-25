-- SQLite flavour of 000141. JSONB becomes TEXT and TIMESTAMPTZ becomes
-- DATETIME, matching the other SQLite migrations. Written only when
-- mcts.gate.translate_cache_version=v2.

CREATE TABLE IF NOT EXISTS decider_cache_entries (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    cache_kind        VARCHAR(16)  NOT NULL,
    cache_key         VARCHAR(64)  NOT NULL,
    cache_version     VARCHAR(16)  NOT NULL DEFAULT 'v1',
    tenant_id         INTEGER      NOT NULL DEFAULT 0,
    knowledge_base_id VARCHAR(36)  NOT NULL DEFAULT '',
    model             VARCHAR(128) NOT NULL DEFAULT '',
    engine_version    VARCHAR(64)  NOT NULL DEFAULT '',
    target_lang       VARCHAR(16)  NOT NULL DEFAULT '',
    prompt_version    VARCHAR(16)  NOT NULL DEFAULT '',
    payload           TEXT         NOT NULL,
    hit_count         INTEGER      NOT NULL DEFAULT 0,
    created_at        DATETIME     NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at        DATETIME     NOT NULL DEFAULT CURRENT_TIMESTAMP,
    expires_at        DATETIME     NOT NULL,
    CONSTRAINT uq_decider_cache_entries_key UNIQUE (cache_kind, cache_key)
);

CREATE INDEX IF NOT EXISTS idx_decider_cache_entries_expires
    ON decider_cache_entries (expires_at);
CREATE INDEX IF NOT EXISTS idx_decider_cache_entries_tenant
    ON decider_cache_entries (tenant_id);
