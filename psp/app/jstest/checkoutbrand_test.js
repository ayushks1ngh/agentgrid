"use strict";
// Runs checkout.html's script (checkout.js) with a stub DOM that records what the page does with the brand: the CSS
// variables it sets, the logo element it builds, and the HTML it writes.
const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");

const script = fs.readFileSync(path.join(__dirname, "../web/checkout.js"), "utf8");
const lib = fs.readFileSync(path.join(__dirname, "../web/checkoutlib.js"), "utf8");

async function render(order) {
  const card = { innerHTML: "", querySelector: () => null };
  const css = {}, classes = new Set(), appended = [];
  const slot = { appendChild: el => appended.push(el) };
  const root = { dataset: {}, style: { setProperty: (k, v) => { css[k] = v; }, removeProperty: k => { delete css[k]; } }, classList: { add: c => classes.add(c), remove: c => classes.delete(c) } };
  const doc = {
    title: "Pay", documentElement: root,
    getElementById: id => id === "c" ? card : id === "brand-logo" && card.innerHTML.includes('id="brand-logo"') ? slot : { focus() {}, querySelector: () => ({}), value: "", textContent: "", href: "" },
    createElement: tag => ({ tag, remove() { this.removed = true; } }),
  };
  const ctx = { console, URL, URLSearchParams, encodeURIComponent, Date, JSON, Promise, String, Number, Math, setTimeout: () => 0, setInterval: () => 1, document: doc };
  ctx.window = ctx; ctx.parent = ctx; ctx.location = { pathname: "/checkout/order_abc", search: "", href: "" };
  ctx.fetch = async () => ({ ok: true, status: 200, json: async () => order });
  vm.createContext(ctx);
  vm.runInContext(fs.readFileSync(path.join(__dirname, "../web/i18n.js"), "utf8"), ctx);
  vm.runInContext(lib, ctx);
  vm.runInContext(script, ctx);
  for (let i = 0; i < 20; i++) await new Promise(r => setImmediate(r));
  return { html: card.innerHTML, css, classes, appended, doc };
}

const O = (o) => ({ id: "order_abc", merchant: "Dev Shop", amount: "10.00", note: "", status: "CREATED", message: "", expiresAt: new Date(Date.now() + 300000).toISOString(), returnUrl: "", otpRequired: false, otpVerified: false, ...o });

test("a branded order sets the accent variables, shows the name and builds the logo through the DOM", async () => {
  const r = await render(O({ brand: { name: "Teal <b>Goods</b>", color: "#0f766e", logoUrl: "https://cdn.example.com/l.png" } }));
  assert.equal(r.css["--accent"], "#0f766e");
  assert.match(r.css["--accent-2"], /^#[0-9a-f]{6}$/);
  assert.match(r.css["--btn-ink"], /^#[0-9a-f]{6}$/);
  assert.ok(r.classes.has("branded"));
  assert.match(r.html, /Teal &lt;b&gt;Goods&lt;\/b&gt;/, "the name is escaped");
  assert.doesNotMatch(r.html, /<b>Goods/);
  assert.doesNotMatch(r.html, /cdn\.example\.com/, "the logo address is never written into markup");
  assert.doesNotMatch(r.html, /<img/);
  assert.equal(r.appended.length, 1);
  const img = r.appended[0];
  assert.equal(img.tag, "img");
  assert.equal(img.src, "https://cdn.example.com/l.png");
  assert.equal(img.referrerPolicy, "no-referrer");
  assert.match(img.alt, /logo/);
});

test("a brand that fails the page's check is ignored completely", async () => {
  const r = await render(O({ brand: { name: "x", color: "red;}</style>", logoUrl: "javascript:alert(1)" } }));
  assert.deepEqual(r.css, {});
  assert.equal(r.appended.length, 0);
  assert.doesNotMatch(r.html, /javascript|<\/style>/);
  assert.equal((await render(O({ brand: { color: "#fff;x", logoUrl: "http://x.example/l.png" } }))).appended.length, 0);
});

test("without a brand the page touches no styles and builds no logo", async () => {
  const r = await render(O({}));
  assert.deepEqual(r.css, {});
  assert.equal(r.classes.size, 0);
  assert.equal(r.appended.length, 0);
  assert.match(r.html, /Dev Shop/);
});

test("a cancelled order shows as cancelled with no payment form", async () => {
  const r = await render(O({ status: "CANCELLED", message: "This order was cancelled. Nothing was charged." }));
  assert.match(r.html, /This order was cancelled/);
  assert.doesNotMatch(r.html, /pay-form|UPI PIN/);
  assert.doesNotMatch(r.html, /Time left to pay/);
});
