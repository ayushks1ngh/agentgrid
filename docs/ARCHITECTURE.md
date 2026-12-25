# Architecture

What runs today. For what limits its scale and the proposed target, see `SYSTEM_DESIGN.md` (ADR-104, proposed).

## Roles
Customer app (TPAP) → PSP bank → **switch (NPCI role)** → remitter bank / beneficiary bank. Banks own balances; the switch orchestrates debit and credit and settles net positions.

## Switch core services
switch-gateway, txn-orchestrator, vpa-mapper, routing-service, risk-limits, key-service, participant-registry, settlement-engine, reconciliation, dispute-service, notification-hub, audit-ledger.

**Limits and metrics (ADR-107).** Each switch process caps payments in progress and refuses more before recording anything; a bank that is overloaded or silent gets no new payments, and recovery ignores both limits. A state change and its event are one SQL statement, and the relay sends events in batches. `METRICS_ADDR` gives the switch and the PSP a private port with Prometheus metrics (`core/metrics`).

**Idle (ADR-111).** The switch's background loops share one pace (`core/idle`): often while things happen, every `SWITCH_IDLE_INTERVAL` once nothing has for three minutes, and at once after the next write.

## PSP layer
psp-gateway, device-binding, vpa-service, account-linking, psp-txn-service.

### Several copies (ADR-109)
With `PSP_HA=true`, copies of one PSP share the gateway's database. `psp/ha` elects one leader through a lease; the others pass requests to it and take over when it stops or dies. The database refuses writes from a replaced leader. What stops money moving twice is stored before the payment is sent (`psp/app/state.go`), and an unfinished payment is asked about at the switch, never sent again. One copy does the work, so more throughput means more PSPs, each with its own shops.

### Merchant gateway (ADR-032)
The PSP also serves shops, as a Razorpay-style replacement with no gateway fee: a shop's server creates an **order** with its API key (`POST /gw/v1/orders`, idempotent on the shop's `orderId`, `409 ORDER_AMOUNT_MISMATCH` if the amount differs), the customer pays on `/checkout/{id}` (optionally after a phone OTP), and the shop learns the result from an HMAC-signed webhook or `GET /gw/v1/orders/{id}`. `/sdk/pay.js` opens checkout in a frame. An order is PAID only when the switch says its payment is SUCCESS; a payment in doubt keeps the order PROCESSING and it never expires while in doubt. Orders, queued webhooks, issued keys and links are kept in Postgres when `GATEWAY_POSTGRES_URL` is set (`psp/pgorders`); without it they are in memory.

### Services (ADR-037)
The PSP serves `/services`: demo billers (bills, recharge, card bills, FASTag) paid through the ordinary payment path, scheduled payments as single-use mandates the payer approved with a PIN (no PIN stored), and PSP-side reward points derived from successful payments. Billers are accounts at bank-b; no switch or bank code changed.

### Payer assistant (ADR-034)
The payer app has a read-only helper that answers questions about the signed-in customer's own payments and prepares payment drafts. It reuses the agent runtime and model port with four tools fixed to one customer; a draft only fills the payment form, and the customer's own PIN and the ordinary payment path are the only way money moves. The built-in rule planner answers by default; `ASSISTANT_MODEL=llm` puts any OpenAI-compatible model behind the same tools (`adapters/openai`, ADR-036).

### Sign-in and accounts (ADR-039 to ADR-046)
`psp/authn` gates the shop console. The landing page is `/`, the payer app is `/app`, and `/console` sits behind `/login`. Sign-in is a password plus an authenticator code, with server-side sessions. Google sign-in replaces only the password step (ADR-040), and a passkey can be the second factor (ADR-042). Each sign-in is written to an audit log the account and the operators can read (ADR-043). Accounts and sessions are in Postgres behind the `authn.Store` port (`psp/pgauth`, ADR-044), so several PSP replicas work. Email verification and password reset go through a `Mailer` port with a log adapter and an SMTP adapter, and a reset still needs the second factor (ADR-045). A shop has a team with five roles (owner, admin, finance, support, developer), invites, and a role check on every change (ADR-046). Sign-up without a shop id and key makes a new sandbox shop, stored in the gateway's store and limited to test mode until activation (ADR-096). Every page is dark only, `/dashboard` redirects to `/console`, the app's home page sends people to the website when `SITE_URL` is set, and the website and the app share one cookie notice (ADR-097). The console's top bar holds Ask AI (a side panel over the read-only assistant), a notifications bell (`GET /gw/v1/notifications`) and an account menu; a Profile page and the password-change and sign-out-other-browsers routes give each person their own settings (ADR-098). Agents built on other stacks pay in the formats they already speak: AP2 cart and payment mandates, an x402 v2 facilitator on network `upi:in`, and ACP checkout sessions over a shop's catalogue. Each adapter turns into an ordinary reserve payment or a one-time token, so the payer's bank still checks every one (ADR-099). Production data has its own encrypted backups and a restore drill, with the recovery plan in `docs/RUNBOOK_DR.md` (ADR-100). A sandbox shop goes live when an operator approves the business details and settlement account it sends from the console's Go live page (ADR-101). Shops keep saved vendors and recurring bills that become ordinary bills a week ahead, and the forecast runs an entered or bank-given balance forward (ADR-102).

### Merchant toolkit (ADR-047 to ADR-055)
On top of orders, the gateway has: two-person approval for refunds above a shop's limit (ADR-047); test mode with its own keys, orders and webhooks, and a switch simulated inside the PSP (`psp/app/sandbox.go`, ADR-048); customers and a product catalogue with Indian tax fields (ADR-049); GST invoices with a gapless series, a hosted page and a PDF (ADR-050); subscriptions on UPI Autopay mandates (ADR-051); statements of what was paid, refunded and is still in doubt (ADR-052); marketplace splits as onward payments by the shop, so the switch still never holds a balance (ADR-053); the shop's view of disputes, where it adds evidence and the operator decides (ADR-054); and the API contract: an event catalogue, dated versions and restricted keys with scopes (ADR-055).

### Payer app (ADR-056 to ADR-059)
The payer app is an installable PWA that caches only its shell (ADR-056), with contacts, requests, bill splitting, insights, reminders and shops' offers (ADR-057). A payer's address can be locked to a phone, after which every approval needs that phone; the PIN is still never stored (ADR-058). Small payments without a PIN ("Lite", ADR-059): up to ₹500 each from a balance of up to ₹2,000 that the payer's bank holds as a second account and limits itself (₹4,000 a day); the switch only forwards, and the PSP allows Lite only on an address locked to a phone.

### Developer platform (ADR-060 to ADR-065)
One OpenAPI description is checked against the routes and served at `/docs` with a test-key explorer (ADR-060). Server SDKs for Node, Python, Go and Java live in `sdk/` and share one conformance file (`sdk/conformance`, ADR-061). A CLI (`sdk/go/cmd/agentgrid`) forwards a test-only webhook stream to localhost (ADR-062). Each key has a request log, and there is a public `/status` page and a changelog (ADR-063). Checkout can be embedded as a modal, inline, or a drop-in button (ADR-065).

### Customising (ADR-066 to ADR-071)
A shop can set its own brand, receipt note and custom domain; the code verifies ownership and routes by host, and does not issue certificates (ADR-066). Strings come from a catalogue (`psp/app/web/i18n.js`), with checkout in English and Hindi (ADR-067). Orders carry their currency (ADR-068). Money moves through a `Rail` port (`psp/app/rail.go`): UPI sits behind it, and a SEPA Instant sandbox pays euros in test mode only (ADR-069). Shop rules ("when this happens to an order, then do that") tag, hold, notify or propose a refund; no rule declines a payment or moves money (ADR-070). Third-party apps connect with OAuth and PKCE, get their own webhooks, and are listed only after the operator approves (ADR-071).

### Agents for shops (ADR-072 to ADR-077)
Every one of these is read-only tools fixed to one shop or one order, plus proposals a person approves; none is in the authorisation path (ADR-007). The owner assistant answers questions about the shop's books (`psp/app/owner_assistant.go`, ADR-072). A daily summary and follow-ups are drafted for a person to send (ADR-073). An invoice can be drafted from a pasted message (ADR-074). Dispute replies are drafted from the shop's records, and rules are suggested with their backtest (ADR-075). A support agent answers customers from the order's real state (`psp/app/support_agent.go`, ADR-076). A merchant MCP server lets a shop's own AI tools read with scopes and propose changes (`psp/app/merchant_mcp.go`, ADR-077). All of them use the built-in rules unless `ASSISTANT_MODEL=llm` is set.

### Agents that pay (ADR-087 to ADR-091)
An AI agent spends only from a **reserve** its payer blocked at their own bank with their UPI PIN, in the manner of UPI Reserve Pay.
- **The bank checks every payment** (`bank/ledger/reserve.go`): the agent, the payee, the per-payment cap, the expiry and what is left. The switch forwards reserve requests like Lite (`switch/lite/reserve.go`) and records the agent on the transaction and its events (`txn.agent_id`, `TxnEvent.agent_id`).
- **Agents at the PSP** (`psp/app/agents.go`) register by Ed25519 key, published at `/.well-known/agent-keys`, and sign each request with a time and a nonce. Payments use `/agent/v1/pay`.
- **When a person must decide:** a purchase over the cap or to a payee not allowed waits for the payer's PIN (`agents_more.go`).
- **One-time tokens and evidence:** one-time tokens pay one payee and one amount, and consent and every signed request are sealed as evidence.
- **Selling to agents** (`agents_sell.go`):
  - one-call agent checkout of a shop's order;
  - pay-per-call over HTTP 402, with sealed receipts an API checks (`/x402/verify`);
  - chat and voice sessions for shops (`/gw/v1/sessions`).
- **MCP for agents and the operator view:** MCP clients connect at `/agent/mcp` with a one-time access token; the paying tools act only under the bank-held mandate (`tools.RegisterUnderMandate`, ADR-091). The console shows and filters agent payments (ADR-093).
- **What agents read:** the rules are at `agentgrid.site/agentgrid.md`.

### A shop's books (ADR-092)
- **Bills:** an agent or a person adds bills; only an owner or finance person pays one, with the shop's PIN.
- **Forecast:** 14 days of expected money in and out, with flags for unusual takings, refunds, failures, or bills larger than income.
- **Reminders and logs:** overdue-invoice reminders rise in tone with lateness, and the agent log exports with personal details removed (`psp/app/gateway_books.go`).

### Pages and brand (ADR-079, ADR-084, ADR-090)
- **Static and embedded:** the pages are plain HTML with no build step, embedded in each binary. `core/static` serves them gzipped, with an ETag, so an unchanged file is not sent again.
- **One tokens file:** every page links `tokens.css`, the one place a colour, radius, shadow or font is set, in Astryx-style names. It now carries the landing page's look: near-black, a mint accent, Geist and Geist Mono, all self-hosted.
- **Brand and flow:** the product is **Agentgrid** throughout, with one logo and favicon. Sign-in (password and authenticator code, a passkey alone, or Google) leads to the console. On the first sign-in, a popup asks a few questions (ADR-085, ADR-086).

### Secrets and settings (ADR-078)
Any secret can come from a file named by `NAME_FILE` instead of the environment (`core/secretenv`), which is how vaults and Kubernetes secret volumes deliver them. Apps' webhook addresses are refused when they point at private networks. The controls and the penetration test plan are in `docs/SECURITY_CONTROLS.md` and `docs/PENTEST_PLAN.md`. On a developer's machine, owner credentials (Google client, SMTP, model key) live in the git-ignored `credentials/.env`, which the Makefile passes to Compose; an empty value keeps that feature off.

### Example deployment (ADR-095)
Nothing is hosted since 2026-12-25 (ADR-108). `deploy/aws` keeps the setup that ran, for anyone to reuse with their own accounts.
- **One server:** a `t4g.small` in AWS Mumbai runs the Compose stack with a production override (`platform/compose/docker-compose.prod.yml`), created by Terraform (`deploy/aws/terraform`).
- **Cloudflare Tunnel** carries `app.` (the PSP) and `wa.` (the WhatsApp webhook) on your domain. `ops.` (the console) is routed only once Cloudflare Access guards it. No web port is open.
- **Neon** (Singapore) holds the data, and **Vercel** serves the landing page.
- **Deploys:** `make deploy` cross-compiles each service for ARM on the deploy machine and ships it over SSH.
- **Settings and secrets:** settings are in `deploy/aws/prod.env`, secrets in `credentials/`. See `deploy/aws/README.md`.

## Sample bank (one image, many configs)
bank-upi-adapter, core-banking (double-entry ledger with holds), upi-pin-service (SoftHSM). A "flaky bank" profile injects timeouts and duplicate callbacks.

## Push payment flow
1. App → PSP: pay intent + encrypted PIN block
2. PSP → switch: ReqPay (signed)
3. Switch: resolve VPA, risk and limits, route
4. Switch → beneficiary bank: ReqValAdd
5. Switch → remitter bank: ReqDebit (hold)
6. Switch → beneficiary bank: ReqCredit
7. Remitter captures hold; switch → PSP: RespPay; PSP → app status push
On credit failure or timeout: ReqReversal to the remitter, or mark DEEMED and resolve with CheckTxn / T+1 reconciliation.

## Transaction states
INITIATED → VALIDATED → DEBIT_HELD → CREDIT_SENT → CAPTURED → SUCCESS
Branches:
- INITIATED → DECLINED (risk, limits or VPA check fails)
- VALIDATED → FAILED (bank rejects the debit)
- VALIDATED, DEBIT_HELD or CREDIT_SENT → DEEMED (a bank leg times out, or the process running the payment died: ADR-019)
- CREDIT_SENT → REVERSAL_PENDING (credit fails)
- DEEMED → CAPTURED, REVERSAL_PENDING or FAILED, by CheckTxn outcome
- REVERSAL_PENDING → REVERSING → REVERSED

Terminal: SUCCESS, DECLINED, FAILED, REVERSED. The table is `core/txnstate` (ADR-012). The id format is `core/txnid` (ADR-011).

## Current state of the code
`switchd` is one process holding gateway, orchestrator, vpa-mapper, routing and risk-limits as separate packages behind ports (ADR-003). `bankd` is one binary for every sample bank, with a failure profile (`healthy`, `slow`, `lossy`, `rejecting`). Postgres storage and a Kafka event bus adapter (`adapters/kafka`) sit behind the same ports; Temporal arrives the same way. `backofficed` follows the events on Kafka and runs settlement, reconciliation, disputes, notifications and the admin console (Phase 3). The back office keeps cycles, exceptions and disputes in Postgres (`backoffice/pgstore`) when `POSTGRES_URL` is set. Risk-limits can run from a versioned rule file with hot reload and backtesting (`switch/risk`, ADR-014). `pspd` serves the payer app, the merchant gateway, the shop console and sign-in, and receives the switch's callbacks. Long-running work (dispute SLA timers, recovery of stuck payments, periodic jobs) runs behind the `Workflow` port (`core/workflow`): in-process by default, or in Temporal (`adapters/temporal`, ADR-020), never in the payment path; payments nobody can resolve are reported on `txn.attention` and shown as `NEEDS_ATTENTION` exceptions. Cells sit behind a stateless router that reads the cell from the transaction id (ADR-017), and a cell's switch can run several replicas because its audit chain, risk counters and outbox lock are in the cell's database (ADR-018), and the Kubernetes manifests are in `platform/k8s`. Collect requests (ADR-015) and mandates (ADR-016) sit in front of the payment saga as their own small state machines (`switch/collect`, `switch/mandate`); for mandates the payer's bank holds and enforces the authorisation. The agent plane has started (ADR-021): `agentd` serves read-only tools over MCP with agent identity, an allow-list policy, a kill switch and an audit log, reading the back office through a read-only token; it can also answer a question through a model gateway port (`agent/model`, the Claude adapter in `adapters/anthropic`, ADR-022) using only those tools, and has no access to the switch. Agents can also record suggestions (`backoffice/proposal`, ADR-026): a triage worker proposes rulings on disputes and advice on exceptions, and nothing happens until a named person approves in the console. A monitor opens incidents from measurements (`backoffice/incident`, `backoffice/ops`), reviewed runbooks (`core/runbook`) list the only procedures that can be run, and an SRE agent may suggest one for a person (two, where it restarts something) to approve (ADR-027). A new bank is onboarded by a conformance suite (`bank/conformance`): an agent may draft a declarative adapter spec (`bank/httpbank`) from the bank's API notes, the back office runs the suite against the sandbox, and two people approve a spec that passes, which exports a package for the deployment pipeline (ADR-028). Risk rules are drafted by an agent, tested by the back office on the switches' pseudonymised history (`switch/replay`, `backoffice/riskreview`) under a code-enforced guard, and published as the next version of the rules file after two people approve (ADR-029). Three narrow capabilities (advice on exceptions, the rejection of small disputes the rules agree with, and runbooks marked auto-runnable) can earn the right to approve their own proposals from a record people agreed with and an evaluation of the agent's exact configuration, under hard caps and with immediate demotion (ADR-030, `backoffice/autonomy`, `agent/eval`). Every call between participants is signed (Ed25519 over the wire bytes, ADR-023, `core/sign`) and can run over mutual TLS (`core/tlsx`); the cell router forwards bytes untouched so signatures survive it. Calls are traced end to end with W3C `traceparent` and OTLP export (`core/trace`, ADR-024); the trace crosses Kafka too (the `traceparent` is stored with each outbox row and continued by the back office's consumers). The payer app can show a payee QR code and fill the pay form from a scanned `upi://pay` link (`core/upiqr`, ADR-025). On Kubernetes, egress is denied by default, the entry points sit behind a TLS ingress, and every database is backed up and restore-checked (`platform/k8s/README.md`). Signing and mutual TLS are on in the Kubernetes overlay, runbook restarts run in the cluster through a Role limited to the restartable workloads, and `agentd` runs as its own pod that can reach only the console. CI (`.github/workflows/ci.yml`) runs the format check, `make vet`, `make test`, `make sdk-test`, `buf lint` and `buf breaking` on every push to `main` and on pull requests. Production runs on one AWS server with Terraform (ADR-095). Not built yet: a DR region, a published load target, Kubernetes in the cloud.

## Rules
- Idempotent on `txnId + msgId` at switch, PSP and bank.
- Outbox + saga; no distributed transactions; each service owns its data.
- The switch never stores balances.
- Edge: signed REST/JSON over mTLS. Internal: gRPC. Events: Kafka (`txn.events`, `txn.deemed`, `settlement.cycle`, `notify.webhook`).

## Compatibility boundary
NPCI's full spec and Common Library are available only to certified participants, and operating a real payment system needs RBI authorisation. This design is UPI-shaped with open schemas.

Full interactive diagrams: https://claude.ai/artifact/7eaocUEDeKsMStwajEuzfp

## Planes (revised)
- **Transaction plane:** switch-gateway, txn-orchestrator, vpa-mapper, routing-service, risk-limits. Low latency, scaled per cell.
- **Control plane:** participant-registry, key-service, rules and config, feature flags. Strongly consistent, rarely written.
- **Back-office plane:** settlement-engine, reconciliation, dispute-service, notification-hub, reporting, admin API.
- **Agent plane (later):** agent runtime, MCP tool registry, model gateway, case management, eval harness, knowledge store.

Cells: participants and VPAs hash to cells; each cell owns its Postgres, Redis and Kafka partitions. Shard key is part of `txnId`.

Agents never run in the authorisation path (ADR-007). See `DECISIONS.md` for all ADRs and `TECH_STACK.md` for the stack.
