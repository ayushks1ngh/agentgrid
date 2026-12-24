// Agentgrid payment tools for agent frameworks (ADR-099). Zero dependencies: pass in the framework's
// own helpers, so this works with whichever version you have installed.
//
//   Vercel AI SDK:  import { tool, jsonSchema } from 'ai';
//                   const tools = vercelTools(client, { tool, jsonSchema });
//                   await generateText({ model, tools, prompt });
//
//   LangChain.js:   import { tool } from '@langchain/core/tools';
//                   const tools = langchainTools(client, { tool });
//                   const agent = createReactAgent({ llm, tools });
//
// `client` is an AgentClient (./agent.js). Every tool pays from the reserve the payer blocked at
// their bank; the bank checks each payment, and anything over the cap waits for the payer.

const str = (description, extra = {}) => ({ type: 'string', description, ...extra });

/** The tools as plain {name, description, parameters (JSON Schema), execute(args)}. */
export function agentTools(client) {
  const obj = (properties, required = Object.keys(properties)) => ({ type: 'object', properties, required, additionalProperties: false });
  return [
    { name: 'reserve_status', description: 'How much this agent may still spend, the per-payment cap, the allowed payees and the end date. Amounts are in paise. Check before buying.',
      parameters: obj({}), execute: () => client.reserve() },
    { name: 'pay', description: 'Pay a UPI address from the reserve. Use a new idempotencyKey per purchase and the same one to retry. Above the cap the answer is NEEDS_APPROVAL: tell the person and check approval_status later.',
      parameters: obj({ to: str('UPI address, name@bank'), amount: str('Rupees, such as "49.00"'), note: str('What it is for'), idempotencyKey: str('New per purchase; the same to retry', { maxLength: 64 }) }, ['to', 'amount', 'idempotencyKey']),
      execute: a => client.pay(a) },
    { name: 'pay_order', description: "Pay a shop's checkout order by its id (order_…, from the checkout link).",
      parameters: obj({ orderId: str('order_…') }), execute: a => client.payOrder(a.orderId) },
    { name: 'pay_cart_mandate', description: "Pay an AP2 CartMandate a shop gave you (from its /gw/v1/public/orders/{id}/ap2-cart). Returns the AP2 PaymentMandate: keep it as the receipt.",
      parameters: obj({ cartMandate: { type: 'object', description: 'The CartMandate, as the shop gave it' } }), execute: a => client.payCartMandate(a.cartMandate) },
    { name: 'make_payment_token', description: "A one-time token for one payee and one exact amount, valid up to 60 minutes, for a shop's checkout (for example an ACP checkout's payment_data.token).",
      parameters: obj({ payee: str('UPI address of the shop'), amount: str('Rupees, exactly the total') }), execute: a => client.makeToken(a) },
    { name: 'approval_status', description: 'Whether the payer approved a purchase that was waiting for them.',
      parameters: obj({ id: str('The approval id from a NEEDS_APPROVAL answer') }), execute: a => client.approval(a.id) },
    { name: 'fetch_paid_api', description: 'GET a URL that may charge per call (HTTP 402, x402 v2 or Agentgrid). Pays once from the reserve if asked, then returns the response. Only use URLs the person asked for.',
      parameters: obj({ url: str('https URL') }),
      execute: async a => {
        const res = await client.fetchPaying(a.url);
        const text = await res.text();
        return { status: res.status, body: text.length > 4000 ? text.slice(0, 4000) + '…' : text };
      } },
  ];
}

/** Tools for the Vercel AI SDK: an object of name → tool(...). Pass { tool, jsonSchema } from 'ai'. */
export function vercelTools(client, { tool, jsonSchema }) {
  if (typeof tool !== 'function' || typeof jsonSchema !== 'function') throw new Error("pass { tool, jsonSchema } from the 'ai' package");
  const out = {};
  for (const t of agentTools(client)) {
    const schema = jsonSchema(t.parameters);
    // inputSchema is AI SDK 5's name; parameters is AI SDK 4's. Each version reads its own.
    out[t.name] = tool({ description: t.description, inputSchema: schema, parameters: schema, execute: t.execute });
  }
  return out;
}

/** Tools for LangChain.js: an array of tool(...). Pass { tool } from '@langchain/core/tools'. */
export function langchainTools(client, { tool }) {
  if (typeof tool !== 'function') throw new Error("pass { tool } from '@langchain/core/tools'");
  return agentTools(client).map(t => tool(async args => JSON.stringify(await t.execute(args || {})), { name: t.name, description: t.description, schema: t.parameters }));
}
