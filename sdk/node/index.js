// Agentgrid server SDK. Zero dependencies; needs Node 18+ (global fetch, node:crypto).
// Use it on your server only: it holds your API key and webhook secret.
import { createHmac, timingSafeEqual } from 'node:crypto';

export class GatewayError extends Error {
  constructor(message, { status = 0, code = '', body = null } = {}) {
    super(message);
    this.name = 'GatewayError';
    this.status = status; // HTTP status, 0 when the request never got an answer
    this.code = code;     // the gateway's code (ORDER_AMOUNT_MISMATCH, ...) or one of ours (BAD_SIGNATURE, ...)
    this.body = body;
  }
}

// "499", 499, "499.5" -> "499.00". More than two decimals is refused rather than rounded.
export function toRupees(amount) {
  const s = String(amount).trim();
  if (!/^\d+(\.\d{1,2})?$/.test(s)) throw new GatewayError(`amount must be rupees with at most two decimals, got ${JSON.stringify(amount)}`, { code: 'BAD_AMOUNT' });
  const [r, p = ''] = s.split('.');
  return `${r}.${p.padEnd(2, '0')}`;
}

export class GatewayClient {
  /**
   * @param {{baseUrl: string, apiKey: string, webhookSecret?: string, timeoutMs?: number, fetch?: typeof fetch}} opts
   */
  constructor({ baseUrl, apiKey, webhookSecret = '', timeoutMs = 15000, fetch: f = globalThis.fetch } = {}) {
    if (!baseUrl) throw new GatewayError('baseUrl is required', { code: 'BAD_CONFIG' });
    if (!apiKey) throw new GatewayError('apiKey is required', { code: 'BAD_CONFIG' });
    this.baseUrl = baseUrl.replace(/\/+$/, '');
    this.apiKey = apiKey;
    this.webhookSecret = webhookSecret;
    this.timeoutMs = timeoutMs;
    this._fetch = f;
  }

  async _call(method, path, body) {
    const ctl = new AbortController();
    const timer = setTimeout(() => ctl.abort(), this.timeoutMs);
    let res;
    try {
      res = await this._fetch(this.baseUrl + path, {
        method,
        headers: { Authorization: `Bearer ${this.apiKey}`, ...(body !== undefined && { 'Content-Type': 'application/json' }) },
        body: body === undefined ? undefined : JSON.stringify(body),
        signal: ctl.signal,
      });
    } catch (e) {
      throw new GatewayError(e.name === 'AbortError' ? 'the gateway did not answer in time' : `could not reach the gateway: ${e.message}`, { code: 'NETWORK' });
    } finally {
      clearTimeout(timer);
    }
    const data = await res.json().catch(() => null);
    if (!res.ok) throw new GatewayError((data && data.error) || res.statusText || 'request failed', { status: res.status, code: (data && data.code) || '', body: data });
    return data;
  }

  /** Make an order. The same orderId and amount returns the same order, so retrying after a timeout is safe. */
  createOrder({ orderId, amount, note, ttlSeconds, returnUrl, metadata }) {
    return this._call('POST', '/gw/v1/orders', { orderId, amount: toRupees(amount), note, ttlSeconds, returnUrl, metadata });
  }
  /** Read an order by the gateway's id (the `id` of createOrder's result, like order_ab12...). */
  getOrder(id) { return this._call('GET', `/gw/v1/orders/${encodeURIComponent(id)}`); }
  listOrders({ status, limit } = {}) {
    const q = new URLSearchParams();
    if (status) q.set('status', status);
    if (limit) q.set('limit', String(limit));
    const s = q.toString();
    return this._call('GET', '/gw/v1/orders' + (s ? '?' + s : '')).then(d => d.orders);
  }
  /** Cancel an order nobody has started paying. Needs a gateway with order cancel (see the gateway guide). */
  cancelOrder(id) { return this._call('POST', `/gw/v1/orders/${encodeURIComponent(id)}/cancel`, {}); }
  /** Refund needs the shop's UPI PIN, used once by the gateway and never stored. Meant for a person at a console, not a script. */
  refund(id, { refundId, amount, reason, pin }) {
    return this._call('POST', `/gw/v1/orders/${encodeURIComponent(id)}/refunds`, { refundId, amount: amount === undefined ? undefined : toRupees(amount), reason, pin });
  }
  createLink({ linkId, amount, note, ttlSeconds }) { return this._call('POST', '/gw/v1/links', { linkId, amount: toRupees(amount), note, ttlSeconds }); }
  listLinks() { return this._call('GET', '/gw/v1/links').then(d => d.links); }
  cancelLink(id) { return this._call('POST', `/gw/v1/links/${encodeURIComponent(id)}/cancel`, {}); }
  listWebhooks({ status } = {}) { return this._call('GET', '/gw/v1/webhooks' + (status ? '?status=' + encodeURIComponent(status) : '')).then(d => d.webhooks); }
  resendWebhook(orderId, deliveryId) { return this._call('POST', `/gw/v1/orders/${encodeURIComponent(orderId)}/webhooks/${encodeURIComponent(deliveryId)}/resend`, {}); }
  testWebhook() { return this._call('POST', '/gw/v1/webhooks/test', {}); }
  listKeys() { return this._call('GET', '/gw/v1/keys').then(d => d.keys); }
  rotateKey({ graceHours } = {}) { return this._call('POST', '/gw/v1/keys/rotate', { graceHours }); }

  /**
   * Check a webhook and return the event. Pass the RAW body (a Buffer or the exact string received), never
   * re-serialised JSON, and the request headers. Throws GatewayError with code BAD_SIGNATURE, STALE or BAD_CONFIG.
   * A valid signature proves who sent it, not that money arrived: confirm with getOrder before you ship, and
   * deduplicate on event.deliveryId (it is the same across retries).
   */
  verifyWebhook(rawBody, headers, { toleranceSeconds = 300, now = () => Date.now() } = {}) {
    if (!this.webhookSecret) throw new GatewayError('webhookSecret is required to verify webhooks', { code: 'BAD_CONFIG' });
    const h = name => { const v = headers[name] ?? headers[name.toLowerCase()]; return Array.isArray(v) ? v[0] : v; };
    const sig = h('X-Gateway-Signature-V2'), ts = h('X-Gateway-Timestamp');
    if (!sig || !ts) throw new GatewayError('missing signature headers', { code: 'BAD_SIGNATURE' });
    const body = Buffer.isBuffer(rawBody) ? rawBody : Buffer.from(String(rawBody), 'utf8');
    const want = createHmac('sha256', this.webhookSecret).update(Buffer.concat([Buffer.from(`${ts}.`), body])).digest();
    const got = Buffer.from(String(sig), 'hex');
    if (got.length !== want.length || !timingSafeEqual(got, want)) throw new GatewayError('signature does not match', { code: 'BAD_SIGNATURE' });
    const age = Math.abs(now() / 1000 - Number(ts));
    if (!(age <= toleranceSeconds)) throw new GatewayError('the webhook timestamp is too old or too new', { code: 'STALE' });
    try { return JSON.parse(body.toString('utf8')); } catch { throw new GatewayError('the webhook body is not JSON', { code: 'BAD_SIGNATURE' }); }
  }
}
