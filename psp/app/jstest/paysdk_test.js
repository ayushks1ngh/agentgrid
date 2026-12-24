"use strict";
// Runs /sdk/pay.js (ADR-065) against a small stub of the DOM. Not a browser: it checks what
// the SDK decides (which frame, which messages it believes, when it closes), not how it looks.
const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");

const sdk = fs.readFileSync(path.join(__dirname, "../web/pay.js"), "utf8");
const BASE = "https://pay.example";

function load(markup = []) {
  const all = [], winL = {}, docL = {}, errors = [];
  const on = (map) => (t, fn) => { (map[t] = map[t] || []).push(fn); };
  const off = (map) => (t, fn) => { map[t] = (map[t] || []).filter(f => f !== fn); };
  function el(tag, attrs = {}) {
    const a = { ...attrs }, kids = [], events = [];
    const e = {
      tagName: tag.toUpperCase(), style: {}, textContent: "", type: "", onclick: null, removed: false, focused: 0, events,
      contentWindow: tag === "iframe" ? { frame: true } : undefined,
      setAttribute: (k, v) => { a[k] = String(v); }, getAttribute: k => (k in a ? a[k] : null), hasAttribute: k => k in a,
      appendChild: c => { kids.push(c); all.push(c); c.parent = e; return c; },
      replaceChildren: c => { kids.splice(0, kids.length, c); all.push(c); c.parent = e; },
      remove() { e.removed = true; }, focus() { e.focused++; }, dispatchEvent: ev => events.push(ev), closest: () => null, kids,
    };
    return e;
  }
  for (const m of markup) all.push(el(m.tag || "div", m.attrs));
  const html = el("html");
  const body = el("body");
  const document = {
    currentScript: { src: BASE + "/sdk/pay.js" }, readyState: "complete", activeElement: null, body, documentElement: html,
    createElement: el, addEventListener: on(docL), removeEventListener: off(docL),
    querySelector: () => null,
    querySelectorAll(sel) {
      const want = sel.match(/^\[([a-z-]+)\]/)[1], not = /:not\(\[([a-z-]+)\]\)/.exec(sel);
      return all.filter(e => e.hasAttribute(want) && !(not && e.hasAttribute(not[1])));
    },
  };
  const ctx = { document, URL, console: { error: m => errors.push(m) }, CustomEvent: class { constructor(t, o) { this.type = t; this.detail = o.detail; } } };
  ctx.window = ctx;
  ctx.addEventListener = on(winL);
  ctx.removeEventListener = off(winL);
  vm.createContext(ctx);
  vm.runInContext(sdk, ctx);
  const frames = () => all.filter(e => e.tagName === "IFRAME");
  const send = (frame, data, origin = BASE) => (winL.message || []).forEach(fn => fn({ source: frame.contentWindow, origin, data }));
  const key = k => (docL.keydown || []).forEach(fn => fn({ key: k }));
  return { OpenUPI: ctx.OpenUPI, all, frames, send, key, el, html, errors, listeners: () => (winL.message || []).length };
}

test("the modal points at our checkout and believes only our checkout in that frame", () => {
  const p = load();
  const got = [];
  p.OpenUPI.checkout({ orderId: "order_abc123", onStatus: s => got.push("status:" + s), onSuccess: id => got.push("paid:" + id) });
  const [f] = p.frames();
  assert.equal(f.src, BASE + "/checkout/order_abc123?theme=light");
  p.send(f, { type: "openupi", status: "PAID", orderId: "order_abc123" }, "https://evil.example"); // another origin
  p.send({ contentWindow: {} }, { type: "openupi", status: "PAID", orderId: "order_abc123" });    // another frame
  p.send(f, { type: "other", status: "PAID" });
  assert.deepEqual(got, []);
  p.send(f, { type: "openupi", status: "PAID", orderId: "order_abc123" });
  p.send(f, { type: "openupi", status: "PAID", orderId: "order_abc123" }); // checkout says it again
  assert.deepEqual(got, ["status:PAID", "paid:order_abc123", "status:PAID"]);
});

test("ids that are not ours are refused before any frame is made", () => {
  const p = load();
  for (const bad of ["../console", "order_abc123/../../login", "order_XYZ", "", "link_zz"]) {
    assert.throws(() => p.OpenUPI.checkout({ orderId: bad }), /orderId/);
  }
  assert.throws(() => p.OpenUPI.mount(p.el("div"), { linkId: "link_abc123" }), /orderId/); // links only open as a modal
  assert.equal(p.frames().length, 0);
});

test("checkout takes the page's theme unless the shop picks one", () => {
  const p = load();
  p.OpenUPI.checkout({ orderId: "order_abc123", theme: "dark" });
  p.OpenUPI.checkout({ orderId: "order_abc123", theme: "<script>" });
  assert.deepEqual(p.frames().map(f => f.src.split("?")[1]), ["theme=dark", "theme=light"]);
});

test("a payment link opens as a modal through the link address", () => {
  const p = load();
  p.OpenUPI.checkout({ linkId: "link_abc123" });
  assert.equal(p.frames()[0].src, BASE + "/pay/link_abc123?theme=light");
});

test("the modal closes when checkout asks, or on Esc, and gives back scroll and focus", () => {
  for (const how of ["message", "escape"]) {
    const p = load();
    p.html.style.overflow = "auto";
    let closed = 0;
    const handle = p.OpenUPI.checkout({ orderId: "order_abc123", onClose: () => closed++ });
    const [f] = p.frames();
    assert.equal(p.html.style.overflow, "hidden");
    if (how === "message") p.send(f, { type: "openupi", close: true, orderId: "order_abc123" });
    else p.key("Escape");
    assert.ok(f.removed, how);
    assert.equal(p.html.style.overflow, "auto", how);
    assert.equal(closed, 1, how);
    assert.equal(p.listeners(), 0, how + ": the message listener was left behind");
    p.key("Escape");
    handle.close(); // the shop's own code closing it too
    assert.equal(closed, 1, how + ": closed twice");
  }
});

test("inline checkout sizes to what checkout reports, within limits", () => {
  const p = load();
  const box = p.el("div");
  const m = p.OpenUPI.mount(box, { orderId: "order_abc123" });
  const [f] = p.frames();
  assert.equal(f.src, BASE + "/checkout/order_abc123?theme=light&embed=inline");
  p.send(f, { type: "openupi", orderId: "order_abc123", height: 640.4 });
  assert.equal(f.style.height, "641px");
  for (const h of [10, 99999, "700"]) p.send(f, { type: "openupi", height: h });
  assert.equal(f.style.height, "641px");
  p.send(f, { type: "openupi", height: 700 }, "https://evil.example");
  assert.equal(f.style.height, "641px");
  m.destroy();
  assert.ok(f.removed);
  assert.equal(p.listeners(), 0);
});

test("the markup forms make a styled button and an inline checkout, and report as events", () => {
  const p = load([
    { tag: "button", attrs: { "data-openupi-button": "order_abc123", "data-amount": "499.00" } },
    { tag: "div", attrs: { "data-openupi-inline": "order_def456" } },
    { tag: "button", attrs: { "data-openupi-button": "javascript:alert(1)" } },
  ]);
  const [btn, box, bad] = p.all;
  assert.equal(btn.textContent, "Pay ₹499.00 with UPI");
  assert.ok(btn.hasAttribute("data-openupi-ready"));
  assert.equal(p.errors.length, 1, "the bad id is reported");
  assert.equal(bad.textContent, "");
  const inline = p.frames()[0];
  assert.equal(inline.src, BASE + "/checkout/order_def456?theme=light&embed=inline");
  p.send(inline, { type: "openupi", status: "PAID", orderId: "order_def456" });
  assert.deepEqual(box.events.map(e => e.type), ["openupi:status", "openupi:paid"]);
  btn.onclick({ preventDefault() {} });
  const modal = p.frames()[1];
  assert.equal(modal.src, BASE + "/checkout/order_abc123?theme=light");
  p.key("Escape");
  assert.ok(modal.removed);
  assert.equal(btn.focused, 1, "focus goes back to the button that opened checkout");
  p.OpenUPI.scan(); // a second scan does not make a second frame
  assert.equal(p.frames().length, 2);
});
