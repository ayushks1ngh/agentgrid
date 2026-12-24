import test from 'node:test';
import assert from 'node:assert/strict';
import http from 'node:http';
import { generateKeyPairSync, sign, verify, createPublicKey } from 'node:crypto';
import { AgentClient, signingString, publicKeyOf, verifyReceipt, requirePayment } from '../agent.js';

const VECTOR = 'agentgrid-v1\nPOST\n/agent/v1/pay\n1700000000\nnonce-0123456789abcdef\n015abd7f5cc57a2dd94b7590f04ad8084273905ee33ec5cebeae62276a97f862';

test('the signing text matches the PSP\'s', () => {
  assert.equal(signingString('POST', '/agent/v1/pay', 1700000000, 'nonce-0123456789abcdef', '{"a":1}'), VECTOR);
});

test('every request is signed so the PSP can check it', async () => {
  const seed = Buffer.alloc(32, 7).toString('base64url');
  const pub = createPublicKey({ key: Buffer.concat([Buffer.from('302a300506032b6570032100', 'hex'), Buffer.from(publicKeyOf(seed), 'base64url')]), format: 'der', type: 'spki' });
  const seen = [];
  const srv = http.createServer((req, rsp) => {
    let b = ''; req.on('data', c => b += c);
    req.on('end', () => {
      const h = req.headers;
      const ok = verify(null, Buffer.from(signingString(req.method, req.url, h['agent-timestamp'], h['agent-nonce'], b)), pub, Buffer.from(h['agent-signature'], 'base64url'));
      seen.push({ ok, id: h['agent-id'], nonce: h['agent-nonce'] });
      rsp.writeHead(200, { 'Content-Type': 'application/json' }); rsp.end(JSON.stringify({ state: 'SUCCESS' }));
    });
  });
  await new Promise(r => srv.listen(0, '127.0.0.1', r));
  const c = new AgentClient({ baseUrl: `http://127.0.0.1:${srv.address().port}`, agentId: 'agt_1', key: seed });
  await c.pay({ to: 'shop@bank', amount: 49, idempotencyKey: 'k1' });
  await c.reserve();
  srv.close();
  assert.equal(seen.length, 2);
  assert.ok(seen.every(s => s.ok && s.id === 'agt_1'));
  assert.notEqual(seen[0].nonce, seen[1].nonce);
  await assert.rejects(() => c.pay({ to: 'shop@bank', amount: 1 }), /idempotencyKey/);
});

test('an API charges per call: 402 first, then the receipt is checked once', () => {
  const psp = generateKeyPairSync('ed25519');
  const recordKey = psp.publicKey.export({ format: 'der', type: 'spki' }).subarray(12).toString('base64url');
  const mw = requirePayment({ payTo: 'api@bank', amount: '0.50', recordKey });
  const run = headers => {
    const res = { statusCode: 200, headers: {}, body: '', setHeader(k, v) { this.headers[k] = v; }, end(b) { this.body = b; } };
    let passed = false;
    mw({ headers: { host: 'api.example', ...headers }, url: '/v1/search' }, res, () => { passed = true; });
    return { res, passed };
  };
  const first = run({});
  assert.equal(first.res.statusCode, 402);
  const req = JSON.parse(first.res.body);
  const receiptFor = (over = {}) => {
    const rec = Buffer.from(JSON.stringify({ type: 'x402-receipt', txnId: 't1', agent: 'agt_1', payTo: 'api@bank', amount: 50, resource: req.resource, nonce: req.nonce, paidAt: 'now', ...over }));
    return Buffer.from(JSON.stringify({ record: rec.toString('base64url'), signature: sign(null, rec, psp.privateKey).toString('base64url') })).toString('base64url');
  };
  assert.equal(verifyReceipt(receiptFor(), recordKey).nonce, req.nonce);
  assert.equal(run({ 'x-payment': receiptFor({ amount: 1 }) }).passed, false, 'a receipt for less is refused');
  assert.equal(run({ 'x-payment': receiptFor() }).passed, true);
  assert.equal(run({ 'x-payment': receiptFor() }).passed, false, 'a receipt is accepted once');
  const forged = generateKeyPairSync('ed25519');
  const rec = Buffer.from(JSON.stringify({ type: 'x402-receipt', payTo: 'api@bank', amount: 50, resource: req.resource, nonce: req.nonce }));
  assert.throws(() => verifyReceipt({ record: rec.toString('base64url'), signature: sign(null, rec, forged.privateKey).toString('base64url') }, recordKey));
});

// ---- ADR-099: the shared vectors, AP2 and x402 v2 helpers, and framework tools ----
import { readFileSync } from 'node:fs';
import { verifyPspJwt, agentKey } from '../agent.js';
import { agentTools, vercelTools, langchainTools } from '../ai.js';

const V = JSON.parse(readFileSync(new URL('../../conformance/vectors.json', import.meta.url))).agent;

test('the shared agent vectors: signing text, signature, receipt and JWT', () => {
  const s = V.signing;
  assert.equal(signingString(s.method, s.path, s.timestamp, s.nonce, s.body), s.string);
  assert.equal(publicKeyOf(s.seed), s.publicKey);
  assert.equal(sign(null, Buffer.from(s.string), agentKey(s.seed)).toString('base64url'), s.signature);
  assert.equal(verifyReceipt(V.receipt.ok, V.pspRecordKey).amount, 50);
  assert.throws(() => verifyReceipt(V.receipt.tampered, V.pspRecordKey));
  assert.equal(verifyPspJwt(V.jwt.ok, V.pspRecordKey).sub, V.jwt.sub);
  assert.throws(() => verifyPspJwt(V.jwt.tampered, V.pspRecordKey));
});

test('fetchPaying answers an x402 v2 402 with PAYMENT-SIGNATURE', async () => {
  const calls = [];
  const fake = async (url, init = {}) => {
    calls.push({ url, init });
    if (url.endsWith('/agent/v1/x402/v2/authorize')) return new Response(JSON.stringify({ header: 'SIG' }), { status: 200 });
    if ((init.headers || {})['PAYMENT-SIGNATURE'] === 'SIG') return new Response('paid data', { status: 200 });
    const req = Buffer.from(JSON.stringify({ x402Version: 2, accepts: [{ scheme: 'exact', network: 'upi:in', amount: '50', asset: 'INR', payTo: 'api@bank' }] })).toString('base64');
    return new Response('', { status: 402, headers: { 'PAYMENT-REQUIRED': req } });
  };
  const c = new AgentClient({ baseUrl: 'https://psp.example', agentId: 'agt_1', key: Buffer.alloc(32, 3).toString('base64url'), fetch: fake });
  const res = await c.fetchPaying('https://api.example/data');
  assert.equal(await res.text(), 'paid data');
  const auth = calls.find(x => x.url.endsWith('/authorize'));
  assert.equal(JSON.parse(auth.init.body).paymentRequired.accepts[0].network, 'upi:in');
});

test('the tools wrap for the Vercel AI SDK and LangChain without either installed', async () => {
  const client = { reserve: async () => ({ remaining: 100 }), pay: async a => ({ state: 'SUCCESS', ...a }) };
  const names = agentTools(client).map(t => t.name);
  assert.deepEqual(names, ['reserve_status', 'pay', 'pay_order', 'pay_cart_mandate', 'make_payment_token', 'approval_status', 'fetch_paid_api']);
  const v = vercelTools(client, { tool: t => t, jsonSchema: s => ({ wrapped: s }) });
  assert.equal(v.pay.inputSchema.wrapped.required.includes('idempotencyKey'), true);
  assert.deepEqual(await v.reserve_status.execute({}), { remaining: 100 });
  const l = langchainTools(client, { tool: (fn, o) => ({ ...o, invoke: fn }) });
  assert.equal(JSON.parse(await l[1].invoke({ to: 'a@b', amount: '1.00', idempotencyKey: 'k' })).state, 'SUCCESS');
  assert.throws(() => vercelTools(client, {}), /'ai' package/);
});
