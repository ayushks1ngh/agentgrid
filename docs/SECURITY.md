# Security

What exists today (development grade) and what does not. Decisions are in `docs/DECISIONS.md`.

## Between participants
- **Message signing** (ADR-023): Ed25519 over the wire bytes of every call and reply, per-participant allow-lists of procedures, validity windows, revocation, rotation by adding then revoking a key. Replays are bounded by a time window and neutralised by idempotency on `txnId + msgId`. `SIGN_REQUIRED` makes a service reject unsigned calls.
- **Mutual TLS** (`core/tlsx`): authenticates the connection under the signatures. Development CA from `tlscerts`.
- A reply that fails verification is a lost reply (`DEEMED`), never a failure.

## Data
- The switch never stores balances. The PIN is a demo value held in memory by the demo PSP and is never returned by an API or written to the audit ledger (a test checks the audit content).
- The audit ledger is a hash chain; the Postgres store refuses updates and deletes.
- Agents (ADR-021): read-only token accepted by the console for GET only, tool allow-lists, kill switch, audit of every call; free text typed by customers is not returned to a model.

- Agent proposals (ADR-026): a proposal token that can only submit a proposal, approval only by a named person and carried out as them, re-checked against the dispute or exception at approval, one waiting proposal per subject, a per-agent cap, an audit record written before a propose tool runs.

- Runbooks (ADR-027): a closed set of operations, a restart only of workloads the catalogue lists and only with two different approvers, every step re-validated at run time, the whole run written to the incident timeline.

- Bank onboarding (ADR-028): an adapter is data that cannot name a host or hold a secret; the sandbox must be on an operator allow-list and the credential name must start `ONBOARD_SANDBOX_`; the engine refuses redirects, oversized replies and headers that change who is spoken to; a bank's API notes are treated as untrusted text; two people approve and nothing is registered live.

- Risk rules (ADR-029): history leaves a switch only with a separate token and with addresses replaced by a keyed hash; an agent cannot publish, the back office computes the evidence itself and re-checks it at the last approval, a guard refuses a change that would have stopped too many successful payments, and the file is replaced atomically with the old version archived.

- Autonomy (ADR-030): the class that can ever be approved without a person is fixed in code and excludes money movement, restarts, risk rules and onboarding; promotion needs two people, a gate on what people decided and an evaluation of the agent's exact configuration; actions are caps-limited, recorded under `autonomy:` names, haltable by a file, and one flag demotes.

## Not done
- KMS/HSM-backed signing keys, a key registry service, automated certificate rotation.
- PIN encryption to a bank key; PSP user login.
- A vault deployment (the daemons read secrets from files with `NAME_FILE`, ADR-078, so any vault that writes files works). (Ingress TLS, default-deny egress and signing with mutual TLS in the Kubernetes overlay are done; see `platform/k8s/README.md`.)
- Console roles and an identity provider. People have their own credentials when `ADMIN_USERS_FILE` is set (ADR-031) and the Kubernetes overlay does so; the compose demo and load tools still use the shared `ADMIN_TOKEN`, where "two different people" is only a convention.
- Temporal mTLS and payload encryption.
- A written threat model. The controls checklist (`docs/SECURITY_CONTROLS.md`) and the penetration test plan (`docs/PENTEST_PLAN.md`) cover parts of one.
