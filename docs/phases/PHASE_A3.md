# Phase A3: SRE and incident agent with approved runbooks

Roadmap scope: "SRE and incident agent with approved runbooks". ADR-027 decides the shape: deterministic detection, reviewed runbooks with a closed set of steps, an agent that can only suggest one, and people (two, for anything that restarts) who approve.

## What was built
- **`backoffice/incident`:** incident model and stores (memory, Postgres, one open per kind and subject), the monitor (thresholds, hysteresis), the service (timeline notes, escalation).
- **`core/runbook`:** the catalogue loader and validator, the six operations, the executor. Dev catalogue: `platform/config/runbooks.json` (deemed backlog, exception spike, dead notifications, a page-on-call runbook for any service, and two-approval restarts of the cell router and each switch).
- **`backoffice/ops`:** the collector (measurements), the HTTP prober, the runner that carries out a runbook for an incident and writes what happened on its timeline, a `kubectl` restarter, and the monitor loop. `backofficed` turns it on with `MONITOR_INTERVAL`, `RUNBOOKS_PATH`, `HEALTH_URLS` (and `RESTART_KUBECTL_NAMESPACE` for restarts).
- **Proposals extended:** subject `incident`, action `RUN_RUNBOOK`, `Required` and `Approvals`, versioned writes (Postgres migration 003 adds those columns and the incident table).
- **Console:** `GET /api/incidents`, `/api/incidents/{id}`, `/api/runbooks` (read only); an **Incidents** tab (with the catalogue) and the Proposals tab showing "approved by 1 of 2 people".
- **Agent:** read tools `list_incidents`, `get_incident`, `list_runbooks` (with an incident id, only the runbooks that fit), the propose tool `propose_runbook`, and the triage worker generalised to incidents with its own instruction (`AGENT_SRE_TOKEN` runs it as the `sre-1` agent).

## Tested
- **Catalogue:** 21 refused shapes (each now checked to fail for the right reason after a first draft of the test passed for the wrong one: its example ids were invalid), every problem reported, ten mutations of the validator caught; the operation set is pinned.
- **Executor:** order, stop at first failure, a verify that finds the problem still there stops before escalation, a hand-built runbook cannot run a step the catalogue forbids, a cancelled context runs nothing.
- **Incidents:** thresholds, one incident per problem with current numbers, resolve only after the signal stays clear (and a flap restarts the count), a recurrence is a new incident.
- **Proposals:** runbook proposals need an open incident and a runbook that fits its kind and subject; two-person approval (one cannot approve twice, the run happens once with both names); one refusal stops it; a failed run is FAILED and reported; a resolved incident makes it stale; a tightened catalogue applies to old proposals; a removed runbook cannot run; 20 rounds of 10 simultaneous approvers give exactly two approvals and one run; the store refuses a write from an old read. Mutations each caught.
- **Ops:** the collector's DEEMED cut-off; the prober (healthy, 503, unreachable); `kubectl` only runs the two rollout commands on a plain name; the runner's timeline; a restart that is unconfigured or failing stops the run with the reason; the loop.
- **Postgres:** incidents (one open per kind and subject by index) and the proposal fields, including a stale approver losing.
- **Console:** proposal token, read token and admin token cross-use; two-person approval through HTTP; a failing run is a 502.
- **Agent:** propose tool takes the agent from the call, refuses forged fields, runbook listing shows only what fits; the worker's incident mode and instruction.
- **End to end (`tests/e2e/sre_test.go`):** a failing health check opens an incident; the scripted SRE agent reads it, lists the fitting runbooks, suggests the right one, and its other suggestion (a runbook for another bank) and its call to a tool that runs runbooks are refused and audited; nothing runs until two different people approve through the console; the agent's tokens cannot approve; the runbook restarts the workload, verifies it, and the timeline names both approvers; the monitor then resolves the incident.
- **Live, Compose:** stopped a bank; the monitor opened `SERVICE_DOWN bank-b` within 45 s; the back office refused a restart runbook for another service; a person approved the page-on-call runbook and the incident was escalated with a full timeline; the bank came back and the incident resolved. **Live, a throwaway k3d cluster:** the `kubectl` restarter replaced a real deployment's pod and waited for the rollout, and refused a missing deployment (`OPENUPI_TEST_KUBE_CONTEXT=... go test ./backoffice/ops`).

## Not tested, said plainly
- **No model, again.** The SRE prompt and the model's choices were never exercised.
- **Restarts from inside the cluster** are now covered by Phase 4 slice 18.

## Left out
- Paging or chat integration, rolling back risk rules, learned thresholds, an incident acknowledge/assign workflow, Kubernetes manifests for `agentd`.
