-- Mandates (ADR-016). The payer's bank holds the authorisation and enforces
-- it; this table is the switch's record of the request and its state.

CREATE TABLE mandate (
    id            text        PRIMARY KEY CHECK (length(id) = 32),
    msg_id        text        NOT NULL,
    payer_vpa     text        NOT NULL,
    payee_vpa     text        NOT NULL,
    max_minor     bigint      NOT NULL,
    currency      text        NOT NULL,
    frequency     integer     NOT NULL,
    valid_from    timestamptz,
    valid_until   timestamptz NOT NULL,
    note          text        NOT NULL DEFAULT '',
    requester_psp text        NOT NULL DEFAULT '',
    state         text        NOT NULL,
    respond_by    timestamptz NOT NULL,
    created_at    timestamptz NOT NULL,
    notified      boolean     NOT NULL DEFAULT false,
    last_msg_id   text        NOT NULL DEFAULT '',
    last_code     integer     NOT NULL DEFAULT 0
);

-- The sweeper looks for live mandates to expire and pending ones to re-announce.
CREATE INDEX mandate_live ON mandate (created_at, id) WHERE state IN ('PENDING', 'ACTIVE');
