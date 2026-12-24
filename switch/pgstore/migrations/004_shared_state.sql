-- State that must be one thing across every replica of a cell's switch: the
-- audit chain and the risk counters (ADR-017).

-- The audit chain. audit_head is one row whose lock orders every append, so
-- replicas cannot fork the chain. Its first hash is audit.Genesis.
CREATE TABLE audit_head (
    id   integer PRIMARY KEY CHECK (id = 1),
    seq  bigint  NOT NULL,
    hash text    NOT NULL
);
INSERT INTO audit_head (id, seq, hash) VALUES (1, 0, '0000000000000000000000000000000000000000000000000000000000000000');

CREATE TABLE audit_record (
    seq       bigint      PRIMARY KEY,
    at        timestamptz NOT NULL,
    direction text        NOT NULL,
    peer      text        NOT NULL,
    procedure text        NOT NULL,
    txn_id    text        NOT NULL,
    msg_id    text        NOT NULL,
    kind      text        NOT NULL,
    code      text        NOT NULL,
    digest    text        NOT NULL,
    prev_hash text        NOT NULL,
    hash      text        NOT NULL
);
CREATE INDEX audit_record_txn ON audit_record (txn_id);

-- Defence in depth: the application never changes or removes a record, so the
-- database refuses to. A database administrator can drop this trigger; the hash
-- chain and the checkpoints in immutable storage are what detect that.
CREATE FUNCTION audit_record_is_append_only() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'audit_record is append-only';
END;
$$ LANGUAGE plpgsql;
CREATE TRIGGER audit_record_append_only BEFORE UPDATE OR DELETE ON audit_record
    FOR EACH ROW EXECUTE FUNCTION audit_record_is_append_only();

-- Payers' recent attempts, for velocity rules.
CREATE TABLE risk_attempt (
    payer text        NOT NULL,
    at    timestamptz NOT NULL
);
CREATE INDEX risk_attempt_payer_at ON risk_attempt (payer, at);
