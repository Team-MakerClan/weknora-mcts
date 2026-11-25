-- Failed judge/audit calls are no longer dropped: the candidate is kept as
-- audit_status='pending' with retry_count / next_retry_at so the next run or a
-- worker can re-judge it. After the retry budget is exhausted the row stays
-- needs_audit=true and unapplied for manual review.
ALTER TABLE wiki_inferred_links
    ADD COLUMN IF NOT EXISTS retry_count INTEGER NOT NULL DEFAULT 0;
ALTER TABLE wiki_inferred_links
    ADD COLUMN IF NOT EXISTS next_retry_at TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS idx_wiki_inferred_links_audit_retry
    ON wiki_inferred_links (knowledge_base_id, audit_status, next_retry_at);
