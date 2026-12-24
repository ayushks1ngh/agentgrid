# Guide: what this project is, what was built, why, and how it maps to the real world

This is the plain-language walkthrough. Read it top to bottom once. The other documents (`ARCHITECTURE.md`, `DECISIONS.md`, `phases/PHASE_*.md`) are the precise records; this one explains them.

Everything here is a **learning and integration platform**. It does not move real money, is not connected to any real bank, and is not affiliated with NPCI (see ADR-010).

---

## 1. The big idea in five minutes

### What UPI is
When you pay someone with a UPI app, four kinds of parties are involved:

| Party | Real-world example | In this project |
|---|---|---|
| **TPAP / PSP** (the app and the bank behind it) | Google Pay, PhonePe, and their sponsor banks | `psp/` — a demo payer web app (`pspd`) |
| **Switch** (the central router, run by NPCI in India) | NPCI's UPI platform | `switch/` — `switchd` |
| **Remitter bank** (your bank, where money leaves) | SBI, HDFC … | `bank/` — `bankd`, one instance per bank |
| **Beneficiary bank** (the receiver's bank) | any bank | another `bankd` |

The **switch never holds your money and never stores balances**. Banks own balances. The switch's job is to coordinate: ask the receiver's bank "is this account real?", ask your bank "hold this money", tell the receiver's bank "credit it", then tell your bank "the hold is final". If anything goes wrong in between, it must put everything back exactly, with no money created or lost.

### Why this is hard
A payment crosses three independent systems over a network that can lose requests, lose replies, or answer late. The worst case is not "the bank said no". The worst case is **"the bank did the work and the reply never arrived"**: you don't know whether the money moved. Most of this project exists to handle that case correctly.

### The one-sentence summary of each piece
- **Switch**: runs each payment as a step-by-step saga and never loses track of it.
- **Banks**: keep balances, place "holds", and answer every message at most once per message id.
- **PSP app**: the customer-facing page and the receiver of status updates.
- **Back office**: after payments happen — daily settlement between banks, finding mismatches, handling complaints, keeping a tamper-evident log, notifying PSPs.
- **Risk rules**: limits and fraud rules stored as data, changeable without redeploying.

---

## 2. How to run it and what to click

Needs Docker and Go. From the repo root:

```sh
make demo        # builds and starts everything, prints the URLs
make demo-down   # stops it and deletes the demo data
```

| What | URL | Notes |
|---|---|---|
| Payer app | http://localhost:19000 | demo PIN `1234` |
| Admin console | http://localhost:18091 | token `dev-admin-token`, any user name |

The ports are 19000/18091/18090 on purpose: port 8080 is commonly taken (on this machine by a k3d cluster), so the defaults avoid it.

**If localhost does not load:** the stack is not running. `make smoke` and the individual test commands start and then stop their own copy, so after any of them you need `make demo` again. Check with `docker compose -f platform/compose/docker-compose.yml ps`. On WSL2, open the URL in a browser on Windows; `localhost` is forwarded automatically.

### A guided tour (10 minutes)
1. **Pay.** Open the payer app, pay Bob ₹250 with PIN `1234`. It says "Paid." The history shows the status and the transaction id.
2. **See it from the other side.** Open the admin console → *Transactions*: the same payment, as the switch's records see it. *Overview* shows counts by state.
3. **Make it fail.** Pay with PIN `9999` → "Wrong PIN." Pay ₹2,500 → "over the allowed limit" (the risk rule). Pay ₹1,500 → "Not enough money" (Alice only has ₹1,000).
4. **Close the books.** Console → *Settlement* → "Close due cycles". Cycles close on a schedule (default 4h); this forces it. You will see each bank's net position; they always sum to zero.
5. **Reconcile.** Console → *Exceptions* → "Run reconciliation". It compares the switch's records with each bank's own report. A healthy run finds nothing.
6. **Try a complaint.** Console → *Disputes* → raise one with a transaction id. Triage it, then have a *different* person name decide (change the "user name" box), because the same person may not raise and decide.
7. **Try a rule change.** Console → *Risk*: see the rules in force, lower `amount_over`, raise the version, press *Backtest*. It tells you which past payments would now be declined. Nothing is applied.
8. **Break a bank.** `BANK_B_PROFILE=lossy make demo` makes the receiving bank lose its replies. Payments end **Pending (DEEMED)** and then resolve by themselves within about 15 seconds, because the switch asks the banks what really happened.

---

## 3. Map of the repository

| Folder | What lives there |
|---|---|
| `api/openupi/v1/` | The protocol: protobuf messages and services. Generated Go in `api/gen`. |
| `core/` | Dependency-free logic: `txnid` (transaction ids), `txnstate` (the state machine), `audit` (hash-chained log), `eventbus` (publish/subscribe port), `objectstore` (file port), `risk` (rules engine). |
| `switch/` | `orchestrator` (the payment saga and its recovery), `directory` (VPA lookup, routing, limits), `connectx` (network handlers), `pgstore` (Postgres), `memstore`, `cmd/switchd`. |
| `bank/` | A sample bank: double-entry `ledger`, idempotent service, failure profiles, `cmd/bankd`. |
| `psp/` | `app` (the PSP logic and web page), `cmd/pspd`, `cmd/pay` (a command-line payer). |
| `backoffice/` | `settlement`, `reconciliation`, `dispute`, `notify`, `admin` (console), `pgstore`, `cmd/backofficed`. |
| `adapters/kafka/` | The Kafka implementation of the event bus port. |
| `platform/` | Dockerfile, Docker Compose, sample risk rules. |
| `tests/e2e/` | Whole-network tests, including the chaos suite. |
| `docs/` | Design records. `docs/LEARNING/IMPLEMENTATION_LOG.md` is the running diary of lessons. |

Two rules shape the layout: **infrastructure sits behind ports** (Postgres, Kafka, files are adapters, so no core logic depends on a particular cloud service), and **the back office never reads the switch's database** — it only listens to events.

---

## 4. Phase by phase: what, why, how it helps, real-world use

### Phase 0 — Protocol first
**What:** protobuf contracts for every message; the response-code catalogue; the transaction id format (ADR-011); the state machine (ADR-012).
**Why:** in a network, the contract is the product. Fixing it first lets every service be built and tested independently, and `buf breaking` stops anyone changing it in a way that would break other participants.
**How it helps:** a transaction id embeds the *cell* (shard) it belongs to, so any message routes to the right place with no lookup. The state machine is one table; every state change in the system must go through it, so illegal jumps (e.g. SUCCESS → FAILED) are impossible.
**Real world:** UPI's specification of ReqPay/RespPay/ValAdd messages, and its transaction id, play this role. Every participant must implement the same spec.

### Phase 1 — Walking skeleton
**What:** the switch's orchestrator, two sample banks, a ledger with holds, a demo client, Docker Compose.
**Why:** prove one payment end to end across separate processes before adding anything else.
**The payment flow** (this is the core of the whole project):
1. Resolve both VPAs (payment addresses like `alice@alpha`) to a bank and account reference.
2. Risk and limit check.
3. Ask the receiver's bank to validate the account (*ValAdd*).
4. Ask the sender's bank to **hold** the money (not move it) — *Debit*.
5. Ask the receiver's bank to **credit** — *Credit*.
6. Tell the sender's bank to **capture** the hold, making it final.
**Why a hold first:** if the credit fails, releasing a hold is trivial and safe; clawing back a completed debit is not.
**How it helps:** every step is recorded together with an event in one database transaction (the *outbox*), so "the payment changed state" and "an event was published" can never disagree.
**Real world:** this is the UPI two-leg model (debit then credit with reversal on failure). Banks hold funds before crediting.

### Phase 2 — Failure handling
**What:** the **DEEMED** state, the fenced `CheckTxn`, the resume loop, fault injection in the bank, a chaos test suite (ADR-013).
**Why:** the dangerous case is a lost reply. A timeout must **never** be treated as "failed", because the bank may have done the work. So a timeout becomes DEEMED ("outcome unknown") and a background loop asks both banks what happened.
**The fence:** asking a bank "did you see transaction X?" is not enough. If the switch concludes "no" and releases things, the original request might still arrive late and execute — money would be created. So the question also tells the bank "from now on refuse anything for X". We proved this: with the fence switched off, the chaos test ended with 629,529 in the system instead of 600,000.
**How it helps:** after the chaos suite (150 payments × 5 random seeds, with lost requests, lost replies, late requests and refusals at both banks), money is conserved, nothing is stuck on hold, and both banks agree with the switch.
**Real world:** UPI has "deemed" transactions and a status-check mechanism for exactly this reason, plus next-day reconciliation to settle any doubt.

### Phase 3 — Back office
Everything after the payment is done. Each piece reads the switch's **events**; none of it can slow a payment down.

| Piece | What it does | Why it exists | Real-world counterpart |
|---|---|---|---|
| **Settlement** | Groups successful payments into cycles; computes each bank's net position (what it is owed or owes; sums to zero); writes a settlement file | Banks settle with each other in bulk, not per payment | Net settlement of UPI positions through the central bank |
| **Reconciliation** | Compares the switch's view with each bank's report; every difference becomes an *exception* with a suggested action | Two systems recording the same thing will eventually disagree | Daily (T+1) reconciliation files |
| **Disputes** | Intake, triage using reconciliation evidence, human decision, refund via a settlement adjustment, SLA timers. The person who raised a dispute cannot decide it (**maker-checker**) | Customers complain; money may need to go back; no single person should be able to move money alone | UPI dispute and issue resolution process |
| **Audit ledger** | Every switch message in and out is chained by hashes; tampering breaks the chain. Payments are refused while the ledger cannot be written | Regulated systems must prove what happened and that records were not altered | Audit trails, WORM storage |
| **Notification hub** | Tells each PSP about status changes: retries with backoff, latest-state-wins, dead-letter topic | Customers' apps must learn the result even if they missed the first reply | Callback/notification to the PSP |
| **Kafka adapter** | The event bus on a real broker; a message is committed only after its handler succeeds; ordered per key | Reliable, ordered, replayable events | Kafka/queues between payment systems |
| **Postgres stores** (this phase's last slice) | Settlement cycles, exceptions, disputes survive a restart | Memory-only state was lost on restart | Any production database |
| **Admin console** | Web page for operators: overview, transactions, exceptions, disputes, settlement, risk, dead letters. Token on every route; every change needs a user name | Operators need a safe window into the system | Network operations console |

**Closed later (Phase 4, slice 12):** the roadmap listed Temporal workflows for Phase 3. They were deliberately not built then, and are now: cycle close, reconciliation runs and SLA checks run as timers inside `backofficed`. Temporal only pays off when the state it acts on is durable, which it now is. This is an open decision.

### Phase 4 (in progress) — scale and platform
Three slices are done; the rest is not started.

**Slice 1 — Risk rules as data (ADR-008, ADR-014).**
*What:* limits and fraud rules live in a JSON file: amount over a threshold, address patterns, "more than N attempts by one payer in a window". Loaded and validated; reloads while running; a bad file or a version rollback is rejected and the old rules stay. Two checks (non-positive amount, paying yourself) cannot be turned off by data.
*Why:* risk teams must change rules quickly without a deployment, and must be able to test a change before it goes live.
*How it helps:* the engine is deterministic and calls nothing outside, so it is safe in the authorisation path (agents are never allowed there, ADR-007). Every decision records which rule and which version made it.
*Real world:* limits (per-transaction caps, velocity checks) and fraud rule engines in payment switches.

**Slice 2 — Payer web app (`pspd`).**
*What:* a demo PSP: a page to pay, a history list, "Check status" and "Retry". It also receives the switch's status callbacks.
*Why:* a payment network you cannot see is hard to understand, and the notification hub needed a real receiver.
*How it helps:* a timeout shows "No answer", not "Failed", and **Retry reuses the same transaction id and message id**, so the switch cannot pay twice. Callbacks carry a sequence number; duplicates and late early-stage updates are ignored, so the customer never sees a final "Paid" revert to "Validated".
*Real world:* what Google Pay or PhonePe do on the customer's phone and server: show pending states honestly and never double-charge.
*Not real:* no login, no encryption of the PIN to a bank key, history in memory.

**Slice 3 — Rules in the console.**
*What:* the Risk tab shows rules in force and runs a **backtest**: replay past payments through the current and a proposed rule set and list what would change.
*Why:* a rule change that accidentally declines thousands of good payments is a real outage. Test first.
*Limit:* the event stream has **no payer or payee addresses by design** (privacy), so only amount rules can be replayed; the rest are listed as "not replayed", never guessed. Full replay needs a privacy decision (add addresses to events, or have the switch export them) and its own ADR.
*Real world:* "shadow mode" or backtesting of fraud rules before activation.

**Slice 4 — Collect requests (ADR-015).**
*What:* the receiver asks for money ("request money"). The payer sees the request in their app and approves with their PIN or declines. Nothing is held or moved until they approve; approving starts an ordinary payment from payer to requester.
*Why:* this is the other half of UPI. Shops, friends and bills ask people to pay, not only the other way round.
*How it helps / design choices:* the collect is its own small state machine (pending, approved, declined, expired) in front of the existing payment saga, so every safety property already proven (hold before credit, DEEMED, fence) applies to collect payments with no change to the core state machine. The first answer wins, so two approvals cannot pay twice. A wrong PIN or no funds returns the request to pending so the payer can retry before it expires. If the payer's phone-side service is down, the switch keeps re-sending the request until it is delivered or expires.
*Real world:* UPI collect requests, merchant "pay now" requests and bill reminders. A QR code is the same idea with the request packed into a link the customer scans.
*Status:* built and tested (unit, race, live in the demo). Try it: in the payer app, use *Request money* to ask Alice for ₹100, then approve it in *Requests* with PIN `1234`.

**Slice 5 — Collect requests survive restarts.** Pending requests are now stored in Postgres, so a switch restart no longer forgets them.

**Slice 6 — Mandates, recurring payments (ADR-016).**
*What:* a gym, a utility or a subscription asks once for a standing authorisation ("up to ₹300 a day, for 30 days"). The customer approves **once** with their PIN. After that the merchant takes payments with no PIN, within the limits. The customer can revoke at any time.
*Why it is the dangerous one:* a payment with no PIN is only safe if something strong stops abuse. Here the **payer's bank** is that something. It stores the mandate and checks every PIN-less debit itself: is the mandate active, in its window, for this payee, within the cap, and long enough since the last debit? The switch is deliberately not trusted for this. A bug or a hacked switch still cannot take more, from the wrong person, or too often. We proved it by asking the orchestrator directly, as a buggy switch would, and watching the bank refuse.
*Other safeguards:* the public payment call refuses a mandate id (so a PSP cannot skip the PIN on an ordinary payment); only the merchant's PSP can charge and only the customer's PSP can revoke; revoking tells the bank first.
*Real world:* UPI AutoPay and e-mandates. Real systems also notify the customer before each debit; that is not built here.
*Status:* built and tested (unit, end to end, mutation checks, live). The payer app has the API but no page yet.

**Slice 7 — Measuring it, and what that found.** A load generator pays between 200 accounts at rising concurrency and then checks the back office agrees with what the switch said. The first result, about 40 payments a second that did not rise with more users, showed a single serialised step: the tamper-evident audit log flushed the disk after every record. Group commit (one flush covers all the records written so far, and a payment is still acknowledged only once its own record is on disk) took one cell to about 485 payments a second. See `docs/LOAD.md` for the numbers, how to reproduce them and every caveat. Plainly: these are measurements on a shared development machine, not capacity promises.

**Slice 8 — Cells and the cell router.** A *cell* is a complete copy of the payment path with its own database and audit log. A transaction id carries its cell, so a stateless *router* in front can read the cell and forward the call, without a lookup. Capacity grows by adding cells, and a failure is contained: with one cell stopped, the other kept taking payments, and when it returned the unanswered payments were retried safely with the same ids. Real world: this is how large payment systems limit the blast radius of a failure.

**Slice 9 — Kubernetes.** Manifests for the whole network (two cells, router, banks, PSP, back office, Kafka, databases), with resource limits, health probes, locked-down containers and network policies. Tested by policy tests on the rendered manifests and by running it on a real (throwaway) cluster, where it also exposed a real bug: services exited if their database was not ready yet, which the Compose setup had been hiding. Everything runs one replica for now, for reasons written down in ADR-017. It is a development setup: throwaway secrets, no ingress or TLS, never run on a cloud.

**Slice 10 — Several switches per cell.** One switch is a single point of failure, and until now a cell could not safely run two: the tamper-evident audit log lived in a file on one machine and the "too many payments too fast" counters lived in memory. Both now live in the cell's database. The audit log stays one unbroken chain however many switches write to it (one database row is locked while each record is placed), the counters give one exact count, and only one switch at a time relays events. Proven live: payments kept succeeding while a switch was killed mid-stream, nothing was doubled, and the audit chain still verified. One consequence worth knowing: because the counters are per cell, a customer is always served by the same cell, otherwise they could beat a limit by being spread around. `auditctl verify` lets an operator check the chain at any time.

**Slice 11 — Finding where it really breaks, and a hole that finding exposed.** The earlier load test let each user wait for an answer, which hides overload because the load slows as the system slows. The new one sends payments at a fixed rate whatever happens and times each from when it was due. Result: one cell is comfortable up to about **350 payments a second** and degrades quickly after 400; under overload it gets slower *and answers fewer*. Then the test broke things on purpose while holding 200 a second. Stopping the event broker or a bank was handled correctly, every uncertain payment resolved, nothing was lost or doubled. But **killing the switch itself left 11 payments permanently unfinished**: the recovery code only handled payments the switch had *noticed* were uncertain, not ones it died in the middle of. That is now fixed (ADR-019): an abandoned payment is declined if nothing had happened to it, and otherwise the banks are asked what they did and it is finished or reversed accordingly. It is a good example of why you test by breaking things.

**Slice 12 — Temporal: work that survives restarts.** Some work takes hours or days and must not be forgotten if a server restarts: a dispute's deadline, a payment waiting for a bank to come back, a daily job. This project's design (ADR-005) said to use Temporal, a system built for exactly that: you describe the work as a *workflow*, and Temporal remembers where it was. It is now built, behind a small interface so nothing else depends on it, with an in-process version that stays the default. Three things use it: each dispute gets a timer that escalates it when it is overdue; each stuck payment gets a recovery process that retries with growing waits; and the periodic jobs (close the settlement cycle, reconcile, sweep disputes) run as schedules. It is never in the payment path: a payment never waits on Temporal, and if Temporal is down the older sweepers keep recovering things.
It closed two gaps. **A payment no bank can resolve now tells a person** (an exception in the console) instead of being retried in silence. And **a backlog after an outage clears in seconds** (2,000 pending payments: 67 s before, 5 s now). Proof, live: a dispute's deadline passed while both the back office *and* the Temporal server were switched off, and it was escalated exactly once when they came back.
Deploying it to a real cluster also found a defect worth knowing about: services were killed after exactly 60 seconds on a first deploy, because Kubernetes thought they were unhealthy while they were only waiting for their database. That is fixed and tested.

**Not started in Phase 4:** QR codes, Terraform for AWS/Azure, a disaster-recovery region, and a published load target.

---

## 5. Concepts you will keep meeting

| Term | Meaning |
|---|---|
| **Idempotency** | Doing the same request twice has the same effect as once. Every message is keyed by `txnId + msgId`; a retry returns the stored answer. |
| **Hold** | Reserved money on the sender's account; not yet moved. Can be released or captured. |
| **DEEMED** | "Outcome unknown." Left only through a status check (CheckTxn) or reconciliation. |
| **Fence** | A bank refuses any later request for a transaction the switch has declared dead. Prevents money being created by a late request. |
| **Outbox** | The event is written in the same database transaction as the state change; a relay then publishes it. No lost or phantom events. |
| **Event-first** | Everything that happens is an event on Kafka. A new capability is a new consumer, not a change to the switch (ADR-009). |
| **Cell** | An independent copy of the transaction path serving a slice of participants. Scale and blast radius are per cell (ADR-004). |
| **Maker-checker** | The person who proposes a money-affecting action cannot approve it. |
| **Settlement cycle / net position** | A time window; each bank's total owed or owing; sums to zero. |
| **Reconciliation exception** | A difference between two records of the same payment, with a suggested action. |
| **Dead letter** | A message that failed all retries, kept for a person to look at. |
| **Backtest** | Replay history through a proposed rule set to see its effect before using it. |
| **VPA** | Virtual payment address, like `alice@alpha`. |
| **TPAP / PSP** | The app / the bank behind the app that connects to the switch. |
| **Remitter / beneficiary** | The paying bank / the receiving bank. |

---

## 6. Decisions at a glance (`docs/DECISIONS.md` has the full text)

| ADR | Decision | Why |
|---|---|---|
| 001 | Protocol first | A network is its contract |
| 002 | Go everywhere | One language, good concurrency, small static binaries |
| 003 | Planes with module boundaries | Scale and fail independently without dozens of services |
| 004 | Cells | Bounded blast radius and linear scaling |
| 005 | Postgres + outbox on the hot path; Temporal for long-running work | Simple, consistent core; durable timers for slow processes (built: ADR-020) |
| 006 | Cloud-agnostic on Kubernetes | No lock-in; cloud services only behind ports |
| 007 | Agents never in the authorisation path | Money movement must be deterministic and auditable |
| 008 | Behaviour as data | Change rules without deploying; backtest them |
| 009 | Event-first | New features are new consumers |
| 010 | Scope: platform for integration and testing (open) | Real funds would need regulatory authorisation |
| 011 | Transaction id with embedded cell | Routing with no lookup |
| 012 | Transaction state machine | One legal set of transitions |
| 013 | Resolve DEEMED with a fenced CheckTxn | Prevents money creation on late requests |
| 014 | Declarative JSON risk rules | No expression engine in the authorisation path; can move to CEL later |
| 015 to 019 | Collect, mandates, cells, shared state, crash recovery | See `docs/DECISIONS.md` |
| 020 | Temporal behind one `Workflow` port; give-up policy | Durable timers and recovery without Temporal in the payment path |

---

## 7. What is real and what is a stand-in

| Area | Here | A real deployment would need |
|---|---|---|
| Money | Demo accounts in sample banks | Real core banking, regulatory authorisation (RBI/NPCI certification) |
| PIN | Plain demo value (`1234`) | PIN block encrypted to the bank's HSM key, never visible to PSP or switch |
| Transport security | Plain HTTP between services | mTLS, message signing, key service, certificate management |
| Admin console | One shared token, no TLS | Identity provider, roles, TLS, audit of who did what |
| PSP app | No login; history in memory | Device binding, SIM binding, account linking, persistent store |
| Back office state | Postgres when `POSTGRES_URL` is set; projection rebuilds from Kafka | Same; durable workflows via Temporal are built, with a development server |
| Risk velocity counters | In the cell's database (or in memory for one process) | Same; limits that must span cells need a different design |
| Kafka | Tested on Redpanda (Kafka protocol) | Apache Kafka/managed Kafka, schema registry |
| Scale | One cell on Docker Compose | Kubernetes, many cells, DR region, published load figures |
| Tracing and metrics | Structured logs only | OpenTelemetry tracing, consoles, alerts |

---

## 8. How we know it works

- **Unit and package tests** in every module, run with the race detector (`make race`).
- **End-to-end tests** over the whole network, in process and over real HTTP.
- **Chaos suite:** random losses and delays at both banks; money conservation is the pass condition.
- **Mutation checks** done by hand: break a safeguard on purpose and confirm a test fails. This proved the fence is essential.
- **Contract tests** against a real Postgres (`make test-pg`) and a real broker (`make test-kafka`).
- **`make smoke`:** real payment through Postgres and Kafka, visible in the console and the PSP, then everything torn down.
- **`buf lint` / `buf breaking`:** the protocol is valid and unchanged in a breaking way.

Commands: `make test`, `make race`, `make vet`, `make fmt`, `make lint`, `make breaking`, `make test-pg`, `make test-kafka`, `make smoke`, `make demo`, `make demo-down`.

---

## 9. What comes next

1. **A mandate page in the payer app, and QR codes.**
3. **Terraform** (needs a way to validate it), a **DR region**, an **open-loop load test**, and moving the audit store and risk counters behind shared implementations so a cell can run more than one replica.
5. **Agentic conversion** (A1–A6 in `ROADMAP.md`): read-only copilots first, then triage helpers with human approval, never in the authorisation path.

Open decisions: whether the platform will ever handle real funds (ADR-010); whether to add addresses to events for full-fidelity backtests.
