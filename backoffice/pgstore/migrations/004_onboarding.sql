CREATE TABLE onboarding (
    id         text PRIMARY KEY,
    bank_id    text NOT NULL UNIQUE,
    filed_at   timestamptz NOT NULL,
    version    int NOT NULL DEFAULT 0,
    doc        jsonb NOT NULL
);
