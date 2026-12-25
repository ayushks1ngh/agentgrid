# BUILD

The work list after `FINISH.md`: from a demo network to a payments product a small or medium business anywhere could run. It covers Razorpay-class merchant tools, a PhonePe/GPay-class payer app, a Stripe/Linear-class developer experience, customisation per shop and per country, and agents that propose while people approve. Approved 2026-10-30. `PRODUCT_MAP.md` shows where each item stands against other products.

The loop takes the first unchecked item whose tag is not `[YOU]`, finishes it, proves it, commits and ticks it. When only `[YOU]` items are left, it stops and says so.

## Rules for every item
- Everything in `FINISH.md` "Rules for every item" still holds: ADRs, tests, mutation checks, commits as the user with no Claude lines, tear-down after live runs, saying plainly what was not run, no secrets in git.
- **Fixed invariants.**
  - Idempotency on `txnId + msgId`.
  - Debit hold before credit.
  - The switch never stores balances.
  - A timeout is `DEEMED`.
  - State goes through `core/txnstate`; ids come from `core/txnid`.
  - Agents never authorise (ADR-007).
  - Rails, clouds and providers sit behind ports.
- **Every page** is checked in Chrome at desktop width and in a 360 px frame (no sideways scroll, nothing covered), in both themes.
- **Money that needs a licence** (real balances, real UPI apps settling in, cards) is written as an adapter boundary and tagged `[YOU]`. Code does not pretend to cross it.

## Phase 0. Land what exists
- [x] P0.1 Commit ADR-039 (landing page, `psp/authn`, `/login`, gated console).
- [x] P0.2 Phone pass at 360 px for the landing, login, console, payer app, services, merchant counter and checkout; overflow and overlap fixed.
- [x] P0.3 This list and `PRODUCT_MAP.md`.

## Phase 1. Identity and the India QR
- [x] P1.1 UPI QR on checkout, ADR-041.
  - **The link.** `upi://pay` with the shop VPA, name and amount; `tr` is the order id. Built with `core/upiqr`.
  - **The image and button.** A PNG at `/gw/v1/public/orders/{id}/qr`, served only for open orders, plus a "Pay with UPI app" button on phones.
  - **Static shop QR** on the merchant counter and the console.
  - **QR payments attach to their order.** A payer-app payment whose `tr` and amount match an open order is recorded on that order, under the `CheckoutPay` lock-and-recheck.
  - **Said in the UI:** real UPI apps read the code but cannot settle on a demo network.
- [x] P1.2 Google sign-in, ADR-040.
  - **Flow.** OIDC code flow with PKCE, keyed by `sub`. Google replaces only the password step; the authenticator code is still required.
  - **Linking.** No auto-link when an email matches. Link needs a session and a fresh code; unlink is refused for an account with no password.
  - **Options.** `/auth/options` tells the page whether Google is configured.
  - Built and tested against a fake provider.
- [x] P1.3 `[YOU]` Google OAuth client. Done 2026-11-02: a real Google sign-in reached the shop-connect step in Chrome; values live in the git-ignored `credentials/.env`, which `make demo` passes to the stack.
  - In Google Cloud Console → APIs & Services → Credentials, create an OAuth client ID of type *Web application*.
  - Authorised redirect URI: `http://localhost:9000/auth/google/callback`, plus your domain's later.
  - Consent screen scopes: `openid email profile`.
  - Put `GOOGLE_CLIENT_ID`, `GOOGLE_CLIENT_SECRET` and `GOOGLE_REDIRECT_URL` in your local env. Then the loop runs one real sign-in in Chrome.
- [x] P1.4 Passkeys (WebAuthn) as another second factor; several authenticators per account.
- [x] P1.5 Sign-in audit log (who, when, from where, which factor), shown to the account and to operators.
- [x] P1.6 Accounts in Postgres, behind the `authn.Store` port. Sessions in a shared store, so several PSP replicas work.
- [x] P1.7 Password reset and email verification behind a `Mailer` port, with a log adapter for development.
- [x] P1.8 `[YOU]` Email provider account for P1.7. Done 2026-11-02: Brevo SMTP, sending as `no-reply@mail.agentgrid.site` (DKIM and DMARC on the subdomain); a real test reached Gmail's inbox with SPF, DKIM and DMARC passing. Brevo only accepts SMTP from authorised IPs, so a new server's IP must be added in Brevo → Security. Any SMTP service works (for example a transactional email provider or your own domain's mail). Then set `MAIL=smtp`, `SMTP_HOST`, `SMTP_PORT` (587), `SMTP_USER`, `SMTP_PASSWORD` and `MAIL_FROM` (an address on a domain you control, with SPF and DKIM set at the provider), and the loop sends a real verification and reset.

## Phase 2. Merchant toolkit
- [x] P2.1 Organisations, invites and roles (owner, admin, finance, support, developer). A role check sits on every console and API route. Roles are tied to accounts, not to shared keys.
- [x] P2.2 Two-person approval for refunds above a shop-set limit, reusing the proposal service.
- [x] P2.3 Test and live mode: separate keys, data and webhooks; a simulator for declines, slow banks and `DEEMED`.
- [x] P2.4 Customers and a product/price catalogue.
- [x] P2.5 Invoices with GST fields, numbering, a PDF, a hosted invoice page with link and QR, and reminders.
- [x] P2.6 Subscriptions on the mandate machinery: plans, trials, proration, dunning with retries, cancel and pause.
- [x] P2.7 Settlement and payout reports (statements: ADR-052) per shop, with CSV and Excel export and a reconciliation view.
- [x] P2.8 Split payments and sub-merchants (marketplaces). Splits are PSP-side entries; the switch never holds a balance.
- [x] P2.9 A disputes screen for shops on the existing dispute service: evidence upload and deadlines.
- [x] P2.10 A webhook event catalogue, dated API versions and restricted keys with scopes.

## Phase 3. Payer app
- [x] P3.1 Installable PWA: manifest, offline shell, camera QR scan, share sheet, home-screen icon.
- [x] P3.2 Contacts pay, request money, split a bill, and a passbook with search and filters.
- [x] P3.3 Spend insights by category and month, bill reminders, and offers from shops.
- [x] P3.4 Device binding and biometric unlock before the PIN (WebAuthn on the device). The PIN is still never stored.
- [x] P3.5 Small fast payments: the ADR is written (ADR-059, proposed, not built).
- [x] P3.6 `[YOU]` Approve or change ADR-059 (Lite payments without a PIN). Approved 2026-11-12 with ₹500 per payment and ₹2,000 in Lite, and built: the bank holds and enforces Lite, the switch forwards, the PSP requires a locked phone (ADR-059 "As built").

## Phase 4. Developer platform
- [x] P4.1 A docs site generated from the OpenAPI file, with a live explorer against test mode.
- [x] P4.2 SDKs for Python, Go and Java beside Node, sharing one conformance suite (ADR-061).
- [x] P4.2b `[YOU]` PHP SDK and publishing. Done 2026-11-12 (ADR-083): all five SDKs are public under Apache-2.0 and each was installed from its registry and run — npm `@openupi/gateway`, PyPI `openupi`, Maven Central `site.agentgrid:openupi-gateway` (signature verified), Packagist `openupi/gateway` (auto-updated by a GitHub webhook), Go `github.com/ayushks1ngh/openupi-sdk/go`, all 0.1.0. Renamed to Agentgrid on 2026-11-14 (ADR-094: npm `agentgrid`, PyPI `agentgrid-pay`, Maven `site.agentgrid:agentgrid-sdk`, Packagist `agentgrid/sdk`, Go `github.com/ayushks1ngh/agentgrid-sdk/go`, 0.2.0), not yet published under the new names (P8.9). Next, later: a release pipeline in CI.
- [x] P4.3 A CLI: sign in, create test orders, trigger events, and `listen` to forward webhooks to localhost (ADR-062).
- [x] P4.4 A request log per key, a changelog and a public status page (ADR-063).
- [x] P4.5 Console polish: command palette, keyboard shortcuts, instant lists and saved filters (ADR-064).
- [x] P4.6 Embeddable checkout components and a drop-in pay button (ADR-065).

## Phase 5. Customise anywhere
- [x] P5.1 White-label: custom domains, full theme tokens, receipt and email templates (ADR-066; the gateway sends customers no email yet, so the receipt is on the page).
- [ ] P5.1b `[YOU]` Serve shops' custom domains over HTTPS: point a wildcard or per-domain route at the PSP's UI port and issue certificates (cert-manager HTTP-01, or Cloudflare for SaaS custom hostnames since the domain is on Cloudflare). The code verifies ownership and routes by host; it does not issue certificates.
- [x] P5.2 Internationalisation: a string catalogue, Hindi first, then other Indian languages; locale-aware money and dates (ADR-067: checkout in English and Hindi; the catalogue takes more languages by adding keys).
- [ ] P5.2b `[YOU]` Native speakers review the languages. Owner's choice 2026-11-12: pages follow each person's language. Checkout, invoices and pay links now speak English, Hindi, Tamil, Bengali, Marathi, Telugu, Gujarati and Kannada; only English is reviewed (`REVIEWED` in `i18n.js`). Needed: one native reviewer per language. Still English only: payer app, console, landing, login, API docs.
- [x] P5.3 Multi-currency in the gateway: amounts carry their currency, and nothing assumes INR outside the UPI adapter (ADR-068).
- [x] P5.4 A `Rail` port. UPI moves behind it; a second rail (Pix or SEPA Instant) is built as a sandbox adapter. Each rail gets an ADR with its compliance notes (ADR-069: SEPA Instant sandbox for EUR, test mode only).
- [ ] P5.4b `[YOU]` Live SEPA (or Pix) needs a licensed payment institution or a partner that is a scheme participant, with its API. With that, a live adapter implements `Rail`; nothing else changes.
- [x] P5.5 No-code rules ("when X then Y": notify, tag, hold, propose a refund) on the risk-rule engine, with a backtest (ADR-070).
- [x] P5.6 Extensions: third-party apps on scoped OAuth and webhooks, then a listing page (ADR-071).
- [x] P5.6b `[YOU]` A review policy and developer terms for listing apps. Drafted 2026-11-12 in `docs/legal/app-review-policy.md` and `docs/legal/developer-terms.md`, by Agentgrid. Before listing any app: fill the placeholders (address, contacts, courts, liability cap) and have a lawyer licensed in India review them. Gaps found while writing (an operator switch that cuts an app off everywhere, app contact fields, re-review on new scopes) are listed in `docs/legal/README.md`.

## Phase 6. Agents for small businesses
Every change an agent wants is a proposal. A person approves, or the autonomy gate does after evaluations. None of it touches authorisation.
- [x] P6.1 Owner assistant: "ask your books" (sales, pending, refunds, why a payment failed) over read-only tools, with evals (ADR-072).
- [x] P6.2 A daily cash-flow summary, plus drafted follow-ups for failed payments and overdue invoices (ADR-073; sending the summary by email or WhatsApp waits for P1.8/P6.8).
- [x] P6.3 An invoice drafted from a pasted message, and from WhatsApp once P6.8 exists (ADR-074; WhatsApp input waits for P6.8).
- [x] P6.4 Dispute reply drafts with evidence; risk-rule suggestions with backtest results (ADR-075).
- [x] P6.5 A customer support agent that answers from real order and refund state (ADR-076).
- [x] P6.6 A merchant MCP server (extending `agent/mcp`): a shop's own AI tools act with scoped keys, and every change is a proposal (ADR-077).
- [x] P6.7 `[YOU]` A model provider key for production use (`ASSISTANT_MODEL=llm`). Then evals are repeated for variance and the corpus is grown with independent labels. Done 2026-11-02 with NVIDIA's OpenAI-compatible API and `nvidia/nemotron-3-ultra-550b-a55b`: both PSP assistants answered from their tools on the live stack, and one eval run passed 20/22 (triage: disputes 6/6, exception advice 8/10, missing ESCALATE for a given-up payment and LIKELY_BENIGN for an already-final one; SRE 6/6). Exception advice is under the 0.9 gate, so it stays propose-only. Not yet done: repeat runs for variance (one run takes about 20 minutes) and independent labels, which need a person.
- [x] P6.8 `[YOU]` A WhatsApp or SMS provider (same as FINISH E2). Done 2026-11-12 with Twilio's WhatsApp sandbox (ADR-081): a checkout code reached the owner's phone (Twilio: delivered), and from the phone "today" and an order got replies through a Cloudflare tunnel. Before real customers: a paid WhatsApp sender (sandbox numbers must join first) and a named tunnel or ingress with a fixed address.

## Phase 7. Production
- [x] P7.1 `[YOU]` Cloud account, cluster and credentials. Done 2026-11-16 (ADR-095): an AWS account with a fenced deploy user, one `t4g.small` in Mumbai made by Terraform, Neon in Singapore, Cloudflare Tunnel; live at https://app.agentgrid.site. A cluster waits for real traffic.
- [ ] P7.2 Terraform, backups, a DR region and the load target in `LOAD.md`, once P7.1 exists. Terraform done 2026-11-16 (`deploy/aws/terraform`); Neon keeps point-in-time history. Backups, a restore drill and the DR runbook done 2026-11-17 (ADR-100, `docs/RUNBOOK_DR.md`). Still open: the load target, and the owner's first drill on a production backup.
- [x] P7.3 A security controls checklist (PCI/SOC2-style), secrets in a vault, a penetration test plan (ADR-078: `docs/SECURITY_CONTROLS.md`, `docs/PENTEST_PLAN.md`, secrets from files; running a vault and the test itself need P7.1).
- [ ] P7.4 `[YOU]` Privacy policy, terms, and a licence or partnership with a licensed PSP/bank before any real money (FINISH E4). Drafted 2026-11-12, by Agentgrid: `docs/legal/privacy-policy.md`, `terms-of-service.md`, `terms-of-use-payers.md`. Still open: placeholders, a lawyer's review, where to publish them (to be discussed), and the licence or licensed partner.

## Phase 8: Agentgrid, payments for AI agents (2026-11-14, `docs/AGENTIC_LANDSCAPE.md`)
- [x] P8.1 The landscape: six YC companies, AP2, ACP, x402, Visa and Mastercard programs, UPI pilots, with sources; published as an artifact.
- [x] P8.2 Agents spend from a reserve the payer's bank holds and checks; signed agent requests; agent keys published; the agent on every transaction (ADR-087).
- [x] P8.3 Over-limit purchases wait for the payer; one-time tokens; sealed consent and request evidence (ADR-088).
- [x] P8.4 Selling to agents: one-call checkout, pay per call over HTTP 402 with receipts, chat and voice sessions (ADR-089).
- [x] P8.5 An MCP server for payer agents, the agent rules file `agentgrid.md`, agent helpers in the Node and Python SDKs (ADR-091).
- [x] P8.6 A shop's books: bills a person pays, a cash-flow forecast with flags, staged chasing, an agent log with personal details removed (ADR-092).
- [x] P8.7 The console shows and filters agent payments (ADR-093).
- [x] P8.8 The product is Agentgrid everywhere: name, logo, landing page with menus, the SDK names (ADR-090, ADR-094).
- [ ] P8.9 `[YOU]` Publish the renamed SDKs (npm, PyPI, Maven, Packagist, tag `go/v0.2.0`). Needs new npm and PyPI tokens for the new names.
- P8.10 Dropped 2026-12-25: nothing is hosted (ADR-108).
- [x] P8.11 (2026-11-17, ADR-099) AP2 mandate format, an ACP-style checkout endpoint and an x402 facilitator interface; tools for LangChain and the Vercel AI SDK; agent helpers in the Go, PHP and Java SDKs.
- [x] P8.12 (2026-11-17, ADR-102) Recurring bills and saved vendors; the bank balance in the forecast when a bank offers it.

## Phase 9: Scale, and open source (2026-12-24, `docs/SYSTEM_DESIGN.md`)
- [x] P9.0 Nothing answered is forgotten: orders kept, test and live ids separate, bank ledgers and transaction events durable (ADR-105).
- [x] P9.1 Cheap speed and sight: one-statement state changes, a batched relay, admission control, metrics (ADR-107).
- [x] P9.2 The PSP runs as several copies: one leads, the others take over in seconds with nothing lost, and updates need no outage; one slow shop delays nobody (ADR-109, which replaces the row-by-row plan of ADR-104).
- [x] P9.2b Services finish open requests before stopping; waiting notifications, bank ledgers on Kubernetes and back-office metrics (ADR-110).
- [x] P9.2c An idle network leaves its database alone; the status page asks the switch; every page looked at in a browser and what was broken fixed (ADR-111).
- [x] P9.3 Apache-2.0 for the whole repository, `docs/BUILD_YOUR_OWN.md`, `CONTRIBUTING.md` (ADR-106).
- [x] P9.4 The repository is public, from one clean commit (2026-12-25).
- P9.5 Dropped 2026-12-25: the hosted deployment was shut down (ADR-108).
