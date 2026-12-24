# Product map

Where OpenUPI stands against the products people compare it to. **Have** means built and tested here. **Planned** points to a `BUILD.md` item. **Licence** means code can reach the boundary but real use needs a licensed operator, a bank or a scheme agreement. The other columns describe each product in general terms, not feature for feature, and were not checked against their current releases.

Updated 2026-10-30.

## Merchant (Razorpay, Stripe)

| Capability | OpenUPI | Where |
|---|---|---|
| Orders, hosted checkout, idempotent create | Have | ADR-032 |
| Signed webhooks with retry, resend and test ping | Have | `GATEWAY.md` |
| Refunds (PIN, partial, idempotent) | Have | `GATEWAY.md` |
| Payment links | Have | `GATEWAY.md` |
| API key rotation with grace | Have | `GATEWAY.md` |
| Cancel, metadata, checkout branding | Have | ADR-038 |
| Node SDK, OpenAPI | Have | `sdk/node` |
| Console behind password and authenticator | Have | ADR-039 |
| Shop reconciliation against the switch | Have | ADR-035 |
| UPI QR on checkout, static shop QR | Have | ADR-041 |
| Google sign-in (then the authenticator code) | Have | ADR-040; a real Google run waits for P1.3 |
| Passkeys as a second factor | Have | ADR-042; first real device use is yours |
| Sign-in activity for the shop and operators | Have | ADR-043 |
| Accounts and sessions shared by replicas (Postgres) | Have | ADR-044; sign-in steps need affinity |
| Email verification, password reset (with second factor) | Have | ADR-045; a real provider is P1.8 |
| Team roles and invites | Have | ADR-046 |
| Two-person refunds above a limit | Have | ADR-047 |
| Test and live mode, simulator | Have | ADR-048 |
| Customers and catalogue (GST fields) | Have | ADR-049 |
| Event catalogue, dated API versions, restricted keys | Have | ADR-055 |
| Invoices (GST, PDF, pay link, WhatsApp share) | Have | ADR-050 |
| Subscriptions on UPI Autopay, dunning, proration | Have | ADR-051 |
| Statements with CSV and Excel | Have | ADR-052 (no payouts: the network holds no balance) |
| Marketplace splits (onward payouts with the shop's PIN) | Have | ADR-053 |
| Dispute screen for shops, evidence | Have | ADR-054 |
| Cards, netbanking, wallets | Licence | needs an acquirer |
| Real settlement to a bank account | Licence | needs a sponsor bank |

## Payer (PhonePe, Google Pay, Paytm)

| Capability | OpenUPI | Where |
|---|---|---|
| Pay by address with PIN, honest Pending | Have | payer app |
| Retry that cannot pay twice | Have | core invariant |
| QR: show, scan, paste `upi://pay` | Have | ADR-025 |
| Collect requests, autopay mandates | Have | payer app |
| Bills, recharge, FASTag (demo billers) | Have | ADR-037 |
| Scheduled payments, reward points | Have | ADR-037 |
| Assistant that only drafts | Have | ADR-034 |
| Installable app (PWA), offline shell, share, camera scan | Have | ADR-056 |
| Contacts, split bills, passbook search, date filter, CSV | Have | payer app, ADR-057 |
| Insights by kind and month, bill reminders, shops' offers | Have | ADR-057 |
| Device binding, fingerprint/face check per payment | Have | ADR-058 |
| Small payments without a PIN (Lite) | Proposed | ADR-059, needs your approval |
| Paying from GPay/PhonePe into this network | Licence | needs NPCI membership via a PSP bank |

## Developer experience (Stripe, Linear)

| Capability | OpenUPI | Where |
|---|---|---|
| OpenAPI description (complete, test-checked), example shop | Have | `/openapi.json`, `sdk/node` |
| Docs site with live explorer (test keys) | Have | ADR-060 |
| Python, Go, Java SDKs (shared conformance) | Have | ADR-061 |
| PHP SDK | Waiting | needs PHP to test (P4.2b) |
| CLI with webhook forwarding (test keys) | Have | ADR-062 |
| Request logs, changelog, status page | Have | ADR-063 |
| Command palette, shortcuts, instant lists, saved views | Have | ADR-064 |
| Embeddable checkout (modal, inline, drop-in button, link button) | Have | ADR-065 |

## Customisation and countries

| Capability | OpenUPI | Where |
|---|---|---|
| Light and dark, per-shop checkout colour and logo | Have | ADR-038 |
| Shop-set brand (colours, corners, font, light/dark, logo), receipt note; custom domains verified by DNS | Have | ADR-066; HTTPS for a domain is the operator's (P5.1b) |
| Hindi and other languages | Checkout in English and Hindi; Indian money grouping | ADR-067; review and more languages P5.2b |
| Multi-currency orders (ISO 4217 decimals, currency in views, webhooks, checkout) | Have; payable only where a rail takes it | ADR-068 |
| Other countries' rails behind a `Rail` port; SEPA Instant sandbox (EUR, test mode) | Have (sandbox) | ADR-069; live use is Licence (P5.4b) |
| No-code shop rules (tag, hold, notify, propose refund) with backtest | Have | ADR-070 |
| Third-party apps: OAuth (PKCE) with scoped tokens, their own signed webhooks, an operator-approved listing | Have | ADR-071; listing policy P5.6b |

## Agents (what sets it apart)

| Capability | OpenUPI | Where |
|---|---|---|
| Operator agents: triage, reconciliation, risk review, incidents, onboarding | Have | A1–A6 |
| Proposals approved by people; autonomy gated by signed evals | Have | ADR-026, ADR-030, ADR-033 |
| Evals run against a real model (once) | Have | ADR-036 |
| Owner assistant over a shop's books (read-only, evaluated) | Have (rule planner; a model plugs in) | ADR-072 |
| Daily summary and drafted follow-ups (failed payments, overdue invoices) | Have | ADR-073 |
| Invoices drafted from a pasted message (WhatsApp input later) | Have | ADR-074; WhatsApp P6.8 |
| Customer support agent on checkout, from the order's real state | Have | ADR-076 |
| Dispute reply drafts from the shop's records; rule suggestions with backtests | Have | ADR-075 |
| Merchant MCP server: a shop's AI tools read and propose with scoped keys, audited | Have | ADR-077 |

## Not code
Hosting, a provider for each message channel, a model key, and above all the legal path to real money. These are `[YOU]` items in `BUILD.md`, and `RISKS_AND_ASSUMPTIONS.md` explains why.
