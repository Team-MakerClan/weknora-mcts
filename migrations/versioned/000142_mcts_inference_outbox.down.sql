-- The outbox only carries trigger intent, never inferred edges. Dropping it
-- discards pending triggers but no inference result; replaying is not possible
-- after the table is gone, so drain it first if pending rows matter.
DROP TABLE IF EXISTS mcts_inference_outbox;
