"use strict";
const id = location.pathname.split("/").pop();
const esc = s => String(s ?? "").replace(/[&<>"']/g, c => ({"&":"&amp;","<":"&lt;",">":"&gt;",'"':"&quot;","'":"&#39;"}[c]));
// The customer's language (ADR-067), chosen as on checkout: ?lang=, then their last choice, then the browser's list.
const I18N = window.OpenUPII18n;
const prefs = [new URLSearchParams(location.search).get("lang")];
try { prefs.push(localStorage.getItem("openupi.lang")); } catch (e) { /* storage blocked: the other sources still count */ }
try { prefs.push(...(navigator.languages || [])); } catch (e) { /* no navigator */ }
let LANG = I18N.pick(prefs);
const T = (k, v) => I18N.t(LANG, k, v);
const inr = p => I18N.money(LANG, (p / 100).toFixed(2), "INR");
const day = t => t && !String(t).startsWith("0001") ? I18N.date(LANG, t) : "";
const party = p => `<b>${esc(p.name)}</b>${p.address ? `<div class="muted">${esc(p.address)}</div>` : ""}${p.gstin ? `<div class="muted">GSTIN ${esc(p.gstin)}</div>` : ""}${p.state ? `<div class="muted">${esc(T("inv.state", { code: p.state }))}</div>` : ""}`;
const doc = document.getElementById("doc");
let v = null, missing = false;

function draw() {
  document.documentElement.lang = LANG;
  document.getElementById("foot").textContent = T("demo.name") + " · " + T("demo.text");
  if (missing) { doc.innerHTML = `<div class="head"><h1>${esc(T("inv.notfound"))}</h1></div>`; return; }
  if (!v) { doc.innerHTML = `<div class="head"><p>${esc(T("inv.loading"))}</p></div>`; return; }
  document.title = T("inv.title", { number: v.number }) + " · " + v.from.name;
  const words = { ISSUED: T("inv.due", { date: day(v.dueAt) }), PAID: T("inv.paid"), VOID: T("inv.void") };
  const tax = v.igstPaise ? `<div><span>IGST</span><span>${inr(v.igstPaise)}</span></div>` : `<div><span>CGST</span><span>${inr(v.cgstPaise)}</span></div><div><span>SGST</span><span>${inr(v.sgstPaise)}</span></div>`;
  // The pay link comes from this server and is only used if it is our own /pay/ address.
  const pay = typeof v.payUrl === "string" && /^https?:\/\/[^/]+\/pay\/link_[0-9a-f]+$/.test(v.payUrl) ? v.payUrl : "";
  doc.innerHTML = `<div class="head"><div><h1>${esc(T(v.from.gstin ? "inv.title.tax" : "inv.title", { number: v.number }))}</h1><div class="muted">${esc(T("inv.issued", { date: day(v.issuedAt) }))}</div></div>
      <div><span class="pill ${esc(v.status)}">${esc(words[v.status] || v.status)}</span></div></div>
    <div class="parties"><div><div class="muted">${esc(T("inv.from"))}</div>${party(v.from)}</div><div><div class="muted">${esc(T("inv.to"))}</div>${party(v.to)}</div></div>
    <div class="scroll"><table><thead><tr><th>${esc(T("inv.item"))}</th><th>HSN/SAC</th><th class="n">${esc(T("inv.qty"))}</th><th class="n">${esc(T("inv.rate"))}</th><th class="n">GST</th><th class="n">${esc(T("inv.amount"))}</th></tr></thead><tbody>
      ${v.lines.map(l => `<tr><td>${esc(l.name)}</td><td>${esc(l.hsn)}</td><td class="n">${esc(l.qty)}</td><td class="n">${inr(l.unitPricePaise)}</td><td class="n">${esc(l.gstRate)}%</td><td class="n">${inr(l.taxablePaise)}</td></tr>`).join("")}
    </tbody></table></div>
    <div class="totals"><div><span>${esc(T("inv.taxable"))}</span><span>${inr(v.taxablePaise)}</span></div>${tax}<div class="grand"><span>${esc(T("inv.total"))}</span><span>${inr(v.totalPaise)}</span></div></div>
    ${v.notes ? `<p class="notes muted">${esc(v.notes)}</p>` : ""}
    <div class="actions">${pay ? `<a class="btn primary" id="pay">${esc(T("inv.pay", { amount: inr(v.totalPaise) }))}</a>` : ""}<a class="btn" href="/gw/v1/public/invoices/${encodeURIComponent(id)}/pdf">${esc(T("inv.pdf"))}</a></div>`;
  const a = document.getElementById("pay"); if (a) a.href = pay + (LANG !== "en" ? "?lang=" + encodeURIComponent(LANG) : "");
}

const pick = document.getElementById("lang");
pick.setAttribute("aria-label", T("lang.label"));
for (const l of I18N.languages) { const o = document.createElement("option"); o.value = l; o.textContent = I18N.t(l, "lang.name"); o.selected = l === LANG; pick.append(o); }
pick.onchange = () => { LANG = pick.value; try { localStorage.setItem("openupi.lang", LANG); } catch (e) { /* not remembered */ } pick.setAttribute("aria-label", T("lang.label")); draw(); };

draw();
(async () => {
  try { const r = await fetch("/gw/v1/public/invoices/" + encodeURIComponent(id), { cache: "no-store" }); if (!r.ok) throw 0; v = await r.json(); }
  catch (e) { missing = true; draw(); return; }
  // The shop's accent, checked again here: only a #rgb/#rrggbb string reaches CSS (ADR-066).
  const b = v.brand || {}, okHex = c => typeof c === "string" && /^#([0-9a-fA-F]{3}|[0-9a-fA-F]{6})$/.test(c);
  if (okHex(b.color)) { document.documentElement.style.setProperty("--accent", b.color); document.documentElement.style.setProperty("--accent-2", okHex(b.color2) ? b.color2 : b.color); document.documentElement.style.setProperty("--accent-ink", "#fff"); }
  if (Number.isInteger(b.radius) && b.radius >= 0 && b.radius <= 24) doc.style.borderRadius = b.radius + "px";
  draw();
})();
