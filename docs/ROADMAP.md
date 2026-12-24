# Roadmap

## Core platform
- **Phase 0, protocol:** protobuf and OpenAPI contracts, response-code catalogue, state machine ADR, txnId format with shard key.
- **Phase 1, walking skeleton:** gateway, orchestrator, vpa-mapper, routing, one PSP, two sample banks, happy-path push payment on Docker Compose with tracing.
- **Phase 2, failure handling:** holds, reversals, deemed state and CheckTxn, idempotency tests, flaky-bank profile, chaos suite.
- **Phase 3, back office:** settlement cycles, reconciliation, disputes, audit chain, admin console, Temporal workflows.
- **Phase 4, scale and platform:** collect and QR, mandates, risk rules, Kubernetes on AWS and Azure, cells, DR region, published load targets.

## Agentic conversion (starts after Phase 3 is stable)
- **A1:** read-only copilots: explain a transaction, natural-language queries over events.
- **A2:** reconciliation and dispute triage, human approves.
- **A3:** SRE and incident agent with approved runbooks.
- **A4:** onboarding and bank-adapter generation agent.
- **A5:** risk-rule authoring with backtesting on replayed events.
- **A6:** bounded autonomy (L2/L3) per capability, gated by eval results.

Prerequisites to build during Phases 0 to 3: typed idempotent APIs (MCP generated from protobuf), decision records, agent identity and OPA policy, replay environment, model gateway.

## Status (2026-10-28)
Phases 0 to 3 are built. Phase 4 is built, and the Kubernetes overlay was deployed and exercised on a real k3s 1.31 cluster (TLS ingress, mutual TLS, signed messages, network policies, backups with restore checks, an admission policy that limits what the back office may change in a restart). Terraform, a DR region and a published load target still need real cloud or production-like hardware (`docs/phases/PHASE_4.md`). The agentic conversion A1 to A6 is built and tested against scripted models. All items from the 2026-10-26 review are fixed, tested with a mutation, or decided with a recorded reason (stranded collect approvals, evaluation attestation, payment request bounds, a closed allowlist for unattended runbooks, a narrowed ingress policy, lost mandate replies, torn audit ledger writes, replayed signed requests, poison Kafka messages).

On top of the network: a **merchant gateway** in the PSP (`docs/GATEWAY.md`, ADR-032): orders idempotent on the shop's reference, checkout page and SDK, signed ordered webhooks with visible delivery and resend, refunds authorised by the shop's PIN, payment links, key rotation, an optional phone check with an HTTPS bridge for any provider, a shop console, durable orders in Postgres behind a port, and an operator summary read by the console's Shops tab (ADR-032 to 035). **Agentic features** (`docs/phases/PHASE_D.md`): a read-only payer assistant with payment drafts that only fill the form, and a shop reconciliation that raises exceptions for the existing triage agent; evaluations include cases where the right answer is to hold back.

What is not done and cannot be done from here (`docs/FINISH.md`): a browser pass over every page (`docs/MANUAL_TEST.md`), a larger independently labelled evaluation corpus and repeated runs (a real model, NVIDIA's `nemotron-3-ultra-550b-a55b`, has run the evaluations once: payer assistant safety 14/14 and skill 8/8; operator agents 6/6, 8/10 and 6/6 with thinking on, and notably worse with it off; ADR-036), a real WhatsApp or SMS provider, cloud hosting, Terraform, DR and load numbers, and the licences, bank agreements and audit that real money needs. Next: the browser pass, then a real model run with a larger independently labelled evaluation corpus.

## Next (2026-10-30)
The product plan after `FINISH.md` is `docs/BUILD.md` (phases 0 to 7: identity and the India QR, merchant toolkit, payer app, developer platform, customisation and other countries' rails, agents for small businesses, production). `docs/PRODUCT_MAP.md` shows what exists and what is planned against Razorpay, PhonePe/GPay and Stripe.
