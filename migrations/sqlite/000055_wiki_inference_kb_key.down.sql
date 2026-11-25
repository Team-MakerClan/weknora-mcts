-- Back to one row per run. Merged duplicate rows cannot be un-merged: only the
-- surviving row keeps the run that originally wrote it.
CREATE TABLE wiki_inferred_links_run (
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
    evidence          TEXT        NOT NULL DEFAULT '[]',
    needs_audit       INTEGER     NOT NULL DEFAULT 0,
    audit_status      VARCHAR(32) NOT NULL DEFAULT '',
    content_block_sha VARCHAR(64) NOT NULL DEFAULT '',
    CONSTRAINT uq_wiki_inferred_links_edge
        UNIQUE (run_id, source_slug, target_slug, relation_type)
);

INSERT INTO wiki_inferred_links_run (
    id, run_id, tenant_id, knowledge_base_id, source_slug, target_slug,
    relation_type, confidence, gate_score, evidence_hash, rationale, source,
    judge_source, status, applied_at, reverted_at, created_at, updated_at,
    evidence, needs_audit, audit_status, content_block_sha
)
SELECT
    id, run_id, tenant_id, knowledge_base_id, source_slug, target_slug,
    relation_type, confidence, gate_score, evidence_hash, rationale, source,
    judge_source, status, applied_at, reverted_at, created_at, updated_at,
    evidence, needs_audit, audit_status, content_block_sha
FROM wiki_inferred_links;

DROP TABLE wiki_inferred_links;
ALTER TABLE wiki_inferred_links_run RENAME TO wiki_inferred_links;

CREATE INDEX IF NOT EXISTS idx_wiki_inferred_links_run
    ON wiki_inferred_links (run_id);
CREATE INDEX IF NOT EXISTS idx_wiki_inferred_links_kb_status
    ON wiki_inferred_links (knowledge_base_id, status);
CREATE INDEX IF NOT EXISTS idx_wiki_inferred_links_source
    ON wiki_inferred_links (knowledge_base_id, source_slug);
CREATE INDEX IF NOT EXISTS idx_wiki_inferred_links_target
    ON wiki_inferred_links (knowledge_base_id, target_slug);
CREATE INDEX IF NOT EXISTS idx_wiki_inferred_links_audit
    ON wiki_inferred_links (knowledge_base_id, audit_status);

DROP TABLE IF EXISTS wiki_inference_run_links;
