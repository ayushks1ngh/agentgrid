CREATE TABLE settlement_entry (
    txn_id      text PRIMARY KEY,
    cycle_id    text NOT NULL,
    remitter    text NOT NULL,
    beneficiary text NOT NULL,
    amount      bigint NOT NULL,
    at          timestamptz NOT NULL
);
CREATE INDEX settlement_entry_cycle ON settlement_entry (cycle_id);

CREATE TABLE settlement_adjustment (
    id        text PRIMARY KEY,
    cycle_id  text NOT NULL,
    from_bank text NOT NULL,
    to_bank   text NOT NULL,
    amount    bigint NOT NULL,
    reference text NOT NULL,
    at        timestamptz NOT NULL
);
CREATE INDEX settlement_adjustment_cycle ON settlement_adjustment (cycle_id);

CREATE TABLE settlement_cycle (
    cycle_id  text PRIMARY KEY,
    start_at  timestamptz NOT NULL,
    end_at    timestamptz NOT NULL,
    positions jsonb NOT NULL,
    txn_count bigint NOT NULL,
    gross     bigint NOT NULL,
    file_key  text NOT NULL,
    file_sha  text NOT NULL,
    closed_at timestamptz NOT NULL
);

CREATE TABLE recon_exception (
    id          text PRIMARY KEY,
    txn_id      text NOT NULL,
    kind        text NOT NULL,
    bank        text NOT NULL,
    detail      text NOT NULL,
    amount      bigint NOT NULL,
    action      text NOT NULL,
    status      text NOT NULL,
    opened_at   timestamptz NOT NULL,
    resolved_at timestamptz,
    note        text NOT NULL DEFAULT ''
);
CREATE INDEX recon_exception_status ON recon_exception (status, opened_at DESC);

CREATE TABLE dispute (
    id             text PRIMARY KEY,
    txn_id         text NOT NULL,
    reason         text NOT NULL,
    raised_by      text NOT NULL,
    note           text NOT NULL,
    amount         bigint NOT NULL,
    remitter       text NOT NULL,
    beneficiary    text NOT NULL,
    status         text NOT NULL,
    recommendation jsonb,
    remedy         text NOT NULL,
    opened_at      timestamptz NOT NULL,
    due_at         timestamptz NOT NULL,
    escalated      boolean NOT NULL,
    history        jsonb NOT NULL
);
CREATE INDEX dispute_status ON dispute (status, opened_at DESC);
-- At most one live dispute per transaction and reason.
CREATE UNIQUE INDEX dispute_one_open ON dispute (txn_id, reason) WHERE status NOT IN ('REFUNDED', 'REJECTED');
