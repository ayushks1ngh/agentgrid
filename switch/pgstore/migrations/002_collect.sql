-- Collect requests (ADR-015). The payment an approval starts is an ordinary
-- row in txn; this table holds the request itself.

CREATE TABLE collect (
    id             text        PRIMARY KEY CHECK (length(id) = 32),
    msg_id         text        NOT NULL,
    payer_vpa      text        NOT NULL,
    payee_vpa      text        NOT NULL,
    amount_minor   bigint      NOT NULL,
    currency       text        NOT NULL,
    note           text        NOT NULL DEFAULT '',
    requester_psp  text        NOT NULL DEFAULT '',
    state          text        NOT NULL,
    expires_at     timestamptz NOT NULL,
    created_at     timestamptz NOT NULL,
    notified       boolean     NOT NULL DEFAULT false,
    payment_txn_id text        NOT NULL DEFAULT '',
    last_msg_id    text        NOT NULL DEFAULT '',
    last_code      integer     NOT NULL DEFAULT 0
);

-- The sweeper looks for pending requests that are overdue or not yet delivered.
CREATE INDEX collect_pending ON collect (created_at, id) WHERE state = 'PENDING';
