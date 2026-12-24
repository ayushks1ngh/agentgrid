-- Transactions owned by the orchestrator, and its transactional outbox.
-- A cell owns its own database (ADR-004), so there is no cell column here.

CREATE TABLE txn (
    id              text        PRIMARY KEY CHECK (length(id) = 32),
    pay_msg_id      text        NOT NULL,
    state           smallint    NOT NULL,
    code            integer     NOT NULL DEFAULT 0,
    payer_vpa       text        NOT NULL,
    payee_vpa       text        NOT NULL,
    amount_minor    bigint      NOT NULL,
    currency        text        NOT NULL,
    payer_bank      text        NOT NULL DEFAULT '',
    payer_ref       text        NOT NULL DEFAULT '',
    payer_name      text        NOT NULL DEFAULT '',
    payee_bank      text        NOT NULL DEFAULT '',
    payee_ref       text        NOT NULL DEFAULT '',
    payee_name      text        NOT NULL DEFAULT '',
    hold_ref        text        NOT NULL DEFAULT '',
    credit_ref      text        NOT NULL DEFAULT '',
    psp_id          text        NOT NULL DEFAULT '',
    created_at      timestamptz NOT NULL,
    updated_at      timestamptz NOT NULL,
    version         integer     NOT NULL DEFAULT 0
);

-- The sweeper looks for unfinished work by state and age.
CREATE INDEX txn_stuck ON txn (state, updated_at)
    WHERE state IN (4, 5, 9, 10, 11); -- CREDIT_SENT, CAPTURED, DEEMED, REVERSAL_PENDING, REVERSING

CREATE TABLE outbox (
    id               bigserial   PRIMARY KEY,
    txn_id           text        NOT NULL REFERENCES txn (id),
    seq              integer     NOT NULL,
    from_state       smallint    NOT NULL,
    to_state         smallint    NOT NULL,
    trigger          smallint    NOT NULL,
    code             integer     NOT NULL,
    at               timestamptz NOT NULL,
    amount_minor     bigint      NOT NULL,
    currency         text        NOT NULL,
    remitter_bank    text        NOT NULL,
    beneficiary_bank text        NOT NULL,
    psp_id           text        NOT NULL,
    relayed_at       timestamptz,
    UNIQUE (txn_id, seq)
);

CREATE INDEX outbox_pending ON outbox (id) WHERE relayed_at IS NULL;
