# Build your own payments company on this

This repository is a complete, UPI-style payment stack that you can run, change and sell under Apache-2.0. This page says what you get, what you must replace, and what code cannot give you.

## What you get

| Piece | What it does | Use it alone? |
|---|---|---|
| `switch/` | Routes payments between banks: holds, credits, reversals, unknown outcomes | Yes, with your own PSPs and banks |
| `psp/` | Payer app, merchant gateway, checkout, invoices, subscriptions, agent payments | Yes, against any switch that speaks `api/` |
| `backoffice/` | Settlement, reconciliation, disputes, operator console | Needs the switch's events |
| `bank/` | A sample bank, an adapter for HTTP bank APIs, and conformance tests | For testing and as a template |
| `sdk/` | Node, Python, Go, Java and PHP clients | Yes |

## Start

```sh
make demo        # the whole network on your machine
make demo-down   # stop it and delete its data
```

Then read `GUIDE.md`, `ARCHITECTURE.md`, and `SYSTEM_DESIGN.md` for its limits. **The PSP runs as one leading process with others ready to take over** (`PSP_HA`, ADR-109). To carry more than one process can, run more PSPs, each with its own shops and database.

## What to replace

Everything outside sits behind an interface, so you change an adapter and not the core.

| Replace | With | Where |
|---|---|---|
| The sample banks | Your partner bank's API. `bankgwd` adapts many HTTP APIs from a description file; the conformance tests tell you if it is right | `bank/httpbank`, `bank/conformance` |
| The demo PIN check | Your partner's PIN handling. Never handle a real PIN yourself unless you are certified to | `PINVerifier`, `bank/service.go` |
| The sandbox rail | A licensed partner's API, for euros or another country | `Rail`, `psp/app/rail.go` |
| WhatsApp and email | Any provider | `Notifier` and `Mailer` in `psp/` |
| Kafka, Postgres and hosting | Any compatible service | `core/eventbus`, `platform/`, `deploy/aws` |
| Name, logo and colours | Your own. The Agentgrid name and logo are not licensed to you | `tokens.css`, the pages in `psp/app/web`, `site/` |
| Every demo secret, token and account | Your own. See `.env.example` | `platform/compose`, `platform/config` |

## A database that sleeps

Some hosted databases bill by the hour and sleep when nobody asks them anything. For a small installation with one copy of each service, set:

```sh
SWITCH_IDLE_INTERVAL=1h
SETTLEMENT_CHECK=1h      # a settlement cycle may close up to an hour late
RECON_INTERVAL=1h
DISPUTE_SWEEP=1h         # each dispute has its own timer; this is the safety net
SHOPRECON_INTERVAL=1h
MONITOR_INTERVAL=        # off: no incidents are opened
```

Leave `PSP_HA` off, and do not have metrics collected: both ask the database all the time. The first payment after a sleep waits for the database to wake. With several copies of the switch keep the default of 5 s (ADR-111).

## Rules to keep

Break one of these and money is lost or made up:

1. The same `txnId` and `msgId` always gets the same answer.
2. Hold the payer's money before crediting the payee.
3. No reply means the outcome is unknown (`DEEMED`), never failed.
4. The switch never stores a balance.
5. AI agents propose; they never authorise a payment. An agent that pays does so only from money its payer's bank has set aside, and the bank checks each payment.

## What code cannot give you

- **Permission.** Moving other people's money needs a licence, or a contract with someone who has one, in nearly every country. In India that means the Reserve Bank of India and, for UPI itself, NPCI. This project is not affiliated with NPCI and does not connect to real UPI.
- **Legal documents.** `docs/legal/` holds unreviewed drafts. Use your own lawyer.
- **Certification.** Security audits and any scheme's certification are yours to pass.

Until those are in place, run it as a sandbox. It comes with no warranty.
