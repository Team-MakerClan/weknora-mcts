-- Dropping the L2 table loses cached translations only; they are regenerated on
-- demand. Roll back after switching mcts.gate.translate_cache_version back to
-- v1, otherwise v2 keeps querying a missing table (reads degrade to misses,
-- writes only warn, but the logs stay noisy).
DROP TABLE IF EXISTS decider_cache_entries;
