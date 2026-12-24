// What the checkout page tells a customer for each state of an order, and where "back to the shop"
// goes. Plain functions with no DOM, tested with node (psp/app/jstest).
(function (root) {
  "use strict";

  // The words come from the catalogue (i18n.js, ADR-067), loaded before this file.
  const I18N = root.OpenUPII18n || (typeof require === 'function' ? require('./i18n.js') : null);

  // describe says what to show, in lang (default English). The rule that matters: an order whose
  // payment the banks have not confirmed is PROCESSING and is never shown as failed or expired, and
  // never offers a second payment.
  function describe(o, lang) {
    lang = lang || 'en';
    const T = (k, v) => I18N.t(lang, k, v);
    const amount = I18N.money(lang, o.amount, o.currency);
    switch (o.status) {
      case 'PAID':
        return { tone: 'ok', title: T('state.paid.title'), text: T('state.paid.text', { amount, merchant: o.merchant }), final: true, canPay: false, poll: false };
      case 'PROCESSING':
        return { tone: 'wait', title: T('state.processing.title'), text: T('state.processing.text'), final: false, canPay: false, poll: true };
      case 'FAILED':
        return { tone: 'bad', title: T('state.failed.title'), text: (o.message || T('state.failed.retry')) + ' ' + T('state.failed.tail'), final: false, canPay: true, poll: false };
      case 'EXPIRED':
        return { tone: 'bad', title: T('state.expired.title'), text: T('state.expired.text'), final: true, canPay: false, poll: false };
      case 'CANCELLED':
        return { tone: 'info', title: T('state.cancelled.title'), text: T('state.cancelled.text'), final: true, canPay: false, poll: false };
      case 'REVERSED':
        return { tone: 'info', title: T('state.reversed.title'), text: T('state.reversed.text'), final: true, canPay: false, poll: false };
      default:
        return { tone: '', title: T('state.open.title', { amount }), text: o.note || '', final: false, canPay: true, poll: false };
    }
  }

  // Whether to ask for the phone before the card. Never both at once.
  function step(o) {
    const d = describe(o);
    if (!d.canPay) return 'none';
    return o.otpRequired && !o.otpVerified ? 'phone' : 'pay';
  }

  // returnLink is the shop's returnUrl with the order id and a status hint added, or null if the
  // address is not an http(s) one. The hint is for the screen; the shop decides from its own server.
  function returnLink(returnUrl, o) {
    try {
      const u = new URL(returnUrl);
      if (u.protocol !== 'https:' && u.protocol !== 'http:') return null;
      u.searchParams.set('order', o.id);
      u.searchParams.set('status', String(o.status).toLowerCase());
      return u.toString();
    } catch (e) { return null; }
  }

  // countdown formats the seconds left as m:ss, never below zero.
  function countdown(expiresAtMs, nowMs) {
    const s = Math.max(0, Math.round((expiresAtMs - nowMs) / 1000));
    return Math.floor(s / 60) + ':' + String(s % 60).padStart(2, '0');
  }

  // safeBrand returns the shop's branding only in a form that is safe to put on the page, or null. The
  // server has checked it already; this is the second check, so a wrong answer can never reach CSS or HTML.
  // The colour is #rgb or #rrggbb; the logo an https address of at most 300 characters without credentials.
  function safeBrand(b) {
    if (!b || typeof b !== 'object') return null;
    const out = {};
    if (typeof b.name === 'string' && b.name.length <= 60 && !/[\u0000-\u001f\u007f]/.test(b.name)) out.name = b.name;
    if (typeof b.color === 'string' && /^#([0-9a-fA-F]{3}|[0-9a-fA-F]{6})$/.test(b.color)) out.color = b.color;
    if (typeof b.logoUrl === 'string' && b.logoUrl.length <= 300 && !/[\s"'<>\\`{}|^]/.test(b.logoUrl)) {
      try {
        const u = new URL(b.logoUrl);
        if (u.protocol === 'https:' && u.hostname && !u.username && !u.password) out.logoUrl = b.logoUrl;
      } catch (e) { /* not an address */ }
    }
    // The rest of the look (ADR-066): fixed lists and small numbers only.
    if (typeof b.color2 === 'string' && /^#([0-9a-fA-F]{3}|[0-9a-fA-F]{6})$/.test(b.color2)) out.color2 = b.color2;
    if (Number.isInteger(b.radius) && b.radius >= 0 && b.radius <= 24) out.radius = b.radius;
    if (['system', 'rounded', 'serif', 'mono'].includes(b.font)) out.font = b.font;
    if (['auto', 'light', 'dark'].includes(b.appearance)) out.appearance = b.appearance;
    if (typeof b.support === 'string' && b.support.length <= 120 && !/[\u0000-\u001f\u007f]/.test(b.support)) out.support = b.support;
    return Object.keys(out).length ? out : null;
  }

  // brandColors turns a checked #rgb/#rrggbb colour into the accent, a second accent (the same colour
  // mixed a quarter of the way towards white, for the gradient) and a readable ink for text on it.
  // Returns null for anything that is not a valid colour. Only #rrggbb strings built here are used in CSS.
  function brandColors(hex) {
    if (typeof hex !== 'string' || !/^#([0-9a-fA-F]{3}|[0-9a-fA-F]{6})$/.test(hex)) return null;
    let h = hex.slice(1).toLowerCase();
    if (h.length === 3) h = h.split('').map(ch => ch + ch).join('');
    const c = [0, 2, 4].map(i => parseInt(h.slice(i, i + 2), 16));
    const to = n => Math.round(n).toString(16).padStart(2, '0');
    const mix = c.map(v => v + (255 - v) * 0.25);
    const lin = v => { v /= 255; return v <= 0.03928 ? v / 12.92 : Math.pow((v + 0.055) / 1.055, 2.4); };
    const lum = 0.2126 * lin(c[0]) + 0.7152 * lin(c[1]) + 0.0722 * lin(c[2]);
    return { accent: '#' + h, accent2: '#' + mix.map(to).join(''), ink: lum > 0.4 ? '#0b0d10' : '#ffffff' };
  }

  const api = { describe, step, returnLink, countdown, safeBrand, brandColors };
  if (typeof module !== 'undefined' && module.exports) module.exports = api;
  else root.CheckoutLib = api;
})(typeof window !== 'undefined' ? window : globalThis);
