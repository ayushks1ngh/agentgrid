# Load: what was measured, how, and what it means

These are **measurements on a development machine**, not capacity promises. Read the caveats.

## How to reproduce
```sh
make load                                   # 8, 16, 32, 64 payers for 20s each
make load LOAD_STEPS=64,128,256 LOAD_DURATION=15s
LOAD_AUDIT_PATH= make load                  # same, with the audit ledger off
```
`make load` starts a separate Compose project (`openupi-load`, ports 28090/28091/29000, so it can run beside `make demo`) with **200 payers on bank A and 200 payees on bank B**, no risk rules, Postgres, Redpanda, one switch (one cell), two banks and the back office. `psp/cmd/loadgen` then runs a closed loop at each concurrency level: every worker sends one ₹1 push payment and waits for the answer before sending the next. Afterwards it **waits for the back office to catch up and checks that the back office counted exactly the payments the switch said succeeded, and that none is left unfinished.** A run that fails that check fails the command.

## Results (one cell, 12 logical cores, WSL2 + Docker, 7.8 GB RAM, other containers running)
Audit ledger on (the shipped configuration):

| Concurrent payers | Payments/s | p50 | p95 | p99 |
|---:|---:|---:|---:|---:|
| 8 | 110 | 72 ms | 84 ms | 92 ms |
| 16 | 189 | 83 ms | 94 ms | 114 ms |
| 32 | 334 | 94 ms | 108 ms | 119 ms |
| 64 | **484** | 128 ms | 159 ms | 173 ms |
| 128 | 470 | 259 ms | 344 ms | 391 ms |
| 256 | 398 | 633 ms | 748 ms | 796 ms |

- **One cell on this machine tops out near 485 payments per second.** Past that, adding payers only adds waiting (latency doubles when concurrency doubles) and throughput falls.
- With the audit ledger **off**, the same machine reached about 645 payments per second (128 payers: p50 194 ms). So the ledger costs roughly a quarter of peak throughput here, which is the price of "no payment without a record".
- Across about 80,000 payments in these runs: no errors, no declines, no failures, no unknown outcomes, and the back office matched every time.
- The back office ran **behind the switch**: it took 17 to 37 seconds after the last payment to finish consuming a minute or so of traffic. It is a separate consumer and cannot slow payments, but its reports lag under sustained load.

## What changed because of this measurement
The first run showed about **40 payments per second, flat from 4 to 16 payers, with latency growing in step**. That is the signature of one serialised step. Switching the audit ledger off took it to about 590, so the cause was the ledger: it appended records one at a time and flushed the disk after each. The hash chain needs records **ordered**, not individually flushed. The ledger now uses **group commit**: records are ordered and written one at a time, then one flush covers everything written so far. A payment is still acknowledged only after its own record is on disk. The result was 40 → 484 payments per second (12×) with the audit ledger on.

Safety was kept, and tested (`core/audit/group_test.go`):
- each append is flushed before it is acknowledged (checked while appends overlap on a slow disk);
- a lone append still flushes;
- if a write or a flush fails, every append waiting on it fails and **every later append is refused** until restart. (The old code could, on a failed flush, leave a line in the file that its in-memory chain did not know about.)
- Breaking either rule on purpose (acknowledge before flushing; do not break the file after a failed flush) makes tests fail.

## Open loop: where it actually breaks (`make load-open`)
The results above are closed loop: each payer waits for an answer before sending the next, so when the system slows, the offered load slows with it, and the breaking point is hidden. `make load-open` sends payments at a fixed arrival rate whatever the switch does, and times each from when it was due (a request that waits in a backlog is slow, even if the generator was late sending it). At most 5,000 are outstanding; arrivals beyond that are shed and counted. Same machine, same single cell, audit ledger on, 15 s per rate:

| Offered /s | Answered /s | p50 | p95 | p99 | Verdict |
|---:|---:|---:|---:|---:|---|
| 100 | 99.7 | 73 ms | 84 ms | 92 ms | kept up |
| 300 | 298.5 | 93 ms | 108 ms | 125 ms | kept up |
| 350 | 348.1 | 101 ms | 132 ms | 163 ms | **kept up** |
| 400 | 397.1 | 506 ms | 1,137 ms | 1,175 ms | falling behind |
| 450 | 359.9 | 3,526 ms | 5,744 ms | 5,788 ms | falling behind |
| 500 | 428.1 | 2,259 ms | 3,745 ms | 3,869 ms | falling behind |
| 700 (separate run) | 238.8 | 9,445 ms | 10,002 ms | 10,005 ms | collapse: 3,681 timeouts, 1,726 shed |

- **The honest capacity of one cell on this machine is about 350 payments per second**, not the 485 the closed loop suggested. The closed loop's peak is real throughput at saturation; the open loop's number is the rate at which users still get a normal answer.
- **Past the knee it gets worse, not just slower.** Offered 450 or 500, the system answers fewer payments per second than at 400 (360 and 428), and at 700 it answers 239: more work in flight means more contention, so throughput falls as demand rises. Steps near the knee are also noisy and depend on what ran before (the 450 step was worse than the 500 step), so read the shape, not the individual numbers.
- After every run the back office is checked against the switch's own database. Under overload requests that timed out at the client are still processed, so the check allows the back office to hold more successes than the client saw, requires every answered payment to be there, and requires nothing to be left unfinished once it has caught up (it ran 46 s behind after the 30,003-payment run).
- The generator itself is tested: arrival rate, backlog showing up as growing latency, shedding, timeouts, unique ids, and a generator that falls behind its own schedule has that lag counted. (Breaking the "time from when it was due" rule is caught.)

## Failure under load (`make load-failure`)
Hold 200 payments per second (comfortably under the knee) for 45 s, break something for 12 s, then check that everything resolves and nothing is lost or doubled. All figures are from the run in this repository's Compose setup; "the switch's own database" is the source of truth.

| Fault for 12 s | What clients saw | What the system ended with |
|---|---|---|
| Event broker (Kafka) stopped | all 9,000 paid, normal latency | 9,000 successful; back office caught up 8 s after the last payment. Payments do not depend on the broker (the outbox holds events) |
| Beneficiary bank stopped (killed and restarted) | 2,520 declined as "bank not reachable" (no money had moved), 8 deemed | 6,472 successful, 2,520 declined, 8 reversed; nothing unfinished |
| Paying bank **frozen** (an outage; it keeps its memory) | 6,919 paid, 2,073 told "pending" (deemed), p95 2.0 s | 6,927 successful, 2,067 reversed, 6 failed; nothing unfinished, and the 2,000 pending payments were cleared **5 s** after the last payment. *Before concurrent resolution (ADR-020) this was 67 s and p95 7.5 s* |
| Switch stopped (killed and restarted) | 6,337 paid, 2,663 connection errors during the outage | 6,344 successful and the 10 interrupted mid-payment resolved (4 declined, 1 failed, 5 reversed); nothing unfinished. **Before ADR-019, 11 were stranded for good.** |
| Paying bank **killed** and restarted | 6,472 paid, 2,520 failed, 8 deemed | 8 payments stuck in CAPTURED: the sample bank keeps holds in memory, so a restart forgets them and the capture can never be acknowledged. A real bank's holds are durable. **Since ADR-020 the switch gives up after `RECOVERY_GIVE_UP_AFTER` and raises a `NEEDS_ATTENTION` exception in the console** (verified live) instead of retrying in silence; it keeps retrying slowly in case a person fixes the bank |

What this shows:
- A payment that gets no answer is never guessed at. Deemed payments are resolved by asking the banks, and every one of them resolved correctly.
- The switch recovering from its own death was the real find: a failure test exposed a hole that unit and chaos tests had not, because they never killed the process that owns a payment.
- Resolution after a long outage used to be slow (the sweeper resolved 500 payments per pass, one at a time: 2,000 pending payments took about a minute). Stuck payments are now resolved concurrently (`SWITCH_RESUME_CONCURRENCY`, and a recovery workflow per payment), and the same 2,000 cleared in 5 seconds.
- Killing a sample bank is not a fair test of the switch, since the bank forgets; freezing it is. Both are kept so the difference stays visible.

## Audit chain in Postgres instead of a file
Running several switch replicas needs the audit chain in the cell's database rather than in a file on one pod (ADR-018). It was measured against the file under the same load (`LOAD_AUDIT_STORE=postgres make load`), 15 s per step:

| Audit store | 32 payers | 64 payers |
|---|---:|---:|
| File (group commit) | 307/s, p50 101 ms | 436/s, p50 141 ms |
| Postgres (batched per process) | 399/s, p50 77 ms | 505/s, p50 122 ms |

Postgres was not slower. Treat the difference as noise: file results on this machine have ranged from 436 to 484 payments per second at 64 payers across runs. What it shows is that moving the chain into the database costs nothing visible here, so the shared store is not a trade between safety and speed.

## Limits and one-statement saves (ADR-107), 2026-12-24
The version before and after ADR-107, as plain processes, one cell, open loop, 8 s per rate, `SWITCH_MAX_IN_FLIGHT=64`. **Other jobs kept this machine's 12 cores busy (load 16 to 31)**, so compare the pairs, not the numbers with the tables above. Postgres's data and the audit file were in memory here, because other jobs' disk writes were adding waits of 2 s at random. The second pair ran in the opposite order.

| Pair | Offered /s | Before | After |
|---|---:|---|---|
| 1 | 200 | 161/s, p50 944 ms | 179/s, p50 27 ms, 42 refused |
| 1 | 400 | 67/s, 1,996 timeouts, 467 failed | 121/s, no timeouts, 2,167 refused |
| 2 | 200 | 200/s, p50 37 ms | 199/s, p50 61 ms |
| 2 | 400 | 367/s, p50 972 ms | 383/s, p50 244 ms, 40 refused |

- **With storage on the shared disk the old version collapsed**: offered 200, 400 and 800 in turn (12 s each) it answered 22, 0.5 and 12 a second, and over 6,000 payments were unfinished a minute later. The new one completed 187, 170 and 151 a second, refused the rest, and had nothing unfinished one second later.
- **The gain is under overload.** Below the limit, with the database next door, the two are about equal. Fewer round trips matter most when the database is far away, which this setup does not show; a test holds the count at 6 statements.
- **A lower limit did as well or better than a higher one** (32, 64, 128 and 256 were tried) but the noise is too large to pick a best value. 64 is a starting point: about twice what 350 payments a second need at 100 ms each. **Slower banks need more**: rate wanted times seconds per payment.
- **Not proven:** the stage's goal, "offered twice its safe rate, a cell still answers its safe rate". No safe rate could be fixed on a machine this busy. Refusing is not free either, since each refused call is still written to the audit chain. Repeat on a quiet machine.

## Why latency is not lower at light load
A payment is a chain of steps, and each step's audit record must be on disk before the next step runs. About seven sequential flushes at roughly 10 ms each on this machine is most of the 70 ms. On production storage with fast fsync this shrinks. It cannot be removed without recording after the fact, which the design rejects.

## Caveats, plainly
- **Shared machine.** The switch, Postgres, Kafka, two banks, the back office and the load generator all share 12 cores, with other containers running. Numbers on separate machines will differ, probably upwards.
- **WSL2 disk.** Flush latency on WSL2 is not representative of cloud disks.
- **Closed loop.** Workers wait for each answer, so this measures capacity at a given concurrency, not behaviour under an arrival rate it cannot keep up with (open loop). An open-loop test is still to do.
- **Sample banks are fast and in memory.** A real bank takes tens to hundreds of milliseconds, so real latency would be higher, and holding concurrency up would need more connections, not different code.
- **One payment shape.** ₹1 push payments between two banks. No collect, mandate or failure injection in these runs.
- **No published target.** A target needs production-like hardware, an open-loop test and failure injection. The honest statement today is the table above.

## What it says about scale
A cell is the unit of scale (ADR-004). If one cell holds about 485 payments per second here, N cells hold roughly N times that, because cells share nothing on the payment path. The cell router lets a PSP talk to many cells through one address. Replicas inside a cell (ADR-018) add availability, not throughput that this single-machine setup could show: all of a cell's replicas share one database and one audit chain, and this machine's CPUs are already shared by every component.
