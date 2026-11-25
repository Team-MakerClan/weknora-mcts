-- SQLite flavour of 000142. TIMESTAMPTZ becomes DATETIME; the partial unique
-- index is supported by SQLite and keeps the active dedupe semantics.

CREATE TABLE IF NOT EXISTS mcts_inference_outbox (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    tenant_id         INTEGER      NOT NULL DEFAULT 0,
    knowledge_base_id VARCHAR(36)  NOT NULL,
    reason            VARCHAR(32)  NOT NULL,
    status            VARCHAR(16)  NOT NULL DEFAULT 'pending',
    skip_reason       VARCHAR(64)  NOT NULL DEFAULT '',
    dedupe_key        VARCHAR(200) NOT NULL,
    attempts          INTEGER      NOT NULL DEFAULT 0,
    next_attempt_at   DATETIME,
    lease_until       DATETIME,
    last_error        TEXT         NOT NULL DEFAULT '',
    run_id            VARCHAR(36)  NOT NULL DEFAULT '',
    requested_at      DATETIME     NOT NULL DEFAULT CURRENT_TIMESTAMP,
    completed_at      DATETIME,
    created_at        DATETIME     NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at        DATETIME     NOT NULL DEFAULT CURRENT_TIMESTAMP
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
