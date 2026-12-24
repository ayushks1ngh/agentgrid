ALTER TABLE proposal ADD COLUMN runbook   text  NOT NULL DEFAULT '';
ALTER TABLE proposal ADD COLUMN required  int   NOT NULL DEFAULT 1;
ALTER TABLE proposal ADD COLUMN approvals jsonb NOT NULL DEFAULT '[]';
ALTER TABLE proposal ADD COLUMN version   int   NOT NULL DEFAULT 0;

CREATE TABLE incident (
    id           text PRIMARY KEY,
    kind         text NOT NULL,
    subject      text NOT NULL DEFAULT '',
    severity     text NOT NULL,
    summary      text NOT NULL,
    signals      jsonb NOT NULL DEFAULT '{}',
    status       text NOT NULL,
    opened_at    timestamptz NOT NULL,
    resolved_at  timestamptz,
    escalated    boolean NOT NULL DEFAULT false,
    escalated_to text NOT NULL DEFAULT '',
    timeline     jsonb NOT NULL DEFAULT '[]'
);
-- One open incident per kind and subject, enforced by the database.
CREATE UNIQUE INDEX incident_one_open ON incident (kind, subject) WHERE status = 'OPEN';
CREATE INDEX incident_status ON incident (status, opened_at DESC);
