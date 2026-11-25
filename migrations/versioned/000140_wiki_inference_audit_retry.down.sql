DROP INDEX IF EXISTS idx_wiki_inferred_links_audit_retry;

ALTER TABLE wiki_inferred_links DROP COLUMN IF EXISTS next_retry_at;
ALTER TABLE wiki_inferred_links DROP COLUMN IF EXISTS retry_count;
