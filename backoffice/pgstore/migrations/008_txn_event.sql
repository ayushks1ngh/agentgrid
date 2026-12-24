-- Every transaction event the back office has seen (ADR-105). Its view of transactions is
-- rebuilt from here at start: Kafka cannot be relied on for that, because the consumer group
-- resumes where it stopped and a topic keeps events for a limited time.
CREATE TABLE txn_event (
    txn_id text        NOT NULL,
    seq    bigint      NOT NULL,
    at     timestamptz NOT NULL,
    event  bytea       NOT NULL, -- openupi.v1.TxnEvent
    PRIMARY KEY (txn_id, seq)
);
