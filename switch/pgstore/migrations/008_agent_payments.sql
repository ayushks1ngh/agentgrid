-- ADR-087: a payment an AI agent asked for, from a reserve at the payer's bank, records the
-- agent and the reserve, so disputes and the audit trail show who asked. Empty for every other
-- payment.
ALTER TABLE txn ADD COLUMN IF NOT EXISTS agent_id   text NOT NULL DEFAULT '';
ALTER TABLE txn ADD COLUMN IF NOT EXISTS reserve_id text NOT NULL DEFAULT '';
