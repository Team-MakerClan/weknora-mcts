-- Content-safety columns for MCTS inferred edges: the full evidence payload,
-- the audit flags, and the hash of the block that was last written to the page.
ALTER TABLE wiki_inferred_links
    ADD COLUMN IF NOT EXISTS evidence JSONB NOT NULL DEFAULT '[]'::jsonb,
    ADD COLUMN IF NOT EXISTS needs_audit BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS audit_status VARCHAR(32) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS content_block_sha VARCHAR(64) NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_wiki_inferred_links_audit
    ON wiki_inferred_links (knowledge_base_id, audit_status);
