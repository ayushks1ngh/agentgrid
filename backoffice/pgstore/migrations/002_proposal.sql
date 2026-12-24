CREATE TABLE proposal (
    id            text PRIMARY KEY,
    kind          text NOT NULL,
    subject_id    text NOT NULL,
    action        text NOT NULL,
    remedy        text NOT NULL DEFAULT '',
    advice        text NOT NULL DEFAULT '',
    rationale     text NOT NULL,
    proposed_by   text NOT NULL,
    proposed_at   timestamptz NOT NULL,
    expires_at    timestamptz NOT NULL,
    basis         text NOT NULL,
    rules         text NOT NULL,
    status        text NOT NULL,
    decided_by    text NOT NULL DEFAULT '',
    decided_at    timestamptz,
    decision_note text NOT NULL DEFAULT '',
    result        text NOT NULL DEFAULT ''
);
-- One waiting proposal per subject, enforced by the database.
CREATE UNIQUE INDEX proposal_one_pending ON proposal (kind, subject_id) WHERE status = 'PENDING';
CREATE INDEX proposal_status ON proposal (status, proposed_at DESC);
CREATE INDEX proposal_agent ON proposal (proposed_by, proposed_at);
