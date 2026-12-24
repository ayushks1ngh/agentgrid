# npci

**Agentgrid**: payment infrastructure for AI agents on UPI rails. Under it sits an enterprise-grade, UPI-style instant payment network: a switch (the NPCI role), a PSP layer and sample bank servers, built in Go as microservices. Agents spend only from a reserve the payer's bank holds and checks, and they never authorise a payment. The project began as "OpenUPI"; some internal names (cookies, headers, the `npci` repository) keep that word.

**Nothing is hosted.** Run it yourself with `make demo` (below). SDKs: https://github.com/ayushks1ngh/agentgrid-sdk.

**Licence:** Apache-2.0 (`LICENSE`): use it, change it and build a company on it. `docs/BUILD_YOUR_OWN.md` says what to replace and what code cannot give you. The Agentgrid name and logo are not included.

This is an integration and testing platform; it does not move real money and is not affiliated with NPCI.

**What it has.**
- **Agent payments:** reserves, signed agent requests, approvals, one-time tokens, pay-per-call, and an MCP server for agents (`docs/AGENTIC_LANDSCAPE.md`, ADR-087 to ADR-093).
- **A shop's books:** bills, forecasts and chasing (ADR-092).
- **The rest:** the payment network (switch, banks, PSP with collect, QR and autopay), a Razorpay-style merchant gateway (orders, checkout, signed webhooks, refunds, payment links, API-key rotation, a shop console; `docs/GATEWAY.md`), a back office with reconciliation, disputes, settlement and a console, and agents that suggest and never decide (`docs/phases/PHASE_A6.md`, `docs/phases/PHASE_D.md`). It is a research system: no real money and no licence. A language model has run the **evaluations** of the agents (`docs/DECISIONS.md` ADR-036), and since 2026-11-02 one answers the PSP's assistants on the demo stack when `ASSISTANT_MODEL=llm` is set; without it the built-in rules answer. What remains, and what only you can do, is in `docs/FINISH.md`; the product plan from here is `docs/BUILD.md` (with `docs/PRODUCT_MAP.md`); what to click through is in `docs/MANUAL_TEST.md`.

**New here? Read `docs/GUIDE.md` first.** It explains what was built, why, how it works and how it maps to real UPI. Then `docs/ARCHITECTURE.md`, `docs/DECISIONS.md`, `docs/ROADMAP.md` and `docs/phases/`.

## Try it

Needs Go 1.23 (fetched automatically), Docker and `buf`.

```sh
make demo        # starts the whole network and prints the URLs
make demo-down   # stops it and deletes the demo data
make demo-temporal   # the same, with long-running work in Temporal (UI: http://localhost:18233)
```

- Landing page: http://localhost:19000. Payer app: http://localhost:19000/app (demo PIN `1234`), with search, receipts, recent payees and a read-only "Ask about your payments" helper
- Merchant counter: http://localhost:19000/merchant. Console: http://localhost:19000/console, behind sign-in: create an account from the landing page with shop id `dev-shop` and API key `dev-shop-key`, then set up an authenticator app
- Admin console: http://localhost:18091 (token `dev-admin-token`, any user name), including a Shops tab

If localhost does not load, the stack is not running: `make smoke` and the other test targets start and stop their own copy. Run `make demo` again.

```sh
make test          # all modules
make race          # with the race detector
make smoke         # real payment through Postgres and Kafka, then tear down
make smoke-gateway # 27 HTTP checks of the merchant gateway on a throwaway real stack, then tear down
BANK_B_PROFILE=lossy make demo   # beneficiary bank loses replies: payments go Pending, then resolve
go run ./psp/cmd/pay -switch http://localhost:18090 -from alice@alpha -to bob@beta -amount 250
```

## Layout

| Path | What |
|---|---|
| `api/` | protobuf contracts, buf config, generated Go in `api/gen` |
| `core/` | domain core with no I/O: `txnid`, `txnstate`, `audit`, `eventbus`, `objectstore`, `risk` |
| `switch/` | orchestrator and its ports, Postgres and in-memory stores, `switchd` |
| `bank/` | sample bank: ledger, service, failure profiles, `bankd` |
| `psp/` | `pspd`: payer app, merchant gateway, shop console and sign-in (`authn`); the `pay` command-line client |
| `backoffice/` | settlement, reconciliation, disputes, notifications, admin console, `backofficed` |
| `agent/`, `agentd/` | agent runtime, tools, policy and evaluations; the `agentd` and `evalrun` commands |
| `adapters/anthropic/`, `adapters/openai/` | model port adapters: Claude, and any OpenAI-compatible server |
| `adapters/kafka/` | Kafka implementation of the event bus port |
| `adapters/temporal/` | Temporal implementation of the `Workflow` port (ADR-020) |
| `sdk/` | Agentgrid SDKs for Node, Python, Go, Java and PHP (agent helpers in Node and Python), one conformance file, and the `agentgrid` CLI; published copy at github.com/ayushks1ngh/agentgrid-sdk |
| `site/` | the landing page on Vercel, and `agentgrid.md`, the rules an agent reads |
| `deploy/aws/` | an example deployment: Terraform, the deploy and Cloudflare scripts, the IAM policy (ADR-095) |
| `tests/e2e/` | whole-network tests, including the chaos suite |
| `platform/` | Dockerfile, Docker Compose, sample risk rules |

## Deploying it

A worked example for one small AWS server; bring your own accounts, domain and keys.

```sh
make aws-plan          # what Terraform would change
make deploy            # build for ARM, ship to the AWS server, restart what changed
make deploy-env        # settings or secrets changed
make cloudflare-setup  # tunnel, DNS, the console's login
```

Details, costs and the one-time setup are in `deploy/aws/README.md`.
