-- ADR-093: the transaction event names the AI agent that asked for a payment from its reserve,
-- so the back office can show it. Empty for every other payment.
ALTER TABLE outbox ADD COLUMN IF NOT EXISTS agent_id text NOT NULL DEFAULT '';
