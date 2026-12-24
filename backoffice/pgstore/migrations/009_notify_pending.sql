-- Results a PSP could not be told yet (ADR-110). A row goes when the PSP has it or the hub gives up.
CREATE TABLE notify_pending (
    txn_id   text        PRIMARY KEY, -- only a payment's newest state is worth sending
    seq      bigint      NOT NULL,
    psp      text        NOT NULL,
    request  bytea       NOT NULL, -- openupi.v1.NotifyStatusRequest
    attempts int         NOT NULL,
    next_at  timestamptz NOT NULL,
    last_err text        NOT NULL
);
