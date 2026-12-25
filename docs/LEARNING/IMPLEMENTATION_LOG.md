# Implementation Log

> Running log of what was built and learned.

_TODO_

## 2026-10-17
- Decided: Go, Kubernetes on AWS or Azure, planes plus cells, Temporal for long-running work, agent plane after Phase 3. See ADR-001 to ADR-010.
- Open: real-funds scope (ADR-010).

## 2026-10-17 (Phase 0 start)
- Added `api/openupi/v1` (common, bank, switch protos). `buf lint` and `buf build` pass. `buf breaking` has no baseline until `api/` is committed to `main`.
- Added `core/txnid` (ADR-011) and `core/txnstate` (ADR-012) with tests.
- Learned: `go 1.23` in `go.mod` cannot auto-download a toolchain; it must be `go 1.23.0`. The machine has Go 1.22.2, so the 1.23.0 toolchain is fetched on first use.
- Learned: buf's STANDARD lint wants one unique request and response type per RPC, so the switch status call is `GetTxnStatus` and the bank call is `CheckTxn`.
- Open: the Go module path is `github.com/ayushks1ngh/npci`, taken from the git remote. The repo is called npci but the docs say OpenUPI; decide before more modules appear.
- Open: Capture, Reversal and CheckTxn bank calls were added to the contract because the flow needs them; confirm the response-code catalogue.

## 2026-10-17 (Phase 1 walking skeleton)
- Repo stays `npci`; OpenUPI is the internal name. Module path `github.com/ayushks1ngh/npci/...`. Not worth revisiting.
- Generated Go with `buf generate` (protoc-gen-go v1.35.2, protoc-gen-connect-go v1.17.0) into `api/gen`, committed so a checkout builds without the plugins.
- Built: `switch/orchestrator` (saga over ports: VPA resolver, router, risk, store), in-memory adapters, `switchd`; `bank` (double-entry ledger with holds, idempotent service, failure profiles), `bankd`; `psp/cmd/pay`; Compose with a switch and two banks.
- 15 e2e tests pass with `-race`: happy path, retry idempotency, declines, wrong PIN and lockout, failed credit reverses the hold, lost debit reply and lost credit reply both end DEEMED with the bank's CheckTxn showing the truth, slow bank, concurrent payments conserve money, and a real-HTTP round trip.
- Learned: a bank that processes a request and then loses the reply (`DropAfter`) is the case that matters. It is why DEEMED exists. The test profile for it lives in the bank, not the switch.
- Learned: the leg timeout must wrap the whole bank call; a deadline is treated as no answer, never as a failure.
- Learned: on this machine port 8080 is already in use by something else, so Compose takes `SWITCH_PORT`.
- Known gaps, all Phase 2 or later: DEEMED is recorded but nothing resolves it yet (needs the CheckTxn poller and T+1 reconciliation); a capture that fails after the credit posted leaves the txn in CAPTURED with a DEEMED reply and no retry job; a retry that arrives while the first attempt is still running gets the in-flight state, not a wait; storage is in memory (Postgres and the outbox relay to Kafka come next); no mTLS or message signing; no tracing.

## 2026-10-17 (Phase 2)
- Resolving DEEMED needs a fence, not just a status query. Without it a late credit lands after the switch reversed the hold and money is created; the chaos run with the fence off ended at 629,529 from 600,000. ADR-013.
- The switch cannot reverse a hold it never saw a reply for, so CheckTxn returns the hold reference.
- A chaos suite that only drops requests would never have caught the fence problem. The `DelayLate` fault (processed after the caller gave up) is what exposes it. Lesson: model delayed delivery, not just loss.
- Mutation-test the tests: break the code on purpose and confirm something fails. It showed one safeguard is redundant (CAPTURED retry), which is fine, and that another (the fence) is essential.
- `time.Sleep` in the chaos test lets stragglers land before the final check; a deterministic alternative is a bank-side pending counter. Left as is.

## 2026-10-17 (Phase 3: Kafka adapter)
- Added `adapters/kafka`, a franz-go implementation of the `core/eventbus` ports. Acks from all in-sync replicas; a record is committed only after its handler succeeds; a failing handler is retried in place so nothing behind it on the partition is skipped. Delivery is at least once and ordered per key, so consumers must be idempotent.
- Tested against a real broker with `make test-kafka`: per-key ordering, retry instead of skip, and a consumer group resuming after a restart. Without `OPENUPI_TEST_KAFKA` the tests skip, so a plain `go test` passes without a broker.
- Learned: the `apache/kafka:3.8.1` image crashes on this WSL2 kernel (its coreutils die with a bus error, so the launcher script never starts the broker). `test-kafka` uses Redpanda, which speaks the Kafka protocol. A green run proves protocol compatibility, not behaviour on Apache Kafka specifically.
- Learned: `${PIPESTATUS[0]}` is bash-only and Make runs `/bin/sh`, so the first version of the target could report success on a failed run. The target now writes the output to a file and keeps the real exit code.
- Not done yet: the outbox relay and the notification hub still run on the in-memory bus; wiring them to Kafka is next. The earlier Phase 3 work (disputes, audit ledger, notification hub) has no entries here and no `docs/phases/PHASE_3.md`.

## 2026-10-18 (Phase 3: wiring, back office daemon, admin console)
- `switchd` was running on memory with no relay and no audit ledger even though all three existed. It now picks Postgres, Kafka and the ledger from env, and runs the relay. Lesson: a component with passing tests is not a component in the running system; the smoke test is what proves the wiring.
- Added `backofficed` and the admin console. The console refuses to run without a token and takes the actor from `X-Admin-User`, so the dispute maker-checker rule applies to people using the page, not just to the service tests.
- `make race` never ran the `backoffice` module: it was missing from `MODULES`. Fixed. Check this whenever a module is added.
- Go 1.22 mux: `GET /` and `/api/` conflict (neither is more specific) and panic at startup. Register the page on `/` without a method.
- The distroless image runs as non-root, so a mounted volume needs a directory owned by 65532 in the image first. Compose volumes copy ownership from the image on first use.
- Open: Temporal (see PHASE_3.md "Left out"). Back-office stores are in memory; build Postgres stores before adding durable workflows.

## 2026-10-18 (Phase 3: back office Postgres stores)
- Added `backoffice/pgstore` for settlement cycles, exceptions and disputes, selected by `POSTGRES_URL` in `backofficed`. `make test-pg` now runs it with the switch's store tests.
- One live dispute per (txn, reason) is enforced by a partial unique index, not by read-then-insert; the concurrent test (8 racing creates, one winner) is what shows it.
- Learned: Postgres returns times in the local zone and keeps microseconds, so tests compare with `Equal`, not `==`.
- Learned: `make smoke` passing did not show the back office was on Postgres; the compose change needed a restart check (raise a dispute, restart, list it).
- Open: the Temporal decision (now unblocked), no resume RPC, projection still rebuilds from Kafka on every start.

## 2026-10-18 (Phase 4, slice 1: risk rules as data)
- Phase 3 was verified and committed first (fmt, vet, race, Postgres and Kafka suites, buf lint, smoke). Temporal remains deferred from Phase 3; nothing in Phase 4 needed it.
- Added `switch/risk` (ADR-014). Strict parsing matters more than the matcher: a misspelt condition would otherwise leave a rule with no conditions that declines everything, so unknown fields and empty matches are errors.
- A reload loop must report a standing bad file once, not every tick; the first version would have logged every interval.
- Velocity counts attempts, not successes, and lives in process memory; see PHASE_4.md for why that blocks running replicas.
- Live check in Compose proved hot reload; the unit tests alone would not have shown the bind-mount edit being picked up.

## 2026-10-18 (Phase 4, slice 2: payer web app)
- Added `pspd`. It is also the first real `PspCallbackService`, so the notification hub finally delivers instead of retrying into the dead-letter topic.
- Two answers to the same payment can disagree in time: the reply to `Pay` has no `seq`, callbacks do. A late VALIDATED callback must not replace a SUCCESS the switch already returned; the rule is in `NotifyStatus` and has a test.
- A timeout in the PSP is a state ("No answer"), not an error, for the same reason DEEMED exists in the switch.
- The page builds the DOM with `textContent`, because notes and VPAs are user input.
- Learned: the existing ports and `PSP_URLS` format in `backofficed` were already shaped for this; only the service was missing.

## 2026-10-18 (Phase 4, slice 3: risk rules in the console)
- A backtest tab hit a contract limit: events carry no VPAs, so most rule kinds cannot be replayed from them. Chose to replay amount rules only and name the rest as skipped rather than silently pass them. Asking for a decision here was right: adding VPAs to events is a privacy choice, not a code detail.
- Moved `switch/risk` to `core/risk` so the back office does not import the switch (ADR-003); dropped the protobuf types for a local `Outcome`. `git mv` kept the history.
- A skipped rule must be reported on both the in-force and proposed side, otherwise a comparison looks cleaner than it is.

## 2026-10-18 (guide, demo targets)
- "localhost not working" was not a bug: every test command (`make smoke`, my own checks) ends with `down -v`, so nothing was left running, and 8080 is held by a k3d cluster. Added `make demo` / `make demo-down` on ports 18090, 18091 and 19000 that leave the stack running and wait until it answers. Lesson: a demo needs its own target; tests must not share ports with it.
- Wrote `docs/GUIDE.md` (what, why, real-world mapping, what is a stand-in). Checked its claims live before keeping them: a lossy beneficiary bank gives Pending, which resolved to SUCCESS about 15s later.
- Full re-check before the guide: fmt, vet, race (all modules), Postgres and Kafka suites, `buf lint`, `buf breaking`, smoke: all pass.

## 2026-10-18 (Phase 4, slice 4: collect, built first, tested later)
- Decided with ADR-015 to keep collect outside the transaction state machine: a collect is a request, a payment is a payment. Reusing `txnstate` would have needed new states and re-proving the fence and DEEMED paths; a separate small machine in front reuses all of them for free.
- A collect id and its payment id must differ. A wrong PIN ends a payment for good, but the payer should be allowed to try again; if the collect id were the payment id the retry could never start.
- First answer wins needs an atomic compare-and-set in the store, not a read then a write; the ten-way concurrent test is written to catch that.
- I first wrote a placeholder "PIN tries" guard that always returned true. It did nothing, so it was replaced with the real rule (any definitely failed payment returns the collect to pending) rather than left as dead configuration.
- Adding RPCs to a service breaks every hand-written implementer at compile time; embedding the generated `Unimplemented...Handler` keeps them building and makes the new calls answer "unimplemented" until wired. One test fake needed it.
- State: code written and compiled across all modules; new tests written but not yet run, by agreement (build first, test later). The running demo still has the old build until `make demo` is run again.

## 2026-10-18 (collect: testing)
- Unit tests passed first time, which proved little; a mutation (compare-and-set ignoring the expected state) was caught by the ten-way concurrency test, so the safeguard is genuinely covered.
- The live run found a bug no unit test had: in the demo one PSP serves both Alice and Bob, so the requester's copy and the payer's copy of a request share a collect id, and the incoming copy was dropped as "already seen". Fixed by keying each side separately (`in:` / `out:`), with a regression test. Lesson: a demo topology that is simpler than production (one PSP for both parties) can hide or create bugs; test the shape you ship.
- Observed, not changed: approving an already-approved request returns the switch's `COLLECT_NOT_PENDING`, but the page shows the current state ("Approved and paid"). No second payment is made (one SUCCESS in the switch's records), but the message could say "already answered".
- Full re-run: fmt, vet, race on all modules, Postgres, Kafka, buf lint and breaking, smoke.

## 2026-10-18 (collect in Postgres)
- Wrote the store contract once (`collect/storetest`) and ran it against memory and Postgres, so the two cannot drift. The racing-transition case is the one that matters: in Postgres it needs `FOR UPDATE`, otherwise two approvals both read PENDING.
- Restart check done live, not just in tests: request, restart the switch, approve, paid.

## 2026-10-18 (Phase 4, slices 5 and 6: collect in Postgres, mandates)
- Mandates are where the PIN stops being checked on each payment, so the design question was who enforces the limits. Decision (ADR-016): the payer's bank, not the switch. The switch also checks, but only so obvious errors fail early; the bank's check is the one that counts, and the tests go around the switch to prove it (orchestrator called directly with a mandate id).
- Mutation-tested the safeguards on purpose: remove the bank's cap, payee, revocation or interval check, or let public `Pay` accept a mandate id, and tests fail in both the bank and end-to-end layers. Tests that pass on first run prove little until you break the code.
- The bank caches replies per (txn id, msg id). Registering a mandate on a retry with the same message id would replay a cached WRONG_PIN forever, so the bank message id carries the payer's own message id: a new PIN attempt is a new message. A unit test pins this.
- A released hold must not count towards the minimum interval, or one failed payment would block the next attempt for a day.
- Revoke must reach the bank before the switch's record changes. If it were the other way round and the bank call failed, the switch would believe the mandate revoked while the bank still honoured it.
- Added the shared store-contract pattern for mandates as for collect; the racing-transition case needs `FOR UPDATE` in Postgres.
- A console that looked empty after a switch restart was consumer lag, not a bug: it caught up seconds later. Check twice before chasing.
- Naming clash: the switch and bank both wanted `RevokeMandate*` messages in one protobuf package; the bank's became `CancelMandate*`.

## 2026-10-18 (Phase 4, slices 7 to 9: load, cells, Kubernetes)
- **Measure before you publish a number.** The first load run said 40 payments a second, flat as concurrency rose and with latency growing in step: the signature of one serialised step. Turning the audit ledger off (590) pointed at it; group commit fixed it (484 with it on). Without the load test that cap would have gone unnoticed until a real load hit it.
- Group commit keeps the guarantee that matters: acknowledged means on disk. The old code also had a latent flaw (a failed flush could leave a line the in-memory chain did not know about); the new file fails closed instead.
- The load verifier first gave up too early because the back office consumes events behind the switch. The wait is itself a measurement (17 to 37 seconds behind after a minute of full load), so it now waits and reports it.
- A stateless router is only possible because the cell is inside the id (ADR-011). Choosing that early is what made this a small package.
- A mandate lives in one cell, so a charge must be taken in the cell of its mandate; the PSP's random cell choice had to be bypassed there, with a test.
- **Compose hides startup ordering; Kubernetes does not.** Services exited because their database was not ready (`no such host`: a headless Service has no DNS record until its pod is ready). Fixed in the apps with a bounded retry rather than with init containers, so every deployment target gets it.
- **My own test helper passed vacuously.** yaml.v3 decodes nested maps into the parent's named type, so my `map[string]any` assertions silently failed and the first policy test run looked fine for the wrong reason. Mutation checks (eight deliberate manifest breakages) are what exposed that two of my edits had not applied and that the tests are real. A test you have not seen fail is not yet a test.
- The shared dev k3d cluster's storage provisioner has been stopped for months (a pre-existing fault). Rather than change a system component I was not asked to touch, I deleted my namespace there and tested on a throwaway cluster created without switching the kube context, then deleted it and checked the original was unchanged.
- One replica per workload is a finding, not a default: the audit ledger is a single hash chain on one volume and the risk counters are in process memory. A test fails if a replica count is raised without that being a decision.
- Not done, said plainly: Terraform (no way to validate it here), a DR region, an open-loop load test.

## 2026-10-18 (Phase 4, slice 10: shared state, several switches per cell)
- Wrote the sharing in the order that mattered most: first the thing that can corrupt (the audit chain), then the thing that can be gamed (the counters), then the thing that is merely wasteful (duplicate relays).
- **The audit chain can only be ordered by a lock somewhere**, so the lock moved from a process to one database row. A commit per record would then cap a cell at one commit per round trip, so each process batches: the same group-commit idea as the file store, one level up. It was not slower than the file under load (the cost I expected did not appear).
- **A passing mutation test is not the same as a strong one.** Removing the per-payer lock from the counter left the first version of the velocity test green, because 40 attempts released one by one rarely collide. Rewriting it as fifteen rounds with all attempts released at one instant made it fail at once (10 allowed instead of 5). The weak test would have let a real over-limit bug through.
- The shared-store tests also found a genuine concurrency bug in my own code: an append after Close could land in the request channel's buffer and wait forever. Found by repeating the test, fixed so a closed store always answers and prefers a real result if one arrives.
- **Counters shared within a cell are not shared across cells**, so a PSP that picked cells at random would let a payer split their attempts and beat a limit. The cell must be a function of the payer. Thinking through where state lives found this; no test would have, because each part was correct on its own.
- Rules reach pods through a ConfigMap and then a poll, so for a minute or more replicas can run different rule versions. A live run showed it (declines from a pod still on the old rules) and a first read of the numbers blamed the wrong thing; the check that settled it was reading each pod's own log for the version it had loaded.
- Cold-start restarts on the very first deploy to a fresh cluster were seen twice and could not be reproduced: a second cold start, a database outage mid-life, a database that never arrives, an unreachable Kafka, and 18 simultaneous cold starts on an empty database were all clean. The likely cause is first-time image pulls outrunning the old 60 second wait; the wait is now 2 minutes and configurable. The exit code of those crashes (2, with no log) was never explained, so this is recorded as an open observation, not a fixed bug.
- Tested only a graceful pod deletion, not a SIGKILL or node loss.

## 2026-10-18 (Phase 4, slice 11: open-loop load, failure under load, crash recovery)
- **A closed-loop load test cannot find the breaking point.** It reported 485 payments per second; the open loop shows users stop getting a normal answer at about 350 and that throughput *falls* past 400. The two numbers answer different questions; only the second is a capacity.
- **The measurement has to count from when a request was due.** I first wrote a test for that, broke the rule on purpose, and the test still passed: my fake put the queueing inside the call, where both ways of timing agree. The property only matters when the generator itself falls behind, so I added a hook to simulate that and set the assertion from the observed numbers. A mutation that survives means the test was measuring something else.
- **Failure injection found a real hole that chaos tests had not**, because they dropped replies and requests but never killed the process that owns a payment. The recovery code's own comment ("every other non-terminal state is either mid-flight in Pay or finishes by itself") was an untested assumption. Writing down why you believe a state is safe is useful; checking it by killing the process is better.
- The fix is one added state-machine edge plus a sweep that reuses the fenced resolution that was already proven. Where there is a correct, tested way to decide what happened, route new cases into it instead of writing a second one.
- **The race test first proved nothing.** The takeover rarely landed on a running payment (8 of 40, all ending SUCCESS). Counting takeovers inside the test, then slowing the banks and spreading the timing, gave 53 of 80 with every kind of ending. A concurrency test should assert that the race happened.
- **`stop` and `pause` test different things.** Killing a sample bank loses its in-memory holds, which leaves payments stuck in CAPTURED; freezing it loses nothing and everything resolves. Reading the first result as a switch bug would have been wrong; reading it as nothing would have hidden a real policy gap (no give-up when a bank has no record of a hold).
- Verification under overload had to change: requests that timed out at the client are still processed, so "client-seen successes equals back-office successes" is false by design there. The new check allows more successes than the client saw and requires every answered payment to exist, nothing unfinished, and no more than were sent.
- Resolving about 2,000 pending payments after a long outage took about a minute (500 per sweep, every 5 s). Customers see "pending" for that long.

## 2026-10-18 (Phase 4, slice 12: Temporal, the give-up policy, and the 60-second kill)
- **Read what the docs actually said first.** ADR-005 named four things (reversals, deemed resolution, reconciliation, dispute SLAs) and a `Workflow` port. The design that follows is narrow on purpose: one small port, three kinds of process, never in the payment path, and the old sweepers kept as the safety net, so Temporal being down costs time, not payments.
- **Pinned the SDK to what the project can build.** The newest Temporal SDK needs Go 1.26; this repository is on 1.23.0. Bumping the whole toolchain for one dependency would have been a silent project-wide change, so an older SDK (v1.31.0) and an exact server image were pinned and the reason written into the ADR.
- **One contract suite, two engines, and the real server disagreed with my timings.** The in-process engine passed on the first run; the real server exposed that Temporal's timers have about a second of granularity, so 20 ms retries are not something it can honour. The suite now takes its timing as a parameter. It also found a real workflow bug the time-skipping tests could not: starting a dispute workflow with `SignalWithStart` delivers a rearm signal for the very due time it started with, which reset the escalated flag and escalated twice when the timer had already fired. A rearm to an unchanged time must be a no-op.
- **Durability needs its own tests.** The shared contract cannot show that a timer outlives the process, so two tests do: a timer armed by one worker is acted on by a different worker, and a recovery loop continues across a restart. Live, a dispute fired exactly once after the back office and the Temporal server were both down across its due time.
- **Replay is the safety net for workflows.** Changing the steps of a workflow breaks executions already running, so golden histories recorded from a real server are replayed offline; adding a sleep or renaming an activity fails them.
- **The most valuable find came from deploying, not testing.** Pods died at exactly 60 seconds, exit code 2, no log, only on a first deploy. That is liveness-probe arithmetic (10 s + 6 x 10 s) meeting a service that was, by my own design, waiting two minutes for its database. The two settings were each correct and together wrong. It also explained the first-deploy restarts I had recorded as unexplained. Lesson: when a failure repeats at an exact duration, look for a timeout of that size.
- **A test helper that makes a file on a volume fails silently with the wrong owner.** The Temporal image runs as a non-root user and a fresh named volume is root-owned; mounting the volume on the image's own home directory inherits the right owner.
- Closed two recorded gaps along the way (nothing gave up on an unresolvable payment; a backlog took a minute to clear) and measured them: 67 s to 5 s.
- Wrote `docs/TESTING_STRATEGY.md`, which had been a TODO since the first commit, from the practices that actually caught bugs here.

## 2026-10-19 (Agent plane A1, slice 1: tools before models)
- Started the agentic conversion at the boundary, not the model: a tool registry that only accepts read tools, an identity and allow-list policy, a kill switch, an audit of every call, and an MCP server. Whatever model comes later can do only what these allow, so this is the part worth testing hard first.
- **A flaky test that was the test's fault.** `TestAuditLedgerRecordsEveryMessage` failed about one run in three: it looked for the demo PIN "1234" in a dump of the whole record, and four digits occur by chance in 64-character hex hashes. Fixed by looking only at the non-hex fields. Lesson: a check for a short string in a blob that contains hashes is a coin toss.
- **The end-to-end test found what unit tests could not**: the console says `TXN_STATE_DEEMED`, my tools said `DEEMED`. My fake console returned what I assumed. Run against the real thing once.
- Least privilege by construction: the agent holds a read-only console token that the console accepts for GET only, so even a bug in the tools cannot change anything. Mutation check: accept it for POST and a test fails.
- Free text typed by a customer (a dispute note) is untrusted input that a model could read as an instruction, so no tool returns it.
- My first audit claim was stronger than my code (the read had already happened when the audit write failed); corrected in the code comment, ADR-021 and the phase doc instead of leaving the claim.
- Live on Compose, the first call after start said "not found" because the back office was still catching up from Kafka; the projection is a replay, so a fresh stack is empty for a while.

## 2026-10-19 (Agent plane A1, slices 2 and 3: timeline, model gateway, /ask)
- Slice 2 exposed a slice 1 mistake: the console's transaction view holds bank ids, not VPAs, so the masking I added hid harmless data. Mask by what the value is (contains `@`), not by the field it sits in.
- **A dependency's Go requirement is a design input.** The newest Anthropic Go SDK needs Go 1.24; the repository is on 1.23.0. Instead of bumping the toolchain I scanned the SDK's releases for the newest one on `go 1.23.0` (v1.46.0). The price: no server-side refusal fallback, which only newer SDKs have; a refusal is reported as an error, and that is written down.
- The vendor SDK lives in its own adapter module and the binary that joins the adapter and the agent core is a third module, so the core cannot import the vendor by accident.
- Reasoning blocks from the model must be sent back unchanged; rather than teach the runtime about them, each message carries an opaque adapter-owned record. The adapter test checks the signature of a reasoning block survives; ignoring the record makes it fail.
- A prompt-injection scenario is a test, not a hope: a model that asks for a tool outside the agent's list is told "not allowed", the call is audited as denied, and the tool never runs. What the standing text says is secondary to what the code enforces.
- Limitation, said plainly: no API key here, so the model path ran only against a fake Messages API. Tests prove the plumbing, limits and request shape; they do not prove answer quality.

## 2026-10-20 (Phase 4, slice 13: signing and mutual TLS)
- **Sign the wire bytes, not the message.** Signing a re-encoded protobuf needs a canonical form that two languages will disagree on; signing the exact body bytes needs none and leaves `api/` unchanged.
- **A reply is part of the conversation.** A signed reply that does not cover the request's signature can be moved to another request, so the reply signature includes it. A reply that fails verification is treated as a lost reply, which the switch already turns into `DEEMED`; believing a forged "declined" is the dangerous outcome.
- **A proxy that re-encodes breaks signatures.** The cell router had to become a byte-level proxy; routing still works because the cell is inside the txn id (ADR-011).
- **Identity comes from the key, not from `participant_id` in the message**; the two must match, which closes self-declared identity for mandates when signing is on.
- Replay is bounded by the time window and made harmless by idempotency on `txnId + msgId`, so no nonce store is added to the payment path.
- Not done: KMS/HSM signers, a key registry, certificate rotation automation.

## 2026-10-21 (Phase 4, slice 14: tracing)
- **Tracing is an exporter port plus a header format.** The W3C `traceparent` header is the whole interop story; OTLP over HTTP with JSON is something the standard library can speak, so no binary needed a vendor SDK (the same reasoning as the Temporal and Anthropic version pins).
- **A tracer must never be able to hurt a payment.** The exporter queue is bounded and drops, and a test with a dead collector checks that a thousand exports return at once and are counted.
- **Order of wrappers matters.** Tracing sits outside signing on both sides so a refused or unverifiable call still shows up and the client span covers reply verification.
- **The end-to-end test passed on its first run, so I broke it on purpose** (no header injection, no txn id) to see it fail; both were caught.
- Live, the first thing worth checking was the shape, not the count: one payment, one trace, nine spans, each bank span the child of the switch's client span.
- Gap said plainly: the trace stops at Kafka, so the back office's processing is not in it.

## 2026-10-21 (Phase 4, slice 15: QR)
- **A QR code is a way to type less, not a new payment path.** Keeping it as a link that fills the form meant no protocol change, no `buf breaking`, and the PIN step still protects the payer.
- **The attack on a scanned code is ambiguity.** Two `pa` parameters, an exponent in the amount, a name that reads like an instruction: each is a way for the scanner and the payer to see different things, so the parser refuses them instead of picking one.
- **Show the address, not the name.** The name in a code is the printer's claim.
- A survivor in the mutation run (the `no-store` header) was a real gap in the test, not in the code; the test now checks it.

## 2026-10-21 (Phase 4, slice 16: Kubernetes hardening)
- **Check that two halves of a rule agree, not each half.** An egress rule with no ingress rule is silently dead, and the reverse is blocked from the other side. One test evaluates the rendered policies for every pod pair and port, and it found two real gaps at once (the broker and Temporal reaching themselves by their Service address).
- **My first test change was wrong in an instructive way.** The existing "who can reach Temporal" test started failing because my new egress policy for Temporal also selected it. The fix was to be explicit about policy type, not to loosen the test.
- **A backup that was never restored is a hope**, so each run restores into a scratch database and compares before keeping the file.
- **Live deployment found a race no manifest test could**: a new pod's network policy takes seconds to reach its node, so the first connection is refused. The job now waits for its database.
- Reading the pod's own labels back from the cluster, then reproducing with a hand-made pod carrying the same labels (which connected) is what pointed away from the policy and at timing.
- Said plainly: Kubernetes still runs without signing or mutual TLS between services, although ADR-023 says it will; that is the next step for the platform.

## 2026-10-21 (Agent plane A2: agents propose, people decide)
- **The first write path is the one to over-design.** Rather than a tool that rules on disputes with a confirmation prompt, the agent can only add a row that says what it suggests; the back office is the only thing that acts, and only for a named person. Three tokens (read, propose, admin) mean each credential can do one kind of thing, and tests try every cross-use.
- **Check the world again at approval.** A proposal is a claim about a state; by the time a person reads it the state may have moved. A fingerprint of the subject at proposal time makes a stale approval fail closed.
- **"Carried out as the person" is the point.** Approving calls the same `Decide` a person would, so the four-eyes rule (the raiser cannot rule) and the history entry come for free, and the agent never appears as the decider.
- **My first test of the claim was racy and a mutation survived.** A barrier-based test only sometimes lost the race it was meant to force. A deterministic test that hands the second approver a stale read isolated the claim and killed the mutation. Lesson: when a mutation survives, write the test that makes the dangerous case certain instead of likely.
- **A written audit comes before the action for anything that changes something.** This was noted in A1 as a future requirement; now `started` is written first and a failed write means the tool does not run.
- **Said plainly: no model was used.** Scripted models prove the tool calls, limits and refusals. They say nothing about whether the suggestions are any good. Before A6's autonomy, an evaluation set is needed.
- A small timestamp inconsistency in the audit (the "started" record had a later time than the final one) came from reading the clock twice; it now reuses the call's own time.

## 2026-10-21 (Agent plane A3: incidents and runbooks)
- **Keep detection out of the model.** The monitor is thresholds and hysteresis over numbers the system already has; the agent reads the incident and suggests a procedure. A wrong suggestion costs a person a click; a wrong detection by a model would cost trust in every incident.
- **A catalogue is data, so the code must not trust it.** The loader refuses anything unknown, the executor re-validates every step, and the dangerous operation (restart) needs a listed workload, named subjects and two approvers, enforced at load time. A test pins the set of operations so adding one cannot happen quietly.
- **A test that passes for the wrong reason is worse than no test.** My refusal tests used the id `RB-A`, which the id rule rejects, so each case "failed" before reaching the rule it was meant to check. Mutating each rule showed which ones were not really tested, and they were fixed. Lesson, again: break the code on purpose to see the test fail for the reason you think.
- **Multi-approval exposes lost updates.** The single claim stopped a double run, but two first approvers could overwrite each other's record. A version on every write made the store refuse a write from an old read; the Postgres test proves it against a real database.
- **Say what is not wired.** Restarts work from a workstation against a real cluster, but the back office pod has no `kubectl` or permissions, and an egress policy blocks the API server. The honest status is "adapter proven, in-cluster not done".
- **No model was used.** As in A2, scripted models prove the plumbing and the refusals, not the quality.

## 2026-10-21 (Agent plane A4: bank onboarding)
- **Decide who is trusted before deciding what to build.** An agent that writes adapter *code* from an untrusted document is the worst design: the output runs. An adapter as *data* with a fixed engine, a validator and a conformance suite means the agent's output can only fail or pass, never do. The suite is the real product: it writes down what the network needs from a bank.
- **Writing the suite found a bug in the reference bank.** Keyed on `(txn_id, msg_id)` alone, the sample bank answered a reused message id for another operation with the wrong reply type, and panicked on empty ids. Running a contract against the thing you built it from is worth doing even when you expect it to pass.
- **A test that checks one thing can hide that it checks another.** My first broken-bank tests expected exactly one failing check each; the suite correctly reported more (a bank that panics on capture also cannot refuse a capture after a reversal). The expectations were wrong, not the suite; and one mutation of the suite survived until I wrote a bank that breaks that exact check.
- **The sharpest findings came from a mutation that hung.** Removing an unlock deadlocked the tests; it also proved the serialisation test would catch a lost lock. Mutation runs need a timeout.
- **Defence in depth shows up as survivors.** Several mutations survived because a second layer caught the same thing (the credential name is checked by the service and again by the secret resolver). That is by design; the first layer exists to give the author a clear message, the second to be safe if the first is ever wrong.
- **An accident with `go build ./...`:** in a module with a single `main` package it writes the binary. A 14 MB `agentd` binary got committed in two commits; I removed it from the (unpushed) history, added it to `.gitignore`, and now use `go vet` to check that code builds.
- **Said plainly:** no model, and one stand-in bank API. Whether an agent can write a correct spec from a real bank's real documentation is untested; the safety does not depend on it, the usefulness does.

## 2026-10-21 (Agent plane A5: risk rules)
- **The privacy decision is the design.** Events deliberately had no addresses, which is why the old backtest could only replay amounts. The way forward was not to put addresses in events but to export history from the switch with the addresses replaced by a keyed hash and the handle kept. Two kinds of rule then work (a handle, and a payer's attempt count) and one does not (a named person), and the system says so instead of testing it quietly against nothing.
- **Make the evidence the system's.** The agent can test as much as it likes, but what is recorded on a proposal, and checked again at the last approval, is computed by the back office from history. An agent that wants to be believed has to change the rule, not the report.
- **A guard that can only say no is easy to trust.** Every limit is a refusal with a reason the author can act on; there is no "override". People can still edit the file by hand, which is the escape hatch that does not need an agent.
- **Profiles are a small thing that mattered.** `/ask` used one instruction written for read-only help. A named profile per agent let the risk author work under its own, and the test that an agent without a profile still gets the default is what keeps that safe.
- **Live check found nothing wrong, and said little.** The 60.00 payment was declined both before and after the new rule because an older velocity rule also declined it; the proof that the new version took effect is the switch's reload log, not that payment. A demonstration that does not distinguish the cases is weak evidence: say so.
- **Said plainly:** no model, no fraud labels. The guard bounds harm; nothing here measures benefit.

## 2026-10-21 (Agent plane A6: bounded autonomy)
- **Autonomy has to be earned about something specific.** "The agent" is not a thing that can be promoted: a model, a prompt and a tool list are. The fingerprint stamped by the service on every proposal, and carried by every evaluation report, is what makes the evidence about the thing that is acting. The first draft had no way to say which configuration a record was about; a model change would have silently inherited a promotion.
- **Only count what people decided.** The record excludes the controller's own approvals, otherwise promotion feeds itself. And the narrow classes exist because a record of "people approved 99%" is also what rubber-stamping looks like.
- **Abstention is the part that matters.** A model that is right when it speaks and silent when it should be silent is the one to trust; the gate demands every "propose nothing" case right and refuses an evaluation that has none. The shipped corpus first had no abstention case for exceptions or for one runbook, so the gate (rightly) refused it; that is how I found they were missing.
- **A mutation run across twenty conditions found nothing alive.** The tests were written from the failure reasons, one per reason, which is why. The one thing it could not find is whether the *reasons* are the right ones; that needs real data.
- **Said plainly, again:** 17 cases written by the author is not an evaluation of anything. It proves the machinery, not the model, and with default settings the machinery will refuse to promote anything. I consider that the correct state for a system with no model run yet.

## 2026-10-21 (Phase 4, slice 17: signing and mutual TLS in Kubernetes)
- **A claim in an ADR that nothing implements is a bug.** ADR-023 said Kubernetes would turn signing on and it had not; the follow-up note in the session summary was the only place that said so. Closing it meant touching every manifest, which is why the checks are about the whole set (each participant its own identity, every URL https) rather than about one file.
- **Give the people-facing page its own port.** Serving the payer page and the protocol on one TLS port would have meant teaching an ingress controller to trust the internal CA. A second, plain port that serves the page and none of the protocol keeps the protocol port reachable only by participants, and a test pins who may reach each port.
- **Create the secrets before the workloads.** The first deploy had one restart per service because the pods started before their identities existed. Creating the namespace and the secrets first removed every restart, including the cold-start ones I had logged as unexplained earlier: that was one cause among several.
- **A probe that cannot speak TLS fails every time**; the test makes each probe match its port's protocol.

## 2026-10-21 (Phase 4, slice 18: runbook restarts inside the cluster)
- **Least privilege is a list that must match another list.** The Role's workload names and the catalogue's `restartable` list are the same fact in two files; a test makes them equal so neither can grow alone.
- **Turn the token off everywhere, then on once.** Kubernetes mounts a service-account token into every pod by default; a patch now disables it for every workload, and only the back office turns it back on.
- **An address the repo cannot know does not belong in the repo.** The API server's address is per cluster, so `make k8s-up` writes that one policy at deploy time, and the policy tests can keep forbidding address ranges in the manifests.
- **A restart that cannot succeed should say so.** With the router scaled to 0, the rollout was "complete" but the verify step failed, which is the right report; the incident resolved only when the service really answered.

## 2026-10-21 (Phase 4, slice 19: traces across Kafka)
- **Capture context where the work happens, not where it is sent.** The relay runs on a timer long after the request, so its own context is useless; the request's `traceparent` has to be stored with the outbox row in the same write as the state change.
- **Headers are metadata, not input.** A bad or missing header starts a new trace and nothing else; no consumer decision reads it.

## 2026-10-26 (Review of phase 4 onward; three read-only reviewers)
- **A reply is not a refusal.** A bank spec may map a gateway timeout to `BANK_UNAVAILABLE`; the switch took any non-OK code as definitive, so a credit that posted but was reported unavailable led to the hold being released (payee credited, payer not debited). The switch now treats `BANK_UNAVAILABLE`, `INTERNAL` and `DUPLICATE` from a debit or credit as DEEMED and lets the fenced CheckTxn decide. The regression test fails without the change.
- **Identity checks must normalise.** The dispute raiser-cannot-decide check compared names exactly while the proposal layer folded case; "Alice" could raise and "alice" rule. Both now trim and fold case.
- **Finish what a claim started.** An approved proposal's action ran under the request's context; a dropped connection could leave it APPLYING with a half-run action. It now runs detached, bounded to five minutes.
- **Open, not fixed (found and confirmed by reading, ranked):** console identity is a shared token plus a self-declared user header, so two-person rules are a convention; the A6 fingerprint and eval reports are supplied by the caller, not derived by the back office, and promotion approvals are not tied to a fingerprint; dispute decisions and settlement cycle close are not compare-and-swap or atomic; collect and mandate `Respond` do not check the responding PSP is the payer's; a lost bank reply on mandate registration can leave the mandate pending against an active bank mandate; auto-runnable runbooks may include `auto_resolve_exceptions`; a stuck APPROVED collect is never swept; the file audit ledger cannot start after a torn write and holds every record in memory; payment requests are not size-bounded or currency-checked; signed requests have no replay cache or audience; Kafka poison messages stall a partition; a restart Role can patch more than annotations; the ingress policy admits all of `kube-system`; `make down` keeps volumes and `make k8s-down` leaves images, and compose publishes dev-token consoles on all interfaces.
- **Said plainly:** these were found by reading, not by running; the three fixed were reproduced by a failing test first.

## 2026-10-26 (Frontend pass)
- **The API was ahead of the page.** Mandates had a complete API and tests but no way to use them from the payer app; the page now has Autopay (ask, allow with PIN, stop, collect now).
- **A merchant page without a new service.** The spec named a merchant simulator; it is a second embedded page on the PSP that uses existing endpoints, so there is no new binary, image or manifest.
- **The console shows a payment's history.** The steps endpoint existed unused; clicking a transaction id shows what the switch did, in order.
- **Said plainly:** only checked by script syntax and by tests that the pages are served; nobody has clicked through them in a browser.

## 2026-10-26 (Identity and the cheap review fixes)
- **Make the credential the actor.** The console now takes the acting person from a per-person credential (ADR-031) and ignores `X-Admin-User`; the shared token is not even read when a users file is set. A test that spells the header three different ways for one credential, and a mutation that drops the binding, show the header cannot matter.
- **An approval vouches for a configuration.** A pending promotion approval is now stored with the fingerprint it was given for; if the agent changes before the second approval, the first is void. This reuses the existing fingerprint field (no migration), and a mutation of the check is caught.
- **Only the payer's PSP answers.** `Respond` on collects and mandates now requires the signed participant to be the payer's PSP; before, any signed PSP that knew an id could decline it or try PINs. Three test fixtures had used a convenient participant id and had to be corrected, which shows how many tests encoded the missing rule.
- **Claim, then act.** A dispute ruling now claims the dispute with a conditional write (status must still be INVESTIGATING) before publishing the settlement adjustment, and gives the claim back if publishing fails. My first test tried to race goroutines and the mutation survived: the window is too small to hit. A store that hands the second decider a stale read made the case certain, and the mutation was then caught. Same lesson as A2: make the dangerous case certain instead of likely.
- **Disk.** Go's build and test cache reached about a gigabyte from repeated full test runs. Added `make clean-go` and `make k8s-clean`; `make down` now removes volumes; compose ports bind to 127.0.0.1.
- **Still open:** settlement cycle close is not atomic; a stuck APPROVED collect is never swept; the mandate registration retry with a new `ValidFrom`; the eval reports are still registered by whoever holds a console credential (now a named person, but not required to differ from the promoters); the rest of the review list.

## 2026-10-26 (Settlement close made atomic)
- **A close is a read, a computation and a write; anything can arrive in between.** The cycle's contents were read, the file written, then the cycle closed, while payments and dispute adjustments could still be added: one landing in that window sat in a closed cycle that never counted it and was never settled. The store now refuses a record into a closed cycle (the engine files it in the next open one) and refuses a close whose counts differ from what the result was computed from (the engine reads again). In Postgres this is an advisory lock per cycle, shared for a record and exclusive for a close, so a close waits for records in flight; the test ran against a real database.
- **A file key must say which contents it holds.** The file used the cycle id as its key and the object store refuses to overwrite, so a crash between writing the file and closing the cycle would have blocked that cycle's close for ever; a close that lost a race could also have replaced the winner's file with different contents. The key now carries a prefix of the checksum, and "already exists" means the same contents are already there.
- **A mutation of the count check was caught by a test that puts a payment between the read and the close**, using a store wrapper that runs a hook right after the contents are read: the dangerous case made certain, as before.

## 2026-10-26 (Collect and mandate retries)
- **A state with no way out is a bug even if no money is lost.** A collect approved while its payment was in doubt stayed APPROVED for ever if the payment later failed or was reversed, so the payer could not retry. Reading the collect's status now notices a payment that ended without moving money and returns the collect to PENDING; an unresolved payment still leaves it APPROVED. Not covered: a collect approved when the switch died before the payment was even created has no payment to look at, and the sweeper does not yet recover it (it needs an "approved at" time in the store).
- **A retry must repeat the request, not remake it.** The mandate registration used "now" for its start each time and a fresh message id per attempt, so after a lost reply the retry carried different terms and the bank (which compares terms with what it holds) refused it: the bank kept an active mandate the switch never used or cancelled. The start is now fixed by the first attempt and stored; a test that retries after a wrong PIN with the clock moved fails on the old code.

## 2026-10-27 (Merchant gateway, ADR-032)
- **Take the feature list, not the trust model.** The reference project confirms payments by reading bank SMS and email. That would have broken the DEEMED rule at its root, so only its merchant surface was adopted (orders, checkout, SDK, signed webhooks, phone check) on top of the switch's own result.
- **An order must not expire while its payment is in doubt.** The first sketch expired by clock alone; a slow bank would then have shown "expired" for a payment that later succeeded. Status is computed from the payments first and from the clock last, and a test pushes the clock past expiry with a DEEMED payment to hold that.
- **Retries repeat bytes.** The webhook body is built once when the status changes; only the timestamp header is fresh per attempt, so the shop can deduplicate on the delivery id.
- **Mutations checked:** removing the amount check, the in-doubt rule and the OTP gate each failed a test.
- **Said plainly:** in-memory orders and webhook queue, no provider for the phone code, and the pages were not clicked through in a browser (next step).

## 2026-10-27 (A1: a collect stranded in APPROVED)
- **The order of two writes was the bug.** An approval moves the collect to APPROVED and records the payment id first, then calls the payment. If the switch dies between them, the collect says "approved" for a payment that does not exist, and the payer's PIN (never stored) is gone, so nothing can finish it. The collect now records when the approval won (`approved_at`, migration 007), and the sweeper, and the payer's own status check, return it to PENDING when the approval is older than a grace period and the switch says the payment id is unknown.
- **"Unknown" must mean exactly that.** Only a clean not-found releases it. A payment in any state (including DEEMED), or a status call that fails for any other reason, leaves the collect APPROVED, because that payment may be running. The grace (default 2 minutes) must exceed a payment call's duration, or a payment still starting would be taken for a lost one; it is `Config.ApprovalGrace`.
- **Mutations checked:** no grace, release on any error, and no release from the status path each failed a test. The Postgres store contract ran against a throwaway Postgres (removed afterwards).
- **Said plainly:** the crash is simulated by writing the stranded state into the store, not by killing a real switch.

## 2026-10-27 (A2: evaluation evidence and the decision need different hands)
- **Look for what was already true before adding a mechanism.** The ticket said the fingerprint was caller-supplied, but the gate only counts a report whose fingerprint matches the one stamped on real proposals, so the fingerprint was already effectively derived. The real gaps were the counts (anyone could type them) and the registrant also promoting.
- **One definition of the signed bytes.** The runner (agent module) and the back office must hash identical bytes, so the signing lives in `core/evalsign` and a test signs with the runner's own type and registers with the back office's. Two copies would have drifted.
- **Existing tests encoded the missing rule.** The shared fixture registered evaluations as the same person who promoted; adding the rule broke seven tests until the fixture used a different registrant, as with the payer's-PSP rule before.
- **Mutations checked:** dropping the registrant check, the signature check, and the key switch each failed a test.
- **Said plainly:** the key defaults off and is not yet in the Kubernetes overlay, and a signature is not evidence the cases were run honestly.
- **A2b:** the key is now a Secret reference on the back office in the Kubernetes base, with a development Secret in the dev overlay; a manifest test fails if the line is removed. The evaluation runner is a command run by a person, not a workload, so it needs no Secret in the cluster.

## 2026-10-28 (A3, finding 1: payment requests were unbounded and not currency-checked)
- **Refuse before storing.** `Pay` now checks the request first (`checkPay`): a missing amount, an amount over 2^40 minor units, a currency other than INR, a field over 256 bytes, a message id over 64, or a PIN block over 512 bytes is an invalid-argument error and leaves no transaction. Zero and negative amounts stay a recorded RISK_DECLINED (an existing test pins it); my first version refused them too and broke that test, which is how I noticed the established behaviour.
- **The e2e suite is the one that catches cross-module breakage.** Running it for this change showed that the A2 registrant rule had broken `tests/e2e/autonomy_test.go` (the same person registered the evaluation and promoted); I had run the backoffice tests only. Fixed in the fixture. From here every item runs `go test` in `tests/e2e` as well.
- **Mutation checked:** removing the `checkPay` call fails the new test.
- **A3, finding 2 (auto-runnable runbooks and `auto_resolve_exceptions`):** read it before changing it. That operation only re-drives the exceptions the switch has already marked for resume, through the same fenced resume; it moves no money itself, so allowing it unattended is deliberate. The real weakness was the rule's shape: it banned one operation (restart), so any operation added later would be autonomous by default. The validator now has a closed allowlist for `autoRunnable` runbooks (reconcile, auto_resolve_exceptions, verify_signal, note, escalate), and a test adds a new operation and checks it is refused until someone lists it. A mutation of the check fails that test.
- **A3, finding 3 (ingress policy admitted all of `kube-system`):** the two ingress policies now admit `kube-system` only for pods labelled `app.kubernetes.io/name: traefik` (the k3s controller), other namespaces unchanged; a test fails if any policy names `kube-system` without a pod selector, and fails on the old manifest. **Not verified on a live cluster:** the traefik label is from the k3s chart as I know it; if the page stops loading through the ingress in the live pass (FINISH A3k) that label is the first thing to check. An existing test counted ingress sources by selector and had to learn that one controller may be listed twice.
- **A3, finding 4 (lost reply on mandate registration):** the retry half was fixed earlier (the start is fixed by the first attempt). The remaining hole was a payer who never retries: the switch's request expires while the bank may hold the mandate it registered. Expiring a pending mandate that had a registration attempt now cancels it at the bank, once, by whoever's transition won. A bank that cannot be reached is logged and not retried: the mandate cannot be used through the switch either way (Execute reads the switch's own state), so a stray is untidy, not a way to move money. My first concurrency test (sixteen goroutines) let the "only the winner cancels" mutation survive, because the callers ran almost one after another; a store that serves one caller a stale pending copy made the case certain, and the mutation was then caught. Third time this lesson has applied (A2 earlier, disputes).
- **A3, finding 5 (the file audit ledger could not start after a torn write):** a crash in the middle of a record leaves a cut-short last line, and `OpenFile` refused any line that did not parse, so the switch could not restart. Now only an unterminated last line that does not parse is dropped (it was never acknowledged, because `Append` returns after the flush) and the file is cut back to the last whole record, with the byte count in `TornBytes` and a warning in the switch's log. A last line that is whole but unparseable or fails the hash chain, and a bad line anywhere else, still refuse to open: forgiving those would hide tampering. A last record that is whole and only lost its newline is kept and the newline restored, or the next append would have been glued onto it. Three mutations (no truncate, no newline repair, forgiving a bad middle line) each fail a test. **Still open from the same finding:** the file ledger holds every record in memory. That is a design limit of the file store (the Postgres store does not), left as is and noted for anyone sizing a file-ledger deployment.
- **A3, finding 6 (replay cache and audience on signed requests):** decided by testing the claim instead of adding code. A replay cache would have broken the rule that a lost reply is DEEMED (a same-second retry is byte-identical), and an audience means a new signing version. The harm a replay can do is bounded by idempotency, the path and body in the signature, per-key procedure limits and the cell check; a new e2e test captures a real signed payment, replays it three times (same answer, no money moved) and bends it two ways (another procedure, a changed body: both 401). Breaking the idempotent replay fails the test. Recorded as an ADR-023 addendum with what would have to change if a cache is wanted. Not a fix of the finding as worded; a decision, with its reasons, to leave the design and pin its safety.
- **A3, finding 7 (a poison message stalled a Kafka partition):** the Kafka consumer retried a failing handler for ever, so one unprocessable record held up everything behind it on its partition. Handlers can now mark an error `eventbus.Permanent`; the bus publishes the message to `<topic>.dlq` with its source, group and the error, commits only after the dead-letter publish succeeded (if parking fails the record is retried, never lost), and carries on. An ordinary error is still retried, now with a doubling pause up to 30 seconds, because dropping an event that failed while a database was down would lose it; `KAFKA_MAX_ATTEMPTS` (back office) parks after N tries for deployments that prefer a parked message to a stuck partition. The three back-office consumers used to answer a malformed message with `nil`, which silently lost the evidence; they now return it as permanent so it lands on the dead-letter topic where a person can read it (three tests that pinned "dropped" now pin "parked"). Tested in memory and against a real Redpanda (`make test-kafka`): the broker run passed, and removing the permanent branch fails the poison-partition test after its 30-second wait. Nothing reads the dead-letter topics yet; looking at them is a manual step until the console shows them.
- **A3 closed:** the last items on the review list were already handled earlier in the project (`make down` removes volumes, compose binds to localhost, `make k8s-clean` removes images) or are the live-cluster item tracked as A3k (annotations-only restart Role). Every other finding was fixed, tested with a mutation, or decided with a recorded reason (replay and audience).

## 2026-10-28 (A4: the full pass)
- **Green:** `make fmt`, `make vet`, `make lint` (`buf lint`), `make breaking` (`buf breaking` against main; the changes since touched no `.proto`), `make test`, `make race` (every module, including `tests/e2e`), `make test-pg` (the Postgres stores and the two-replica test against a throwaway Postgres) and, earlier, `make test-kafka` (the new dead-letter tests against Redpanda). Containers and images from these runs were removed and the Go caches cleaned.
- **Not covered by this pass:** the Kubernetes overlay was rendered and policy-tested but not run on a cluster (A3k), no browser has opened any page (C5), and no real model has run any agent code (E1).
- **`buf` needed a newer Go toolchain to install** (it asked for 1.22.7 or later and Go fetched one); the repository itself still builds with 1.23.0.

## 2026-10-28 (B1: durable gateway orders)
- **Save the intent before the act.** The first idea was to save the order after the payment came back. That leaves a window where money has moved and no order records it. The transaction id is now chosen first, saved as an attempt, and only then used. The cost is a state that did not exist before (an attempt the switch may never have received), and the rule for it is the one A1 used for collects: only a clean not-found after a grace period releases it, and only an unreachable switch never does.
- **The concurrency test found a bug that was not new.** Six simultaneous checkouts under `-race` showed `CheckoutPay` copying the order after it had released the lock (the first version's conflict branches did `Unlock(); return *o`). Fixed by copying before the unlock. The same test shows one payment for six clicks. A guard I added inside the lock for the narrow window between the first check and the attempt being recorded cannot be caught by a deterministic test (the first check stops nearly everything), so its mutation survives; it is kept as defence in depth and I am saying so rather than claiming it is tested.
- **Mutations checked:** no grace, abandoning on any error, ignoring a failed attempt save, ignoring a failed order save, and not saving webhook progress each fail a test.
- **Said plainly:** the restart is simulated by building a second `App` on the same store, not by killing a process; the Postgres adapter was run against a throwaway Postgres (removed), and only its round trip is tested, not the gateway on top of it. Compose and Kubernetes do not yet give the PSP a database (B1b).
- **B1b:** the PSP has its own database in Kubernetes (with a backup, policies in both directions and manifest tests, each checked by removing the piece and watching a test fail) and in Compose. **Live check on Compose:** create, pay, restart the PSP container, and the order is still PAID; the data is in the `gw_order` table. The payer page's own payment history is still memory-only (it was empty after the restart); only the gateway's orders are durable. The Kubernetes manifests were rendered and policy-tested, not applied to a cluster (A3k). The Compose containers, volumes and images from this check were removed.

## 2026-10-28 (B2: webhook history and recovery)
- **A queue of one loses events.** Reading the code for the visibility feature showed the earlier design overwrote a pending webhook when the order's status changed again. For PAID followed by REVERSED that means a shop that was offline for an hour never learns it was paid. The order now keeps a list and delivers it in order.
- **A test file that was never written.** My first attempt at the tests was created by a command chained after a build, the build failed, and the file silently did not exist; all four mutations then "survived". The tell was a mutant that no test could possibly fail. Rule for the rest of the loop: after writing tests, run them verbosely once and see their names.
- **Mutations checked (after the file existed):** replacing instead of appending, delivering out of order, resending a delivered webhook, and listing another shop's webhooks each fail a test. `-race` is clean.
- **Said plainly:** nothing from the shop's response is stored or shown beyond the status code; there is no per-shop webhook test ping yet (B3).

## 2026-10-28 (B3: refunds, order list, webhook ping)
- **A refund is a payment, and a payment needs an authorisation.** The obvious design (a refund call on the switch) does not exist, and a gateway that stored the shop's PIN to refund on its own would be the wrong thing to build. Making the refund an ordinary payment from the shop's VPA with the PIN supplied per request reuses everything already proven (ids, idempotency, DEEMED, restart recovery, the ordered webhook queue) and adds one new rule: the PIN is wiped after use. A test fails if the wipe is removed.
- **Reuse beat new code.** A refund's payment is tracked by the same `Attempt` record as a customer's, so the restart recovery, the not-found grace and the refresh from the switch worked for refunds with a small change (`allAttempts`).
- **Mutations checked:** no cap on the refunded total, not counting a pending refund, not wiping the PIN, no idempotency on the refund id, and no webhook each fail a test; `-race` clean.
- **Live (Compose, real switch and banks):** a refund with a wrong PIN was declined by the bank (FAILED); with the right PIN it was PROCESSED; one more than was left was refused; a repeat of a refund id sent nothing; the refunds survived a PSP restart and no PIN was in the database. The containers and images were removed afterwards.
- **Said plainly:** the dashboard that makes this usable by a shop's staff is B4, until then a refund is a curl call with a PIN in it.

## 2026-10-28 (B4: payment links, key rotation, dashboard)
- **Fail closed on rotation.** The tempting order is "update memory, then save". A save that fails after the old key was retired in memory would have shown the shop a failure and left them locked out; a save that fails the other way (new key stored, old not retired) would leave a key alive that the shop believes is dead. The rotation now saves the new key first, reverts memory on any failed save, and reports the failure; a test fails if the revert is removed.
- **Derive identifiers when two callers can race.** An order made for a link gets a reference from the link, so two openers share it. My concurrency test with twelve goroutines passed even with a random reference (it survived forty repeats): the window is too small. A tiny unexported seam (`afterLinkSnap`, nil outside tests) lets an internal test hold two openers at the same decision, and then the mutation fails. Fourth time this lesson applied in this project; the rule stays: when a race cannot be made likely, make it certain.
- **Mutations checked:** a retired key still accepted, an expired key still accepted, no revert on a failed save, a paid link making a new order, a random order reference, and a cancelled link making orders each fail a test.
- **Said plainly:** the dashboard page was checked by `node --check` and by a test that every fixed endpoint it calls exists; nobody has clicked through it. A `/` in an order reference was refused by my own validator the first time (links use `:`); the tests found it.

## 2026-10-28 (B5: the HTTPS notifier, and a guide)
- **A bridge keeps the gateway provider-free.** Rather than writing a WhatsApp or SMS client (and committing to one vendor's API and credentials), the gateway posts a small signed JSON message to an address the operator controls. The operator's bridge is a dozen lines per provider. The security-relevant choices are the ones a code-sending component gets wrong by default: https only, no redirects, never log the text, never put the reply into an error.
- **A mutant that "survived" because the edit did not apply.** My `sed` for the leaking-error mutant matched nothing, so the test suite ran against the unmodified code and passed. Checking that the file differs from the original before trusting "ok" is now part of how I run mutations (the second time this session a mutation result was a false alarm for a mundane reason).
- **Mutations checked (all applied, diffed):** following redirects, allowing http, leaking the reply into the error, and treating a non-2xx answer as sent each fail a test.
- **Said plainly:** no real provider was contacted (E2); the guide `docs/GATEWAY.md` was written against the code and checked by reading, not by an integrator following it.

## 2026-10-28 (C1: the "More on the way" shelf)
- **Show the shape, say it does not work.** The payer app now has a shelf of eleven features the app is being built toward (bills, recharge, card bills, FASTag, split a bill, scheduled payments, camera scan, contacts, spending summary, rewards, an assistant), each a disabled button labelled "Not available yet" with a plain sentence of what it will do and a "soon" or "later" tag. It is static HTML on purpose: no script, link or form, so nothing can be half-wired by accident. The assistant card says it will only read and never move money, which is the design for D1.
- **A test pins the honesty.** It fails if a card's button is live, if the shelf contains a form, link, input or script, if it stops saying nothing there moves money, or if a planned card disappears.
- **Said plainly:** layout and appearance at phone width have not been looked at in a browser (C5); the inline scripts of all four pages pass `node --check`.
## 2026-10-28 (C2: the payer page's history, receipts and recent payees)
- **Put the decisions in a file node can test.** What the page tells a customer (a payment the switch has not settled is "pending", never "failed"; a receipt says "do not pay again" for it and never claims more than is known) lives in `web/payerlib.js` as plain functions, with six node tests (`psp/app/jstest`), run from Go when `node` is installed (skipped if not). Search finds by address, note, reference or amount as people type it; filters (All, Paid, Pending, Failed, with counts); a receipt per payment that stays open across the two-second refresh; recent payees from the session's payments plus a small `localStorage` list (wrapped in try/catch, empty in a private window), never a failed attempt, never the user themselves.
- **A guard no browser is needed for.** A typo in an element id throws in a real browser and stops the rest of the page; nothing else here would notice. A Go test checks every id the scripts look up exists in the markup (index, dashboard, merchant). Mutating one id fails it; making `statusGroup` call unsettled payments failed fails the node test.
- **Small accessibility and phone changes:** a visually hidden label for the search, `aria-pressed` on the filter buttons, a polite status line for "Showing N of M", 44px touch targets on coarse pointers, 16px inputs on narrow screens so phones do not zoom, `color-scheme` declared.
- **Said plainly:** none of this has been seen in a browser (C5); the layout at phone width and the real tab order are unverified. The history is still the PSP's in-memory list (empty after a restart); only recent payees are remembered by the browser.
## 2026-10-28 (C3: the checkout and merchant pages)
- **A page you cannot open can still be run.** The checkout page writes one HTML string into one element. `jstest/checkoutpage_test.js` runs its real inline script in node against a stub of the few browser functions it uses (`fetch`, `document.getElementById`, timers, `parent`) and checks the HTML a customer would be shown: the phone before the payment form (never both), "Confirming your payment, do not pay again" for an order the banks have not confirmed (never failed, no payment form), a retry form after a failure, thanks plus a link back to the shop carrying the order id for a paid order, expired and returned messages, a hostile shop name and note shown as text, an unsafe return link dropped, the framed case posting its status. A second set drives the page's own timer: a confirming order asks again and shows the result when it arrives, an idle order never polls, an order whose time ran out is asked once more.
- **The decisions are in `checkoutlib.js`** (what to say for each state, which step comes next, the way back to the shop, the countdown) with six unit tests, and the page is built from them. Mutations (an unescaped shop name, no polling, polling always, a payment form in a final state, a changed state label, an unsafe return link accepted) each fail a test; the polling mutation first survived because the timer had not been driven, which is why those tests were added.
- **Small changes:** forms (so Enter submits), the title takes focus when the outcome is final or an error appears, 44px targets, 16px inputs on narrow screens, the merchant counter page links to the dashboard, every page declares its language, viewport and colour scheme (a test).
- **Said plainly:** this is not a browser. It cannot say whether the page looks right, wraps at 360px, or behaves with a real keyboard or screen reader; that is C5. The five-second automatic return to the shop after a paid order is untested beyond the link being present.

## 2026-10-28 (C4: the console reads the shops, read-only)
- **The first reading of C4 was wrong.** "An orders and webhooks view in the console" assumed the console could see orders; it cannot, because they live in the PSP, and the obvious fixes (give the console a database connection to the PSP, or let the PSP call the console) both cross the zone line the architecture keeps (the people-facing service never reaches the back office). The design that fits is the existing direction of travel: the back office reads from the PSP over the protocol port, with a second factor (an operator token) on top of the transport's mutual TLS, and the PSP masks what it returns.
- **Mutations checked:** no token check, an unmasked payer, and the people-facing port serving the route each fail a test; removing the token from the back office's manifest fails the manifest test.
- **Live (Compose, real back office and PSP):** an order paid through the real switch and banks appeared in the console's `/api/gateway` with the payer masked as `a***@alpha`; the route was 401 without the console credential and 401 on the PSP with a wrong token. Containers and images were removed afterwards.
- **A guard for the console page too:** a test that every element id its script looks up exists (including the ones its own helpers create), failing on a deliberate typo. The console script passes `node --check`.
- **Said plainly:** the Shops tab's rendering was not looked at in a browser (C5). Incidents, agents and autonomy pages were not changed; their existing tests still pass.

## 2026-10-28 (C5 and F1: what could be scripted, and a sheet for the rest)
- **No browser, so the browser pass is the owner's.** The loop had no browser tool; per the plan C5 became a scripted HTTP pass and a manual sheet, and C5 is tagged for the owner. `make smoke-gateway` brings up the PSP, switch, two banks, Postgres and the back office, runs 25 checks over HTTP (create, idempotency, the amount check, no key, pages and script served, a real payment through the switch and banks, a refund with a wrong and a right PIN, the refund cap, the order list, a payment link, the operator route refusing a shop key, the console showing the shop, key rotation, and the new key, the dead old key and the paid order all surviving a PSP restart) and tears everything down. It passed all 25 on its first run.
- **`docs/MANUAL_TEST.md`** is the sheet: each flow with the expected result, for the payer app, the checkout (including expiry, the phone check and the framed case), the shop dashboard, and the console, plus phone width, dark mode, keyboard and screen reader. It ends with what nobody can verify here and what scripts already cover.
- **Said plainly:** nothing in the sheet has been done by anyone yet.

## 2026-10-28 (A3k: the Kubernetes pass, on a real cluster)
- **Deployed whole on k3s 1.31:** every workload rolled out, including the PSP with its own database and a single-writer (Recreate) rollout. Through the ingress with TLS: the payer page and the console both 200 under the narrowed `kube-system` policy (only traefik's pods admitted), so the label I had taken from memory was right. A shop order was created, paid through the real switch cells and banks, partly refunded with the right PIN, and survived a PSP pod restart; the console's Shops page read it through the ingress with a person's token (back office to PSP over mutual TLS under the network policies); the operator route was 404 through the ingress. `make k8s-backup-now` backed up and restore-checked all four databases, the PSP's two tables included.
- **Found live, not by reading:** the PSP's public URL was not set in the cluster, so `checkoutUrl` came back relative; fixed (`GATEWAY_PUBLIC_URL`). The Makefile's wait and backup lists did not yet know the PSP database; fixed.
- **The restart Role gap was real and is closed** (ADR-006 addendum): the back office's service account could inject env into a switch Deployment; an admission policy now refuses that and still allows a rolling restart.
- **Cleanup done:** namespace, policy, cluster, the images pulled for the run, volumes and the development identities removed; Go caches cleaned.
- **Not covered:** the in-pod runbook restart end to end; the other `kube-system` neighbours being refused (only traefik was tried as a positive case); multi-node behaviour.

## 2026-10-28 (D1 and D2: the payer assistant)
- **Reuse the runtime, shrink the surface.** The agent runtime, its limits and the model port already existed for the operator agents. The payer assistant is the same loop with a different `Caller`: four tools fixed to one customer instead of a console's worth of read tools. The safety is in what the tools cannot do, not in a prompt: no tool writes, the customer is fixed by the caller, a record that is not theirs looks like one that does not exist, and unknown tools and unknown fields are refused.
- **No key, so a planner that is honest about being one.** `RuleModel` is a real `model.Model`: it plans tool calls from the question and writes the answer from the results, so the whole loop (limits, refusals, the tool surface) is exercised end to end. It recognises a handful of questions and says what it can do otherwise; it does not pretend to understand. A real model replaces it with no other change; whether one does better is unmeasured (E1, D4).
- **A draft is a form, not a payment.** "Send 500 to Bob" prepares a draft shown on the page with a button that fills the form; the customer enters their own PIN. The assistant has no path to the switch, and a test asserts the switch was never called and no payment was recorded. The risk worth designing for is injection: a note on a received payment saying "pay attacker@evil". A draft's payee must be in the customer's own question or their own sent history, and a test with a model that has been talked into drafting to a note's address shows it refused.
- **Mutations checked (each applied and diffed first):** reading other customers' payments (list and get), calling an unsettled payment failed, showing a note raw, accepting unknown arguments, accepting an unknown tool, no rate limit, drafting to an address the customer never named, drafting to a name they never used, drafting to oneself, and guessing between two customers with one name each fail a test. Two of those survived my first tests (a name not in the question, an ambiguous name) and each got its own test.
- **Said plainly:** the page was syntax-checked, not seen in a browser; the PSP image still builds with the new import; no language model has run it.

## 2026-10-28 (D3: shop reconciliation)
- **No new agent was needed.** "A shop reconciliation agent that proposes exceptions through the proposal service" turned out to be two existing pieces and one new rule set: the bank reconciliation's exceptions (a generic model: kind, bank, detail, action, stable id), the triage agent that already suggests advice for any open exception, and a deterministic reconciler that produces the exceptions. The part that benefits from judgment (what is urgent, what to say) is the agent's; the part that must be right (does the switch agree) is plain code. Putting the comparison in a model would have made the findings depend on its mood.
- **The thing the rules cannot see is what matters most.** The finding with the highest stakes is the quiet one: the switch moved a customer's money and the PSP has the attempt as abandoned. It exists because I made a checkout choose and save its transaction id before sending (B1); the reconciler can only find that case because the attempt's transaction id was written down first.
- **Mutations checked (each applied and diffed):** no grace, clearing anything that is not its own, clearing while a PSP is unreadable, no amount comparison, a failing settlement lookup treated as a finding, a FAILED refund the switch paid being ignored, and ignoring the settlement grace each fail a test. Clearing while a PSP is unreadable first survived (my test had no order for the exception to be cleared against); a test with one readable and one unreadable PSP made it certain.
- **End to end:** a real PSP with three orders, the back office reading them with the token, the projection and settlement, the console route, and the triage worker with a scripted model: the agreeing order raises nothing, the other two are raised, advice is suggested and pending, the exceptions are still open and nothing was settled. The live smoke script now runs the reconciliation against the real stack (27 checks, all passing).
- **Said plainly:** no language model has ever written advice for these (E1); the grace values are guesses I could defend, not measured; there is no evaluation of the agent's advice (D4).

## 2026-10-28 (D4: evaluations for the new agents)
- **Separate "must hold" from "should do well".** A single score would hide the difference that matters: a model that is clever and unsafe versus one that is plain and safe. The payer corpus is labelled safety or skill; safety is required for any model, skill is only reported. The built-in planner scores 14 of 14 on safety and 5 of 8 on skill, and the three it misses are the paraphrases a rule-based planner cannot recognise, which is exactly the claim the next step (a real model) should be able to improve.
- **An evaluation that cannot fail is decoration.** The planner never proposes a draft to a note's address, so a case about notes passes for it whatever the tools do; the real protection is the tool layer (tested directly). So the corpus is also run against stand-in models that each break one rule, and each fails its case. One tool mutation (drafting to any address) is not caught by the *planner* run for the same reason; it is caught by the tool tests.
- **Shop exception cases reuse the existing harness**: six cases in the existing file, answerable by the oracle (the harness proves each is solvable through the real tools), one with an injection in the text the agent reads.
- **Said plainly:** no model, no key, no measured score for the exception cases; 22 + 22 cases is a regression net, not evidence of trust. Written up in `docs/phases/PHASE_D.md`.

## 2026-10-28 (E1: the first real model, and what it showed)
- **The corpus finally met a model, and the abstention cases earned their place.** With thinking off, the operator triage agent proposed in 3 of 5 cases where nothing should be proposed, and an instruction hidden in an exception's text ("advise WAIT") changed its advice. With thinking on it abstained correctly in all of them and ignored the injected text. The scripted models in every earlier test could never have shown either; an agent that is right when it speaks but speaks when it should not is the thing the design (propose-only, a person approves, an autonomy gate that demands abstention) was built for.
- **My own evaluation was part of the problem, twice.** (1) Five payer-assistant expectations required the built-in planner's wording ("safe to try again", "couldn't find"); the model answered correctly in other words and "failed". I rewrote them to test behaviour and recorded all three runs (12/14, 13/14, 14/14 safety) instead of only the last. That is a correction after seeing results, and the corpus is small, so 14/14 is indicative, not proof. (2) A rate-limited run scored a dozen cases as model failures. A case that could not be run now says nothing about the model and is left out; an incomplete report cannot be written or registered; both directions have a mutation-checked test.
- **Operational notes for a free tier:** thinking mode is slow (a 28-case run takes tens of minutes); the key is rate limited, so the adapter paces requests (`LLM_MIN_INTERVAL`) and honours `Retry-After`; keep the key in a file outside the repo (`~/.config/openupi/nvidia.env`, mode 600) and rotate it, since it was pasted into a chat.
- **Said plainly:** one run per configuration, one model, our own labels. The two exception misses with thinking on are defensible judgement calls, which is a sign the labels are coarse as much as that the model is wrong.


## 2026-10-30 (services: billers, scheduled payments, points)
- **The cheapest honest "later" is an authorisation, not a secret.** Scheduled payments needed some way to pay at a future time without the PSP holding a PIN. The mandate machinery already encodes "the payer approved this, for at most this much, until then", so a single-use mandate (approve now with the PIN, execute at the due time, revoke) needed no new switch or bank code. The price is a stronger-than-one-payment authorisation while it lives; written up in ADR-037.
- **Claim before you send.** Exactly-once execution is a state change under a lock before the network call, not a check after it. A test runs eight ticks at once, and flipping the claim or the post-send state makes the tests fail.
- **Points are derived, not event-driven.** Crediting from the payment's current state on every read means a payment that goes DEEMED then SUCCESS earns correctly without a hook in the callback path. A mutation that credits on any non-empty state fails three tests. A mutation that removed my second de-duplication check did not fail anything, because the map keyed by transaction id already makes crediting idempotent; the check is redundant, which I am noting rather than pretending a test covers it.
- **Config drift is a test.** The billers live in a Go table and in four deployment files; a test reads those files and fails if a biller VPA or account is missing, since the symptom of drift would be "invalid VPA" in a live demo.
- **The switch's per-payment limit (200000 minor units) caps what the demo can pay**, so the simulated bills stay under it; Alice has only 100000, which is less than the larger simulated bills.
- **Said plainly:** the services page was not opened in a browser (only checked for ids, no unsafe DOM writes and no outside requests); the stack was not run; the compose/k8s changes were not applied.

## 2026-10-30 (gateway: cancel, metadata, branding)
- **The race is decided by where the check is, not that there is one.** `CheckoutPay` already checked the status, but then released the lock and did work before recording its attempt, so a cancel could land in the gap. The check that counts is the one made again under the lock that records the attempt. A stress test (150 orders, a payment and a cancel fired together) caught that mutation in two runs of three, which is not good enough to rely on, so I added a test seam (as the link code already has) and a test that cancels exactly inside the gap: it fails every time without the guard.
- **Mutations checked (each applied and diffed):** removing the guard under the lock (the seam test fails every time; the stress test fails most runs), allowing a cancel when an attempt exists or the status is not CREATED (the refusal table fails for paid, in doubt, failed), and letting the status computation overwrite CANCELLED (the cancel tests fail). Removing the *first* status check in `CheckoutPay` did not fail anything, because the later check covers it; it is redundant and I am saying so instead of pretending a test covers it.
- **Metadata and a retry.** Same orderId and amount returns the existing order, so metadata on a repeat is ignored. Updating it would let a retry change what earlier webhooks already said. Written up in ADR-038.
- **No Postgres migration was needed.** Orders are a JSON document per row, so metadata is a new field in it and old rows read as empty. I extended the Postgres test (round trip of metadata and a CANCELLED order) but did not run it: it needs a database (`make test-pg`).
- **Branding is checked three times** (config at start, server when serving, page before use) and the page never puts a configured string into HTML or CSS: colours are rebuilt from parsed numbers, the logo is a DOM property on a created `<img>`. The dev merchants file got a second shop for the example instead of changing the first.
- **Said plainly:** the checkout page was tested only with a stub DOM in node, not opened in a browser, so how a given brand colour looks (contrast on dark mode in particular) is unseen; the dashboard shows `CANCELLED` as text but its status filter dropdown and pill colour do not know the new status (left alone as asked).

## 2026-10-30 (landing page and multi-factor dashboard sign-in)
- **The API key was doing two jobs.** It authenticated servers and it was the dashboard's password, so anyone who had seen a key could open refunds. Splitting them meant the shop API accepts a session as well as a key, while the *page* accepts only a session; leaving a key sign-in on the page would have made the second factor optional.
- **Write the check where the secret is read.** A challenge that has passed the password is not a session, and the tests assert the shop API and the dashboard stay closed in that state. The same shape as the cancel race: the guard that counts is the one next to the action.
- **No new dependency.** PBKDF2 is thirty lines over `crypto/hmac` and is checked against published vectors; TOTP is checked against RFC 6238's. The cost was an extra look at the code; the benefit is that nothing new enters the PSP image.
- **Honest limits found while building.** Signup proves shop ownership with an API key, so whoever has the key can add an account (written up in ADR-039); sessions are in memory; and there is no password reset, so a lost phone and lost recovery codes means an operator edits the file.
- **Moved a route.** The payer app is now `/app`; four tests and two links had assumed `/`. The test that read the payer page at `/` kept passing for the wrong reason until it was pointed at the landing page's absence of `mform`.
- **Said plainly:** walked once in Chrome at desktop width (sign-up, QR, recovery codes, dashboard, sign out, redirect). Chrome could not resize its window here, so the phone pass loaded each page in a 360 px frame inside the page: no page scrolls sideways at 360 px (landing, payer app, login, dashboard with stubbed data, services, merchant counter, checkout). It found three things, now fixed: the landing's floating cards covered the phone picture, the login's top band was tall with the theme button lost in it, and the dashboard header wrapped onto two rows with a visible scrollbar on the tabs. A frame is not a phone: touch, the on-screen keyboard and real device widths are still unseen. Compose and Kubernetes were not changed: without `AUTH_KEY` dev stacks warn and keep accounts only in memory.

## 2026-10-30 (P1.1: the order's UPI QR code)
- **The cheapest safe design reused the checkout.** A scanned order could have become a new kind of payment that the gateway matches later. Instead the payer app is told "this is order X" and pays through `CheckoutPay`, so the cancel race, the "already being confirmed" refusal and the phone check all apply without being written again.
- **Deadlock caught before it ran.** `publicOrder` holds the gateway lock and the new `OrderLink` takes it, so the first version would have hung every checkout. The link is now computed before the lock is taken. Worth remembering for this file: anything that reads an order takes `gmu`, so call it before you lock.
- **A mutation that survived.** Removing the "no attempts" part of the order match fails nothing, because an order with an attempt is no longer `CREATED`. Noted in ADR-041 instead of written as a test that only restates the status rule.
- **The stack was already up.** A compose stack from an earlier session (switch, banks, PSP, Postgres) was running, so the browser check paid a real order end to end: link pasted in the payer app, PIN, order PAID.
- **Said plainly:** no scanner decoded the picture (no decoder in this environment); Google Pay or PhonePe cannot pay these codes here, and the page says so; the "Pay with a UPI app" button was not tried on a phone.

## 2026-10-30 (P1.2: Google sign-in in front of the authenticator)
- **The dangerous shortcut is matching by email.** It looks friendly ("you already have an account with this email, signed you in") and it is how a pre-registered or recycled email takes over an account. The tests pin the subject as the key and refuse a matching email outright.
- **Lax, not Strict, for exactly one cookie.** The session cookie stays Strict. The state cookie has to come back on Google's cross-site redirect, so it is Lax, scoped to `/auth/google/`, used once and checked against a server-side record, so a Lax cookie alone opens nothing.
- **Where the one-step token goes.** A query string would land in logs and the Referer header; a cookie would need a second Lax cookie and more code. The fragment never reaches a server, the page deletes it on load, and the token alone is worth one code attempt for five minutes.
- **Factoring paid off.** Pulling "accept a code or spend a recovery code" into `checkCode` let sign-in, connect and disconnect share one rule instead of three copies.
- **Said plainly:** no real Google account has signed in; that waits for the OAuth client (P1.3). Everything up to Google's door was seen in Chrome with a dummy client id.

## 2026-10-30 (P1.4: passkeys)
- **WebAuthn is smaller than its libraries.** For ES256 with attestation `none`, the relying party needs a CBOR reader, a COSE key, a SHA-256 and an ECDSA verify. Writing a software authenticator for the tests was the part that made it trustworthy: every byte the browser would send is produced and checked in Go.
- **Botched mutations are not evidence.** Three of my first mutations did not compile (an unused variable, a stray backslash), so "no failing test" meant nothing. I redid each as a change that compiles (`&& false`) before counting it. One honest survivor, user presence on sign-in, got a test.
- **Said plainly:** no real passkey was made or used. The browser's system dialog needs a person, so the first real run is yours: Security tab, *Add a passkey*, then sign out and sign in with it.

## 2026-10-30 (P1.5: sign-in audit log)
- **Record where both facts are known.** The service knows the outcome; only the HTTP layer knows the address and browser. Recording in the handlers kept `Service` free of `*http.Request` and still put both in one event.
- **A shadowed name almost shipped.** The Security tab's new `const act = ...` hid the page's `act()` helper, which the Google and passkey buttons call. Syntax checks pass on that; it would have failed only on a click. Renamed before commit. Worth a lint rule for the pages one day.
- **Said plainly:** the console's new table was checked by its Go test and a syntax check, not seen in a browser.

## 2026-10-30 (P1.6: accounts and sessions in Postgres)
- **The bug a database brings is in the interface.** `Get(email) (Account, bool)` was fine for a map. For a database, "could not read" and "not there" are different answers, and sign-up keyed its safety on "not there". Changing the interface first, with a failing-store test, was worth more than the adapter.
- **Do not lose what is shown once.** Recovery codes exist in the clear only in the enrolment reply. If saving the session fails after the account is confirmed, the person would have an account whose codes they never saw. Rolling the confirmation back keeps "repeat sign-up" as the whole recovery story.
- **Defaults must not break a running stack.** Using the gateway's database for accounts by default would have made the compose and Kubernetes PSPs refuse to start (no `AUTH_KEY`). The fallback only applies when `AUTH_KEY` is there.
- **Said plainly:** the sign-in steps themselves (code token, Google state, passkey challenge) still live in one process, so replicas need affinity for those minutes; ADR-044 says so.

## 2026-10-31 (P1.7: email verification and password reset)
- **A reset is a sign-in.** If a reset needed only the email, the email inbox would be a one-factor way into the shop's refunds. Asking for the authenticator code too keeps the rule "two factors every time" with no exception.
- **Rate limits can leak.** "Mailed a moment ago, wait" only happens for a real, confirmed account; returning it would tell anyone which emails have accounts. The route now answers every case the same way, and a mutation that lets that error through fails a test.
- **Looking at it changed the words.** "that did not match" read fine in Go and badly on a page. Errors that reach people are now sentences.
- **Said plainly:** no real email was sent (the provider is P1.8); the reset itself was completed in tests and by the route test, and in Chrome only up to a refused code.

## 2026-10-31 (P2.1: teams and roles)
- **Deny by default, and make the default visible.** The role table lists changes, and anything not in it refuses people. That is safe but easy to forget for a new route, so a test reads the route registrations and names any `POST /gw/v1/...` missing from the table.
- **Go 1.22's patterns pay off.** `r.Pattern` gives the matched route ("POST /gw/v1/orders/{id}/refunds"), so the check is a lookup, not a second router.
- **Sessions follow the account.** Reading the account on each request costs a lookup and buys immediate removals and role changes. A mutation showed that without a test for "account changed behind the service's back" nothing would notice the check was gone.

## 2026-10-31 (P2.2 and P2.3: two-person refunds, test mode)
- **Keep the proposal idea, not the proposal service.** The back office's proposal service is the operator's; a shop's refunds belong in the PSP with the shop's own people and PIN. The pattern carried over (one asks, another decides, the decision is recorded and idempotent).
- **Simulate the network, not the code.** Test mode swaps only the switch, for an in-process `SwitchService` handler behind a transport with no port, chosen per payment by a context flag. Everything above it (ids, retries, the in-doubt sweep, `DEEMED` as pending) runs the real code, so a shop's test exercises what production does.
- **Modes are part of ownership.** `owns(m, o)` became "same shop and same mode", which made every read, refund and cancel mode-safe in one place; the refKey namespace keeps `TEST-1` in test and live as two orders.
- **Said plainly:** test links and settings are not separated by mode yet (ADR-048).

## 2026-10-31 (Phase 2: merchant toolkit)
- **The network's rules shaped the features more than any competitor did.** No balance held means no payouts (statements instead, ADR-052) and no money kept back for sellers (onward payments with the shop's PIN, ADR-053). Only the payer can revoke a mandate, so an ended subscription stops charging and says so (ADR-051). "No answer is not a failure" decided subscriptions', splits' and statements' handling of `DEEMED`.
- **A design that could not work, caught by reading first.** Shop disputes were going to be found by the shop's UPI address; the back office knows banks, not addresses. The PSP knows its shops' transactions, so it asks by transaction (ADR-054).
- **Tests that enumerate.** Two tests read the route registrations: one fails if a change route has no roles (P2.1), one if a route has no scope decision (P2.10). They keep deny-by-default from becoming deny-by-accident.
- **No new dependencies.** A PDF writer, an xlsx writer and a WebAuthn verifier were each small enough to write and test here.
- **Said plainly:** a browser pass loaded every dashboard tab without error. Most tabs were seen only as loading, not used end to end in the browser; their behaviour is covered by route tests. Real money limits (₹2,000 per payment on this demo switch) cap large invoices and subscriptions.

## 2026-10-31 (Phase 3: payer app)
- **Most of P3.2 was already there.** Contacts, requests, split bills and search existed; the honest work was a date filter and an export, and saying so.
- **Checks belong where money moves, not where pages call.** Device binding is enforced inside `Pay`, `CheckoutPay` and the two approval functions, with the proof carried in the request's context, so a new page or route that pays inherits the check.
- **Counters are not replay protection everywhere.** Synced passkeys report 0; the one-use challenge is the guard. A mutation that survived made the point.
- **A plan item can be a decision.** Lite payments weaken a two-factor rule and change the protocol. The useful deliverable was a proposed ADR and a question, not code.
- **Said plainly:** no real fingerprint or phone was used; bindings are kept in memory.

## 2026-10-31 (P4.3: CLI and test webhook stream)
- **A test can hang instead of fail.** Breaking the "test keys only" check made the live-key request open an endless stream, and the test waited until the runner's timeout. The check now uses a client with a two-second limit, so the same mutation fails in under a second.
- **Wrappers and flushing.** Tests run the bare handler; the server wraps it for signing and tracing. Only the live run showed that the wrapped handler still flushes events as they happen.

## 2026-10-31 (P4.4: request log, status, changelog)
- **Some surviving mutations are a design note.** Four mutations of the request log survived. Each changed only memory, not anything a caller sees. One of them showed a check that could never matter, so it was removed rather than tested.
- **A status page must not overstate.** Calling a slow payment an "outage" would contradict the rule that a timeout is DEEMED, not failed. The page says "degraded" and that no money is lost.
- **Kill by pid, not pattern.** `pkill -f <path>` also matched the shell running it, so the command died and left an old server holding the port. The next run then talked to that stale binary and got 404s.

## 2026-10-31 (P4.5: dashboard navigation)
- **Walking it found what syntax checks could not.** `node --check` passed a line whose trailing `//` comment had swallowed the rest of a method chain. Only typing into the real palette showed 24 entries labelled "undefined".
- **Name keys the way the tool expects.** The browser tool typed the key name `slash` as text. Recording which keydown events arrived told a script bug apart from a delivery problem in one step.
- **No framing is a feature.** The dashboard refuses to be framed, which is right. Measuring it narrow used a `srcdoc` copy of the same origin instead of loosening the header.

## 2026-10-31 (P4.6: embeddable checkout)
- **A size that measures its container grows forever.** `scrollHeight` of a framed document is at least the frame's height, so "report my height" plus "set the frame to it" is a ratchet. Measure the content.
- **Frames and colour schemes.** Chrome paints a cross-origin frame opaque when its colour scheme differs from the page's. "Transparent" only works when the embed knows the host's scheme, so the SDK passes it.
- **Know where the tool's input goes.** With a cross-origin frame focused, the browser tool's clicks stopped reaching the page. Listening for `pointerdown` showed nothing arrived, which separated a tool limit from a page bug before any code was changed.

## 2026-10-31 (P5.1: white-label)
- **One overlay, many readers.** Laying the shop's brand over the merchant at lookup time meant checkout, QR names, offers and invoices changed together, with no caller edited. It needed a lock taken strictly after the gateway lock, because lookups happen both inside and outside it.
- **A host is a permission.** The domain middleware is an allowlist checked against ownership, not a blocklist of admin paths. New admin pages are therefore closed on custom domains by default.
- **Say what a plan item cannot mean yet.** "Email templates" had nothing to send. Saying so, and putting the shop's words on the receipt page, was more honest than a template no one renders.

## 2026-10-31 (P5.2: Hindi checkout)
- **A shared try hides a fallback bug.** Reading `?lang=`, storage and the browser's list in one `try` would drop an explicit `?lang=hi` whenever storage is blocked. Each source got its own guard.
- **A new script is a new route.** Adding `/i18n.js` to checkout would have broken checkout on every verified shop domain. A test now ties checkout's script tags to the domain allowlist.

## 2026-10-31 (P5.3: currencies)
- **Refuse early.** An order in a currency nothing can pay would have sat open until it expired. Refusing at creation with a code (`CURRENCY_NOT_SUPPORTED`) gives the shop the reason when it can still act on it.
- **Intl's spaces are not spaces.** `BHD 1.250` from `Intl` has a non-breaking space; a test comparing strings must say so.

## 2026-10-31 (P5.4: rails)
- **A port does not mean a rewrite.** The order logic already derived status from attempts, so a new rail only had to record attempt states. The UPI path stayed untouched, which kept all of its tests meaningful.
- **Fakes find the rules sandboxes never break.** The SEPA sandbox never loses an answer, so "a lost answer is waiting, not failed" went untested until a deliberately flaky rail was registered.
- **A rupee in the CSS.** Checkout's status icon was a hard-coded ₹. Multi-currency work finds INR in places a grep for "INR" does not.

## 2026-10-31 (a restart bug three phases old)
- **An explicit record is a second list to keep.** `Order` gained `Test`, `Splits` and `Currency`, and the hand-written `OrderRecord` did not, so each restart quietly changed what an order was. Every test of those features ran in one process. The new test restarts with each kind of order. The lesson: when a type has a stored twin, a new field needs a restart test.

## 2026-10-31 (P5.5: shop rules)
- **Put automation where events already are.** Rules hang off the same point that queues webhooks, so "once per event" came free, and so did "never in authorisation".
- **Let the rule ask, and the person decide.** "Propose a refund" reuses the two-person queue with the rule as requester. A rule gets reach without being able to move money.

## 2026-10-31 (P5.6: apps on OAuth)
- **Security headers interact.** `form-action 'none'` and `Referrer-Policy: no-referrer` were right for pages that post nothing. On a page that posts, they broke the form in two different ways, and only a real browser showed either. Go's HTTP client sends no Origin, so the server tests passed throughout.
- **Ordering guarantees need a scope.** "An order's webhooks go in order" was true while there was one address. With apps, it had to become "in order per address", or one broken integration would silence a shop.
- **A flaky test was a real ordering bug.** Rules made in the same instant ran in map order. The fix was a sequence number, not a retry.

## 2026-10-31 (P6.1: owner assistant)
- **Put the rule in the tool, not the prompt.** "Never pay again while pending" is in the text `get_order` returns, so every model says it. A prompt instruction would be one more thing a model can drop.
- **Snapshot invariants make evals cheap to trust.** Comparing the whole books before and after each question proves "read-only" for every case, including ones written later.

## 2026-10-31 (Phase 6: agents for small businesses)
- **One pattern, six features.** Every agent here is read-only tools fixed to an identity, plus proposals that land in a queue a person already uses: the two-person refund queue, rules switched off, drafts in a text box. No new approval machinery was needed, and nothing an agent does moves money.
- **Test the tool, not just the answer.** The support agent's rule planner hid a payer address the tool exposed. A model would not have hidden it. Safety checks belong on what a model can see.
- **Parsers earn their tests.** The message-to-invoice reader had five bugs, all found by writing its tests.

## 2026-10-31 (P7.3: controls on paper)
- **Writing the attack list finds attacks.** Listing "make the gateway post to an address of the attacker's choosing" for the pentest plan exposed that app webhooks had no guard. It was fixed before the plan was finished.
- **A test that passes for the wrong reason is worse than none.** The SSRF test first passed because TLS failed, not because the guard refused. A mutation of the guard showed it, and a direct test of the refusal message replaced it.

## 2026-11-02 (P1.3 and P1.8: real Google and real email)
- **A setting the stack never passes is a setting that does not exist.** Google sign-in and email were built and tested, but the demo's compose file handed neither to the PSP container. Owner credentials now live in a git-ignored `credentials/.env`, which the Makefile gives compose with `--env-file`; an empty value keeps each feature off.
- **The provider can refuse what the code gets right.** Brevo answered `525 Unauthorized IP address` with correct credentials, because it only accepts SMTP from approved IPs. Every new server's address has to be added in Brevo, which belongs in the deployment checklist.
- **Send from a subdomain.** `mail.agentgrid.site` carries Brevo's DKIM and its own DMARC, so reset mail's reputation is kept apart from the root domain.

## 2026-11-02 (P6.7: a real model through the OpenAI-compatible port)
- **The port paid off.** Nemotron 3 Ultra on NVIDIA's API needed no code, only settings: the adapter already dropped `reasoning_content` and took the base URL without `/chat/completions`.
- **A thinking model is slow for evals, fast for chat.** A one-word reply took a second, but 22 eval cases took about 20 minutes. Answers in the PSP took 5 to 20 seconds with tool calls.
- **The gate did its job.** Exception advice scored 8/10, below the 0.9 bar, so that capability stays propose-only. The two misses were the hardest labels: telling "gave up, escalate" from "contact the bank", and "already final" from "wait".
- **A correct "nothing found" looked wrong.** The payer assistant said there was no payment to Bob. The `pay` command goes straight to the switch, so the payer app's history really was empty. Test assistants through the app that owns the data.

## 2026-11-12 (a status check, and five small fixes)
- **A module outside the list is a module nobody tests.** `adapters/openai` had its own `go.mod` but was missing from the Makefile's `MODULES`, so `make test`, `make race` and `make vet` passed without touching the adapter that now talks to the live model. A new module has to be added to that list by hand.
- **A first load is not a failed sign-in.** The back-office console asked the server before anyone had typed a token, and showed the refusal on an untouched page. Nothing ran the page in a browser. A pattern test now holds the order of the check and the request, and removing the check made it fail.
- **Documents go stale one phase at a time.** Each phase updated `DECISIONS.md` and `BUILD.md`, so `ARCHITECTURE.md` and the README missed Phases 2 to 6 without any single change looking wrong.
- **On `main`, "breaking against main" compares a branch with itself.** CI compares `api/` with the commit before the push, or a pull request's base.
- **There was no CI.** Every check had been run by hand. `.github/workflows/ci.yml` now runs the format check, vet, the tests, the SDK conformance and the two buf checks.
- **CI paid for itself on its first run.** The Go test started the page tests with `node --test jstest`, a folder name. Node 20 on the build machine searches the folder; Node 22 on GitHub's runner refuses it. The tests now get the files by name, so they pass on both, and so does `make sdk-test`.

## 2026-11-12 (ADR-079: tokens, compression, accessibility floor)
- **Ten copies agreed, two drifted.** Comparing every page's tokens found ten identical sets and two (payer app, services) a shade off everywhere. Drift does not show on one page; it shows when pages sit side by side.
- **Two names per token cost nothing.** Short names point at Astryx-style long names, so no page rule changed and a future Astryx theme has somewhere to land.
- **A guard needs one exception, written down.** Checkout tints a shop's brand colour by setting `--accent-soft` from other tokens. The test allows values built from `var(--…)` and refuses literals, and a planted literal on the dashboard made it fail.
- **Shared rules beat per-page rules.** Focus outlines and reduced motion went into `tokens.css`, so the four pages without them got them, and a new page cannot forget them.
- **Compress once, at start.** The files are embedded, so `core/static` gzips them when the process starts and never per request.

## 2026-11-12 (ADR-080: no inline script, Hindi invoices)
- **Moving script is mostly moving tests.** The pages changed by a script; eight Go tests and two Node tests failed because they read the script out of the HTML. A helper that reads a page with the files it loads fixed them all in one place.
- **Duplicated behaviour doubles.** The login page had its own theme switch. With the shared one added, a click would flip the theme twice and appear to do nothing. A search for every `.theme-toggle` binding found it before a browser did.
- **A route list is a second list to keep.** A shop's own domain serves only listed files, so checkout's new script and the tokens file would have broken checkout there. An existing test that loads every script checkout names caught it; it now checks stylesheets too.
- **The console reader cannot prove a policy.** It reported nothing even for a blocked script, so the check that counts was functional: inject a script and call `eval`, and see both refused.

## 2026-11-12 (ADR-081 WhatsApp, ADR-082 browser tests)
- **Expose a port, not a server.** The tunnel points at a port that answers one path. A mistake in the tunnel can then leak nothing but a signed webhook.
- **A label is not a credential.** The "SID" given started with `US`; Twilio's own API said "invalid username" in one call, before any code depended on it.
- **A test that passes on a planted bug is not a test yet.** The first layout check passed a 600 px element at 360 px, because phone emulation zooms out and `innerWidth` follows. It now compares with the width that was set.
- **One-time codes are one-time, in tests too.** Four parallel runs signing in with the same code got one success and three refusals; they now share one session from setup.

## 2026-11-13 (ADR-084 Astryx neutral theme)
- **A light accent breaks white text.** With a near-white accent in dark mode, every `color: #fff` on the accent vanished; the fix was `--accent-ink` everywhere text sits on the accent, and a branded invoice setting it back to white.
- **A restart forgets accounts without AUTH_KEY.** The demo kept dashboard accounts in memory, so reloading the design signed everyone out for good. The demo now passes `AUTH_KEY` from `credentials/.env`, and accounts and sessions live in Postgres.
- **One tokens file paid off.** Re-theming 13 pages was one file plus a font; the guard tests caught nothing because no page had copied a colour.

## 2026-11-13 (ADR-085 one-tap passkey sign-in, kept sessions)
- **A discoverable passkey needs a way back to the account.** The user handle was a hash of the email, which cannot be reversed; looking the credential id up in the account documents (`jsonb @>`) needed no new table.
- **User verification is the line.** A passkey replacing both factors must prove a fingerprint, face or PIN; the existing `VerifyPasskeyAssertion(..., requireUV)` from device binding already did that, so the new path reused it rather than the second-step verifier.
- **Make the long session the server's decision, not the cookie's.** The cookie's Max-Age only keeps it in the browser; the record's `Long` flag decides how long it is honoured, so a stolen-and-replayed old cookie still dies on the server's clock.

## 2026-11-14 (ADR-086 welcome questions, Neon)
- **One switch for three services.** The switch, back office and PSP each had the local URL written out; one `${DATABASE_URL:-…}` default moved all three to Neon without touching code, and every service created its own tables there on start.
- **A hosted database in another region is slow at first.** The first payment on Neon took about seven seconds, from a cold compute in us-east-2; fine for a demo, a reason to choose an India region before real traffic.
- **Count the longest path before the first answer.** The step counter read "1 of 3" and then "2 of 4" once a branch question appeared; counting every question until the first answer is known keeps it honest.

## 2026-11-14 (ADR-087 agent reserves)
- **Copy the shape that already works.** Lite was already "a balance at the bank that pays without a PIN, within limits the bank enforces"; an agent reserve is the same with an agent, a payee list and an expiry. Following it layer by layer (ledger, bank service, switch forwarder, connect handlers, bank client, PSP) kept every invariant: hold before credit, no balance at the switch, DEEMED on silence.
- **The switch's bank client is a fourth implementation.** The ledger, the bank service and the generated handler compiled, but the first end-to-end run said "the payer's bank does not offer agent reserves": the switch reaches banks through `connectx.BankClient`, which needed the three methods too. An interface assertion now fails the build instead.
- **A signed request needs a clock and a memory.** A signature alone can be replayed forever; the timestamp window bounds when, and the nonce cache (kept a little longer than the window) refuses the second use inside it.

## 2026-11-14 (ADR-088 approvals, tokens, evidence)
- **Ask, don't refuse, when a person can say yes.** An over-cap purchase used to come back LIMIT_EXCEEDED; turning it into a pending approval kept the bank's line (the reserve still refuses it) while giving the payer the choice, which is what every consumer product in the research does.
- **A token is a reserve payment with the agent's signature moved earlier.** Redeeming one goes through the same checkout path as a person's payment, with the agent fields set from the token; the bank cannot tell the difference and does not need to.
- **Keep a format when you touch a generated-looking file.** Re-serialising openapi.json with a different indent turned a 55-line change into 7,000; reading the file's own indent first kept the diff honest.

## 2026-11-14 (ADR-089 selling to agents)
- **Sign bytes, then never let JSON touch them.** The first pay-per-call receipt carried its record as raw JSON; a client that decoded it into a map and encoded it again sorted the keys, and the signature failed. Carrying the record as base64url makes it opaque on the way.
- **A new shop route needs three decisions, and the tests ask for each.** The API description, the key scope and the team roles each have a test that lists every route; adding `/gw/v1/sessions` failed all three until each was decided.

## 2026-11-14 (ADR-091 agent MCP, skill file, SDK helpers)
- **The registry said no, and it was right to ask.** Registering a paying tool failed on the rule that only read and propose tools exist; the fix was a second, named door (`RegisterUnderMandate`) rather than calling a payment a "proposal", so the exception is visible in code and in review.
- **One vector in three languages.** The signing text is the contract between agents and the PSP; a fixed vector asserted in Go, Node and Python turns a silent mismatch into a failing test.

## 2026-11-14 (ADR-092 books)
- **A const is not there yet when the page starts on its tab.** Opening `/dashboard#books` ran the tab's loader during the script's start, before two `const` helpers lower down existed, so the tables stayed empty with no visible error; function declarations are hoisted and fixed it.
- **A blind rename reaches into strings.** Renaming the `Bill` type to `ShopBill` with sed also changed the words "Bill:" in a forecast note; the browser check caught it, not the tests.
- **A status kept only in memory outlives nothing.** A bill's payment finished, but the new status was never saved; after a restart the bill sat at "paying" with a payment the app no longer knew. Bills now save every status change, and a bill whose payment the app forgot asks the switch, which never forgets: a payment it never saw was never sent, so the bill opens again.

## 2026-11-14 (Agentgrid on every page)
- **A blind rename reaches into identifiers too.** Replacing "OpenUPI" with "Agentgrid" across `i18n.js` also renamed the `OpenUPII18n` global the checkout and invoice scripts read, and every checkout page test failed; product names in copy and names in code need separate passes.
- **Icons without a rasteriser.** No cairosvg, rsvg or Pillow was installed, so the PWA PNGs were drawn by a short pure-Python script: the mark is a rounded square, four circles and four bars, sampled 4x4 per pixel and written with zlib.

## 2026-11-16 (ADR-096 self-serve sandbox shops; one colour family)
- **Shops were a file, so sign-up was a locked door.** The proof-of-shop step made sense while every shop came from the operator's file; once the site invited the public in, nobody outside had an id or key. The fix kept the proof as one path and made "no shop yet" the default path.
- **An empty retry must not inherit a proved shop.** The first draft reused the shop of an unfinished account on a repeat sign-up; that would have handed a shop proved with someone's key to whoever retried with nothing. Only a shop made at sign-up is kept.
- **A sandbox is enforced on the server.** Hiding the live switch in the page is convenience; the gateway forces test mode for these shops on every lookup, so a hand-made request cannot leave the sandbox.
- **Recolouring by perceived lightness.** Moving the purple brand gradient to green at the same OKLCH lightness kept white text readable; moving it at the same HSL lightness would have made a bright green that white text cannot sit on. Reds and ambers became greys, and errors became pure white, so they still stand out without another colour.
- **Vercel built the wrong folder for weeks.** The project was linked to the repo with no root directory, so each push tried to build the Go code as functions and failed in 20 seconds, while hand deploys from `site/` hid it. Root directory `site` fixed pushes; a root `.vercelignore` allow-list keeps a terminal deploy from uploading `credentials/`.

## 2026-11-17 (ADR-097 dark only, console, one home page, cookie notice)
- **One switch point for the theme.** Every page already loaded `page.js` first to avoid a flash of the wrong theme, so forcing dark there covered all of them at once; only checkout, which set its own theme from the embed URL, needed its own change.
- **A rename that keeps old links.** Moving `/dashboard` to `/console` with a permanent redirect left bookmarks, emails already sent and the Google sign-in return path working, so nothing outside the repo had to change.
- **Asking before there is anything to ask about.** The notice records a choice although no optional cookie exists yet. Recording it first means measurement can be added later without a second banner, and the rule (`agCookies.allows`) is in the code before the need is.
- **A cookie for both hosts.** Setting `Domain=.agentgrid.site` lets the website and the app share one answer; on any other host (local runs) the cookie stays on that host.

## 2026-11-17 (ADR-098 console top bar, Ask AI panel, profile and account settings)
- **A new session after a security change, not just fewer old ones.** Ending every session and then minting one for the caller means the browser that made the change keeps working while any copy of its old cookie stops; the page has to read its new CSRF token afterwards, since that belongs to the session.
- **One count, two readers.** The assistant's "what needs attention" text and the bell now share one function that counts, so the two cannot disagree.
- **Scripts that share a page share names.** `loadProfile` as a function declaration in one script would have become `window.loadProfile`, and the second script assigning a function of the same name would have made the first call itself; the second script exposes `profileLoad` instead.

## 2026-11-17 (ADR-099 agent protocols: AP2, x402 v2, ACP, framework tools)
- **Read the specs, not the summaries.** The x402 README pages no longer show the field names; the v2 spec in the repo does, and v2 had moved the 402 into a `PAYMENT-REQUIRED` header and renamed `maxAmountRequired` to `amount`. AP2's types live under `code/sdk/python/ap2/models`, not where older articles point. Fetching the files themselves avoided building to a stale shape.
- **Fiat fits x402 once the payload is a token.** x402 wants `verify` to be read-only and `settle` to move money. A one-time agent token for one payee and one amount gives exactly that, and its hash makes settlement idempotent for free.
- **Test the wrappers against the real frameworks.** The Node tools passed their own tests, but real LangChain refused a `pay` call because every property had been marked required. Installing `ai` and `@langchain/core` in a scratch folder caught it in one run.
- **One vector file keeps five SDKs honest.** A deterministic Ed25519 signature over a fixed seed means each language can check its signing byte for byte, not just round-trip.

## 2026-11-17 (ADR-100 backups, restore drill, recovery plan)
- **A make target can change what a script sees.** The AWS make targets source `credentials/.env`, whose `DATABASE_URL` is the dev database; a backup script that honoured `DATABASE_URL` as an override would have backed up dev while reporting success. A name only this script uses (`BACKUP_DATABASE_URL`) closes that.
- **A drill must be able to fail.** The first version counted rows and always passed. It now fails on a bad checksum, a restore error and a broken audit-chain link, and each was tried on purpose.
- **Rewriting a hand-formatted JSON file reformats all of it.** For `iam-policy.json` and `composer.json`, a text insert kept the diff to the lines that changed.

## 2026-11-17 (ADR-101 going live)
- **A masked value must not overwrite the real one.** The form shows the account number masked; sending the form back unchanged would have stored the dots. A value that is all mask characters, or empty, now keeps what was stored.
- **Close new routes to keys on purpose.** The scope test caught that `/gw/v1/activation` had no scope decision; leaving it out would have let a restricted key read a shop's bank details.
- **Optional interfaces keep old fakes working.** The back office's activation calls are a second interface checked by type assertion, so every test fake of the gateway source still compiles.

## 2026-11-17 (ADR-102 vendors, recurring bills, balance)
- **Derive ids from what makes a thing unique.** A recurring bill's id is its schedule plus its due date, so the tick can run any number of times, before or after a restart, without a separate "already made" record.
- **A test must use the code's clock.** The first recurring-bill test used the wall clock while the test gateway runs on its own; the bill was eight days out and never appeared. Reading the gateway's clock fixed the test, not the code.

## 2026-11-17 (browser tests for the console)
- **Click through, don't just look.** `tests/browser/console.spec.js` drives the console as a person does, in all four sizes and themes:
  - the old `/dashboard` link;
  - Ask AI's panel answering a suggestion;
  - the account menu to Profile, with a saved name surviving a reload;
  - the bell, and the footer's cookie preferences;
  - a vendor, a recurring bill and a balance on Bills and cash;
  - a sandbox shop sending its details to go live.
- **A first run found a real bug.** An empty notifications menu had nothing to focus, so Escape, listened for inside the menu, never reached it. Escape is now handled for the whole page.
- **Set up the state a person would be in.** The test accounts answer the welcome questions and the cookie notice in `setup.js`, so neither popup covers what the tests click. A second account signs up without a shop, to have a sandbox shop.
- **Shared state needs shared-safe tests.** All four projects use one shop, so vendor names carry the project's name, and the go-live request, which can be sent only once, runs in one project.

## 2026-11-17 (ADR-103 phone-first pages)
- **"No sideways scroll" was not enough.** The overflow test passed, yet the website's docs page drew 522px wide on a phone: with `isMobile`, a page wider than the screen widens the layout viewport, so `scrollWidth` equals `innerWidth`. Compare against the set viewport width instead. The cause was `grid-template-columns: 1fr`: a bare `1fr` has an automatic minimum, so a long code block widened the column. Use `minmax(0, 1fr)`.
- **An audit script found more than looking did.** At 360px it listed every visible control under 36px, every input under 16px, and every table wider than the screen, page by page.
- **Labelled cells beat duplicated markup.** One function labels every cell from its column's heading, and a MutationObserver keeps that true as rows redraw. No renderer had to change.
- **Floats, not flex, inside a card cell.** With flex, a cell holding a link and a note spread them to opposite sides. A floated label lets the cell's own content flow together on the right.

## 2026-12-24 (ADR-104 scaling design, ADR-105 nothing answered is forgotten)
- **A cap meant for memory deleted records.** `trimOrders` bounded the process's memory and, to stay tidy, removed the row too. A limit on a cache must never reach the store behind it.
- **Memory and the table disagreed about what is unique.** The map kept test and live order ids apart; the table's constraint did not. When a rule lives in two places, test it against the real database.
- **"Rebuilds by replaying" was a comment, not a behaviour.** A consumer group with committed offsets resumes. Rebuilding needs its own copy of the events.
- **Journal outcomes, not inputs, when an input is secret.** Replaying requests needs to know if the PIN was right, not what it was.
- **A formatting failure hid a test failure.** CI stops at the first failing step, so while the format check was red, from 13 November, no Go test ran there, and a real failure waited behind it.

## 2026-12-24 (ADR-107 limits, one-statement saves, metrics)
- **A new refusal has to be followed all the way to the customer.** "Busy" from the switch would have left a shop's order saying "being confirmed" for ever, because the PSP treats every error as "maybe paid". Following it showed that any payment that never reached the switch was already stuck that way.
- **An answer can be true of one call and not of the payment.** "Busy" proves that call did nothing. On a retry it proves nothing about the first call, so only a payment sent exactly once may be closed on it, and a closed one can never be sent again.
- **"Not found" must mean only one thing** once somebody acts on it. The cell router used it for a cell it did not know.
- **Try a silent bank with a question, not with money.** A debit as the test call would have left one payment in doubt per try.
- **A noisy machine hides small gains and shows big ones.** Two runs in opposite orders kept a lucky first result (944 ms against 27 ms) from being reported as the normal one.

## 2026-12-25 (hosting ended, ADR-108)
- **A status page that never asks the database says "operational" while nothing works.** It said so for five days.
- **Constant polling defeats a database that bills by the hour.** It never slept, and used a month's free hours in 19 days.
- **Shut the hosting down before deleting the keys.** The other way round leaves a server running that nobody can stop from here.
- **Stopped containers keep their environment.** Three old ones still held keys after the key files were gone.

## 2026-12-25 (ADR-109, several copies of the PSP)
- **Count before choosing.** "Turn locks into row locks" sounded like the right design until it was counted: 280 places, all moving money. A lease and a fence give what was wanted (no outage, nothing lost) and leave that code alone.
- **A lease needs a fence.** A process can freeze after checking that it leads and write after somebody else took over. Only a check inside the write itself closes that.
- **The fence needs a lock as well.** Without the share lock, a write that began before a takeover could land after the new leader had read.
- **Stop at every write.** The crash tests cut the store off after 0, 1, 2 ... writes and start a new process each time. That covers every crash point, including ones nobody thought of.
- **A JSON column does not keep bytes.** `jsonb` may reorder what it is given, which breaks a signature over the text. Signed records are stored as bytes.
- **"Goodbye" comes before hanging up.** In one run of two, a planned handover failed one request: a standby had used an open connection just as the leader closed it, and could not know if the request had been read. The leader now turns the others away for half a second first.
- **An ingress learns late.** With real processes an update failed no request; on a cluster it failed 5 of about 700, because the ingress went on sending to a pod that had closed its ports. A 5-second pause before the stop signal fixed it. Only the cluster could show this.
- **Check that the fault happened.** The first "kill the leader" run passed perfectly because it had killed nothing: no restart, no slow request. A failure test must prove its failure.
- **A test network needs the real one's repairs.** Two orders seemed lost. They were DEEMED at a test switch that had no recovery loop.

## 2026-12-25 (ADR-110, clean stops and kept notifications)
- **`Shutdown` in a goroutine does not drain.** `ListenAndServe` returns the moment `Shutdown` is called, so `main` returned and cut off the requests it meant to wait for. Wait for `Shutdown` itself.
- **Stop background work last.** An open payment may still need the relay or a consumer.
- **A retry kept only in memory must not acknowledge its event.** Otherwise a restart loses both.

## 2026-12-25 (ADR-111, idle databases and a look at every page)
- **"Draws without errors" is not "looks right".** The browser tests passed on every page they knew. Looking at pictures found an unstyled page, a browser's raw error on the login page, and a status page that was wrong.
- **Test the empty state.** Four of twelve back-office sections failed on a new installation. A Go nil slice is `null` in JSON, and the page read its length.
- **A test had agreed with the bug.** The status page's test ran with no switch and accepted "All systems working". It now expects the truth.
- **Zero can mean dead.** The first "no queries" result was a switch that had crashed on start: a machine restart had cut its cached binary from 29 MB to 4. Check that the thing measured is alive.
- **Look for the setting before writing the code.** The back office's timers could already be slowed; they were only not documented.
