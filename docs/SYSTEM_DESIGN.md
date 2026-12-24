# System design: how Agentgrid scales

Status: **proposed**, 2026-12-24 (ADR-104); stages 0 and 1 are built (ADR-105, ADR-107), and stage 2 in another form (ADR-109, section 3.1). `ARCHITECTURE.md` describes what runs today. This file says what stops it scaling, what it should become, and in what order.

## 1. The verdict

The switch is designed to scale and mostly does: cells that share nothing, a stateless router, the cell in every `txnId`, an outbox, and recovery that has been tested by killing things. Keep all of it.

**The PSP was the limit.** One process kept every shop's orders, keys, links, invoices and agents in memory behind one lock, and used Postgres as a save file. It could not run as two copies, so it could not survive a crash or be updated without an outage. Since ADR-109 it can: one copy leads and others take over. **What remains:** the leading copy still does all the work for its shops, so one PSP carries what one process can. More than that means more PSPs, each with its own shops.

## 2. What was found

"Run" means it was reproduced or measured on 2026-12-24 on the development machine. "Read" means it follows from the code.

### Bugs, fixed 2026-12-24 (ADR-105)

| # | What was wrong | Now |
|---|---|---|
| B1 | At 2,000 orders, across all shops together, each new order deleted the oldest settled one from Postgres, with its refunds and statement lines. | Stored orders are never deleted by the program. |
| B2 | A shop that used the same order id in test and in live got an error on the second. | Unique per mode; old databases are moved over at start. |
| B3 | After a back-office restart the transaction view started empty: its Kafka group resumes, it does not replay. | Events are kept in Postgres and the view is rebuilt from them. |
| B4 | The sample banks forgot balances, holds, mandates and agent reserves when restarted. | `BANK_JOURNAL` keeps them; production sets it. |

### Limits on scale

| # | Limit | Evidence |
|---|---|---|
| L1 | One PSP process. Two would overwrite each other's orders. **Fixed for outages (ADR-109):** a standby takes over. Not for throughput: one copy still does the work. | Read: `OrderStore`, `platform/k8s/base/psp.yaml` |
| L2 | One lock for every shop, held during the database write. While one order saves, no other shop's order moves. | Read: `save` runs under `gmu` |
| L3 | Each payment callback scans every order under that lock. With 1,000 orders: 0.01 ms. With 100,000: 27 ms. With 300,000: 47 ms. **Fixed** with an index by transaction id. The 5-second pass reads only orders with work left (ADR-109). Reports still scan every order. | Run |
| L4 | Webhooks: 16 per pass, one pass every 5 seconds, so **about 3 a second for all shops**. **Fixed (ADR-109):** up to 64 at once, 8 to one address, sent as soon as they are made. | Read: `ordersPerTick`, `RunGateway` |
| L5 | A successful payment makes 21 database round trips one after another: 1 to create it, then 5 state changes of 4 each. Production's server is in Mumbai and its database in Singapore, so each trip crosses countries. **Fixed (ADR-107):** 6 statements. | Read: `switch/pgstore` `Create`, `Save` |
| L6 | Past its knee a cell gets worse: 350/s is fine, but offered 700/s it answers 239/s. Nothing refuses work early. | Run earlier: `LOAD.md` |
| L7 | Adding a cell moves payers: the cell is `hash % number of cells`, so going from 2 to 3 moves about two thirds of them, away from their velocity counters. | Read: `cellFor` |
| L8 | The address directory (which bank an address belongs to) is an environment variable. A new address needs a restart of every cell. | Read: `SWITCH_VPAS` |
| L9 | The outbox relay sends one event, waits for Kafka, sends the next. **Fixed (ADR-107):** batches of 500. | Read: `Relay.Flush` |
| L10 | Transactions, outbox and audit records are never archived or partitioned. The back office's view holds every transaction in memory. | Read |
| L11 | There are no metrics to scale on: tracing exists, a metrics endpoint does not. **Fixed** for the switch and the PSP (ADR-107) and the back office (ADR-110). | Read |

## 3. The target

```mermaid
flowchart TB
  C[Payer apps, shops, AI agents] --> E[Edge: CDN, TLS, WAF, rate limit per key]
  E --> W[PSP web: stateless, N copies]
  W --> PDB[(PSP database, sharded by shop)]
  PDB --> K[PSP workers: webhooks, expiry, subscriptions]
  K --> H[Shops' webhook addresses]
  W --> R[Cell router: stateless, N copies]
  D[Control plane: directory, bucket map, rules, participants] -. versioned snapshots .-> R
  D -. snapshots .-> W
  D -. snapshots .-> C1
  D -. snapshots .-> C2
  R --> C1
  R --> C2
  subgraph C1 [Cell 1]
    S1[Switch x3] --> P1[(Postgres, standby in another zone)]
  end
  subgraph C2 [Cell N]
    S2[Switch x3] --> P2[(Postgres, standby in another zone)]
  end
  C1 <--> B[Banks]
  C2 <--> B
  P1 --> Q[[Kafka txn.events, 64 partitions]]
  P2 --> Q
  Q --> BO[Settlement, reconciliation, notifications: a consumer group each]
  BO --> BDB[(Back-office database)]
  Q --> L[(Object storage archive and reporting store)]
  BDB --- A[Agents: read and propose only]
```

Four rules make it scale:

1. **No request needs a particular process.** State is in a database or it does not exist.
2. **No lock is wider than one order, one payer or one shop.**
3. **The payment path calls only its own cell and the two banks.** The control plane can be down and payments continue on the last snapshot.
4. **Every queue has a limit, and work is refused before money moves, never after.**

### 3.1 PSP: a leader, standbys, and more PSPs

**Built (ADR-109).** Several copies share one database. One holds a lease and does the work; the others pass requests to it. State that lived only in memory is stored, and whatever stops money moving twice is stored *before* the money moves. The database refuses writes from a copy that has been replaced.

| | |
|---|---|
| Planned update | No request fails; some wait about a second |
| The leader dies | Requests wait until its lease runs out (6 s), then go on |
| The leader freezes and wakes | Its writes are refused and it restarts |
| More load than one process carries | Another PSP with its own id, database and address, holding other shops. Moving a shop between PSPs is not built |

**The plan before that, kept for whoever outgrows it.** It lets every copy work at once, at the price of rewriting about 280 locked sections of payment code:


- **Postgres becomes the truth.** Split the one JSON document into rows: `orders`, `attempts` (unique on `txn_id`, which removes the scan in L3), `refunds`, `webhook_deliveries`, and a table for each kind that is listed or searched. Rarely queried fields stay in JSON.
- **Locks become row locks.** `gmu` protects check-then-act sequences, such as "not cancelled, so record an attempt". Each becomes one short transaction with `SELECT ... FOR UPDATE` on that order. **The attempt is still committed before the payment is sent**, and no transaction is held open during a network call.
- **Workers claim jobs** with `FOR UPDATE SKIP LOCKED` and a lease. Webhooks keep their rule: in order for each order and address, one slow shop never delays another, and a cap per shop.
- **One binary, two roles** (`PSP_ROLE=web`, `worker` or `all`), so a laptop still runs one process.
- **Short-lived shared state** (sign-in challenges, agent nonces, one-time tokens, rate limits) goes to Postgres with an expiry. A nonce or a token must be used once *across all copies*, so this comes before the second copy, not after. Add Redis only if measurement shows these tables are hot.
- **Shard by shop, later.** Every row carries `shop_id`, and new order ids carry a bucket. A single database goes a long way; carrying the key now makes the split a data move instead of a rewrite.
- **Reports** read rollup tables and page by key. No screen scans all orders.

### 3.2 Switch cells

- **Fewer round trips.** Do the state update and the outbox insert in one SQL statement: 21 trips become 6. Same atomicity, no change to the state machine. This is the cheapest speed-up in the system.
- **Database beside the switch**, in the same region, with a synchronous standby in another zone.
- **Admission control.** A cap on payments in flight per replica, and a cap per bank. Over the first, refuse before the transaction is created, with a "busy, retry" answer; no record means nothing to resolve. Over a bank's cap, or when a bank keeps failing, decline before the debit. Built (ADR-107). **Nothing after the debit is ever shed.** A lost reply is still DEEMED.
- **Buckets, not modulo.** Hash payers into 4,096 fixed buckets and keep a versioned map of bucket to cell. Adding a cell moves chosen buckets only. Old transactions still route by the cell in their id. Before a bucket moves, its velocity counters are copied and new payments for it pause briefly, so nobody gets a fresh limit by moving.
- **Audit in Postgres** (`AUDIT_STORE=postgres`, already built, ADR-018), so a cell can have three replicas. The chain is one row lock per cell. If that becomes the limit, more cells is the answer before a more complex chain.
- **Partition by month** for transactions, outbox and audit. Closed months go to object storage with the chain's checkpoints, then the partition is dropped.

### 3.3 Control plane

One small service owns the address directory, the bucket map, participants and risk rules. It publishes numbered snapshots and changes; cells and PSPs keep a local copy. A cell with a stale copy keeps working. An address that changes bank needs care: the old bank must refuse credits to a closed account, which the existing "is the payee valid" step already checks.

### 3.4 Events and back office

- Create topics on purpose with 64 partitions, keyed by `txnId`. Order matters only within one transaction.
- The relay publishes a batch together, then marks what was acknowledged. Consumers already tolerate repeats.
- The transaction view moves to Postgres, updated only by a higher `seq`. Its events are already there (ADR-105); reading the view from there too lets several copies share the work and frees the memory.
- Heavy reporting reads its own store, never a cell's database.

### 3.5 Availability

| Failure | What happens |
|---|---|
| A process dies | Others serve; stuck payments resume through the existing fenced recovery (ADR-019) |
| A zone is lost | The standby is promoted; replicas run in the other zones. No committed payment is lost |
| One cell is lost | Only its payers are affected; others are untouched |
| The region is lost | A second region is promoted by a person. Replication across regions lags, so the last moments are **reconciled with the banks, not assumed** |
| Kafka is down | Payments continue; the outbox holds events (tested) |
| Control plane is down | Payments continue on the last snapshot |

Two regions both taking payments for the same payer is rejected: it would need agreement between regions on every payment, or risk spending a limit twice.

### 3.6 Where data lives

India's central bank requires payment system data to be stored in India (its 2018 direction on storage of payment system data). Production's database is in Singapore. That is fine for a sandbox. Before real money, the databases, backups and event archive must be in an Indian region; confirm the details with the lawyer in BUILD P7.4. It also removes the distance in L5.

## 4. How big

Capacity is a sum, not a promise. One cell on the development machine safely answers about 350 payments a second (`LOAD.md`). Plan for half of that, so a lost replica or a spike fits:

> cells = peak payments per second / (safe rate per cell x 0.5)

| Peak payments/s | Cells at 175/s each |
|---:|---:|
| 100 | 1 |
| 1,000 | 6 |
| 10,000 | 58 |

These use a laptop's number and in-memory banks. Replace 350 with a figure from real hardware before buying anything; the round-trip work in 3.2 should raise it.

## 5. The order to do it in

Each stage is useful alone, and the next starts on a trigger, not a date.

| Stage | What | Done when | Start when |
|---|---|---|---|
| **0. Stop losing data** | B1 to B4 and the DR runbook: **done**. Left: deploy it, and the first production backup and drill | 5,000 orders survive a restart; a bank restart keeps its balances | Now |
| **1. Cheap speed and sight** | **Built (ADR-107)**; the goal still needs a run on a quiet machine (`docs/LOAD.md`). One-statement state change; batched relay; admission control; metrics for rate, errors, latency, queue age, lock and pool waits | Offered twice its safe rate, a cell still answers its safe rate | Now |
| **2. A PSP that survives** | **Built (ADR-109):** a leader and standbys, all state stored, webhooks apart | Killing a PSP mid-payment loses nothing; one slow shop delays nobody: both tested | Done |
| **3. Highly available, in India** | Managed Postgres with a standby in an Indian region; managed Kafka; Kubernetes across zones, using the manifests already here | A zone can be switched off during a load test | Before the first real-money shop |
| **4. Many cells** | Control plane, bucket map, moving buckets, partitions and archive | A cell is added under load and no limit is bypassed | A cell passes 50% of its safe rate at peak |
| **5. Second region, PSP shards** | Standby region with practised failover; shops split over databases | Failover drill meets its target, and reconciliation accounts for every payment | Contracts or volume require it |

**A second server now buys availability**, since the PSP can use it. It does not buy PSP throughput.

### Moving the PSP to rows, if it is ever needed

1. Add the tables and write to both the document and the rows.
2. Copy old orders across; compare the two nightly until they agree.
3. Read from the rows; keep writing both.
4. Replace the lock, one operation at a time, payments last. The current tests run against both stores.
5. Run two copies, then stop writing documents.

Steps 1 to 4 can be rolled back by a setting. From step 5, going back means returning to one copy first.

## 6. Considered and not chosen

- **Split the PSP into many microservices.** Its problem is shared memory, not its size. Two roles from one binary fix that without network calls between parts of one order.
- **A distributed SQL database everywhere.** It would hide sharding, but adds consensus latency to each of a payment's writes and ties the core to one product. Cells already divide the work.
- **Redis as the source of truth for orders or limits.** Losing a few seconds of writes in a failover is acceptable for a cache, not for a payment attempt.
- **Kafka in the payment path.** Payments survive a Kafka outage today; that is worth keeping.
- **Kubernetes first.** See stage 3.

## 7. How it is proved

- Every invariant in `CLAUDE.md` has a test that runs with **two** PSP copies and three switch replicas against one database: idempotency, attempt before payment, hold before credit, DEEMED on silence.
- `make load-open` and `make load-failure` run on production-like hardware, through the PSP's order path as well as the switch.
- Failure tests are repeated for each stage's "done when", and `LOAD.md` records the result.
