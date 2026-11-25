DROP INDEX IF EXISTS idx_wiki_inferred_links_audit;

ALTER TABLE wiki_inferred_links DROP COLUMN content_block_sha;
ALTER TABLE wiki_inferred_links DROP COLUMN audit_status;
ALTER TABLE wiki_inferred_links DROP COLUMN needs_audit;
ALTER TABLE wiki_inferred_links DROP COLUMN evidence;
