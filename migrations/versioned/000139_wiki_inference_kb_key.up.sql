-- Inferred edges become knowledge-base scoped: one row per
-- (kb, source, target, relation) instead of one row per run. The run that
-- produced an edge is recorded in wiki_inference_run_links, which is what keeps
-- "revert one run" exact while the edge itself is shared.
--
-- Existing duplicate rows are merged before the new unique index is created:
-- the earliest row survives, evidence is unioned, score takes the maximum and
-- status takes the strongest value (applied > pending_review > weak >
-- proposed > rejected > reverted).

CREATE TABLE IF NOT EXISTS wiki_inference_run_links (
    run_id     VARCHAR(36) NOT NULL,
    link_id    BIGINT      NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (run_id, link_id)
);
CREATE INDEX IF NOT EXISTS idx_wiki_inference_run_links_link
    ON wiki_inference_run_links (link_id);

-- Backfill before deduplicating: every pre-existing row belongs to its run.
INSERT INTO wiki_inference_run_links (run_id, link_id)
SELECT run_id, id FROM wiki_inferred_links
ON CONFLICT DO NOTHING;

-- Merge score / status / evidence into the surviving (earliest) row.
WITH grouped AS (
    SELECT knowledge_base_id, source_slug, target_slug, relation_type,
           MIN(id) AS keep_id,
           MAX(confidence) AS confidence,
           MAX(gate_score) AS gate_score,
           bool_or(needs_audit) AS needs_audit
    FROM wiki_inferred_links
    GROUP BY knowledge_base_id, source_slug, target_slug, relation_type
), merged AS (
    SELECT g.keep_id, g.confidence, g.gate_score, g.needs_audit,
           (
               SELECT l2.status
               FROM wiki_inferred_links l2
               WHERE l2.knowledge_base_id = k.knowledge_base_id
                 AND l2.source_slug = k.source_slug
                 AND l2.target_slug = k.target_slug
                 AND l2.relation_type = k.relation_type
               ORDER BY CASE l2.status
                            WHEN 'applied' THEN 0
                            WHEN 'pending_review' THEN 1
                            WHEN 'weak' THEN 2
                            WHEN 'proposed' THEN 3
                            WHEN 'rejected' THEN 4
                            ELSE 5
                        END, l2.id
               LIMIT 1
           ) AS status,
           COALESCE(
               NULLIF(k.audit_status, ''),
               (
                   SELECT l2.audit_status
                   FROM wiki_inferred_links l2
                   WHERE l2.knowledge_base_id = k.knowledge_base_id
                     AND l2.source_slug = k.source_slug
                     AND l2.target_slug = k.target_slug
                     AND l2.relation_type = k.relation_type
                     AND l2.audit_status <> ''
                   ORDER BY l2.id
                   LIMIT 1
               ),
               ''
           ) AS audit_status,
           (
               SELECT jsonb_agg(DISTINCT e)
               FROM wiki_inferred_links l2,
                    jsonb_array_elements(
                        CASE WHEN jsonb_typeof(l2.evidence) = 'array'
                             THEN l2.evidence
                             ELSE '[]'::jsonb
                        END
                    ) AS e
               WHERE l2.knowledge_base_id = k.knowledge_base_id
                 AND l2.source_slug = k.source_slug
                 AND l2.target_slug = k.target_slug
                 AND l2.relation_type = k.relation_type
           ) AS evidence
    FROM grouped g
    JOIN wiki_inferred_links k ON k.id = g.keep_id
)
UPDATE wiki_inferred_links AS t
   SET confidence = m.confidence,
       gate_score = m.gate_score,
       status = m.status,
       needs_audit = m.needs_audit,
       audit_status = m.audit_status,
       evidence = COALESCE(m.evidence, '[]'::jsonb),
       updated_at = now()
  FROM merged m
 WHERE t.id = m.keep_id;

-- Repoint the associations of the rows that are about to be deleted.
WITH grouped AS (
    SELECT knowledge_base_id, source_slug, target_slug, relation_type,
           MIN(id) AS keep_id
    FROM wiki_inferred_links
    GROUP BY knowledge_base_id, source_slug, target_slug, relation_type
)
UPDATE wiki_inference_run_links rl
   SET link_id = g.keep_id
  FROM wiki_inferred_links l
  JOIN grouped g
    ON g.knowledge_base_id = l.knowledge_base_id
   AND g.source_slug = l.source_slug
   AND g.target_slug = l.target_slug
   AND g.relation_type = l.relation_type
 WHERE rl.link_id = l.id
   AND l.id <> g.keep_id;

-- A run cannot hold both the survivor and a duplicate (the old run-level unique
-- constraint guaranteed it), but drop any duplicate association defensively.
DELETE FROM wiki_inference_run_links a
 USING wiki_inference_run_links b
 WHERE a.run_id = b.run_id
   AND a.link_id = b.link_id
   AND a.ctid < b.ctid;

WITH grouped AS (
    SELECT knowledge_base_id, source_slug, target_slug, relation_type,
           MIN(id) AS keep_id
    FROM wiki_inferred_links
    GROUP BY knowledge_base_id, source_slug, target_slug, relation_type
)
DELETE FROM wiki_inferred_links l
 USING grouped g
 WHERE l.knowledge_base_id = g.knowledge_base_id
   AND l.source_slug = g.source_slug
   AND l.target_slug = g.target_slug
   AND l.relation_type = g.relation_type
   AND l.id <> g.keep_id;

-- Swap the old run-level unique constraint for the KB-level unique index.
ALTER TABLE wiki_inferred_links
    DROP CONSTRAINT IF EXISTS uq_wiki_inferred_links_edge;
DROP INDEX IF EXISTS uq_wiki_inferred_links_edge;
CREATE UNIQUE INDEX IF NOT EXISTS uq_wiki_inferred_links_edge
    ON wiki_inferred_links (knowledge_base_id, source_slug, target_slug, relation_type);
