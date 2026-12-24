# Agentic payments: the landscape, and what Agentgrid takes from it

Researched 2026-11-14. Sources are linked inline. Funding and headcount figures from aggregators are left out as unverified.

## The pattern everyone is converging on
1. A **user signs a scoped mandate**: an amount cap, the merchants or categories allowed, and an expiry.
2. A **registered agent presents a scoped credential**: a token limited to one merchant, amount and time, and a signed request.
3. The **authoriser checks both**. The agent never decides.

NPCI's chairman said in September 2026 that agents may suggest payments but must not approve them ([MediaNama](https://www.medianama.com/2026/09/223-npci-ai-agents-upi-payments/)). That is Agentgrid's ADR-007.

## YC companies
| Company | Batch (verified) | Layer | Features worth copying |
|---|---|---|---|
| [Sponge](https://www.ycombinator.com/companies/sponge) | W26 | Agent wallet, plus a gateway for selling to agents | Fund once and the agent spends. `set_controls` sets daily and per-transaction budgets and approved domains. A one-command MCP setup and an agent skill file (sponge.md). The gateway takes x402 and MPP. ([paysponge.com](https://paysponge.com)) |
| [Orthogonal](https://ycombinator.com/companies/orthogonal) | W26 | Pay-per-call marketplace for APIs | One key and one balance for 87 APIs, with a daily cap per key. Prices from $0.000001 to $0.05 a call. Set up with `claude mcp add`. ([docs](https://www.orthogonal.com/docs/payments)) |
| [Maven](https://ycombinator.com/companies/maven) | W26 | Voice and chat agents *accepting* payments | `POST /v1/sessions` (voice) and widget sessions (chat). Can save a card without charging it. HMAC-signed webhooks. Vapi, Retell and Twilio, and 25 payment gateways. ([trymaven.com](https://trymaven.com)) |
| [Allowance](https://ycombinator.com/companies/allowance) | Spring 26 | Spend control for consumers | One-time cards locked to one merchant. Caps per task, day or month. Permissions expire and can be revoked at once. Approval on the phone and a receipt for every purchase. ([useallowance.com](https://useallowance.com/)) |
| [Blaze](https://ycombinator.com/companies/blaze-2) | S24 (pivoted) | AI CFO for small businesses | Pays bills after approval, chases invoices, forecasts cash flow, and flags anomalies. |
| [Runtime](https://ycombinator.com/companies/runtime) | Spring 26 (not S26) | Ops agents for fintechs | Named human approvers, scopes per agent, exportable run logs, PII redaction, and self-hosting. ([runtm.com](https://www.runtm.com/for/fintechs/)) |

None of the six mentions India or UPI.

## Protocols and networks
- **Google AP2.** Signed intent, cart and payment mandates, and a flag for whether the user is present. More than 60 partners. ([Google](https://cloud.google.com/blog/products/ai-machine-learning/announcing-agents-to-payments-ap2-protocol))
- **Google UCP.** Discovery and checkout, plugged into AP2. ([Forkast](https://forkast.news/glossary/universal-commerce-protocol-ucp/))
- **OpenAI and Stripe ACP.** A Shared Payment Token limited to one merchant, amount and time. OpenAI pulled back in-chat checkout in March 2026, but the protocol continues. ([OpenAI](https://developers.openai.com/commerce/guides/key-concepts), [DC360](https://www.digitalcommerce360.com/2026/03/06/openai-shifts-checkout-plans-agentic-commerce-strategy/))
- **Coinbase x402.** Pay per request over HTTP 402, with a facilitator that settles the payment. Now part of the Linux Foundation. ([Coinbase](https://docs.cdp.coinbase.com/x402/support/x402-foundation))
- **Visa Intelligent Commerce and Trusted Agent Protocol.** Each agent gets its own token, users confirm with passkeys, agents are listed in a registry, and requests are signed per RFC 9421. ([Visa](https://developer.visa.com/capabilities/trusted-agent-protocol/overview))
- **Mastercard Agent Pay and Verifiable Intent.** Tokens issued for agents, and an open-source record of what the user actually agreed to. Skyfire is its partner for checking agents' identity ("Know Your Agent"). ([Mastercard](https://www.mastercard.com/global/en/news-and-trends/stories/2026/verifiable-intent.html))
- **MCP servers.** Stripe (including Issuing for agents), PayPal and Cashfree. ([Stripe](https://docs.stripe.com/issuing/agents))
- **Others outside YC:**
  - Skyfire: KYAPay, a signed proof of the agent's identity.
  - Payman: agent wallets.
  - Nekuda: signed user mandates.
  - Natural: agent wallets on Column bank.
  - Crossmint: Agentic Cards.
  - Adyen Agentic: supports UCP, ACP and AP2.

## India
- **Live pilots:**
  - UPI inside ChatGPT, with NPCI and Razorpay (October 2025). ([Business Today](https://www.businesstoday.in/tech-today/news/story/razorpay-npci-openai-launch-pilot-for-agentic-payments-where-ai-powered-shopping-meets-upi-497545-2025-10-09))
  - UPI inside Claude, through Razorpay's MCP server, with Zomato, Swiggy and Zepto (February 2026). ([Razorpay](https://razorpay.com/newsroom/razorpay-npci-launch-agentic-payments-on-claude-powering-zomato-swiggy-zepto-at-the-india-ai-impact-summit/))
- **The UPI building blocks:**
  - Reserve Pay: block an amount once, then debit it many times. ([Razorpay docs](https://razorpay.com/docs/payments/recurring-payments/upi-reserve-pay.md))
  - UPI Circle: another person spends within limits you set.
  - Hello UPI: pay by voice.
- **Reported:** an NPCI "Unified Agent Protocol" with an agent registry. NPCI has not confirmed it. ([Outlook Business](https://www.outlookbusiness.com/news/india-plans-ai-powered-upi-payments-framework-through-unified-agent-protocol))
- **RBI:** no rule yet for agents paying on a user's behalf. FREE-AI is guidance only.

## What Agentgrid already has
- Agents never authorise payments (ADR-007).
- Each agent has an identity, an allow-list of tools, an autonomy level per capability (L0–L3) and a kill switch.
- Every agent action is a proposal for a person to approve, and an audit chain records it all.
- An MCP server for shops, with scoped keys (ADR-077), and OAuth for third-party apps (ADR-071).
- Signed messages and mutual TLS.
- Mandates, and UPI Lite with the balance held at the bank.
- Passkeys bound to the payer's device.

## What Agentgrid adds, in order
**G1. Agents that spend on UPI rails.** This is the differentiator: India-native, and none of the six offers it.
- An agent registry with a published key directory.
- Requests that agents sign, protected against replay.
- Agent mandates in the Reserve Pay style, held and enforced by the payer's bank.
- Agent and mandate ids, and a flag for "agent-initiated, user not present", on every payment.
- Signed intent and cart records.
- One-time tokens locked to one merchant.
- An Agents screen for payers: caps, revoke, and approvals.

**G2. Selling to agents.**
- Checkout that an agent completes without a browser.
- Pay per call over HTTP 402, with the switch as the facilitator.
- Payment sessions inside chat and voice.

**G3. Finance-ops agents.**
- Bill pay with a named approver.
- Invoice chasing.
- Cash-flow forecasts and flags.
- Run logs that can be exported, with PII redacted.

**G4. Interoperability.**
- A hosted MCP server with OAuth, and a skill file for agents.
- Adapters for AP2, ACP and x402.
- Tools for LangChain, the Vercel AI SDK and the OpenAI Agents SDK.

**Not copied:**
- Crypto and stablecoin wallets, and stock trading: no clear path under Indian rules.
- Visa and Mastercard agent programs: these need card issuing through a licensed partner, so they wait for P7.
