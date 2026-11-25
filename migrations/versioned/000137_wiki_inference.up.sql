-- MCTS knowledge inference: one row per inference run and one row per
-- inferred candidate edge. Kept separate from wiki_links so inferred edges can
-- be reverted by run_id without ever touching human-authored links.

CREATE TABLE IF NOT EXISTS wiki_inference_runs (
    id                VARCHAR(36) PRIMARY KEY,
    tenant_id         BIGINT       NOT NULL,
    knowledge_base_id VARCHAR(36)  NOT NULL,
    status            VARCHAR(32)  NOT NULL DEFAULT 'pending',
    scope             JSONB        NOT NULL DEFAULT '{}'::jsonb,
    stats             JSONB        NOT NULL DEFAULT '{}'::jsonb,
    error             TEXT         NOT NULL DEFAULT '',
    started_at        TIMESTAMPTZ,
    finished_at       TIMESTAMPTZ,
    created_at        TIMESTAMPTZ  NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ  NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_wiki_inference_runs_kb_status
    ON wiki_inference_runs (knowledge_base_id, status);
CREATE INDEX IF NOT EXISTS idx_wiki_inference_runs_tenant
    ON wiki_inference_runs (tenant_id);

CREATE TABLE IF NOT EXISTS wiki_inferred_links (
    id                BIGSERIAL PRIMARY KEY,
    run_id            VARCHAR(36)      NOT NULL,
    tenant_id         BIGINT           NOT NULL,
    knowledge_base_id VARCHAR(36)      NOT NULL,
    source_slug       VARCHAR(255)     NOT NULL,
    target_slug       VARCHAR(255)     NOT NULL,
    relation_type     VARCHAR(64)      NOT NULL DEFAULT 'related_to',
    confidence        DOUBLE PRECISION NOT NULL DEFAULT 0,
    gate_score        DOUBLE PRECISION NOT NULL DEFAULT 0,
    evidence_hash     VARCHAR(64)      NOT NULL DEFAULT '',
    rationale         TEXT             NOT NULL DEFAULT '',
    source            VARCHAR(32)      NOT NULL DEFAULT '',
    judge_source      VARCHAR(32)      NOT NULL DEFAULT '',
    status            VARCHAR(32)      NOT NULL DEFAULT 'proposed',
    applied_at        TIMESTAMPTZ,
    reverted_at       TIMESTAMPTZ,
    created_at        TIMESTAMPTZ      NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ      NOT NULL DEFAULT now(),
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
