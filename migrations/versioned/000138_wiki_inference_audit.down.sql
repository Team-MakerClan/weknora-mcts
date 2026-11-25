DROP INDEX IF EXISTS idx_wiki_inferred_links_audit;

ALTER TABLE wiki_inferred_links
    DROP COLUMN IF EXISTS content_block_sha,
    DROP COLUMN IF EXISTS audit_status,
    DROP COLUMN IF EXISTS needs_audit,
    DROP COLUMN IF EXISTS evidence;
