// A complete shop in one file, using only the SDK and Node's own http module.
//   GATEWAY_URL=http://localhost:9000 GATEWAY_KEY=gk_test_... WEBHOOK_SECRET=... node server.js
// What it shows: make an order on the server, send the customer to the hosted checkout, and decide
// "paid" ONLY from the gateway (the webhook, confirmed by reading the order), never from the browser.
import http from 'node:http';
import { readFile } from 'node:fs/promises';
import { randomUUID } from 'node:crypto';
import { GatewayClient, GatewayError } from '../../index.js';

const PORT = Number(process.env.PORT || 3000);
const SELF = process.env.SELF_URL || `http://localhost:${PORT}`;
const gw = new GatewayClient({
  baseUrl: process.env.GATEWAY_URL || 'http://localhost:9000',
  apiKey: process.env.GATEWAY_KEY,
  webhookSecret: process.env.WEBHOOK_SECRET || '',
});

const PRODUCTS = { tee: { name: 'T-shirt', price: '499.00' }, mug: { name: 'Mug', price: '249.00' } };
const fulfilled = new Map();   // gateway order id -> what we did (a real shop writes to its database)
const seenDeliveries = new Set(); // webhook ids already handled: retries carry the same id

async function readBody(req) { const parts = []; for await (const c of req) parts.push(c); return Buffer.concat(parts); }
const json = (res, status, data) => { res.writeHead(status, { 'Content-Type': 'application/json' }); res.end(JSON.stringify(data)); };

http.createServer(async (req, res) => {
  const url = new URL(req.url, SELF);
  try {
    if (req.method === 'GET' && url.pathname === '/') {
      res.writeHead(200, { 'Content-Type': 'text/html; charset=utf-8' });
      return res.end(await readFile(new URL('./public/index.html', import.meta.url)));
    }
    if (req.method === 'GET' && url.pathname === '/api/products') return json(res, 200, PRODUCTS);

    // 1. The customer pressed Buy. The price comes from OUR table, never from the browser.
    if (req.method === 'POST' && url.pathname === '/api/checkout') {
      const { sku } = JSON.parse((await readBody(req)).toString() || '{}');
      const p = PRODUCTS[sku];
      if (!p) return json(res, 400, { error: 'unknown product' });
      const order = await gw.createOrder({
        orderId: `shop-${randomUUID()}`, amount: p.price, note: p.name,
        returnUrl: `${SELF}/?back=1`, metadata: { sku },
      });
      return json(res, 200, { id: order.id, checkoutUrl: order.checkoutUrl });
    }

    // 2. The page asks us how the order is going. We ask the gateway; the browser's word is never used.
    if (req.method === 'GET' && url.pathname.startsWith('/api/orders/')) {
      const o = await gw.getOrder(decodeURIComponent(url.pathname.slice('/api/orders/'.length)));
      return json(res, 200, { status: o.status, message: o.message, fulfilled: fulfilled.has(o.id) });
    }

    // 3. The gateway tells us. Verify against the raw bytes, deduplicate, then confirm by reading the order.
    if (req.method === 'POST' && url.pathname === '/webhook') {
      const raw = await readBody(req);
      let ev;
      try { ev = gw.verifyWebhook(raw, req.headers); }
      catch (e) { console.warn('webhook refused:', e.code); return json(res, 400, { error: e.code }); }
      if (seenDeliveries.has(ev.deliveryId)) return json(res, 200, { duplicate: true });
      if (ev.event === 'order.paid') {
        const o = await gw.getOrder(ev.id); // a valid signature proves who sent it, not that money arrived
        if (o.status === 'PAID' && !fulfilled.has(o.id)) {
          fulfilled.set(o.id, { sku: o.metadata?.sku, at: new Date().toISOString() });
          console.log(`fulfilling ${o.orderId} (${o.amount})`);
        }
      }
      seenDeliveries.add(ev.deliveryId); // only after we handled it, so a failure is retried by the gateway
      return json(res, 200, { ok: true });
    }
    json(res, 404, { error: 'not found' });
  } catch (e) {
    if (e instanceof GatewayError) { console.warn('gateway:', e.code || e.status, e.message); return json(res, 502, { error: 'the payment service said: ' + e.message }); }
    console.error(e); json(res, 500, { error: 'server error' });
  }
}).listen(PORT, () => console.log(`shop on ${SELF}`));
