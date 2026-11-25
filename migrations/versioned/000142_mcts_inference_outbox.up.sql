-- Durable intent log for inference triggers that must not be lost when the KB
-- is archived, transferred or deleted. The write path only inserts a row; a
-- worker consumes pending rows when mcts.enabled is on. Terminal skipped rows
-- (soft_deleted, archived, mcts_disabled) are written directly so a disabled or
-- already-archived KB never produces a backlog.
--
-- dedupe_key is kb_id|reason|<bucket>; the partial unique index keeps one
-- active row per key while allowing a later re-enqueue after the first row
-- finishes.

CREATE TABLE IF NOT EXISTS mcts_inference_outbox (
    id                BIGSERIAL PRIMARY KEY,
    tenant_id         BIGINT       NOT NULL DEFAULT 0,
    knowledge_base_id VARCHAR(36)  NOT NULL,
    reason            VARCHAR(32)  NOT NULL,
    status            VARCHAR(16)  NOT NULL DEFAULT 'pending',
    skip_reason       VARCHAR(64)  NOT NULL DEFAULT '',
    dedupe_key        VARCHAR(200) NOT NULL,
    attempts          INTEGER      NOT NULL DEFAULT 0,
    next_attempt_at   TIMESTAMPTZ,
    lease_until       TIMESTAMPTZ,
    last_error        TEXT         NOT NULL DEFAULT '',
    run_id            VARCHAR(36)  NOT NULL DEFAULT '',
    requested_at      TIMESTAMPTZ  NOT NULL DEFAULT now(),
    completed_at      TIMESTAMPTZ,
    created_at        TIMESTAMPTZ  NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ  NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_mcts_inference_outbox_active
    ON mcts_inference_outbox (dedupe_key)
    WHERE status IN ('pending', 'processing');
CREATE INDEX IF NOT EXISTS idx_mcts_inference_outbox_due
    ON mcts_inference_outbox (status, next_attempt_at);
CREATE INDEX IF NOT EXISTS idx_mcts_inference_outbox_kb
    ON mcts_inference_outbox (knowledge_base_id, status);
CREATE INDEX IF NOT EXISTS idx_mcts_inference_outbox_requested
    ON mcts_inference_outbox (requested_at);
