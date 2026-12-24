-- The trace context of the request that caused each state change, so the
-- consumers of txn.events can continue the same trace (ADR-024).
ALTER TABLE outbox ADD COLUMN traceparent text NOT NULL DEFAULT '';
