-- SQLite flavour: JSONB becomes TEXT, BOOLEAN becomes INTEGER.
ALTER TABLE wiki_inferred_links ADD COLUMN evidence TEXT NOT NULL DEFAULT '[]';
ALTER TABLE wiki_inferred_links ADD COLUMN needs_audit INTEGER NOT NULL DEFAULT 0;
ALTER TABLE wiki_inferred_links ADD COLUMN audit_status VARCHAR(32) NOT NULL DEFAULT '';
ALTER TABLE wiki_inferred_links ADD COLUMN content_block_sha VARCHAR(64) NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_wiki_inferred_links_audit
    ON wiki_inferred_links (knowledge_base_id, audit_status);
