# Phase 0: Protocol

**Goal.** Make the network protocol the product (ADR-001): contracts first, then the two primitives everything depends on, the transaction id and the state machine.

## Built
- `api/openupi/v1/common.proto`: `Header` (api version, txnId, msgId, participant, sent_at), `Amount` in minor units, the `ResponseCode` catalogue, the `TxnState` enum.
- `api/openupi/v1/bank.proto`: `BankService` with `ValAdd`, `Debit` (a hold), `Credit`, `Capture`, `Reversal`, `CheckTxn`.
- `api/openupi/v1/switch.proto`: `SwitchService` (`Pay`, `GetTxnStatus`) and `PspCallbackService` (`NotifyStatus`).
- `core/txnid`: 128-bit id, 4 bits version, 16 bits cell (shard key), 44 bits ms time, 64 bits random. ADR-011.
- `core/txnstate`: 12 states, one transition table, `Next` and `Allowed`. ADR-012.

## Run
```sh
make lint        # buf lint
make generate    # buf generate into api/gen
make test        # includes core/txnid and core/txnstate
```

## Tested
- txnid: round trip, cell and time extraction, rejects uppercase, wrong length, bad version, time overflow.
- txnstate: the happy path, the reversal path, every DEEMED resolution, and table-wide properties: every state reachable, SUCCESS only from CAPTURED, every non-terminal state can reach a terminal one.

## Decisions
ADR-011 (id format), ADR-012 (state machine, including that a debit timeout is also DEEMED).

## Left out
`buf breaking` has nothing to compare against until `api/` is on `main`. Message signing is HTTP-level and not in the proto.
