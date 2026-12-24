CREATE TABLE autonomy_state (
    capability  text PRIMARY KEY,
    level       int NOT NULL,
    fingerprint text NOT NULL DEFAULT '',
    approvals   jsonb NOT NULL DEFAULT '[]',
    since       timestamptz,
    version     int NOT NULL DEFAULT 0
);
CREATE TABLE autonomy_event (
    id         bigserial PRIMARY KEY,
    capability text NOT NULL,
    at         timestamptz NOT NULL,
    by         text NOT NULL,
    kind       text NOT NULL,
    detail     text NOT NULL
);
CREATE INDEX autonomy_event_cap ON autonomy_event (capability, at DESC);
CREATE TABLE autonomy_eval (
    id            bigserial PRIMARY KEY,
    at            timestamptz NOT NULL,
    fingerprint   text NOT NULL,
    model         text NOT NULL,
    registered_by text NOT NULL,
    by_capability jsonb NOT NULL
);
CREATE TABLE autonomy_action (
    proposal_id text PRIMARY KEY,
    capability  text NOT NULL,
    at          timestamptz NOT NULL,
    outcome     text NOT NULL,
    result      text NOT NULL DEFAULT '',
    flagged     boolean NOT NULL DEFAULT false,
    flagged_by  text NOT NULL DEFAULT '',
    flag_note   text NOT NULL DEFAULT ''
);
CREATE INDEX autonomy_action_cap ON autonomy_action (capability, at DESC);
