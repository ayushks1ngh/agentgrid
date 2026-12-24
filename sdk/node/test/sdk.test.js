import test from 'node:test';
import assert from 'node:assert/strict';
import http from 'node:http';
import { createHmac } from 'node:crypto';
import { GatewayClient, GatewayError, toRupees } from '../index.js';

// A stand-in gateway that records what it was sent and answers from a script.
function stub(handler) {
  return new Promise(res => {
    const seen = [];
    const srv = http.createServer((req, rsp) => {
      let b = ''; req.on('data', c => b += c);
      req.on('end', () => {
        seen.push({ method: req.method, url: req.url, auth: req.headers.authorization, body: b ? JSON.parse(b) : undefined });
        const [status, data] = handler(req, b);
        rsp.writeHead(status, { 'Content-Type': 'application/json' }); rsp.end(JSON.stringify(data));
      });
    }).listen(0, '127.0.0.1', () => res({ seen, url: `http://127.0.0.1:${srv.address().port}`, close: () => srv.close() }));
  });
}

test('toRupees keeps two decimals and refuses more', () => {
  assert.equal(toRupees(499), '499.00');
  assert.equal(toRupees('499.5'), '499.50');
  assert.equal(toRupees('0.07'), '0.07');
  for (const bad of ['1.234', '-5', 'abc', '', '1e3', '1,000']) assert.throws(() => toRupees(bad), e => e.code === 'BAD_AMOUNT', bad);
});

test('createOrder sends the key, the amount as rupees text, and returns the order', async () => {
  const s = await stub(() => [200, { id: 'order_1', orderId: 'A1', status: 'CREATED' }]);
  const c = new GatewayClient({ baseUrl: s.url + '/', apiKey: 'k1' });
  const o = await c.createOrder({ orderId: 'A1', amount: 99, returnUrl: 'https://shop.example/done', metadata: { sku: 'x' } });
  assert.equal(o.id, 'order_1');
  assert.equal(s.seen[0].url, '/gw/v1/orders');
  assert.equal(s.seen[0].auth, 'Bearer k1');
  assert.deepEqual(s.seen[0].body, { orderId: 'A1', amount: '99.00', returnUrl: 'https://shop.example/done', metadata: { sku: 'x' } });
  s.close();
});

test('a gateway error becomes a GatewayError with status and code', async () => {
  const s = await stub(() => [409, { error: 'ORDER_AMOUNT_MISMATCH: this orderId already exists with a different amount', code: 'ORDER_AMOUNT_MISMATCH' }]);
  const c = new GatewayClient({ baseUrl: s.url, apiKey: 'k' });
  await assert.rejects(c.createOrder({ orderId: 'A', amount: 5 }), e => e instanceof GatewayError && e.status === 409 && e.code === 'ORDER_AMOUNT_MISMATCH');
  s.close();
});

test('ids are path-escaped, and list and cancel hit the documented routes', async () => {
  const s = await stub(() => [200, {}]);
  const c = new GatewayClient({ baseUrl: s.url, apiKey: 'k' });
  await c.getOrder('a/b'); await c.listOrders({ status: 'PAID', limit: 5 }); await c.cancelOrder('order_9');
  assert.deepEqual(s.seen.map(r => r.method + ' ' + r.url), ['GET /gw/v1/orders/a%2Fb', 'GET /gw/v1/orders?status=PAID&limit=5', 'POST /gw/v1/orders/order_9/cancel']);
  s.close();
});

test('an unreachable or slow gateway is a NETWORK error, not a hang', async () => {
  const c = new GatewayClient({ baseUrl: 'http://127.0.0.1:1', apiKey: 'k', timeoutMs: 500 });
  await assert.rejects(c.getOrder('x'), e => e.code === 'NETWORK');
  const slow = http.createServer(() => {}).listen(0, '127.0.0.1');
  await new Promise(r => slow.once('listening', r));
  const c2 = new GatewayClient({ baseUrl: `http://127.0.0.1:${slow.address().port}`, apiKey: 'k', timeoutMs: 100 });
  await assert.rejects(c2.getOrder('x'), e => e.code === 'NETWORK' && /in time/.test(e.message));
  slow.closeAllConnections(); slow.close();
});

const SECRET = 's3cret';
const BODY = '{"event":"ping","deliveryId":"d1","timestamp":"2023-11-14T22:13:20Z"}';
const TS = '1700000000';
const at = ms => () => ms;
const hdr = (sig, ts = TS) => ({ 'x-gateway-signature-v2': sig, 'x-gateway-timestamp': ts });

test('webhook: a known-answer signature (computed independently with openssl) is accepted', () => {
  const c = new GatewayClient({ baseUrl: 'http://x', apiKey: 'k', webhookSecret: SECRET });
  const ev = c.verifyWebhook(BODY, hdr('f6da6c592e200b77989456da3b10d76ce684b58a1443e439d7525c0e23a00609'), { now: at(1700000100000) });
  assert.equal(ev.event, 'ping');
  assert.equal(ev.deliveryId, 'd1');
});

test('webhook: the raw bytes are what is signed, as a Buffer or a string', () => {
  const c = new GatewayClient({ baseUrl: 'http://x', apiKey: 'k', webhookSecret: SECRET });
  const sig = createHmac('sha256', SECRET).update(`${TS}.${BODY}`).digest('hex');
  assert.equal(c.verifyWebhook(Buffer.from(BODY), hdr(sig), { now: at(1700000000000) }).event, 'ping');
  // whitespace changed = a different body = refused (this is why re-serialised JSON must never be verified)
  assert.throws(() => c.verifyWebhook(BODY.replace(',', ', '), hdr(sig), { now: at(1700000000000) }), e => e.code === 'BAD_SIGNATURE');
});

test('webhook: wrong secret, tampered body, missing or malformed signature are all refused', () => {
  const good = createHmac('sha256', SECRET).update(`${TS}.${BODY}`).digest('hex');
  const c = new GatewayClient({ baseUrl: 'http://x', apiKey: 'k', webhookSecret: SECRET });
  const other = new GatewayClient({ baseUrl: 'http://x', apiKey: 'k', webhookSecret: 'other' });
  const o = { now: at(1700000000000) };
  assert.throws(() => other.verifyWebhook(BODY, hdr(good), o), e => e.code === 'BAD_SIGNATURE');
  assert.throws(() => c.verifyWebhook(BODY.replace('d1', 'd2'), hdr(good), o), e => e.code === 'BAD_SIGNATURE');
  assert.throws(() => c.verifyWebhook(BODY, {}, o), e => e.code === 'BAD_SIGNATURE');
  assert.throws(() => c.verifyWebhook(BODY, hdr('zz'), o), e => e.code === 'BAD_SIGNATURE');
  assert.throws(() => c.verifyWebhook(BODY, hdr(good.slice(0, 10)), o), e => e.code === 'BAD_SIGNATURE');
});

test('webhook: a replayed (old) delivery is refused even with a valid signature; the timestamp is signed', () => {
  const good = createHmac('sha256', SECRET).update(`${TS}.${BODY}`).digest('hex');
  const c = new GatewayClient({ baseUrl: 'http://x', apiKey: 'k', webhookSecret: SECRET });
  assert.throws(() => c.verifyWebhook(BODY, hdr(good), { now: at(1700000000000 + 301000) }), e => e.code === 'STALE');
  assert.equal(c.verifyWebhook(BODY, hdr(good), { now: at(1700000000000 + 299000) }).event, 'ping');
  // moving the timestamp to look fresh breaks the signature
  assert.throws(() => c.verifyWebhook(BODY, hdr(good, '1700000500'), { now: at(1700000500000) }), e => e.code === 'BAD_SIGNATURE');
});

test('webhook: without a secret it refuses to verify instead of accepting everything', () => {
  const c = new GatewayClient({ baseUrl: 'http://x', apiKey: 'k' });
  assert.throws(() => c.verifyWebhook(BODY, hdr('00')), e => e.code === 'BAD_CONFIG');
});

test('list calls unwrap the gateway\'s {orders|links|webhooks|keys} objects into arrays', async () => {
  const s = await stub(req => req.url.startsWith('/gw/v1/orders') ? [200, { orders: [{ id: 'o1' }] }] : req.url.startsWith('/gw/v1/links') ? [200, { links: [{ id: 'l1' }] }] : req.url.startsWith('/gw/v1/webhooks') ? [200, { webhooks: [] }] : [200, { keys: [{ id: 'k' }] }]);
  const c = new GatewayClient({ baseUrl: s.url, apiKey: 'k' });
  assert.deepEqual(await c.listOrders(), [{ id: 'o1' }]);
  assert.deepEqual(await c.listLinks(), [{ id: 'l1' }]);
  assert.deepEqual(await c.listWebhooks(), []);
  assert.deepEqual(await c.listKeys(), [{ id: 'k' }]);
  s.close();
});

// The shared conformance cases (sdk/conformance/vectors.json), the same for every SDK (ADR-061).
import { readFileSync } from 'node:fs';
const V = JSON.parse(readFileSync(new URL('../../conformance/vectors.json', import.meta.url)));

test('conformance: amounts', () => {
  for (const [input, want] of V.rupees.ok) assert.equal(toRupees(input), want);
  for (const bad of V.rupees.bad) assert.throws(() => toRupees(bad), e => e.code === 'BAD_AMOUNT', bad);
});

test('conformance: requests', async () => {
  const s = await stub(() => [200, { orders: [], links: [], keys: [] }]);
  const gw = new GatewayClient({ baseUrl: s.url, apiKey: 'k' });
  try {
    for (const c of V.requests) {
      const a = c.args;
      const call = {
        createOrder: () => gw.createOrder(a), getOrder: () => gw.getOrder(a.id), listOrders: () => gw.listOrders(a),
        cancelOrder: () => gw.cancelOrder(a.id), refund: () => gw.refund(a.id, a), createLink: () => gw.createLink(a),
        cancelLink: () => gw.cancelLink(a.id), resendWebhook: () => gw.resendWebhook(a.orderId, a.deliveryId), rotateKey: () => gw.rotateKey(a),
      }[c.call];
      await call();
      const got = s.seen.pop();
      assert.equal(got.method, c.method, c.call);
      assert.equal(got.url, c.path, c.call);
      if (c.body) assert.deepEqual(got.body, c.body, c.call);
    }
  } finally { s.close(); }
});

test('conformance: webhooks', () => {
  const gw = new GatewayClient({ baseUrl: 'http://x', apiKey: 'k', webhookSecret: V.webhooks.secret });
  for (const c of V.webhooks.cases) {
    const headers = { 'x-gateway-timestamp': c.timestamp, ...(c.signature ? { 'x-gateway-signature-v2': c.signature } : {}) };
    const run = () => gw.verifyWebhook(c.body, headers, { now: () => c.now * 1000 });
    if (c.ok) assert.equal(run().deliveryId, 'd1', c.name);
    else assert.throws(run, e => e.code === c.error, c.name);
  }
});
