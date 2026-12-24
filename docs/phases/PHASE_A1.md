# Phase A1: read-only copilots, tool layer first

Roadmap scope: "read-only copilots: explain a transaction, natural-language queries over events". ADR-021 decides the order: the tool layer, identity, policy and audit come first and are tested without a model; a model gateway comes after.

## Slice 1: tools, policy, MCP server
- `agent/policy`: agents have an id, a credential (stored as a SHA-256 hash), a level (L0 to L3) and a tool allow-list, loaded from a JSON file in which unknown fields are errors. The level comes from the file, never from what a caller claims. Kill switches: all, one agent, or a file whose existence stops everything; each is checked on every call.
- `agent/tools`: registry that refuses any tool whose effect is not `read`. Six tools over the back office's console API: `get_transaction`, `list_transactions`, `explain_transaction`, `list_exceptions`, `list_disputes`, `get_dispute`. Arguments are decoded strictly, ids are path-escaped, list limits are clamped, VPAs are masked, and a dispute's free-text note (untrusted input) is never returned.
- `explain_transaction` is deterministic: the state in plain words, whether it is final, what is safe to do (DEEMED says do not pay again; only DECLINED and FAILED say a new attempt is fine), and the open exceptions and disputes for that payment.
- `agent/mcp`: JSON-RPC 2.0 (`initialize`, `ping`, `tools/list`, `tools/call`) over HTTP (bearer credential) or stdio. `tools/list` shows an agent only what it may call. Every call is audited (agent, tool, digest of the arguments, outcome); if the audit write fails the caller gets an error and no result. Tool failures are results with `isError`, not protocol errors, so a model can read them.
- `agentd`: `AGENT_POLICY_PATH`, `AGENT_KILL_FILE`, `AGENT_AUDIT_PATH`, `CONSOLE_URL`, `ADMIN_READ_TOKEN` (see `.env.example`). Compose profile: `docker compose -f platform/compose/docker-compose.yml --profile agent up --build -d`, then POST JSON-RPC to `http://localhost:8095/mcp` with `Authorization: Bearer dev-agent-token`.
- Back office: a new `ADMIN_READ_TOKEN` is accepted for GET only, so the agent plane never holds a credential that can change anything.

## Slice 2: payment timeline
- Back office: the projection now keeps each payment's steps (seq, from, to, trigger, response code, time), ordered, deduplicated and bounded to 64 per payment; `GET /api/txns/{id}/steps` serves them.
- Agent: new tool `get_transaction_timeline`; `explain_transaction` now includes the timeline. State names are short (`DEBIT_HELD`), codes drop their prefix.
- Fixed a mistake from slice 1: the console's transaction view carries bank ids, not VPAs, so masking turned them into `***`. Fields are now masked only when they contain `@`.
- Still true: the steps are only those since the back office last replayed the topic.

## Slice 3: model gateway, runtime and `/ask`
- `agent/model`: the port (ADR-022). `adapters/anthropic`: the Claude adapter on `anthropic-sdk-go` v1.46.0 (the newest that builds on Go 1.23.0). `agentd` is now its own module that joins them.
- `agent/runtime`: question, model, tool calls, model, answer, with limits (8 turns, 12 tool calls, 60,000 tokens, 16 KB per result). Tool results are framed as data; the money rules are in the standing text.
- `mcp.Server.Call` is the one place a tool runs (authorise, run, audit); MCP and the runtime both use it. `POST /ask {"question": "..."}` with an agent credential that has `ask` on its list; 401, 403, 422 (refused, cut off or over a limit), 429 (too many at once), 502 (model unavailable, no provider text), 503 (killed), 501 (no key).
- Run: set `ANTHROPIC_API_KEY`, then `curl -H "Authorization: Bearer dev-agent-token" localhost:8095/ask -d '{"question":"What is the state of <txn id>?"}'`.

## Tested
- Policy: authentication, allow-list, level, claimed level ignored, every kill switch and resuming, bad files, a misspelt field.
- Tools: write-capable tools refused at registration, masking, strict arguments, path escaping, limits, customer text and addresses never in output, each state has a meaning and none of the money-at-risk states says to try again.
- MCP: round trip with audit, 401 and 503, a denied or unknown tool audited, kill and resume without a restart, no audit means no result, protocol errors, notifications, stdio.
- End to end (`tests/e2e/agent_test.go`): the tools against the real console with the read token; the read token refused on a POST.
- Mutation checks that failed the tests: authorisation skipped in `tools/call`; audit failure ignored; the read token accepted for POST.
- Live on Compose: a real payment explained over MCP; a bad token 401; the read token 401 on `POST /api/reconcile`; the kill file gave 503 and removing it 200.

- Slice 3: the runtime with a scripted model (answer after tools, parallel tool calls answered in one turn, a refused tool reported to the model, each limit and that the call over the limit does not run, long results cut, every ending, the standing text keeps the rules); `Ask` (denied without `ask` and the model never called, audited by digest, only the agent's tools shown, no audit means no model call); the endpoint (status codes, kill switch, provider text never returned, a second question while one runs gets 429); the adapter against a fake Messages API (request shape, no settings the Claude 5 family rejects, reasoning block and signature sent back unchanged, tool results in one user turn, stop reasons, no body in errors); and end to end (adapter, runtime, MCP tools and the real console, with the console's data reaching the model). Mutations that failed the tests: the opaque turn ignored, thinking disabled in the request.
- **Not tested:** a real model. No API key was available, so nothing here shows that the answers are good or that the real API accepts this exact request; the fake API checks the shape the docs describe.

## What it taught
- The end-to-end test found a bug that the unit tests could not: the console names states `TXN_STATE_DEEMED` (the protobuf enum) and the tools assumed `DEEMED`, so every payment would have been "a state this tool does not know" and a state filter would never match. The unit tests used a canned fake that said what I expected. A fake is only as right as the guess behind it; run the tools against the real service at least once.
- The audit rule I first wrote ("no unaudited calls") was stronger than the code: the tool had already run when the audit write failed. For read-only tools withholding the result is enough, and the comment, ADR and test now say exactly that; the first tool that changes anything must write its record before acting.

## Left out
- Not run against a real model (see above); no evaluation set for answer quality; no refusal fallback (needs a newer SDK); no streaming; no natural-language queries over the event log beyond what the tools return.
- OPA behind the policy port; per-agent rate limits and amount caps (only needed once tools can act); a tamper-evident chain for agent audit records; agent credentials are static bearer tokens (no mTLS).
- The console's projection has no VPAs and no event history, so there is no payer or payee address on a payment (only bank ids).
- Kubernetes manifests for `agentd`.
