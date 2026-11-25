-- SQLite flavour of 000139: inferred edges become knowledge-base scoped and
-- the run -> edge associations move into wiki_inference_run_links.
--
-- SQLite cannot drop a table-level UNIQUE constraint, so the table is rebuilt:
-- rows are merged into wiki_inferred_links_kb, the old table is dropped and the
-- new one takes its name. Merge rule: earliest row survives, evidence is
-- unioned, score takes the maximum, status takes the strongest value
-- (applied > pending_review > weak > proposed > rejected > reverted).

CREATE TABLE IF NOT EXISTS wiki_inference_run_links (
    run_id     VARCHAR(36) NOT NULL,
    link_id    INTEGER     NOT NULL,
    created_at DATETIME    NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (run_id, link_id)
);
CREATE INDEX IF NOT EXISTS idx_wiki_inference_run_links_link
    ON wiki_inference_run_links (link_id);

INSERT OR IGNORE INTO wiki_inference_run_links (run_id, link_id)
SELECT run_id, id FROM wiki_inferred_links;

-- Repoint the associations of the rows that the merge is about to drop.
CREATE TABLE wiki_inferred_links_merge AS
SELECT k.id AS old_id, g.keep_id
FROM wiki_inferred_links k
JOIN (
    SELECT knowledge_base_id, source_slug, target_slug, relation_type,
           MIN(id) AS keep_id
    FROM wiki_inferred_links
    GROUP BY knowledge_base_id, source_slug, target_slug, relation_type
) g
  ON g.knowledge_base_id = k.knowledge_base_id
 AND g.source_slug = k.source_slug
 AND g.target_slug = k.target_slug
 AND g.relation_type = k.relation_type;

UPDATE wiki_inference_run_links
   SET link_id = (
       SELECT m.keep_id FROM wiki_inferred_links_merge m
        WHERE m.old_id = wiki_inference_run_links.link_id
   )
 WHERE link_id IN (
       SELECT old_id FROM wiki_inferred_links_merge WHERE old_id <> keep_id
 );

-- A run cannot hold both the survivor and a duplicate (the old run-level unique
-- constraint guaranteed it), but drop any duplicate association defensively.
DELETE FROM wiki_inference_run_links
 WHERE rowid NOT IN (
       SELECT MIN(rowid) FROM wiki_inference_run_links GROUP BY run_id, link_id
 );

DROP TABLE wiki_inferred_links_merge;

CREATE TABLE wiki_inferred_links_kb (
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
        UNIQUE (knowledge_base_id, source_slug, target_slug, relation_type)
);

WITH grouped AS (
    SELECT knowledge_base_id AS kb, source_slug AS src,
           target_slug AS tgt, relation_type AS rel,
           MIN(id) AS keep_id,
           MAX(confidence) AS max_confidence,
           MAX(gate_score) AS max_gate,
           MAX(needs_audit) AS merged_needs_audit
    FROM wiki_inferred_links
    GROUP BY knowledge_base_id, source_slug, target_slug, relation_type
)
INSERT INTO wiki_inferred_links_kb (
    id, run_id, tenant_id, knowledge_base_id, source_slug, target_slug,
    relation_type, confidence, gate_score, evidence_hash, rationale, source,
    judge_source, status, applied_at, reverted_at, created_at, updated_at,
    evidence, needs_audit, audit_status, content_block_sha
)
SELECT
    k.id, k.run_id, k.tenant_id, k.knowledge_base_id, k.source_slug, k.target_slug,
    k.relation_type, g.max_confidence, g.max_gate, k.evidence_hash, k.rationale, k.source,
    k.judge_source,
    (
        SELECT l2.status FROM wiki_inferred_links l2
        WHERE l2.knowledge_base_id = g.kb AND l2.source_slug = g.src
          AND l2.target_slug = g.tgt AND l2.relation_type = g.rel
        ORDER BY CASE l2.status
                     WHEN 'applied' THEN 0
                     WHEN 'pending_review' THEN 1
                     WHEN 'weak' THEN 2
                     WHEN 'proposed' THEN 3
                     WHEN 'rejected' THEN 4
                     ELSE 5
                 END, l2.id
        LIMIT 1
    ),
    k.applied_at, k.reverted_at, k.created_at, k.updated_at,
    COALESCE((
        SELECT json_group_array(DISTINCT je.value)
        FROM wiki_inferred_links l2,
             json_each(CASE WHEN json_valid(l2.evidence) THEN l2.evidence ELSE '[]' END) AS je
        WHERE l2.knowledge_base_id = g.kb AND l2.source_slug = g.src
          AND l2.target_slug = g.tgt AND l2.relation_type = g.rel
    ), '[]'),
    g.merged_needs_audit,
    CASE WHEN k.audit_status <> '' THEN k.audit_status
         ELSE COALESCE((
             SELECT l2.audit_status FROM wiki_inferred_links l2
             WHERE l2.knowledge_base_id = g.kb AND l2.source_slug = g.src
               AND l2.target_slug = g.tgt AND l2.relation_type = g.rel
               AND l2.audit_status <> ''
             ORDER BY l2.id LIMIT 1
         ), '')
    END,
    k.content_block_sha
FROM wiki_inferred_links k
JOIN grouped g ON g.keep_id = k.id;

DROP TABLE wiki_inferred_links;
ALTER TABLE wiki_inferred_links_kb RENAME TO wiki_inferred_links;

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
