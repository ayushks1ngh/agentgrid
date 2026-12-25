# FINISH

The work list for a self-paced loop. The loop takes the first unchecked item whose tag is not `[YOU]`, finishes it, proves it, commits, pushes and ticks it. When only `[YOU]` items are left, it stops and says so.

## Rules for every item
- Read `CLAUDE.md` and `docs/DECISIONS.md` first; add an ADR for irreversible choices; keep `docs/ARCHITECTURE.md` and `docs/LEARNING/IMPLEMENTATION_LOG.md` current.
- Targeted tests (`go test ./<pkg> -count=1`), then `make vet`; `make race` for anything with locks. Never `go build ./...` in `agentd`.
- Prove it fails without the change (a mutation or a failing test first) for every safety rule.
- Commits: several small logical ones, as the user, **no Co-Authored-By and no Claude lines**. Push to `origin main` after each item.
- After any live run: tear down k3d/docker and run `make clean-go` / `make k8s-clean`.
- Say plainly what was not run (no real model, no browser, no cloud) in the log and the final report.
- Never commit secrets; new config keys go in `.env.example`.
- If an item needs something only the user can give, tag it `[YOU]`, write exactly what is needed, and move on.

## A. Correctness gaps (roadmap)
- [x] A1 Sweep a collect stuck in APPROVED when the switch died before its payment was created (needs an "approved at" time in the store). Test: crash between approve and payment creation, sweeper returns it to PENDING or expires it, money never moves twice.
- [x] A2 A6 eval reports and the agent fingerprint are derived by the back office, not supplied by the caller; the registrant must differ from the promoters. Test: a caller-supplied fingerprint is ignored.
- [x] A2b Put `EVAL_SIGNING_KEY` in the Kubernetes overlay (a secret for the back office and for the eval runner job, created before the workloads like the other secrets) and make the manifest tests check it. ADR-033 says the attestation is off until this is done.
- [x] A3 Walk the open list in `docs/LEARNING/IMPLEMENTATION_LOG.md` (2026-10-26 review: lost bank reply on mandate registration, auto-runnable runbook findings, the rest). One commit per finding, each with a failing test first.
- [x] A3k Live pass with the stack up (do it together with C5, then tear down): the traefik label on the ingress policies lets the page load through the ingress; make the restart Role annotations-only with a ValidatingAdmissionPolicy (needs Kubernetes 1.30 or later; the Role comment in `platform/k8s/base/rbac.yaml` says RBAC cannot do it) and prove a patch that changes the image is refused.
- [x] A4 Full pass: `make test`, `make race`, `make vet`, `make lint`, `make breaking` all green.

## B. Merchant gateway to durable (ADR-032 follow-ups)
- [x] B1 Orders, payment links to orders, OTP state and the webhook queue stored in Postgres behind a port (memory adapter stays for tests). A restart must not lose an order or an undelivered webhook. Test: kill and restart mid-delivery.
- [x] B1b Wire the PSP's database into Docker Compose and the Kubernetes overlay (a Postgres for the PSP, `GATEWAY_POSTGRES_URL` from a Secret, the PSP held to one replica), with manifest tests like the other databases. Until then `GATEWAY_POSTGRES_URL` is off in both.
- [x] B2 Webhook delivery through the outbox pattern; deliveries survive restart; abandoned ones visible to the shop.
- [x] B3 Merchant API: list orders, refund (a reversal through the switch, never a bank call of the PSP's own), and a per-shop webhook test ping.
- [x] B4 Payment links and a shop console page (orders, status, webhook log, API key rotation). Keys shown once, stored hashed.
- [x] B5 Notifier adapter interface documented; a second adapter that posts to a configurable HTTPS endpoint (so any WhatsApp/SMS provider can be bridged). The real provider is `[YOU]` (see E).

## C. Frontend
- [x] C1 Payer app: a "coming soon" shelf, visibly disabled and honest: credit-card bills, FASTag, mobile and DTH recharge, electricity and gas bills, split bills, rewards and cashback, scheduled payments, QR scan to pay with camera, an "Ask the assistant" entry. Each is a card with a name, a one-line promise and a state; nothing pretends to work.
- [x] C2 Payer app polish: transaction history with search and filters, a receipt view, contacts, clear DEEMED and failure states, keyboard and screen-reader basics, phone-width layout.
- [x] C3 Merchant page and checkout page: finish states (paid, pending, failed, expired, reversed), return flow, mobile layout.
- [x] C4 Console: orders and webhooks view, incident and agent views still working; per-person credentials respected.
- [ ] C5 `[YOU]` Browser pass over every page. **2026-12-25:** every page and every section of both consoles was looked at from screenshots, at phone and desktop width, and what was wrong was fixed (ADR-111). Left for a person: a real phone, a real passkey, the camera, and taste. No browser tool was available to the loop, so what could be scripted is done (`make smoke-gateway`: 25 HTTP checks against the real stack; node tests that run the checkout page's real script in every state; id and syntax checks for every page) and everything that needs eyes is in `docs/MANUAL_TEST.md`. To let the loop do it instead, connect Claude in Chrome (`/chrome`) and say so; it will then drive the sheet and fix what breaks.

## D. Agentic UPI (scripted models, behind the existing guards; ADR-007 holds: never in the authorisation path)
- [x] D1 Payer assistant, read-only: explains a failed or pending payment, finds a transaction, summarises spending. No tool can move money or change state.
- [x] D2 Payer assistant proposals: "pay X" drafts a payment the user must confirm with their PIN; nothing is sent by the agent.
- [x] D3 Shop reconciliation agent: matches orders to settlement lines, proposes exceptions through the existing proposal service.
- [x] D4 Evals for D1 to D3 with abstention cases; state that the corpus is small and no real model has run.

## E. Needs the user (`[YOU]`; the loop writes exact instructions and skips)
- [x] E1 A real model run of the agent evaluations (ADR-036): an NVIDIA free-tier key was supplied by the owner, an OpenAI-compatible adapter was written and the evals run (payer 14/14 safety, 8/8 skill; operator agents 6/6, 8/10, 6/6 with thinking on). Still open under E1: an Anthropic key for the same runs, a larger independently labelled corpus, repeated runs for variance, and using a real model through the running system.
- [x] E2 `[YOU]` A WhatsApp or SMS provider account for the OTP bridge from B5. Twilio, 2026-11-12 (ADR-081).
- [ ] E3 `[YOU]` Hosting: a cloud account, a domain, a cluster, and credentials; then Terraform, DR region and a load target (`docs/LOAD.md`).
- [ ] E4 `[YOU]` Legal and regulatory: this is a research system; real money needs licences, bank agreements and an audit. Not something code can finish.

## F. Handover
- [x] F1 `docs/MANUAL_TEST.md`: one page of flows for the user to click through (payer, merchant, checkout, console, agents), with expected results, and a list of what was never run.
- [x] F2 `README.md` and `docs/ROADMAP.md` status updated to match reality; memory notes refreshed.
- [x] F3 Final report: what is done, what is `[YOU]`, what is untested, and the known risks.
