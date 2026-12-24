"use strict";
const id = location.pathname.split("/").pop(), api = "/gw/v1/public/orders/" + encodeURIComponent(id);
const c = document.getElementById("c");
let o = null, sent = "", err = "", note = "", brandKey = "", helpAnswer = "";
const esc = s => String(s ?? "").replace(/[&<>"']/g, ch => ({"&":"&amp;","<":"&lt;",">":"&gt;",'"':"&quot;","'":"&#39;"}[ch]));
const framed = parent !== window;
const inline = framed && new URLSearchParams(location.search).get("embed") === "inline";
if (framed) document.documentElement.classList.add(inline ? "inline" : "modal");
// Embedded, checkout matches the shop page's light or dark: a frame whose scheme differs is painted opaque.
const theme = framed ? new URLSearchParams(location.search).get("theme") : "";
document.documentElement.dataset.theme = "dark"; // dark only (ADR-097), framed or not
// The customer's language (ADR-067): ?lang=, then their last choice, then the browser's list.
const I18N = window.OpenUPII18n;
const prefs = [new URLSearchParams(location.search).get("lang")];
try { prefs.push(localStorage.getItem("openupi.lang")); } catch (e) { /* storage blocked: the other sources still count */ }
try { prefs.push(...(navigator.languages || [])); } catch (e) { /* no navigator */ }
let LANG = I18N.pick(prefs);
const T = (k, v) => I18N.t(LANG, k, v), money = (r, cur) => I18N.money(LANG, r, cur);
function setLang(l) { LANG = l; try { localStorage.setItem("openupi.lang", l); } catch (e) { /* not remembered */ } words(); if (o) view(); }
function words() {
  document.documentElement.lang = LANG;
  const n = document.getElementById("demo-name"), d = document.getElementById("demo-text");
  if (n) n.textContent = T("demo.name"); if (d) d.textContent = T("demo.text");
}
words();
const coarse = typeof matchMedia === "function" && matchMedia("(pointer: coarse)").matches;

async function call(path, body, proof) {
  const r = await fetch(api + path, body ? {method:"POST", headers:{"Content-Type":"application/json", ...(proof ? {"X-Device-Proof": proof} : {})}, body:JSON.stringify(body)} : {cache:"no-store"});
  const j = await r.json().catch(() => ({}));
  if (!r.ok) throw new Error(j.error || T("error.generic"));
  return j;
}
// Only the status and the order id go to the shop's page: never the payer's address or PIN.
function tell(status, close) { if (framed) parent.postMessage({type:"openupi", status, orderId:id, close:!!close}, "*"); }
// The card's own height: the document's would never be less than the frame, and would only grow.
function size() {
  if (!inline) return;
  const foot = document.querySelector(".demo-foot"), last = foot ? foot.getBoundingClientRect().bottom + 12 : 0;
  parent.postMessage({type:"openupi", orderId:id, height:Math.ceil(Math.max(c.getBoundingClientRect().bottom, last))}, "*");
}
if (inline && typeof ResizeObserver === "function") new ResizeObserver(size).observe(c);
if (framed && !inline) addEventListener("keydown", e => { if (e.key === "Escape") tell(o ? o.status : "", true); });
function announce() { if (o && o.status !== sent) { sent = o.status; tell(o.status); } }

// The shop's branding. Both the server and CheckoutLib.safeBrand check it; only values that passed are used,
// the colours are set as CSS variables from strings this page built itself, and the logo is an <img>
// whose src is set as a DOM property (never written into markup).
function brand() { return CheckoutLib.safeBrand(o && o.brand); }
const FONTS = { system: "", rounded: '"Nunito", "Varela Round", ui-rounded, system-ui, sans-serif', serif: 'Georgia, "Iowan Old Style", "Times New Roman", serif', mono: 'ui-monospace, "SF Mono", Menlo, Consolas, monospace' };
function applyBrand(b) {
  const key = b ? JSON.stringify(b) : "";
  if (key === brandKey) return;
  brandKey = key;
  const root = document.documentElement, k = b && CheckoutLib.brandColors(b.color);
  ["--accent", "--accent-2", "--btn-ink", "--radius", "--radius-sm", "font-family"].forEach(v => root.style.removeProperty(v));
  root.classList.remove("branded");
  if (k) {
    const k2 = b.color2 && CheckoutLib.brandColors(b.color2);
    root.style.setProperty("--accent", k.accent); root.style.setProperty("--accent-2", k2 ? k2.accent : k.accent2); root.style.setProperty("--btn-ink", k.ink); root.classList.add("branded");
  }
  if (b && Number.isInteger(b.radius)) { root.style.setProperty("--radius", b.radius + "px"); root.style.setProperty("--radius-sm", Math.round(b.radius * .75) + "px"); }
  if (b && FONTS[b.font]) root.style.setProperty("font-family", FONTS[b.font]);
  // The shop's light or dark, unless the page that embeds checkout asked for one.
  root.dataset.theme = "dark"; // dark only (ADR-097): an old light brand setting is ignored
  document.title = b && b.name ? "Pay " + b.name : "Pay";
}
function placeLogo(b) {
  const slot = document.getElementById("brand-logo");
  if (!slot || !b || !b.logoUrl) return;
  const img = document.createElement("img");
  img.className = "brandlogo";
  img.alt = (b.name || o.merchant) + " logo";
  img.referrerPolicy = "no-referrer";
  img.onerror = () => img.remove();
  img.src = b.logoUrl;
  slot.appendChild(img);
}

function view() {
  const b = brand();
  if (b || brandKey) applyBrand(b);
  const name = b && b.name ? b.name : o.merchant;
  const d = CheckoutLib.describe(o, LANG), step = CheckoutLib.step(o), amt = money(o.amount, o.currency);
  const back = o.returnUrl ? CheckoutLib.returnLink(o.returnUrl, o) : null;
  const hasNote = o.note && o.note !== d.text;
  const langs = I18N.languages.map(l => `<option value="${esc(l)}"${l === LANG ? " selected" : ""}>${esc(I18N.t(l, "lang.name"))}</option>`).join("");
  let h = `<div class="top"><svg class="logo" viewBox="0 0 32 32" aria-hidden="true" focusable="false"><rect width="32" height="32" rx="8" fill="#08090b"/><g fill="#eceef1"><circle cx="10" cy="10" r="2.4"/><circle cx="22" cy="10" r="2.4"/><circle cx="10" cy="22" r="2.4"/></g><circle cx="22" cy="22" r="3.2" fill="#5eea9d"/><path d="M10 10h12M10 10v12M22 10v9M10 22h9" stroke="#eceef1" stroke-width="1.6"/></svg><span>${esc(T("top.title"))}</span><select id="lang" class="lang" aria-label="${esc(T("lang.label"))}">${langs}</select></div>`;
  const iban = o.form === "iban"; // a SEPA order asks for an account, not a UPI address and PIN (ADR-069)
  if (o.test === true && iban) h += `<div class="testbar" role="note"><b>${esc(T("test.label"))}</b> ${esc(T("test.iban"))} <code>DE89370400440532013000</code> (paid), <code>DE02120300000000202051</code> (declined), <code>NL91ABNA0417164300</code> (slow)</div>`;
  else if (o.test === true) h += `<div class="testbar" role="note"><b>${esc(T("test.label"))}</b> ${esc(T("test.text"))} <code>success@sandbox</code>, <code>decline@sandbox</code>, <code>nofunds@sandbox</code>, <code>slow@sandbox</code>, <code>deemed@sandbox</code></div>`;
  h += `<div class="head">${b && b.logoUrl ? `<div id="brand-logo"></div>` : ""}<h1>${esc(name)}</h1><div class="amt">${esc(amt)}</div></div>`;
  h += `<div class="sum"><div><span>${esc(T("sum.paying"))}</span><span>${esc(name)}</span></div>${hasNote ? `<div><span>${esc(T("sum.for"))}</span><span>${esc(o.note)}</span></div>` : ""}<div><span>${esc(T("sum.amount"))}</span><span>${esc(amt)}</span></div></div>`;
  h += `<div class="msg ${d.tone}" role="${d.tone === "bad" ? "alert" : "status"}"><h2 id="title" tabindex="-1">${esc(d.title)}</h2>${d.text ? `<p>${esc(d.text)}</p>` : ""}</div>`;
  if (err) h += `<div class="msg bad" role="alert"><p>${esc(err)}</p></div>`;
  if (note) h += `<div class="msg info" role="status"><p>${esc(note)}</p></div>`;
  if (step === "phone") {
    h += `<form id="send-form"><label>${esc(T("phone.label"))}<input id="ph" inputmode="tel" autocomplete="tel" placeholder="+919876543210" required></label><button class="primary" type="submit">${esc(T("phone.send"))}</button></form>
          <form id="chk-form"><label>${esc(T("code.label"))}<input id="cd" inputmode="numeric" maxlength="6" autocomplete="one-time-code" pattern="[0-9]{6}"></label><button class="primary" type="submit">${esc(T("code.verify"))}</button></form>`;
  } else if (step === "pay" && iban) {
    h += `<form id="iban-form"><label>${esc(T("pay.iban"))}<input id="ibn" autocomplete="off" spellcheck="false" placeholder="DE89 3704 0044 0532 0130 00" required></label>
          <p class="muted">${esc(T("pay.iban.note"))}</p>
          <button class="primary" id="pay" type="submit">${esc(T("pay.button", { amount: amt }))}</button></form>`;
  } else if (step === "pay") {
    // The order's standard UPI code (ADR-041): a button that opens a UPI app on a phone, the picture on a computer.
    const upi = typeof o.upiLink === "string" && o.upiLink.startsWith("upi://pay?") ? o.upiLink : "";
    if (upi) h += `<div class="scan"><a class="btn primary app" href="${esc(upi)}">${esc(T("upi.app"))}</a>
          <details class="qr"${coarse ? "" : " open"}><summary>${esc(T("upi.scan"))}</summary><img src="${esc(api + "/qr")}" alt="${esc(T("upi.alt", { name, amount: amt }))}" width="200" height="200">
          <p class="muted">${esc(T("upi.note"))}</p></details>
          <div class="or">${esc(T("upi.or"))}</div></div>`;
    h += `<form id="pay-form"><label>${esc(T("pay.vpa"))}<input id="vpa" autocomplete="off" placeholder="name@bank" required></label>
          <label>${esc(T("pay.pin"))}<input id="pin" type="password" inputmode="numeric" autocomplete="off" required></label>
          <button class="primary" id="pay" type="submit">${esc(T("pay.button", { amount: amt }))}</button></form>`;
  }
  if (!d.final) h += `<p class="muted timer">${esc(T("timer"))} <span id="t">${CheckoutLib.countdown(new Date(o.expiresAt).getTime(), Date.now())}</span></p>`;
  if (o.status === "PAID" && (typeof o.receipt === "string" || (b && b.support))) {
    // The shop's own words, as plain text (ADR-066).
    h += `<div class="receipt">${typeof o.receipt === "string" && o.receipt.length <= 400 ? `<p>${esc(o.receipt)}</p>` : ""}${b && b.support ? `<p class="muted">${esc(T("receipt.help", { support: b.support }))}</p>` : ""}</div>`;
  }
  if (d.final && !inline) { // ADR-076: questions about this payment, answered from its real state
    h += `<form id="help-form" class="help"><label>${esc(T("help.label"))}<input id="help-q" maxlength="300" placeholder="${esc(T("help.placeholder"))}" autocomplete="off"></label><button type="submit">${esc(T("help.ask"))}</button></form>`;
    if (helpAnswer) h += `<p class="help-a" role="status">${esc(helpAnswer)}</p>`;
  }
  if (d.final) {
    if (back) h += `<a class="btn primary" id="back" href="${esc(back)}" rel="noopener">${esc(T(o.status === "PAID" ? "back.paid" : "back.other", { name }))}</a>`;
    else if (framed && !inline) h += `<button class="primary" id="x" type="button">${esc(T("close"))}</button>`;
    else if (!inline) h += `<p class="muted">${esc(T("close.page"))}</p>`; // inline, the shop's page carries on
  }
  c.innerHTML = h;
  document.title = (d.final ? d.title : T("state.open.title", { amount: amt })) + " · " + name; // in the page's language
  const box = c.querySelector(".msg"); if (box && box.style) box.style.setProperty("--sym", JSON.stringify(I18N.symbol(LANG, o.currency))); // the order's currency, not always ₹
  placeLogo(b);
  size();
  const t = document.getElementById("title"); if (t && (d.final || err)) t.focus();
  const on = (formId, fn) => { const f = document.getElementById(formId); if (f) f.onsubmit = async e => { e.preventDefault(); const b = f.querySelector("button"); b.disabled = true; err = ""; note = ""; try { await fn(); } catch (x) { err = x.message; await refresh(); } };};
  on("send-form", async () => { await call("/otp", {phone: document.getElementById("ph").value.trim()}); note = T("phone.sent"); await refresh(); });
  on("iban-form", async () => { o = await call("/pay", {from: document.getElementById("ibn").value.trim(), pin: ""}); announce(); view(); });
  on("help-form", async () => { const j = await call("/ask", {question: document.getElementById("help-q").value.trim()}); helpAnswer = j.answer; view(); });
  on("chk-form", async () => { await call("/otp", {code: document.getElementById("cd").value.trim()}); await refresh(); });
  on("pay-form", async () => {
    const vpa = document.getElementById("vpa").value.trim(), pin = document.getElementById("pin").value;
    const proof = window.OpenUPIDevice ? await OpenUPIDevice.proofFor(vpa) : ""; // a payer locked to a phone confirms on it (ADR-058)
    o = await call("/pay", {from: vpa, pin}, proof); announce(); view();
  });
  const x = document.getElementById("x"); if (x) x.onclick = () => tell(o.status, true);
  const ls = document.getElementById("lang"); if (ls) ls.onchange = () => setLang(ls.value);
  const k = document.getElementById("back");
  if (k && o.status === "PAID" && !framed) setTimeout(() => { location.href = k.href; }, 5000); // the link is on screen; this saves the tap
}

async function refresh() { try { o = await call(""); } catch (x) { err = err || x.message; if (!o) { c.innerHTML = `<div class="msg bad" role="alert"><h2>${esc(T("error.open"))}</h2><p>${esc(err)}</p></div>`; return; } } announce(); view(); }

async function tick() {
  if (!o) return;
  const d = CheckoutLib.describe(o);
  const t = document.getElementById("t"); if (t) t.textContent = CheckoutLib.countdown(new Date(o.expiresAt).getTime(), Date.now());
  const ran = new Date(o.expiresAt).getTime() <= Date.now();
  const scannable = o.status === "CREATED" && !!o.upiLink; // someone may pay the code from another device
  if (d.poll || scannable || (ran && !d.final)) { const before = o.status; try { o = await call(""); } catch (x) { /* try again next tick */ } if (before !== o.status) { announce(); err = ""; view(); } }
}
refresh(); setInterval(tick, 2000);
