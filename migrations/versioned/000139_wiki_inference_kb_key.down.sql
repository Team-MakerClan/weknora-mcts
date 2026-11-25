-- Back to one row per run. Merged duplicate rows cannot be un-merged: the run
-- that originally wrote a merged row is only preserved for the surviving row.
DROP INDEX IF EXISTS uq_wiki_inferred_links_edge;

ALTER TABLE wiki_inferred_links
    ADD CONSTRAINT uq_wiki_inferred_links_edge
    UNIQUE (run_id, source_slug, target_slug, relation_type);

DROP TABLE IF EXISTS wiki_inference_run_links;
