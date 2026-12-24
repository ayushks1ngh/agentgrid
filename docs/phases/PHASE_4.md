# Phase 4: scale and platform

Roadmap scope: collect and QR, mandates, risk rules, Kubernetes on AWS and Azure, cells, DR region, published load targets. Built in slices; this file records each.

## Slice 1: risk rules as data
- `switch/risk`: versioned JSON rule set (ADR-014), `Engine` implementing `orchestrator.Risk`. Conditions: `amount_over`, `payer_vpa` / `payee_vpa` patterns, payer `velocity` (attempts in a window). First match declines with `RISK_DECLINED` or `LIMIT_EXCEEDED`.
- Hot reload: `RISK_RULES_PATH` turns it on, `RISK_RULES_RELOAD` sets the poll interval. An invalid file or a lower version is rejected, the rules in force stay, and the problem is logged once.
- `risk.Backtest(before, after, samples)` replays history through two rule sets and lists newly declined, newly allowed and changed-code payments.
- Compose mounts `platform/config/risk-rules.json`.

## Slice 2: payer web app (`pspd`)
- `psp/app` + `psp/cmd/pspd`: a demo PSP with a payer page (pay from a demo user, history, status badges, "Check status" and "Retry (same payment)"), a JSON API, and the `PspCallbackService` the notification hub delivers to. Compose runs it as `psp-alpha` on `${PSP_PORT:-9000}`; the back office's `PSP_URLS` points at it, so notifications no longer dead-letter.
- A payment that gets no reply shows as "No answer", never as failed; retry reuses the same `txnId` and `msgId`, so the switch cannot pay twice. DEEMED shows as "Pending, do not pay again".
- Callbacks keep the highest `seq`; duplicates and late early-stage updates change nothing.
- Amounts are parsed from text to minor units without floating point. The PIN is held in memory only to allow a retry and is never returned by the API.
- Run: `PSP_PORT=19000 SWITCH_PORT=18090 BACKOFFICE_PORT=18091 docker compose -f platform/compose/docker-compose.yml up --build -d`, open http://localhost:19000, demo PIN `1234`.

## Slice 3: risk rules in the console
- Moved the rule library to `core/risk` (no protobuf dependency); `switch/directory.RuleRisk` adapts it to `orchestrator.Risk`. `switchd` behaviour is unchanged.
- Console **Risk** tab: shows the rules in force (read from the same file, mounted read-only) and lets an operator edit a proposed rule set and **Backtest** it. Result: payments replayed, declined before and after, newly declined / newly allowed with txn ids and the rule that fired. API: `GET /api/risk/rules`, `POST /api/risk/backtest` (needs `X-Admin-User`).
- Nothing is applied by the console. Going live is still replacing the rules file, which the switch reloads.
- Replay uses the transactions the back office has seen. Events carry no VPAs (deliberate), so only amount rules are replayed; VPA and velocity rules are named as skipped. See the ADR-014 amendment.

## Slice 4: collect requests (ADR-015)
- **Protocol (additive, `buf breaking` passes):** `SwitchService.Collect`, `RespondCollect`, `GetCollectStatus`; `PspCallbackService.NotifyCollect`; `CollectState`; response codes `COLLECT_EXPIRED`, `COLLECT_DECLINED`, `COLLECT_NOT_PENDING`.
- **`switch/collect`:** the collect state machine (`PENDING` → `APPROVED` / `DECLINED` / `EXPIRED`). Nothing is held or moved while pending. Approval starts an ordinary push payment from payer to requester under a fresh txn id, so the debit-hold-before-credit saga, DEEMED handling and the fence apply unchanged and `core/txnstate` is untouched.
- **Rules it enforces:** first answer wins (compare-and-set on state); retries of `Collect` and of the last `RespondCollect` return the stored result and start nothing; a payment that definitely fails (wrong PIN, no funds, limit) returns the collect to `PENDING` so the payer can retry until expiry; a payment with no answer stays `APPROVED` and reads as pending; expiry between 1 minute and 24 hours, default 30 minutes.
- **Delivery:** the payer's PSP is told through `NotifyCollect`; a sweeper (every 5s in `switchd`) re-sends any not yet acknowledged and expires overdue requests. `SWITCH_PSPS` maps a VPA handle to a PSP, `SWITCH_PSP_URLS` gives callback addresses.
- **Payer app:** "Request money" form, a list of requests (made and received) with PIN + Approve / Decline, and "Check status".
- **Real-world mapping:** UPI "collect" (pull) requests: a merchant or friend asks, the customer approves with their PIN in their own app. A QR code is the same request or a push payment encoded as a link; that is client work on top of this.

## Slice 5: collect requests in Postgres
- `switch/pgstore` migration `002_collect.sql` and `CollectStore` (`Store.Collects()`); `switchd` uses it when `POSTGRES_URL` is set, memory otherwise. `Transition` locks the row (`SELECT ... FOR UPDATE`), so of two racing answers exactly one applies.
- `switch/collect/storetest` is a shared contract suite: the memory store and the Postgres store must behave identically (idempotent create, whole read-back, transition only from the expected state, twelve racing transitions give one winner, open lists oldest first).

## Slice 6: mandates, recurring payments (ADR-016)
- **Protocol (additive, `buf breaking` passes):** switch side `CreateMandate`, `RespondMandate`, `ExecuteMandate`, `RevokeMandate`, `GetMandate`, `PspCallbackService.NotifyMandate`, `MandateState`, `MandateFrequency`, `PayRequest.mandate_id`; bank side `RegisterMandate`, `CancelMandate`, `DebitRequest.mandate_id` and `payee_vpa`; response codes `MANDATE_INVALID`, `MANDATE_LIMIT_EXCEEDED`, `MANDATE_TOO_SOON`, `MANDATE_NOT_PENDING`.
- **The rule that shapes it: the payer's bank is the authority.** The payer approves once with the PIN; the switch passes it to the payer's bank, which checks it and stores the mandate (payee, per-debit cap, window, minimum interval). Each execution is an ordinary push payment whose `Debit` carries the mandate id and no PIN, and the bank refuses it unless the mandate is active, in window, for that payee, within the cap, and far enough from the last live debit. A buggy or compromised switch cannot take more, from someone else, or more often than the payer allowed.
- **`bank/ledger/mandate.go`:** the enforcement. A released hold (a failed payment) does not count towards the interval, so a failed attempt can be retried at once.
- **`switch/mandate`:** the request state machine (`PENDING`, `ACTIVE`, `DECLINED`, `EXPIRED`, `REVOKED`), idempotent create and respond, first answer wins, the bank is told **before** the record on revoke, only the creating PSP may execute and only the payer's PSP may revoke, a sweeper expires and re-announces. `core/txnstate` is untouched.
- **The public `Pay` call refuses `mandate_id`**, so a PSP cannot attach one to a normal payment to skip the PIN.
- **Postgres:** migration `003_mandate.sql`, `MandateStore`, and a shared contract suite run on memory and on real Postgres.
- **Payer app (API only, UI later):** `/api/mandates` to request, answer (PIN once), revoke, refresh and charge; charges appear in the payments list.
- **Real-world mapping:** UPI AutoPay / e-mandates: a gym, a utility or a subscription asks once; the customer approves with their PIN; later charges need no PIN, are capped, and can be revoked. Real systems also send a notice before each debit (not built here).

## Slice 7: load measurement and the audit bottleneck it found (`docs/LOAD.md`)
- `psp/cmd/loadgen` and `make load`: 200 payers pay 200 payees at rising concurrency in its own Compose project; afterwards it waits for the back office and **fails if the back office's count differs from what the switch said succeeded** or anything is unfinished.
- **Finding:** the first run gave about 40 payments per second, flat from 4 to 16 payers. Switching the audit ledger off gave about 590. The ledger flushed the disk once per record under a global lock.
- **Fix:** group commit. Records are ordered and written one at a time, then one flush covers everything written so far; a payment is acknowledged only after its own record is on disk; a failed write or flush makes the file refuse every later append (fail closed).
- **Result:** 40 → 484 payments per second per cell with the ledger on (645 with it off). Past 64 concurrent payers it only queues. All figures are on a shared development machine and `docs/LOAD.md` lists the caveats; there is no published target.

## Slice 8: cells and the cell router (ADR-017)
- `switch/cellrouter` and `cellrouterd`: a stateless router that reads the cell from the transaction id and forwards every switch call (payments, collect, mandates) to that cell, passing the message and headers through. Unknown cell: not found. Malformed id: invalid argument. One cell down does not stop the others; `/readyz` reports each cell.
- The PSP spreads new transactions over its cells (`SWITCH_CELLS`); a retry keeps its id and so its cell; a mandate charge is made in its mandate's cell.
- `make demo-cells`: a second switch with its own Postgres and audit volume, the router, and the PSP behind it.

## Slice 9: Kubernetes (`platform/k8s`, `platform/k8s/README.md`)
- Kustomize base, a cell template, per-cell overlays and a dev overlay; network policies; resource limits, probes, locked-down pods. `make k8s-up` / `k8s-down` / `k8s-check`.
- Starting it on a real cluster found a defect: services exited when their database was not ready yet (Compose had hidden this with `depends_on`). Both Postgres stores now retry the first connection for up to 60 seconds, with tests.

## Slice 10: shared state, so a cell's switch can run several replicas (ADR-018)
- **Audit chain in Postgres** (`audit.ChainStore`, `pgstore.AuditStore`): one locked head row orders every append across replicas, so the chain cannot fork; appends are batched per process; the table refuses updates and deletes. `auditctl verify` checks a chain.
- **Risk counters behind a port** (`risk.Counter`, `pgstore.RiskCounter`): a per-payer lock makes a velocity limit exact across replicas; each call has a timeout and an explicit decline-or-allow policy when it fails.
- **Outbox relay lock**: one relay at a time, so each event is published once instead of once per replica.
- **The PSP picks a cell by payer** so one payer's attempts always meet the same counters (found while reasoning about the counters; the earlier random choice would have let a payer exceed a limit by being split across cells).
- **Kubernetes:** two switch replicas per cell, no audit volume, rolling updates, a disruption budget; the policy tests now require shared audit and counters for any replicated switch.
- Startup waits up to `DB_CONNECT_TIMEOUT` (2 minutes) for its database.

## Slice 11: open-loop load, failure under load, and the crash recovery they found (ADR-019)
- `loadgen -rates` / `make load-open`: arrivals at fixed rates timed from when each was due, a shed cap, a knee summary, and verification against the back office and the switch's own database. `make load-failure` holds a rate and stops or freezes a service for a while.
- **Result:** one cell sustains about **350 payments per second** (median wait ~100 ms) and degrades sharply past 400; under overload throughput falls rather than plateaus. Full table and caveats in `docs/LOAD.md`.
- **Found by killing the switch under load:** payments left in INITIATED, VALIDATED, DEBIT_HELD or CREDIT_SENT were stranded for good. Fixed by one added state-machine edge (DEBIT_HELD on timeout becomes DEEMED) and `RecoverAbandoned`, which declines an abandoned INITIATED payment and sends the rest through the existing fenced resolution.

## Slice 12: Temporal workflows behind a `Workflow` port, the give-up policy, and startup probes (ADR-020)
- **The port** is `core/workflow.Engine` (`WatchDispute`, `UnwatchDispute`, `RecoverTxn`, `Every`, `Run`). Two engines pass one contract suite: `workflow.Local` (in-process, the previous behaviour, still the default) and `adapters/temporal` (Go SDK v1.31.0, server image `temporalio/temporal:1.9.1`). Nothing outside the adapter imports Temporal.
- **Three kinds of work:** **DisputeSLA** (one durable timer per dispute, moved by a signal when the stage changes, ended by a signal when the dispute ends); **TxnRecovery** (one per stuck payment: exponential backoff, one `NEEDS_ATTENTION` exception after `RECOVERY_GIVE_UP_AFTER`, then slow retries so a payment a person fixes still finishes); **periodic jobs** as Temporal Schedules (cycle close, reconciliation, dispute sweep).
- **Never in the payment path.** Starting a payment, risk, debit, credit and capture never touch Temporal. Recovery starts are best effort; the sweepers run in both modes, so a Temporal outage delays recovery and cannot lose a payment.
- **State machine:** no change in this slice (the one edge ADR-019 added is what lets abandoned payments reach DEEMED).
- **The give-up policy (a Phase 4 gap, closed):** a payment no bank can resolve, or whose banks disagree, now raises a `TxnAttention` event (new topic `txn.attention`, additive protobuf); the back office shows a `NEEDS_ATTENTION` exception that clears only when the payment is final. Inconsistent banks are reported at once.
- **Bulk resolution (a Phase 4 gap, closed):** the sweeper resolves stuck payments concurrently and drains a backlog in one tick. 2,000 pending payments after an outage: 67 s before, 5 s after.
- **Disputes re-armed on start:** `Service.Rearm` re-creates the timer of every unfinished dispute when a process starts, so even the in-process engine loses nothing across a restart.
- **Kubernetes:** a development Temporal server (single node, file database on a volume, pinned image, reachable only from the switches and the back office); `WORKFLOW_ENGINE=temporal` for the switches and the back office; **startup probes on every application workload** (see below).
- **Docs:** `docs/TESTING_STRATEGY.md`, a TODO since the beginning, is now written from what is actually done.
- **A defect found by deploying it:** pods died after *exactly 60 seconds* on a first deploy, exit code 2, no log. The services wait up to two minutes for their database or Temporal, but are not listening while they wait, and the liveness probe (60 s) killed them for being "unhealthy". Fixed with startup probes (5 minutes) and a policy test; verified by keeping a database away for 95 s while a switch started (no restart). This also explains the unexplained first-deploy restarts recorded earlier.

## Slice 13: signing and mutual TLS between participants (ADR-023)
- `core/sign`: Ed25519 over method, path, key id, time and body hash; replies are signed and bound to the request's signature; a key ring with allow-lists, validity windows and revocation; `signkeys` makes a development ring. Wired into `switchd`, `bankd`, `pspd`, `backofficed`, the CLIs and the load generator. The cell router became a byte-level proxy so a cell verifies the PSP's own signature.
- `core/tlsx`: mutual TLS with a development CA (`tlscerts`), wired into the same services and the router. `make demo-signed` runs the signed (and https) stack on Compose.
- Tests: `core/sign`, `core/tlsx`, `tests/e2e/signing_test.go`. Still development keys only: no KMS/HSM signer, no key registry service, no certificate rotation automation.

## Slice 14: distributed tracing (ADR-024)
- `core/trace`: spans, sampling, `traceparent` propagation, HTTP server and client wrappers, exporters (`log`, `otlp` over HTTP/JSON with a bounded drop-on-full queue, in-memory). Wired through `connectsign.Service` into `switchd`, `bankd`, `pspd`, `backofficed`, the CLIs and the cell router. Server spans carry `txn_id` and `msg_id`.
- Config: `TRACE_EXPORTER` (off, log, otlp, or a list), `TRACE_OTLP_ENDPOINT`, `TRACE_SAMPLE`, `ROUTER_ID`. `make demo-traced` runs Compose with Jaeger and shows one payment's trace.
- Tested: unit tests (parent and child, propagation over HTTP, sampling and honouring a sampled or unsampled parent, nil tracer, errors, OTLP payload, drop under a full queue and a dead collector, env validation) and `tests/e2e/tracing_test.go` (PSP, router, switch and both banks give one trace, every server span is the child of the caller's client span, `txn_id` is on the switch span). Mutations caught: no injection, ignoring the parent's sampling, recording unsampled spans, dropping exports, not flagging 5xx, no txn id. Live: one payment is one Jaeger trace of nine spans over `switch-1`, `bank-a` and `bank-b`.
- Left out: Kafka and back-office spans, metrics, Kubernetes manifests for a collector, span events.

## Slice 15: QR codes (ADR-025)
- `core/upiqr`: build and strictly parse `upi://pay` links. Payer app (`psp/app/qr.go`): `GET /api/qr/link`, `GET /api/qr/image` (PNG, only for this PSP's own users), `POST /api/qr/resolve`; a "QR code" section on the page to show your code (with or without an amount) and to fill the pay form from a pasted link or a picture of a code (browser `BarcodeDetector`, else paste).
- Tested: round trips including non-ASCII; the exact link shape; 21 refused links (wrong scheme or host, repeated parameters, exponents, three decimals, other currency, control characters, userinfo, fragments); the picture is a square PNG of exactly the link and is not cached; other people's addresses and bad amounts are refused; a scan fills the form but a payment without a PIN never reaches the switch; hostile links are refused without echoing them. Mutations caught: repeated parameters allowed, currency unchecked, control characters allowed, host unchecked, any address accepted, caching allowed.
- Left out: camera scanning in a mobile client, dynamic merchant codes with expiry, signed links, payee name verification.

## Slice 16: Kubernetes hardening
- Default-deny egress with per-role allow rules, entry points only through the ingress controller, a TLS `Ingress` for the PSP and console (certificate supplied from outside the repository), and a backup CronJob per database that proves each dump by restoring it. Details and the live results are in `platform/k8s/README.md`.
- Tests (`platform/k8s/hardening_test.go`): egress denied by default and never to an address or a foreign namespace; egress and ingress agree for every pod pair and port; twenty named paths that must be open or closed (a cell reaches only its own database, a bank never calls the switch, each backup reaches only its own database); the Ingress covers exactly the PSP and the console with matching TLS hosts and no certificate in the repository; every database has a backup that reads its own secret, is pinned, resource-limited, non-root and has its own volume. Mutations caught: wrong secret, shared or missing volume, overlapping runs, a dropped ingress rule, a widened egress target, an open entry point, a mismatched TLS secret or host.
- Left out: signing and mutual TLS inside the cluster, off-cluster backups, point-in-time recovery, per-pod certificates, autoscaling.

## Slice 17: signing and mutual TLS in Kubernetes
- ADR-023 said Kubernetes would turn signing and mutual TLS on; it had not. It is now on for every participant call (see `platform/k8s/README.md`): per-service identity Secrets supplied from outside the repository, `https` participant URLs, HTTPS probes, a second plain port for the payer page (`PSP_UI_ADDR`, `PSP.UIHandler`, which serves none of the protocol), and policy tests for each of those. Verified live on a throwaway cluster with zero restarts.

## Slice 18: runbook restarts inside the cluster

- `backoffice/ops/kubeapi.go`: a restarter that uses the Kubernetes API with the pod's service account. `platform/k8s/base/rbac.yaml`: a ServiceAccount and a Role allowing `get` and `patch` on the three restartable deployments only. Every other pod has no API token (`automountServiceAccountToken: false` patched onto every workload).
- The back office now runs its monitor and runbook catalogue in the cluster, and trusts the internal CA for its health checks.
- `make k8s-up` adds the `backoffice-to-kube-api` egress policy from the cluster's own endpoint.
- **Live (throwaway k3d):** scaled the router to 0; the monitor opened `SERVICE_DOWN cellrouter`; two people approved `RB-RESTART-CELLROUTER`; the Deployment's generation moved and the restart annotation was set; the run reported its verify step failing while the router was still at 0; after scaling back up the incident resolved. `auth can-i`: delete is refused, patching `bank-a` is refused, patching `cellrouter` is allowed.

## Slice 19: traces across Kafka

- `outbox.traceparent` (migration 006), `Event.Traceparent`, message headers on the bus port and the Kafka adapter, `eventbus.Traced` around the back office's consumers.
- **Tested:** the e2e payment trace now continues through the relayed events into back-office spans parented on a switch span (a mutation that drops the header fails it); the store contract checks the value survives the outbox in memory and Postgres; the wrapper handles missing and malformed headers and a nil tracer.

## Tested
- Rule order, boundary (`over` is strict), built-ins that data cannot disable, velocity per payer and window expiry, nine kinds of invalid file, the `Risk` port, backtest with out-of-order input, reload accepting a valid file and refusing an invalid one and a rollback.
- Live in Compose: a 2,500 payment declined `LIMIT_EXCEEDED` under v1; after editing the file to v2 the log showed `risk rules loaded` and the same payment passed risk, with no restart.

- PSP app: amount parsing, request contents, invalid input never reaching the switch, timeout then retry with identical ids, out-of-order and duplicate callbacks, DEEMED then refresh, HTTP API including PIN not leaking. Live in Compose: success, `LIMIT_EXCEEDED`, `WRONG_PIN`, callbacks delivered with seq, no dead letters. `make smoke` now covers it.

- Console risk: pages off until configured, rules shown, backtest result and skipped rules, the file untouched, bad rules rejected, user and token required. Live in Compose with real payments through the PSP app.

- Collect: unit tests written for the service (create and notify once, retries, bad requests, approval direction and fresh id, ten concurrent approvals make one payment, failed payment returns to pending, no-answer stays approved, decline, PIN required, expiry and sweeper, notification retry, status). All pass with `-race`. A mutation check (making the state compare-and-set ignore the expected state) makes `TestConcurrentApprovalsMakeExactlyOnePayment` fail, so that safeguard is tested.
- Collect, PSP app: request reaches the switch with the right ids and direction, bad requests never leave the PSP, both sides of one request coexist when one PSP serves both people, approve sends the PIN and shows paid, wrong PIN stays pending with a reason, PIN required, own request cannot be answered, HTTP API and no PIN in responses.
- Collect, live in Compose (real switch, banks, PSP): request, wrong PIN stays pending, right PIN pays, a second approval changes nothing, requester refresh shows paid, decline, insufficient funds stays pending with the reason, a 60-second request expires. The switch's records show exactly one successful ₹100 payment and two failed attempts.

- Collect store contract on memory and on real Postgres (`make test-pg`). Live: a request made before restarting the switch was still there afterwards and could be approved and paid.

- Mandates, bank rules (`bank/ledger`): debit inside the mandate is held with no PIN and is idempotent per transaction; over the cap, wrong payee, wrong account, unknown or empty id, before the window and at its end are refused; the interval counts live holds only; revoke and re-register behave; changed terms under an existing id are refused; a mandate debit still needs funds and respects a fence.
- Mandates, switch service: create and notify once, retries, bad requests, registration terms reach the bank (payee, cap, 23h interval for daily, window, the PIN), a wrong PIN leaves it pending and each attempt is a new bank message (otherwise the bank would replay the first answer), a silent bank leaves it pending, eight concurrent approvals give one activation, decline and expiry, execute only for the creating PSP and within the cap, pending or expired mandates cannot be executed, revoke tells the bank first and stays active if the bank is down, status only for the two PSPs, sweeper.
- Mandates, end to end against the real bank ledger (`tests/e2e`): a mandate payment moves money with no PIN, is held back until the next period, a wrong PIN at approval creates nothing, **the bank refuses over-cap, wrong-payee, revoked and expired debits even when the orchestrator is asked directly** (as a buggy switch would), a PSP cannot attach a mandate id to an ordinary `Pay`, and a lost bank reply on a mandate payment is DEEMED then resolved like any other.
- **Mutation checks on the safeguards**, each making tests fail at both the bank and the end-to-end layer: the bank ignoring the cap, the payee, revocation or the interval, and the public `Pay` accepting a mandate id.
- Live in Compose: request, charge before approval refused, wrong then right PIN, the switch restarted mid-way (mandate survived), a PIN-less charge paid, a second charge refused as too soon, an over-cap charge refused, the PIN-skip attack on the public API refused, revoke, charge after revoke refused.

- Audit group commit (`core/audit/group_test.go`): 200 concurrent appends needed 4 flushes and the file reads back as one valid chain; each append is on disk before it is acknowledged (checked on a slow disk); a lone append still flushes; a failed flush fails every waiter and every later append; a failed write breaks the file. Breaking the acknowledgement rule or the fail-closed rule makes tests fail.
- Load: about 80,000 payments across the runs with no errors, declines, failures or unknown outcomes, and the back office matched every time.
- Cell router: every one of the ten calls routes by the cell in its id to the right cell; message and headers arrive untouched; unknown cell and malformed ids reach no cell; one cell's error passes through while the other keeps working; retries land on the same cell. Routing everything to cell 1 makes four tests fail. PSP: transactions spread over cells, a retry keeps its id, a charge uses its mandate's cell.
- Live, two cells in Compose: 40 payments split 20 and 20 over two databases, each holding only its own cell's ids; a collect and a mandate completed; with cell 2 stopped, cell 1 served 10 of 20 payments while the other 10 got no answer, `/readyz` returned 503 naming cell 2, and after cell 2 returned all 10 retries succeeded; the back office saw every payment exactly once.
- Kubernetes policy tests: 12 tests on the rendered manifests; eight deliberate breakages (missing probe, literal token, two cells sharing a database secret, router missing a cell, two replicas, `:latest`, running as root, a database opened to everyone) are each caught. Live on a throwaway k3d cluster: zero restarts, payments across both cells' databases, and a probe pod blocked from every database, bank, switch, Kafka and the router while the two entry points stayed open.
- Postgres connect retry: gives up after its timeout and stops when its context ends.

- Shared audit: two replicas and sixteen workers append 400 records to one chain with no duplicated sequence number and a valid chain verified from either replica; the chain continues after a restart; the database refuses to update or delete a record; appends fail and nothing is acknowledged when the database or the store is gone (this found and fixed a race where an append after Close could wait forever).
- Shared counters: fifteen rounds of 40 simultaneous attempts over two replicas let exactly 5 through every time; an unreachable counter declines by default and allows when told to, and the built-in checks never depend on it; pruning removes only old attempts.
- Two replicas of one cell, end to end on Postgres: 400 payments, half on each replica, then one replica stopped and the survivor taking the rest; money conserved exactly, one valid audit chain of 800 records, every outbox event published exactly once by two competing relays.
- **Mutation checks, each making tests fail:** the audit head row not locked, the per-payer lock removed (only caught after I made the test adversarial: many rounds released at once; the first version passed without the lock), the relay lock always granted, a replicated switch with a file audit, memory counters, a persistent volume, one replica, Recreate strategy, no disruption budget, a replicated bank, and a random cell choice.
- Live on a throwaway k3d cluster with four switch pods: payers map to different cells, a rate limit holds across replicas, both audit chains verify from their databases, and 80 of 80 payments succeeded with a switch pod deleted mid-stream (exactly 80 rows for 80 payments, chain intact).

- Crash recovery: a payment stranded in each of seven mid-flight situations (with the banks holding exactly the facts a crash there leaves) is resolved to the right end and money is conserved; a second pass changes nothing; recent payments are untouched; a credit delayed past recovery is refused by the fence; taking over a payment still running was raced 80 times (53 takeovers; SUCCESS 46, REVERSED 18, DECLINED 16; money conserved every time, nothing left on hold). Breaking the new transition, the INITIATED decline, the fence or the age check each makes tests fail. Live: the same switch kill that stranded 11 payments now leaves none unfinished.
- Open-loop generator: arrival rate, a backlog showing as growing latency, shedding, timeouts, unique ids, and generator lag counted; breaking the "from when it was due" rule is caught.

- **Engine contract (10 cases)** on both engines: a dispute escalates once at its due time; watching again moves the timer; unwatching cancels it; an overdue dispute escalates promptly; a failing escalation is retried and counts once; a stuck payment is retried until it resolves then left alone; recovering the same payment twice runs one loop; a payment that stays unresolved raises exactly one exception and keeps being retried until fixed; 150 stuck payments resolve concurrently (about 1.7 s on a real server); a periodic job repeats and stops with the engine. Mutating the in-process engine four ways is caught.
- **Workflow logic** in Temporal's time-skipping environment (a 90-day lifetime tests in milliseconds): escalation at the due time, moved timers, close before due, an overdue dispute, retried escalation, a second stage escalating again, bounded lifetime, doubling backoff to the exact second, one give-up with the reason and a late fix, the 7-day limit, activity errors, the job run, the policy travelling with the input. Six mutations of the workflows are each caught.
- **On a real Temporal server:** a timer armed by one worker is honoured by a *different* worker started later; a recovery loop carries on across a worker restart; the engine factory chooses and validates.
- **Replay safety net:** golden histories recorded from the server replay offline against the current code; adding a step, or renaming an activity, fails the replay.
- **Orchestrator against the real banks:** recovery starts when a payment goes DEEMED and when a capture or reversal is not acknowledged and never for a payment that succeeds; a failing engine never fails a payment; `ResolveOnce` reports final or not; banks that disagree are reported at once; a payment that cannot be resolved is given up on exactly once after the deadline and not before; 120 stuck payments resolve in 0.7 s against slow banks (over 7 s sequentially). Five mutations are each caught.
- **Disputes:** raise arms the timer; every ending cancels it; the refund stage moves it; `Escalate` is idempotent and accepts early and late calls; a failing timer never fails a dispute and the sweep catches it; the sweep does not re-arm; `Rearm` arms exactly the unfinished disputes. Five mutations caught.
- **Reconciliation:** an attention note becomes one exception, repeats refresh it, a run does not clear it while the payment is stuck, it clears on any final state, a note for a finished payment or a malformed message is ignored. Two mutations caught.
- **Manifests:** the Temporal server is pinned, on a volume and reachable only from the switches and the back office; every service using Temporal names a real Service; no two cells share a task queue; startup probes outlast the services' own wait. Eight further mutations caught.
- **Live (Compose, `make demo-temporal`):** three schedules registered; five uncertain payments resolved by their workflows; a payment stranded after the credit with the bank then replaced (it forgot the hold) became a `NEEDS_ATTENTION` exception in the console 25 s later; **a dispute timer fired exactly once after both the back office and the Temporal server were stopped across its due time and restarted.** Live (throwaway k3d cluster): schedules running, workers on the back office's and both cells' queues, Temporal unreachable from a stranger pod, and pods surviving a 95 s database outage.
- **Failure under load, re-run:** paying bank frozen now clears in 5 s (67 s before); the switch kill still leaves nothing unfinished.

## Left out
- Velocity history is per process memory: it resets on restart and is not shared between switch replicas in a cell. Needs a shared counter behind a port before running more than one replica.
- No source of replayed samples yet: `Backtest` takes samples in code; nothing reads them from `txn.events` or exposes it in the console.
- No rule registry or approval flow, only a file; no per-participant or per-bank rules.
- PSP app: no login (anyone who can reach the port can pay as any demo user), history is in memory, the PIN is a plain demo value (not encrypted to a bank key), and it polls every 2s instead of pushing. It is a demo, not a deployable PSP.
- Console backtest cannot test VPA or velocity rules (events have no VPAs) and cannot publish rules; there is no approval flow. Replay covers only payments since the back office last started, because the projection rebuilds from Kafka.
- Collect: the requester is not pushed the outcome (it polls `GetCollectStatus`); no reminders, per-payer collect limits, blocking of abusive requesters, or merchant onboarding; no QR generation.
- Mandates: no pre-debit notice to the payer; the executing PSP is identified by its self-declared participant id (with signing on, the participant comes from the signing key; with it off, it is only as strong as the self-declared id); no pause or resume, no calendar months ("monthly" is four weeks), no varying amounts or schedules, the sample bank's ledger (and so its mandates) is in memory, and the payer app has no mandate page yet.
- Not started: QR codes; Terraform (none available to validate here); a disaster-recovery region; a published load target (needs production-like hardware, an open-loop test and failure injection).
- Cells: velocity limits hold within a cell, not across cells (a payer is pinned to one cell so this is exact for them, but a limit that must span cells needs a different design); a payer's cell being down fails that payer's payments rather than moving them; no participant-to-cell directory (every cell is configured with every VPA). A hard kill or node loss of a switch was not tried.
- Kubernetes: development overlay only (throwaway secrets, single-node Postgres and Redpanda), no ingress or TLS, no egress policies, no backups, never run on EKS or AKS.
- Load: one payment shape; the sample banks are fast and in memory; one machine shared by every component; failure runs hold 200 per second, not the capacity limit; no published target (still needs production-like hardware).
- Temporal: mTLS and payload encryption to the server, a clustered server with real persistence (the dev server is one node), search attributes and a Temporal view in the console, a namespace per cell. A bank that has lost a hold is now reported but not automatically repaired: a person must act (the payment keeps being retried slowly). Collect and mandates change the protocol and the state machine, so each needs `buf breaking` and an ADR first.
