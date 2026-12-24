# Phase 3: back office

## Built
- **Settlement** (`backoffice/settlement`): cycles built from `txn.events`, closed on schedule, file written to the object store, `settlement.cycle` published. Idempotent writes.
- **Reconciliation** (`backoffice/reconciliation`): compares the switch's view with each bank's `Report`, keeps exceptions with stable ids.
- **Disputes** (`backoffice/dispute`): triage from reconciliation evidence, maker-checker decisions, inter-bank refunds as settlement adjustments, SLA escalation.
- **Audit ledger** (`core/audit`, `switch/connectx/audit.go`): hash-chained, every switch message in and out; payments are refused while the ledger cannot be written.
- **Notification hub** (`backoffice/notify`): retry with backoff, latest-state-wins, dead-letter topic.
- **Kafka adapter** (`adapters/kafka`): the `core/eventbus` ports on franz-go.
- **`switchd` wiring**: `POSTGRES_URL` selects the Postgres store, `KAFKA_BROKERS` the Kafka bus, `AUDIT_PATH` turns on the ledger. The outbox relay now runs inside `switchd`.
- **`backofficed`** (`backoffice/cmd/backofficed`): follows the switch's events on Kafka and runs settlement, reconciliation, notifications and disputes, with periodic cycle close, reconciliation and SLA checks.
- **Admin console** (`backoffice/admin`): JSON API plus one embedded page (overview, transactions, exceptions, disputes, settlement, dead letters). Bearer token on every API route; every change needs `X-Admin-User`, which becomes the actor in the dispute history, so maker-checker holds. `backofficed` refuses to start without `ADMIN_TOKEN`.
- **Back office Postgres stores** (`backoffice/pgstore`): settlement cycles, reconciliation exceptions and disputes. `backofficed` uses them when `POSTGRES_URL` is set and falls back to memory (with a warning) when not. Own migration table (`backoffice_migrations`), so it can share the switch's database. Idempotency is in SQL (`ON CONFLICT DO NOTHING`; a partial unique index allows one live dispute per transaction and reason).
- Compose now runs Postgres, a Redpanda broker, the switch, two banks and the back office.

## Run
```sh
SWITCH_PORT=18090 BACKOFFICE_PORT=18091 docker compose -f platform/compose/docker-compose.yml up --build -d
go run ./psp/cmd/pay -switch http://localhost:18090 -from alice@alpha -to bob@beta -amount 250
# console: http://localhost:18091  token: dev-admin-token (ADMIN_TOKEN), any user name
make smoke      # does the above, checks the payment reached the console, tears down
make race       # unit and e2e tests
make test-pg    # switch and back office Postgres stores (Docker)
make test-kafka # Kafka adapter against a real broker
```

## Tested
- Admin API: token required, no-token config refuses everyone, changes need a user, dispute lifecycle with maker-checker (409 when the raiser tries to decide), reconcile and close.
- `make smoke`: a real payment through Postgres and Kafka appears in the console, reconciles with no exceptions, and is in the audit file.
- Postgres stores: duplicate record/close are no-ops, reopen keeps or resets `opened_at` as in memory, dispute history and recommendation round-trip, eight concurrent raises make one dispute. A dispute raised through the console was still there after restarting `backofficed`.
- Kafka adapter: ordering per key, retry not skip, consumer group resume (Redpanda).

## Left out
- ~~Temporal workflows are not built.~~ **Built in Phase 4, slice 12 (ADR-020):** the periodic jobs are Temporal schedules, each dispute has a durable SLA timer, and stuck payments are recovered by a workflow each. `WORKFLOW_ENGINE=local` (the default) keeps the old in-process behaviour.
- **Some back-office state is still in memory.** The projection and the notification queue are lost on restart and rebuild by replaying Kafka. Settlement cycles, disputes and exceptions are durable when `POSTGRES_URL` is set.
- No resume RPC on the switch: `ActionResume` only logs; the switch's own sweeper does the work.
- The notification hub has no PSP callback URLs in Compose (no PSP service yet), so notifications retry and then dead-letter.
- Audit verification is not shown in the console; the ledger file lives in the switch's volume.
- Console is a plain token behind HTTP: no TLS, no per-user identity provider, no roles beyond "has the token".
- Tested against Redpanda, not Apache Kafka (the Apache image crashes on this WSL2 kernel).
