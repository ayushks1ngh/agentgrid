# Phase 1: Walking skeleton

**Goal.** One real payment end to end across separate processes, with the failure cases that matter already visible.

## Built
- `switch/orchestrator`: the saga (resolve VPAs, risk, ValAdd, debit hold, credit, capture) over ports: `VPAResolver`, `Router`, `Risk`, `Store`. Every step goes through `txnstate` and is written to an outbox in the same atomic step as the state change.
- `switch/memstore`, `switch/directory`: in-memory store and outbox, VPA mapper, router, per-transaction limit.
- `switch/connectx`, `switch/cmd/switchd`: ConnectRPC handler, bank client, and the switch binary with one log line per payment (ids, state, code; no VPAs or amounts).
- `bank/ledger`, `bank/service.go`, `bank/cmd/bankd`: double-entry ledger with holds, PIN check with lockout, replies cached per `(txnId, msgId)`, failure profiles `healthy`, `slow`, `lossy`, `rejecting`.
- `psp/cmd/pay`: demo client.
- `platform/`: Dockerfile and Compose with a switch and two banks.

## Run
```sh
make up                                    # SWITCH_PORT=18090 make up if 8080 is taken
go run ./psp/cmd/pay -from alice@alpha -to bob@beta -amount 250
BANK_B_PROFILE=lossy make up               # reply lost after the credit posts: ends DEEMED
make down
```

## Tested (`tests/e2e`, with `-race`)
Happy path and its outbox events; retry idempotency; same txn with a new msgId is DUPLICATE; five decline reasons; insufficient funds; wrong PIN then lockout; failed credit reverses the hold; lost debit reply and lost credit reply both DEEMED with CheckTxn showing the truth; slow bank; wrong cell and bad ids; 60 concurrent payments conserve money; proto and Go states stay aligned; the same flows over real HTTP.

## Decisions and lessons
- A bank that does the work and then loses the reply (`DropAfter`) is the case DEEMED exists for.
- The leg timeout wraps the whole call; a deadline is no answer, never a failure.
- The switch holds no balances and no account numbers: only an opaque `AccountRef`.

## Left out
DEEMED is recorded but not resolved, a failed capture is not retried, storage is in memory, no mTLS or signing, no tracing. Phase 2 takes the first two; the rest are scheduled in later phases.
