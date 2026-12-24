// Agentgrid for AI agents (ADR-087 to ADR-091). Zero dependencies; Node 18+.
//
// AgentClient: an agent that pays from the reserve its payer blocked at their bank. Every request
// is signed with the agent's Ed25519 key; the payer's bank checks every payment.
//
// requirePayment / verifyReceipt: for an API that charges agents per call with HTTP 402.
// verifyPspJwt: check an AP2 mandate's signature (ADR-099). Tools for agent frameworks: ./ai.js.
import { createHash, createPrivateKey, createPublicKey, randomBytes, sign, verify } from 'node:crypto';

const b64u = buf => Buffer.from(buf).toString('base64url');

/** The exact text an agent signs (see agentgrid.md). */
export function signingString(method, path, timestamp, nonce, body) {
  const sum = createHash('sha256').update(body || '').digest('hex');
  return ['agentgrid-v1', method, path, String(timestamp), nonce, sum].join('\n');
}

/** Turn a 32-byte Ed25519 seed (base64url) or a PEM into a private KeyObject. */
export function agentKey(key) {
  if (typeof key === 'object' && key.type === 'private') return key;
  const s = String(key).trim();
  if (s.startsWith('-----')) return createPrivateKey(s);
  const seed = Buffer.from(s, 'base64url');
  if (seed.length !== 32) throw new Error('an agent key is a 32-byte Ed25519 seed in base64url, or a PEM');
  // PKCS#8 wrapping of a raw Ed25519 seed.
  const der = Buffer.concat([Buffer.from('302e020100300506032b657004220420', 'hex'), seed]);
  return createPrivateKey({ key: der, format: 'der', type: 'pkcs8' });
}

/** The public half of an agent key, base64url, to give the payer when they register the agent. */
export function publicKeyOf(key) {
  const der = createPublicKey(agentKey(key)).export({ format: 'der', type: 'spki' });
  return b64u(der.subarray(der.length - 32));
}

export class AgentError extends Error {
  constructor(message, { status = 0, body = null } = {}) { super(message); this.name = 'AgentError'; this.status = status; this.body = body; }
}

export class AgentClient {
  /** @param {{baseUrl: string, agentId: string, key: string|import('node:crypto').KeyObject, fetch?: typeof fetch}} opts */
  constructor({ baseUrl, agentId, key, fetch: f = globalThis.fetch }) {
    if (!baseUrl || !agentId || !key) throw new AgentError('baseUrl, agentId and key are required');
    this.baseUrl = baseUrl.replace(/\/+$/, '');
    this.agentId = agentId;
    this.key = agentKey(key);
    this._fetch = f;
  }

  async _call(method, path, body) {
    const raw = body === undefined ? '' : JSON.stringify(body);
    const ts = Math.floor(Date.now() / 1000), nonce = b64u(randomBytes(18));
    const sig = sign(null, Buffer.from(signingString(method, path, ts, nonce, raw)), this.key);
    const res = await this._fetch(this.baseUrl + path, {
      method, body: raw || undefined,
      headers: { 'Content-Type': 'application/json', 'Agent-Id': this.agentId, 'Agent-Timestamp': String(ts), 'Agent-Nonce': nonce, 'Agent-Signature': b64u(sig) },
    });
    const data = await res.json().catch(() => null);
    if (!res.ok && res.status !== 202) throw new AgentError((data && data.error) || `HTTP ${res.status}`, { status: res.status, body: data });
    return { status: res.status, data };
  }

  /** Pay a UPI address. Same idempotencyKey = same payment. Returns {state:'NEEDS_APPROVAL', approval} above the cap. */
  async pay({ to, amount, note = '', idempotencyKey }) {
    if (!idempotencyKey) throw new AgentError('idempotencyKey is required: a new one per purchase, the same one to retry');
    return (await this._call('POST', '/agent/v1/pay', { to, amount: String(amount), note, idempotencyKey })).data;
  }
  /** Pay a shop's checkout order (order_...). */
  async payOrder(orderId) { return (await this._call('POST', '/agent/v1/checkout', { orderId })).data; }
  /** What the reserve allows now. */
  async reserve() { return (await this._call('GET', '/agent/v1/reserve')).data; }
  /** Whether the payer approved a waiting purchase. */
  async approval(id) { return (await this._call('GET', '/agent/v1/approvals/' + encodeURIComponent(id))).data; }
  /** A one-time token for one payee and amount, to hand to a shop's checkout. */
  async makeToken({ payee, amount, minutes = 15 }) { return (await this._call('POST', '/agent/v1/tokens', { payee, amount: String(amount), minutes })).data; }
  /** Pay an API's 402 requirement; returns the X-Payment header value. */
  async payApiCall(requirement) {
    const { status, data } = await this._call('POST', '/agent/v1/x402/pay', requirement);
    if (status !== 200) throw new AgentError('the payment did not go through', { status, body: data });
    return data.header;
  }
  /**
   * x402 version 2 (ADR-099): turn a 402's PaymentRequired (the decoded PAYMENT-REQUIRED header)
   * into the PAYMENT-SIGNATURE header value. Nothing is paid until the API settles it, once.
   */
  async x402Authorize(paymentRequired) {
    return (await this._call('POST', '/agent/v1/x402/v2/authorize', { paymentRequired })).data.header;
  }
  /** AP2 (ADR-099): pay a shop's CartMandate from the reserve; returns {payment_mandate, order}. */
  async payCartMandate(cartMandate, paymentMandateId) {
    const body = { cart_mandate: cartMandate };
    if (paymentMandateId) body.payment_mandate_id = paymentMandateId;
    return (await this._call('POST', '/agent/v1/ap2/pay', body)).data;
  }
  /** AP2: this agent's reserve as an IntentMandate, with the PSP's attestation. */
  async intentMandate() { return (await this._call('GET', '/agent/v1/ap2/intent')).data; }
  /**
   * fetch() that pays when an API answers 402, once, and retries. x402 version 2 (a
   * PAYMENT-REQUIRED header) is answered with PAYMENT-SIGNATURE; Agentgrid's own 402 body with
   * X-Payment and a receipt.
   * @param {string} url @param {RequestInit} [init]
   */
  async fetchPaying(url, init = {}) {
    let res = await this._fetch(url, init);
    if (res.status !== 402) return res;
    const v2 = res.headers && res.headers.get && res.headers.get('payment-required');
    if (v2) {
      const required = JSON.parse(Buffer.from(v2, 'base64').toString('utf8'));
      const sig = await this.x402Authorize(required);
      return this._fetch(url, { ...init, headers: { ...(init.headers || {}), 'PAYMENT-SIGNATURE': sig } });
    }
    const req = await res.json();
    const header = await this.payApiCall({ payTo: req.payTo, amount: req.amount, resource: req.resource, nonce: req.nonce });
    return this._fetch(url, { ...init, headers: { ...(init.headers || {}), 'X-Payment': header } });
  }
}

/** Check a receipt (the X-Payment header value, or {record, signature}) against the PSP's record key. */
export function verifyReceipt(receipt, pspRecordKey) {
  const r = typeof receipt === 'string' ? JSON.parse(Buffer.from(receipt, 'base64url').toString('utf8')) : receipt;
  const rec = Buffer.from(r.record, 'base64url');
  const spki = Buffer.concat([Buffer.from('302a300506032b6570032100', 'hex'), Buffer.from(pspRecordKey, 'base64url')]);
  const pub = createPublicKey({ key: spki, format: 'der', type: 'spki' });
  if (!verify(null, rec, pub, Buffer.from(r.signature, 'base64url'))) throw new AgentError('the receipt is not signed by this PSP');
  const paid = JSON.parse(rec.toString('utf8'));
  if (paid.type !== 'x402-receipt') throw new AgentError('not a pay-per-call receipt');
  return paid;
}

/**
 * Check a JWT the PSP signed (an AP2 merchant_authorization, user_authorization or attestation)
 * against its record key, and return the claims. An expired one is refused.
 */
export function verifyPspJwt(token, pspRecordKey, now = Date.now()) {
  const [h, p, s] = String(token).split('.');
  if (!h || !p || !s) throw new AgentError('not a compact JWT');
  const header = JSON.parse(Buffer.from(h, 'base64url').toString('utf8'));
  if (header.alg !== 'EdDSA') throw new AgentError('the JWT is not EdDSA');
  const spki = Buffer.concat([Buffer.from('302a300506032b6570032100', 'hex'), Buffer.from(pspRecordKey, 'base64url')]);
  const pub = createPublicKey({ key: spki, format: 'der', type: 'spki' });
  if (!verify(null, Buffer.from(h + '.' + p), pub, Buffer.from(s, 'base64url'))) throw new AgentError('the JWT is not signed by this PSP');
  const claims = JSON.parse(Buffer.from(p, 'base64url').toString('utf8'));
  if (typeof claims.exp === 'number' && now / 1000 >= claims.exp) throw new AgentError('the JWT has expired');
  return claims;
}

/** Fetch the PSP's record key from /.well-known/agent-keys. */
export async function pspRecordKey(pspBaseUrl, f = globalThis.fetch) {
  const res = await f(pspBaseUrl.replace(/\/+$/, '') + '/.well-known/agent-keys');
  const k = (await res.json()).keys.find(k => k.kid === 'psp-records');
  if (!k) throw new AgentError('the PSP publishes no record key');
  return k.x;
}

/**
 * Express/Connect-style middleware: answer 402 with a price until the request carries a receipt
 * for this resource, this price, this payee and a nonce issued here, used once.
 * @param {{payTo: string, amount: string|((req:any)=>string), recordKey: string, resourceOf?: (req:any)=>string, nonceTtlMs?: number}} o
 */
export function requirePayment({ payTo, amount, recordKey, resourceOf = req => `${req.protocol || 'http'}://${req.headers.host}${req.originalUrl || req.url}`, nonceTtlMs = 10 * 60 * 1000 }) {
  const issued = new Map(); // nonce -> {resource, amount, until}
  const used = new Set();
  const priceOf = req => (typeof amount === 'function' ? amount(req) : amount);
  const toPaise = a => Math.round(Number(a) * 100);
  return (req, res, next) => {
    const now = Date.now();
    for (const [n, v] of issued) if (v.until < now) issued.delete(n);
    const resource = resourceOf(req), price = priceOf(req);
    const header = req.headers['x-payment'];
    if (header) {
      try {
        const paid = verifyReceipt(header, recordKey);
        const want = issued.get(paid.nonce);
        if (want && !used.has(paid.nonce) && paid.payTo === payTo.toLowerCase() && paid.resource === want.resource && paid.amount === toPaise(want.amount)) {
          used.add(paid.nonce); issued.delete(paid.nonce);
          req.payment = paid;
          return next();
        }
      } catch { /* fall through to a fresh 402 */ }
    }
    const nonce = b64u(randomBytes(18));
    issued.set(nonce, { resource, amount: price, until: now + nonceTtlMs });
    res.statusCode = 402;
    res.setHeader('Content-Type', 'application/json');
    res.end(JSON.stringify({ payTo, amount: price, resource, nonce, how: 'Pay with an Agentgrid agent (agentgrid.site/agentgrid.md), then retry with X-Payment.' }));
  };
}
