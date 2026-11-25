-- SQLite flavour of the MCTS knowledge-inference tables. JSONB becomes TEXT
-- (validated on read by the Go layer) and TIMESTAMPTZ becomes DATETIME.

CREATE TABLE IF NOT EXISTS wiki_inference_runs (
    id                VARCHAR(36) PRIMARY KEY,
    tenant_id         INTEGER     NOT NULL,
    knowledge_base_id VARCHAR(36) NOT NULL,
    status            VARCHAR(32) NOT NULL DEFAULT 'pending',
    scope             TEXT        NOT NULL DEFAULT '{}',
    stats             TEXT        NOT NULL DEFAULT '{}',
    error             TEXT        NOT NULL DEFAULT '',
    started_at        DATETIME,
    finished_at       DATETIME,
    created_at        DATETIME    NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at        DATETIME    NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_wiki_inference_runs_kb_status
    ON wiki_inference_runs (knowledge_base_id, status);
CREATE INDEX IF NOT EXISTS idx_wiki_inference_runs_tenant
    ON wiki_inference_runs (tenant_id);

CREATE TABLE IF NOT EXISTS wiki_inferred_links (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    run_id            VARCHAR(36) NOT NULL,
    tenant_id         INTEGER     NOT NULL,
    knowledge_base_id VARCHAR(36) NOT NULL,
    source_slug       VARCHAR(255) NOT NULL,
    target_slug       VARCHAR(255) NOT NULL,
    relation_type     VARCHAR(64) NOT NULL DEFAULT 'related_to',
    confidence        REAL        NOT NULL DEFAULT 0,
    gate_score        REAL        NOT NULL DEFAULT 0,
    evidence_hash     VARCHAR(64) NOT NULL DEFAULT '',
    rationale         TEXT        NOT NULL DEFAULT '',
    source            VARCHAR(32) NOT NULL DEFAULT '',
    judge_source      VARCHAR(32) NOT NULL DEFAULT '',
    status            VARCHAR(32) NOT NULL DEFAULT 'proposed',
    applied_at        DATETIME,
    reverted_at       DATETIME,
    created_at        DATETIME    NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at        DATETIME    NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_wiki_inferred_links_edge
        UNIQUE (run_id, source_slug, target_slug, relation_type)
);

CREATE INDEX IF NOT EXISTS idx_wiki_inferred_links_run
    ON wiki_inferred_links (run_id);
CREATE INDEX IF NOT EXISTS idx_wiki_inferred_links_kb_status
    ON wiki_inferred_links (knowledge_base_id, status);
CREATE INDEX IF NOT EXISTS idx_wiki_inferred_links_source
    ON wiki_inferred_links (knowledge_base_id, source_slug);
CREATE INDEX IF NOT EXISTS idx_wiki_inferred_links_target
    ON wiki_inferred_links (knowledge_base_id, target_slug);
