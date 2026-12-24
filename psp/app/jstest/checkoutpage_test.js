"use strict";
// Runs the real script of checkout.html (checkout.js) against a stub of the few browser functions it uses, and
// looks at the HTML it would put on screen. Not a browser: it cannot say how the page looks, only what it says.
const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");

const script = fs.readFileSync(path.join(__dirname, "../web/checkout.js"), "utf8");
const lib = fs.readFileSync(path.join(__dirname, "../web/checkoutlib.js"), "utf8");

async function render(order, { framed = false, search = "" } = {}) {
  const card = { innerHTML: "", getBoundingClientRect: () => ({ bottom: 612 }), querySelector: () => null };
  const posted = [];
  let timer = null, fetches = 0, current = order;
  const stub = () => ({ focus() {}, onsubmit: null, onclick: null, querySelector: () => ({ disabled: false }), value: "", textContent: "", href: "" });
  const ctx = { console, URL, URLSearchParams, encodeURIComponent, Date, JSON, Promise, String, Number, Math, setTimeout: () => 0, setInterval: fn => { timer = fn; return 1; } };
  ctx.window = ctx;
  ctx.parent = framed ? { postMessage: (m) => posted.push(m) } : ctx;
  ctx.location = { pathname: "/checkout/order_abc123", search, href: "" };
  const classes = new Set(), keys = [], dataset = {};
  ctx.addEventListener = (type, fn) => { if (type === "keydown") keys.push(fn); };
  ctx.document = { querySelector: () => null, getElementById: id => (id === "c" ? card : stub()), documentElement: { classList: { add: c => classes.add(c), remove() {} }, dataset, style: { setProperty() {}, removeProperty() {} } } };
  ctx.fetch = async () => { fetches++; return { ok: true, status: 200, json: async () => current }; };
  vm.createContext(ctx);
  vm.runInContext(fs.readFileSync(path.join(__dirname, "../web/i18n.js"), "utf8"), ctx);
  vm.runInContext(lib, ctx);
  vm.runInContext(script, ctx);
  for (let i = 0; i < 20; i++) await new Promise(r => setImmediate(r)); // let refresh() finish
  const settle = async () => { for (let i = 0; i < 20; i++) await new Promise(r => setImmediate(r)); };
  return {
    get html() { return card.innerHTML; }, posted, classes, dataset,
    press(key) { keys.forEach(fn => fn({ key })); },
    fetches: () => fetches,
    // The page's own timer, run once, after the server's answer has changed.
    async tick(next) { if (next) current = next; await timer(); await settle(); },
  };
}

const O = (o) => ({ id: "order_abc123", merchant: "Shop", amount: "499.00", note: "Invoice 7", status: "CREATED", message: "", expiresAt: new Date(Date.now() + 300000).toISOString(), returnUrl: "", otpRequired: false, otpVerified: false, ...o });

test("a new order asks for the address and PIN, with the amount on the button", async () => {
  const { html } = await render(O({}));
  assert.match(html, /id="pay-form"/);
  assert.match(html, /Pay ₹499\.00/);
  assert.match(html, /Time left to pay/);
  assert.doesNotMatch(html, /id="send-form"/);
});

test("with the phone check on, the phone comes first and the payment form is not shown", async () => {
  const { html } = await render(O({ otpRequired: true }));
  assert.match(html, /id="send-form"/);
  assert.doesNotMatch(html, /id="pay-form"/);
  const after = await render(O({ otpRequired: true, otpVerified: true }));
  assert.match(after.html, /id="pay-form"/);
  assert.doesNotMatch(after.html, /id="send-form"/);
});

test("an order the banks are still confirming never offers a second payment and is not shown as failed", async () => {
  const { html } = await render(O({ status: "PROCESSING" }));
  assert.match(html, /Confirming your payment/);
  assert.match(html, /Do not pay again/);
  assert.doesNotMatch(html, /id="pay-form"/);
  assert.doesNotMatch(html, /didn't go through|expired/i);
});

test("a failed payment can be tried again", async () => {
  const { html } = await render(O({ status: "FAILED", message: "The PIN was not right." }));
  assert.match(html, /didn&#39;t go through/);
  assert.match(html, /The PIN was not right\./);
  assert.match(html, /id="pay-form"/);
  assert.match(html, /role="alert"/);
});

test("a paid order thanks the customer and links back to the shop with the order id", async () => {
  const { html } = await render(O({ status: "PAID", returnUrl: "https://shop.example/thanks" }));
  assert.match(html, /Payment received/);
  assert.match(html, /₹499\.00 paid to Shop/);
  assert.match(html, /Continue to Shop/);
  assert.match(html, /href="https:\/\/shop\.example\/thanks\?order=order_abc123&amp;status=paid"/);
  assert.doesNotMatch(html, /id="pay-form"/);
  assert.doesNotMatch(html, /Time left to pay/);
});

test("expired and returned orders say what happened and offer no payment", async () => {
  const e = await render(O({ status: "EXPIRED" }));
  assert.match(e.html, /This order has expired/);
  assert.match(e.html, /Nothing was charged/);
  assert.doesNotMatch(e.html, /id="pay-form"/);
  const r = await render(O({ status: "REVERSED" }));
  assert.match(r.html, /Your payment was returned/);
});

test("a shop name or note with markup is shown as text, and an unsafe return link is dropped", async () => {
  const { html } = await render(O({ merchant: "<img src=x onerror=alert(1)>", status: "PAID", note: "<b>hi</b>", returnUrl: "javascript:alert(1)" }));
  assert.doesNotMatch(html, /<img/);
  assert.doesNotMatch(html, /<b>hi/);
  assert.match(html, /&lt;img src=x onerror=alert\(1\)&gt;/);
  assert.doesNotMatch(html, /javascript:/);
  assert.match(html, /You can close this page/);
});

test("inside the shop's frame the page reports the status and offers Close instead of a link", async () => {
  const { html, posted } = await render(O({ status: "PAID" }), { framed: true });
  assert.match(html, /id="x"/);
  assert.deepEqual(posted.map(p => [p.type, p.status, p.orderId]), [["openupi", "PAID", "order_abc123"]]);
});

test("while the banks confirm, the page asks again by itself and shows the result when it arrives", async () => {
  const p = await render(O({ status: "PROCESSING" }));
  assert.match(p.html, /Confirming your payment/);
  const before = p.fetches();
  await p.tick(O({ status: "PAID", returnUrl: "https://shop.example/thanks" }));
  assert.ok(p.fetches() > before, "the page did not ask again");
  assert.match(p.html, /Payment received/);
  assert.doesNotMatch(p.html, /Confirming/);
});

test("an order nobody is paying does not keep asking the server", async () => {
  const p = await render(O({ status: "CREATED" }));
  const before = p.fetches();
  await p.tick();
  assert.equal(p.fetches(), before, "an idle order must not poll");
});

test("an order whose time has run out is asked about once more, so it shows expired", async () => {
  const gone = new Date(Date.now() - 1000).toISOString();
  const p = await render(O({ status: "CREATED", expiresAt: gone }));
  const before = p.fetches();
  await p.tick(O({ status: "EXPIRED", expiresAt: gone }));
  assert.ok(p.fetches() > before);
  assert.match(p.html, /This order has expired/);
});

test("an open order shows its UPI code and a UPI app button, and only a upi://pay link is used", async () => {
  const link = "upi://pay?pa=shop@beta&pn=Shop&am=499.00&cu=INR&tr=order_abc123";
  const { html } = await render(O({ upiLink: link }));
  assert.match(html, /Scan the QR code/);
  assert.match(html, /src="\/gw\/v1\/public\/orders\/order_abc123\/qr"/);
  assert.match(html, /href="upi:\/\/pay\?pa=shop@beta&amp;pn=Shop&amp;am=499\.00&amp;cu=INR&amp;tr=order_abc123"/);
  assert.match(html, /only the Agentgrid payer app can pay it/);
  assert.match(html, /id="pay-form"/);
  for (const bad of ["javascript:alert(1)", "https://evil.example/pay", "upi://collect?pa=x@y", 42]) {
    const r = await render(O({ upiLink: bad }));
    assert.doesNotMatch(r.html, /Scan the QR code|Pay with a UPI app/, String(bad));
  }
});

test("a paid or pending order shows no code", async () => {
  for (const status of ["PAID", "PROCESSING", "EXPIRED"]) {
    const { html } = await render(O({ status, upiLink: "upi://pay?pa=shop@beta&am=499.00&cu=INR" }));
    assert.doesNotMatch(html, /Scan the QR code/, status);
  }
});

test("while its code is on screen the page keeps asking, so a payment from another phone shows up", async () => {
  const r = await render(O({ upiLink: "upi://pay?pa=shop@beta&am=499.00&cu=INR&tr=order_abc123" }));
  const before = r.fetches();
  await r.tick(O({ status: "PAID" }));
  assert.ok(r.fetches() > before, "the page did not ask again");
  assert.match(r.html, /Payment received/);
});

test("a test order says so and lists the simulator's addresses; a live order does not", async () => {
  const t = await render(O({ test: true }));
  assert.match(t.html, /Test mode\./);
  assert.match(t.html, /success@sandbox/);
  const live = await render(O({}));
  assert.doesNotMatch(live.html, /Test mode|sandbox/);
});

test("over a shop's page, a finished payment offers Close and Esc asks the page to close (ADR-065)", async () => {
  const p = await render(O({ status: "PAID" }), { framed: true });
  assert.ok(p.classes.has("modal"));
  assert.match(p.html, /id="x"/);
  p.press("Escape");
  assert.deepEqual(JSON.parse(JSON.stringify(p.posted.at(-1))), { type: "openupi", status: "PAID", orderId: "order_abc123", close: true });
});

test("inside a shop's page, checkout reports its height, never offers Close, and is never told to close", async () => {
  const p = await render(O({ status: "PAID" }), { framed: true, search: "?embed=inline" });
  assert.ok(p.classes.has("inline") && !p.classes.has("modal"));
  assert.doesNotMatch(p.html, /id="x"|close this page/);
  assert.ok(p.posted.some(m => m.height === 612 && m.orderId === "order_abc123"));
  p.press("Escape");
  assert.ok(!p.posted.some(m => m.close), "an inline checkout asked to close");
});

test("embed=inline means nothing when the page is not framed", async () => {
  const p = await render(O({}), { search: "?embed=inline" });
  assert.equal(p.classes.size, 0);
  assert.equal(p.posted.length, 0);
});

test("what checkout tells the shop's page is the status and order id only", async () => {
  const p = await render(O({}), { framed: true, search: "?embed=inline" });
  await p.tick(O({ status: "PAID" }));
  for (const m of p.posted) assert.deepEqual(Object.keys(m).filter(k => !["type", "status", "orderId", "close", "height"].includes(k)), []);
});

test("checkout is always dark (ADR-097), whatever the shop's page or the brand asks", async () => {
  for (const search of ["?theme=dark&embed=inline", "?theme=light", "?theme=red", ""]) {
    assert.equal((await render(O({}), { framed: true, search })).dataset.theme, "dark");
  }
  assert.equal((await render(O({ brand: { appearance: "light" } }))).dataset.theme, "dark");
});

test("a paid order shows the shop's receipt note and support line as text, never markup (ADR-066)", async () => {
  const p = await render(O({ status: "PAID", receipt: "Thanks! <img src=x onerror=alert(1)>", brand: { support: "<b>help</b>@shop" } }));
  assert.match(p.html, /class="receipt"/);
  assert.match(p.html, /Thanks! &lt;img src=x onerror=alert\(1\)&gt;/);
  assert.match(p.html, /Need help\? &lt;b&gt;help&lt;\/b&gt;@shop/);
  assert.doesNotMatch(p.html, /<img src=x/);
  const unpaid = await render(O({ receipt: "Thanks!" }));
  assert.doesNotMatch(unpaid.html, /class="receipt"/);
});

test("?lang=hi shows the page in Hindi, with a language switch (ADR-067)", async () => {
  const p = await render(O({}), { search: "?lang=hi" });
  assert.match(p.html, /₹499\.00 का भुगतान करें/);
  assert.match(p.html, /आपका UPI पता/);
  assert.match(p.html, /<option value="hi" selected>हिन्दी<\/option>/);
  assert.match(p.html, /<option value="en">English<\/option>/);
  const en = await render(O({}));
  assert.match(en.html, /Pay ₹499\.00/);
});

test("a finished payment offers a question box; an open or embedded one does not (ADR-076)", async () => {
  assert.match((await render(O({ status: "PAID" }))).html, /id="help-form"/);
  assert.match((await render(O({ status: "PAID" }), { search: "?lang=hi" })).html, /इस भुगतान के बारे में सवाल\?/);
  assert.doesNotMatch((await render(O({}))).html, /id="help-form"/);
  assert.doesNotMatch((await render(O({ status: "PROCESSING" }))).html, /id="help-form"/);
  assert.doesNotMatch((await render(O({ status: "PAID" }), { framed: true, search: "?embed=inline" })).html, /id="help-form"/);
});
