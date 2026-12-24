# Phase 2: Failure handling

**Goal.** A payment that goes wrong ends in a correct, explainable state, with no money created or lost, however the network misbehaves.

## Built
- **Fenced CheckTxn** (ADR-013). `CheckTxnRequest.fence` makes a bank refuse any later hold or credit for the transaction (`TXN_CANCELLED`), atomically with the status reply. `CheckTxnResponse.hold_ref` lets the switch reverse a hold whose Debit reply it never saw. Both are additive; `buf breaking` passes.
- **Resume** (`switch/orchestrator/resume.go`). Moves stuck transactions forward: DEEMED is resolved from both banks' answers; CAPTURED retries the capture; REVERSAL_PENDING and REVERSING retry the reversal. Safe to call from many workers: bank calls are idempotent and the store rejects a stale write.
- **Sweeper and background loop.** `ResumeStuck` and `RunResumer`; `switchd` runs it every `SWITCH_RESUME_INTERVAL` (5s) for transactions older than `SWITCH_RESUME_MIN_AGE` (10s).
- **Bank fault injection.** `DropBefore`, `DropAfter`, and `DelayLate` (processed after the caller gave up). Randomised `Chaos` with a seed, and `SetProfile` to heal a bank mid-test.

## Resolution table
| After CheckTxn(fence) on both banks | Action | End state |
|---|---|---|
| Remitter has no hold, no credit anywhere | `CHECK_NO_DEBIT` | FAILED |
| Hold and credit | `CHECK_CREDITED`, capture | SUCCESS |
| Hold, no credit | `CHECK_NOT_CREDITED`, reverse | REVERSED |
| Credit but no live hold | stop, `ErrInconsistent` | stays DEEMED |
| A bank does not answer | retry later | stays DEEMED |

## Run
```sh
make race                                   # everything, with the race detector
go test -count=1 -race -run Chaos -v ./tests/e2e/...
```

## Tested
- Every resume path: lost debit reply, lost credit reply, request that never arrived (late debit and late credit are refused afterwards), failed capture, failed reversal, banks silent, terminal transactions untouched, the sweeper, and the background loop.
- **Chaos** (`tests/e2e/chaos_test.go`). 5 seeds, 150 payments each, many submitted up to three times at once, with random lost requests, lost replies, delayed requests and refused credits at both banks. After healing and sweeping: money conserved, nothing on hold, every transaction terminal, and both banks agree with each transaction's outcome. A second test keeps one bank down for the whole run and checks nothing is guessed.
- **Mutation checks, run by hand.** Turning the fence off makes the chaos suite fail with money created. Removing the capture in the DEEMED path fails two resume tests (the CAPTURED retry covers it in chaos, which is deliberate redundancy).

## Decisions
ADR-013.

## Left out
- No real Toxiproxy: faults are injected inside the bank, which tests the protocol logic but not TCP-level behaviour. A Toxiproxy run belongs with the Kubernetes work in Phase 4.
- No duplicate callbacks: the protocol is request and reply, so duplication is covered by retried requests (idempotency) rather than by a separate fault.
- Resolution results are not yet pushed to the PSP; the outbox records them and the notification hub (Phase 3) will deliver them.
- The store is still in memory, so a switch restart forgets everything. Phase 3 replaces it.
