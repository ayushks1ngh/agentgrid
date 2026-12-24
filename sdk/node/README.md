# agentgrid

Server SDK for the Agentgrid merchant gateway. No dependencies, Node 18+. **Server side only**: it holds your API key and webhook secret.

> Agentgrid is a demo network: demo banks, no real money. Use this to build and test a shop's payment flow against it. Taking real payments needs a licensed operator and bank agreements (`docs/RISKS_AND_ASSUMPTIONS.md`); the API your site calls can stay the same when that exists.

The HTTP API is described at `/openapi.json` on any Agentgrid PSP (browsable at `/docs`); the gateway itself in `docs/GATEWAY.md`.

## Install

`npm install agentgrid`

## The whole flow

```js
import { GatewayClient } from 'agentgrid';

const gw = new GatewayClient({
  baseUrl: process.env.GATEWAY_URL,        // e.g. http://localhost:9000
  apiKey: process.env.GATEWAY_KEY,         // a test key, gk_test_...
  webhookSecret: process.env.WEBHOOK_SECRET,
});

// 1. Your server makes the order. The price comes from YOUR data, never from the browser.
const order = await gw.createOrder({
  orderId: 'ORD-1001', amount: '499.00', note: 'T-shirt',
  returnUrl: 'https://shop.example/thanks', metadata: { sku: 'tee' },
});
// 2. Send the customer to the hosted checkout.
redirect(order.checkoutUrl);

// 3. The gateway tells you. Verify the RAW body, deduplicate, then confirm by reading the order.
app.post('/webhook', rawBodyParser, async (req, res) => {
  const ev = gw.verifyWebhook(req.body /* Buffer */, req.headers);   // throws BAD_SIGNATURE or STALE
  if (seen.has(ev.deliveryId)) return res.sendStatus(200);           // retries carry the same id
  if (ev.event === 'order.paid') {
    const o = await gw.getOrder(ev.id);                              // a valid signature proves who sent it, not that money arrived
    if (o.status === 'PAID') ship(o.orderId, o.metadata);
  }
  seen.add(ev.deliveryId);
  res.sendStatus(200);
});
```

`examples/shop/server.js` is this, complete and runnable: `GATEWAY_URL=http://localhost:9000 GATEWAY_KEY=gk_test_... node examples/shop/server.js`.

Or embed checkout with `<script src="GATEWAY/sdk/pay.js"></script>`: `<button data-openupi-button="ORDER_ID" data-amount="499.00"></button>` for a styled button, or `<div data-openupi-inline="ORDER_ID"></div>` to put it inside your page (see `docs/GATEWAY.md`). The page tells your page the status for the screen only; decide on your server.

## Methods

| Method | Does |
|---|---|
| `createOrder({orderId, amount, note?, ttlSeconds?, returnUrl?, metadata?})` | Make an order. Same `orderId` + amount returns the same order, so a retry after a timeout is safe. A different amount is `ORDER_AMOUNT_MISMATCH`. Metadata of a repeat request is ignored. |
| `getOrder(id)` | Read by the gateway id (`order_…`, the `id` field, not your `orderId`). Statuses: `CREATED PROCESSING PAID FAILED EXPIRED REVERSED CANCELLED`. |
| `listOrders({status?, limit?})` | Array of orders. |
| `cancelOrder(id)` | Only while `CREATED` with no payment started; otherwise `ORDER_NOT_CANCELLABLE` (409). Idempotent. |
| `refund(id, {refundId, amount?, reason?, pin})` | Needs the shop's UPI PIN, used once and never stored: for a person at a console, not a script. |
| `createLink`, `listLinks`, `cancelLink` | Single-use payment links. |
| `listWebhooks`, `resendWebhook`, `testWebhook` | Delivery log, resend an abandoned one, test ping. |
| `listKeys`, `rotateKey({graceHours?})` | Keys (no secrets); a new key is shown once. |
| `verifyWebhook(rawBody, headers, {toleranceSeconds?})` | Returns the event or throws `GatewayError` (`BAD_SIGNATURE`, `STALE`, `BAD_CONFIG`). |

Amounts are rupees as text with at most two decimals (`toRupees` refuses more rather than rounding). Errors are `GatewayError` with `status`, `code` (the gateway's, or `NETWORK`, `BAD_AMOUNT`, `BAD_CONFIG`) and `body`.

## Rules worth keeping

- Decide "paid" only from the gateway: the webhook **and** `getOrder`. Never from the browser or the return URL.
- Verify against the **raw bytes**. Re-serialised JSON fails verification on purpose.
- A payment in doubt keeps the order `PROCESSING`; do not ship, do not cancel, do not call it failed.
- Keep keys and the webhook secret in server environment variables. Rotate with `rotateKey`.

## Using it from another site

Your other site's **server** calls `baseUrl`, so the gateway must be reachable from it, and the gateway must reach your webhook address. The customer's browser only opens the hosted checkout (`checkoutUrl`), so no cross-origin setup is needed for redirect or the framed overlay. Today that means the gateway running somewhere you host; hosting is open item E3 in `docs/FINISH.md`.

Branding: a shop's `brandName`, `brandColor` and `logoUrl` in `MERCHANTS_FILE` restyle its checkout (ADR-038).

## For AI agents

`agentgrid/agent` is an agent that pays from the reserve its payer blocked at their bank. Every request is signed, and the bank checks every payment.

```js
import { AgentClient, verifyPspJwt, pspRecordKey } from 'agentgrid/agent';
const agent = new AgentClient({ baseUrl: 'https://app.agentgrid.site', agentId, key });

await agent.pay({ to: 'shop@bank', amount: '49.00', idempotencyKey: crypto.randomUUID() });
const res = await agent.fetchPaying('https://api.example/data');    // pays an HTTP 402 once: x402 v2 or Agentgrid's own
const { payment_mandate } = await agent.payCartMandate(cartMandate);  // AP2
```

`agentgrid/ai` gives the same agent tools to an agent framework. You pass in the framework's helpers, so the SDK still has no dependencies:

```js
import { tool, jsonSchema } from 'ai';                               // Vercel AI SDK
import { vercelTools, langchainTools } from 'agentgrid/ai';
const tools = vercelTools(agent, { tool, jsonSchema });
// LangChain.js: langchainTools(agent, { tool }) with tool from '@langchain/core/tools'
```

## Tests

`npm test` (11 tests, no network). The webhook tests include a signature computed independently with `openssl`.
