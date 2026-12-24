# Testing strategy

How this project is tested, why, and what is not covered. It describes what is done, not what is hoped for. Every command below exists in the `Makefile`.

## The layers

| Layer | What it proves | Where | Command |
|---|---|---|---|
| **Unit** | One package behaves; invariants of the pure core (the state machine, id format, hash chain, rules engine) | next to the code | `make test`, `make race` |
| **Contract suites** | Two implementations of one port behave identically | `switch/storetest`, `switch/collect/storetest`, `switch/mandate/storetest`, `core/workflow/enginetest` | with the layers below |
| **End to end, in process** | Real switch logic against real sample banks: money, holds, idempotency, recovery | `tests/e2e` | `make race` |
| **Chaos** | With random lost requests, lost replies and late requests at both banks, money is conserved and every payment ends final | `tests/e2e/chaos_test.go` | `make race` |
| **Real dependencies** | The adapters work on the real thing, not a fake | Postgres stores and the two-replica test; the Kafka adapter; the Temporal adapter | `make test-pg`, `make test-kafka`, `make test-temporal` |
| **Manifest policy** | The Kubernetes manifests keep the properties the system depends on | `platform/k8s/policy_test.go` | `make k8s-check` |
| **Whole stack** | The assembled system works from a payer's click to the console | Compose | `make smoke` |
| **Live scenarios** | Behaviours that need real processes: restarts, a bank frozen or killed, a switch killed mid-payment, a Temporal server restarted | Compose, a throwaway k3d cluster | `make load-failure`, `make demo-temporal`, `make k8s-up` |
| **Load** | Capacity and how the system fails past it | `psp/cmd/loadgen` | `make load` (closed loop), `make load-open` (open loop), `make load-failure` |
| **Protocol** | The contract is valid and not broken for existing participants | `api/` | `make lint`, `make breaking` |

`make test` and `make race` run every module (`MODULES` in the Makefile; a new module must be added there, which was once forgotten and meant a whole module's tests never ran).

## Principles

**1. A test you have not seen fail is not yet a test.** Every safeguard that protects money, ordering or safety has been *broken on purpose*, and a test must fail. This is called mutation checking and is done by hand (change the code, run the suite, restore). It has repeatedly found that a green result meant nothing: a rate-limit test passed with its lock removed until it was rewritten to release all attempts at the same instant; a load-measurement test passed with its key rule broken because the fake put the queueing where both ways of timing agree; a manifest test never saw an edit because the YAML was written in a different style. Tests that pass on the first run are treated with suspicion.

**2. Concurrency tests assert that the race happened.** A test of "taking over a payment that is still running" first took over only 8 of 40 times and always the same way; it now counts takeovers and fails if too few happened (it takes over a running payment in about two thirds of 80 rounds, with every kind of ending). A race test that never races proves nothing.

**3. Test the failure, not only the success.** The interesting cases are the lost reply, the late request, the process that dies between two steps, the dependency that is down at start-up, the bank that forgets. Fault profiles live in the sample bank for this purpose. Killing the process that *owns* a payment was the one failure the chaos suite did not do, and it found a real hole (ADR-019).

**4. Check against the source of truth.** After load and failure runs the result is compared with the switch's own database, not only with what the client saw: the client may have timed out on a payment that still went through, and the back office reads events behind the switch.

**5. Time is injected, or it is the real clock, never a hard-coded date.** Services take a clock, so tests move time. Code that uses the real clock is tested with times relative to now: a test that compared a fixed 2026 timestamp with the real clock failed the day the clock passed it.

**6. One contract, every implementation.** Where there are two implementations of a port (memory and Postgres stores, in-process and Temporal engine) the same suite runs against both, so they cannot drift. A suite takes its timing as a parameter when engines cannot meet the same time scale (Temporal's timers have about a second of granularity, so it is run with a slower retry policy and checks the same behaviour).

**7. Measure before believing.** A closed-loop load test said one cell reached 485 payments per second; the open-loop test said users stop getting a normal answer at about 350, and that throughput *falls* past 400. The first run of the closed loop showed a flat 40 per second that exposed a serialised audit flush. `docs/LOAD.md` states the numbers, how they were produced and every caveat.

**8. Recorded history guards live executions.** Temporal workflows replay history against the code. Golden histories recorded from a real server (`adapters/temporal/testdata`) are replayed offline in the normal suite, so a change that would break an execution already in flight fails a test (changing the sequence of steps is caught; shown by mutation).

**9. Prove it on the real platform at least once.** The Kubernetes manifests were not trusted from their tests: they were deployed to a throwaway cluster, which found that pods were killed after exactly 60 seconds while waiting for a database (a liveness probe shorter than the service's own start-up wait). That became a policy test.

**10. Do not touch what is not yours.** Live tests that need a cluster use one created for the purpose, without switching the user's kube context, and delete it afterwards.

## What each real-dependency suite needs

- `make test-pg` starts a throwaway Postgres: the switch and back-office stores against the shared contracts, the shared audit chain and risk counters across two replicas, and the two-replica end-to-end test.
- `make test-kafka` starts Redpanda: ordering per key, retry instead of skip, consumer-group resume.
- `make test-temporal` starts the pinned Temporal dev server: the engine contract, timers and recovery loops surviving a worker restart, the engine factory.

Each skips cleanly when its environment variable is not set, so a plain `go test` passes without Docker.

## What is not covered

- **Real banks, real money, real NPCI.** Everything runs against sample banks.
- **mTLS, signing, HSM, payload encryption.** Not built, so not tested.
- **A hard kill or node loss of a switch under load.** Only graceful pod deletion and a container stop were tried.
- **Temporal at scale or with a real cluster.** One development node.
- **Disaster recovery.** Not built.
- **Browsers.** The pages are exercised through their APIs; no browser automation exists.
- **Production-like load.** One shared machine; no published target (`docs/LOAD.md`).
- **Fuzzing and property-based testing** beyond the state-machine and chain invariants.
