"use strict";
const test = require("node:test");
const assert = require("node:assert/strict");
const C = require("../web/checkoutlib.js");

const O = (o) => ({ id: "order_abc", merchant: "Shop", amount: "499.00", status: "CREATED", message: "", otpRequired: false, otpVerified: false, ...o });

test("an order the banks have not confirmed is confirming: never failed, never payable again", () => {
  const d = C.describe(O({ status: "PROCESSING" }));
  assert.equal(d.tone, "wait");
  assert.equal(d.canPay, false);
  assert.equal(d.poll, true);
  assert.match(d.text, /Do not pay again/);
  assert.doesNotMatch(d.title + d.text, /fail|expired|didn't/i);
});

test("each final state says what happened and offers no payment", () => {
  for (const [status, title] of [["PAID", "Payment received"], ["EXPIRED", "This order has expired"], ["REVERSED", "Your payment was returned"]]) {
    const d = C.describe(O({ status }));
    assert.equal(d.title, title);
    assert.equal(d.final, true);
    assert.equal(d.canPay, false);
    assert.equal(C.step(O({ status })), "none");
  }
  assert.match(C.describe(O({ status: "PAID" })).text, /₹499\.00 paid to Shop/);
  assert.match(C.describe(O({ status: "EXPIRED" })).text, /Nothing was charged/);
});

test("a failed payment can be tried again and says why", () => {
  const d = C.describe(O({ status: "FAILED", message: "The PIN was not right." }));
  assert.equal(d.canPay, true);
  assert.equal(d.final, false);
  assert.match(d.text, /The PIN was not right\./);
  assert.equal(C.step(O({ status: "FAILED" })), "pay");
});

test("the phone is asked for first, once, and never together with the payment", () => {
  assert.equal(C.step(O({ otpRequired: true, otpVerified: false })), "phone");
  assert.equal(C.step(O({ otpRequired: true, otpVerified: true })), "pay");
  assert.equal(C.step(O({ otpRequired: false })), "pay");
  assert.equal(C.step(O({ status: "PROCESSING", otpRequired: true })), "none");
});

test("the way back to the shop carries the order id and a status hint, and only http(s)", () => {
  const link = C.returnLink("https://shop.example/thanks?cart=7", O({ status: "PAID" }));
  const u = new URL(link);
  assert.equal(u.origin + u.pathname, "https://shop.example/thanks");
  assert.equal(u.searchParams.get("cart"), "7", "the shop's own query is kept");
  assert.equal(u.searchParams.get("order"), "order_abc");
  assert.equal(u.searchParams.get("status"), "paid");
  for (const bad of ["javascript:alert(1)", "data:text/html,x", "ftp://x.example", "not a url", ""]) assert.equal(C.returnLink(bad, O({})), null, bad);
});

test("the countdown never goes below zero", () => {
  assert.equal(C.countdown(300000, 0), "5:00");
  assert.equal(C.countdown(61000, 0), "1:01");
  assert.equal(C.countdown(0, 5000), "0:00");
});

test("a cancelled order is final, says nothing was charged, and offers no payment", () => {
  const d = C.describe(O({ status: "CANCELLED" }));
  assert.equal(d.title, "This order was cancelled");
  assert.match(d.text, /Nothing was charged/);
  assert.equal(d.final, true);
  assert.equal(d.canPay, false);
  assert.equal(d.poll, false);
  assert.equal(C.step(O({ status: "CANCELLED" })), "none");
});

test("branding is used only when it passes the page's own check", () => {
  assert.deepEqual(C.safeBrand({ name: "Teal", color: "#0f766e", logoUrl: "https://cdn.example.com/l.png" }), { name: "Teal", color: "#0f766e", logoUrl: "https://cdn.example.com/l.png" });
  assert.equal(C.safeBrand(null), null);
  assert.equal(C.safeBrand({}), null);
  assert.equal(C.safeBrand("x"), null);
  for (const color of ["red", "#ggg", "#abcd", "#fff;x:y", "url(x)", "#fff\n", 5]) assert.equal(C.safeBrand({ color }), null, String(color));
  for (const logoUrl of ["http://x.example/l.png", "data:image/png;base64,AA", "javascript:alert(1)", "//x.example/l.png", "/l.png",
    "https://u:p@x.example/l.png", 'https://x.example/a"b', "https://x.example/a b", "https://x.example/" + "a".repeat(300)]) {
    assert.equal(C.safeBrand({ logoUrl }), null, logoUrl);
  }
  // A bad field is dropped; the good ones stay.
  assert.deepEqual(C.safeBrand({ name: "Teal", color: "red" }), { name: "Teal" });
});

test("brand colours are derived only from a valid hex colour", () => {
  assert.deepEqual(C.brandColors("#0f766e"), { accent: "#0f766e", accent2: "#4b9892", ink: "#ffffff" });
  assert.equal(C.brandColors("#fff").accent, "#ffffff");
  assert.equal(C.brandColors("#FFF").ink, "#0b0d10");
  assert.equal(C.brandColors("#abc").accent2.length, 7);
  for (const bad of ["red", "#12", "#12345", "#ggg", "#fff;}", "", null, undefined, 7]) assert.equal(C.brandColors(bad), null);
  // Whatever goes into CSS is a #rrggbb built here.
  for (const h of ["#0f766e", "#abc", "#FF00aa"]) { const k = C.brandColors(h); for (const v of Object.values(k)) assert.match(v, /^#[0-9a-f]{6}$/); }
});

test("the rest of the look passes only as fixed choices and small numbers (ADR-066)", () => {
  assert.deepEqual(C.safeBrand({ color2: "#14b8a6", radius: 8, font: "serif", appearance: "dark", support: "help@shop.example" }),
    { color2: "#14b8a6", radius: 8, font: "serif", appearance: "dark", support: "help@shop.example" });
  for (const bad of [{ color2: "teal" }, { radius: 25 }, { radius: -1 }, { radius: 4.5 }, { radius: "8" }, { font: "comic" }, { font: "serif;x" }, { appearance: "neon" }, { support: "a\nb" }, { support: "x".repeat(121) }]) {
    assert.equal(C.safeBrand(bad), null, JSON.stringify(bad));
  }
  assert.deepEqual(C.safeBrand({ radius: 0 }), { radius: 0 });
});

const I = require("../web/i18n.js");

test("every language has every English key with the same placeholders and no markup (ADR-067)", () => {
  const holes = s => (s.match(/\{\w+\}/g) || []).sort().join(",");
  for (const lang of I.languages) {
    for (const [k, en] of Object.entries(I.CATALOG.en)) {
      const s = I.CATALOG[lang][k];
      assert.equal(typeof s, "string", `${lang} lacks ${k}`);
      assert.equal(holes(s), holes(en), `${lang} ${k} placeholders`);
      assert.doesNotMatch(s, /[<>]/, `${lang} ${k} has markup`);
    }
    assert.deepEqual(Object.keys(I.CATALOG[lang]).filter(k => !(k in I.CATALOG.en)), [], `${lang} has keys English lacks`);
  }
});

test("the language is the first one asked for that we have, else English", () => {
  assert.equal(I.pick(["hi-IN", "en"]), "hi");
  assert.equal(I.pick([null, "fr-FR", "hi"]), "hi");
  assert.equal(I.pick(["en-US", "hi"]), "en");
  assert.equal(I.pick(["xx", 5, undefined]), "en");
  assert.equal(I.pick([]), "en");
  assert.equal(I.t("hi", "no.such.key"), "no.such.key");
  assert.equal(I.t("zz", "close"), "Close", "an unknown language falls back to English");
  assert.equal(I.t("hi", "pay.button", { amount: "₹5.00" }), "₹5.00 का भुगतान करें");
  assert.equal(I.t("en", "pay.button", {}), "Pay {amount}", "a missing value leaves the placeholder visible, not blank");
});

test("money uses Indian grouping in every language", () => {
  assert.equal(I.money("en", "499.00"), "₹499.00");
  assert.equal(I.money("en", "100000.5"), "₹1,00,000.50");
  assert.equal(I.money("hi", "100000.5"), "₹1,00,000.50");
  assert.equal(I.money("en", "abc"), "₹abc");
});

test("describe speaks Hindi when asked and keeps the rule about pending payments", () => {
  const o = { amount: "499.00", merchant: "Chai", status: "PAID" };
  assert.equal(C.describe(o, "hi").title, "भुगतान मिल गया");
  assert.equal(C.describe(o, "hi").text, "Chai को ₹499.00 का भुगतान हो गया।");
  const p = C.describe({ ...o, status: "PROCESSING" }, "hi");
  assert.equal(p.canPay, false); assert.equal(p.poll, true); assert.equal(p.tone, "wait");
  assert.equal(C.describe(o).title, "Payment received", "English stays the default");
});

test("money uses each currency's own decimals and symbol (ADR-068)", () => {
  assert.equal(I.money("en", "500", "JPY"), "JP¥500");
  assert.equal(I.money("en", "499.5", "EUR"), "€499.50");
  assert.equal(I.money("en", "1.25", "BHD"), "BHD\u00a01.250");
  assert.equal(I.money("en", "5", "inr<>"), "₹5.00", "a currency that is not three capitals is ignored");
  assert.equal(C.describe({ amount: "10.00", currency: "EUR", status: "PAID", merchant: "M" }).text, "€10.00 paid to M.");
});

test("the sign shown with an open order is its own currency's", () => {
  assert.equal(I.symbol("en", "EUR"), "€");
  assert.equal(I.symbol("en", "INR"), "₹");
  assert.equal(I.symbol("hi", undefined), "₹");
  assert.equal(I.symbol("en", "x\"}"), "₹");
});

test("a person's language is found by its region tag too, and only English is marked reviewed (P5.2b)", () => {
  assert.equal(I.pick(["bn-IN"]), "bn");
  assert.equal(I.pick(["ta_IN", "en"]), "ta");
  assert.equal(I.pick([null, "kn", "hi"]), "kn");
  assert.deepEqual(Object.keys(I.REVIEWED).filter(l => I.REVIEWED[l]), ["en"]);
  for (const l of I.languages) {
    if (l !== "en") assert.notEqual(I.t(l, "lang.name"), "English", `${l} names itself in its own language`);
    assert.match(I.money(l, "1180.50"), /1,180\.50/, `${l} writes amounts with 0-9`);
  }
});

