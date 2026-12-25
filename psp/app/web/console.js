"use strict";
let CSRF = "";
// Test mode (ADR-048): the console asks for the shop's test orders. Remembered for this tab only.
let TEST = false;
let ME = {}, SHOP = {};
try { TEST = sessionStorage.getItem("openupi.testmode") === "1"; } catch (e) { /* not remembered */ }
const $ = id => document.getElementById(id);
const esc = s => String(s ?? "").replace(/[&<>"']/g, c => ({"&":"&amp;","<":"&lt;",">":"&gt;",'"':"&quot;","'":"&#39;"}[c]));
const when = t => t && !String(t).startsWith("0001") ? new Date(t).toLocaleString() : "";

// The page is served only to a signed-in person (password and authenticator code). The session is an
// HttpOnly cookie the page cannot read; changes carry its CSRF token. Nothing secret lives in the page.
const toLogin = () => location.replace("/login?next=/console");
async function api(method, path, body) {
  const r = await fetch(path, { method, credentials: "same-origin", headers: { ...(method !== "GET" ? {"X-CSRF": CSRF} : {}), ...(TEST ? {"X-OpenUPI-Mode": "test"} : {}), ...(body ? {"Content-Type":"application/json"} : {}) }, body: body ? JSON.stringify(body) : undefined, cache: "no-store" });
  const j = await r.json().catch(() => ({}));
  if (r.status === 401) { toLogin(); throw new Error("signed out"); }
  if (!r.ok) throw new Error(j.error || ("Error " + r.status));
  return j;
}
function say(text, bad) { const m = $("msg"); m.textContent = text || ""; m.className = "msg " + (bad ? "err" : "good"); }
async function act(fn) { try { say(""); await fn(); } catch (e) { if (e.message !== "signed out") say(e.message, true); } }

$("out").onclick = async () => { try { await fetch("/auth/logout", { method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json", "X-CSRF": CSRF }, body: "{}" }); } catch (e) { /* leave anyway */ } location.replace("/login"); };

(async () => {
  try {
    const me = await (await fetch("/auth/me", { credentials: "same-origin", cache: "no-store" })).json();
    if (!me.csrf) return toLogin();
    CSRF = me.csrf; $("who").textContent = me.email + " · " + me.shopId + " · " + (me.role || "owner");
    ME = me;
    try { SHOP = await (await fetch("/gw/v1/shop", { credentials: "same-origin", cache: "no-store" })).json(); } catch (e) { SHOP = {}; }
    if (SHOP.sandbox) { // a shop made at sign-up (ADR-096): test mode only, so no switch
      TEST = true; $("testmode").closest(".modeswitch").classList.add("hidden"); $("sandbox-badge").classList.remove("hidden");
      document.querySelectorAll(".live-only").forEach(e => e.classList.add("hidden"));
      document.querySelectorAll(".sandbox-only").forEach(e => e.classList.remove("hidden"));
      $("who").textContent = me.email + " · " + (SHOP.name || me.shopId) + " · " + (me.role || "owner");
      applyMode();
    }
    sideShop(SHOP.name || me.shopId, me.email);
  } catch (e) { return toLogin(); }
  if (!googleReturn()) show(loaders[location.hash.slice(1)] ? location.hash.slice(1) : "orders");
})();

const loaders = { rules: loadRules, brand: loadBrand, orders: loadOrders, links: loadLinks, hooks: loadHooks, shopqr: loadShopQR, settings: loadKeys, catalog: loadCatalog, invoices: loadInvoices, subs: loadSubs, reports: loadStatement, splits: loadSplits, disputes: loadDisputes, books: loadBooks, team: loadTeam, security: loadSecurity, profile: loadProfile, activate: loadActivate };
function show(tab) {
  for (const t of Object.keys(loaders)) $(t).classList.toggle("hidden", t !== tab);
  document.querySelectorAll("#tabs button").forEach(b => {
    b.setAttribute("aria-selected", b.dataset.tab === tab);
    if (b.dataset.tab === tab) b.scrollIntoView({ block: "nearest", inline: "center" }); // the menu scrolls: on a phone sideways
  });
  if (location.hash !== "#" + tab) history.replaceState(null, "", "#" + tab);
  act(loaders[tab]);
}
document.querySelectorAll("#tabs button").forEach(b => { b.onclick = () => show(b.dataset.tab); b.title = b.textContent; });

// ---- sidebar: the shop at the top, and a rail of icons when collapsed (remembered per browser)
function sideShop(name, email) {
  $("side-shop").textContent = name || "Your shop";
  $("side-email").textContent = email || "";
  $("side-avatar").textContent = (name || "A").trim().charAt(0).toUpperCase();
  $("side").querySelector(".side-shop").title = [name, email].filter(Boolean).join(" · ");
}
function setSideMini(on) {
  document.body.classList.toggle("side-mini", on);
  const t = $("side-toggle");
  t.setAttribute("aria-pressed", String(on));
  t.setAttribute("aria-label", on ? "Expand the sidebar" : "Collapse the sidebar");
  t.title = on ? "Expand" : "Collapse";
  try { localStorage.setItem("ag.sideMini", on ? "1" : ""); } catch (e) {}
}
$("side-toggle").onclick = () => setSideMini(!document.body.classList.contains("side-mini"));
try { if (localStorage.getItem("ag.sideMini")) setSideMini(true); } catch (e) {}

// ---- orders
window.onShopNamed = name => { // the welcome questions named a sandbox shop
  if (!SHOP.sandbox || !name) return;
  SHOP.name = name; $("who").textContent = ME.email + " · " + name + " · " + (ME.role || "owner");
  sideShop(name, ME.email);
  loadGetStarted().catch(() => {});
};
// ---- get started (ADR-096): what a new shop does first, ticked from what has already happened
async function loadGetStarted() {
  const box = $("gs");
  let hidden = false;
  try { hidden = localStorage.getItem("agentgrid.gs." + ME.shopId) === "hide"; } catch (e) { /* not remembered */ }
  if (hidden || !SHOP.sandbox) { box.classList.add("hidden"); return; }
  const [keys, paid, team] = await Promise.all([
    api("GET", "/gw/v1/keys").then(j => (j.keys || []).some(k => k.mode === "test" && k.active)).catch(() => false),
    api("GET", "/gw/v1/orders?status=PAID").then(j => (j.orders || []).length > 0).catch(() => false),
    fetch("/auth/team", { credentials: "same-origin", cache: "no-store" }).then(r => r.json()).then(j => (j.members || []).length > 1).catch(() => false)]);
  const steps = [
    [true, "Secure your account", "Authenticator and recovery codes are set.", null],
    [keys, "Create a test key", "For your server or your agent. Shown once.", ["Open API keys", () => show("settings")]],
    [paid, "Make your first test payment", "A ₹1 test order, paid in the simulator.", ["Pay ₹1 in test", firstPayment]],
    [team, "Invite a teammate", "They join this shop with a role you choose.", ["Open Team", () => show("team")]]];
  const done = steps.filter(s => s[0]).length;
  $("gs-sub").textContent = done === steps.length ? "All done. You can hide this." : "Your sandbox shop " + (SHOP.name && SHOP.name !== "My shop" ? SHOP.name + " " : "") + "is ready. " + done + " of " + steps.length + " done.";
  $("gs-steps").replaceChildren(...steps.map(([ok, title, sub, btn]) => {
    const li = document.createElement("li"); if (ok) li.className = "done";
    const tk = document.createElement("span"); tk.className = "tk"; tk.textContent = "✓"; tk.setAttribute("aria-label", ok ? "done" : "to do");
    const t = document.createElement("div"); const b = document.createElement("b"); b.textContent = title; const m = document.createElement("span"); m.className = "muted"; m.textContent = sub; t.append(b, m);
    li.append(tk, t);
    if (btn && !ok) { const x = document.createElement("button"); x.type = "button"; x.className = "ghost sm"; x.textContent = btn[0]; x.onclick = () => act(btn[1]); li.append(x); } else li.append(document.createElement("span"));
    return li;
  }));
  box.classList.remove("hidden");
}
async function firstPayment() {
  const w = window.open("about:blank", "_blank"); // opened now, while the click still counts, so it is not blocked
  const o = await api("POST", "/gw/v1/orders", { orderId: "first-test-" + Date.now(), amount: "1.00", note: "My first test payment" });
  if (w) w.location = o.checkoutUrl; else location.href = o.checkoutUrl;
  say("A ₹1 test order is open in a new tab. Pay it there, then come back: it shows here as PAID.");
}
$("gs-hide").onclick = () => { try { localStorage.setItem("agentgrid.gs." + ME.shopId, "hide"); } catch (e) { /* this visit only */ } $("gs").classList.add("hidden"); };

async function loadOrders() {
  loadGetStarted().catch(() => {});
  const st = $("o-status").value;
  const j = await api("GET", "/gw/v1/orders" + (st ? "?status=" + encodeURIComponent(st) : ""));
  $("o-rows").innerHTML = j.orders.map(o => `<tr class="click" tabindex="0" data-id="${esc(o.id)}"><td>${esc(o.orderId)}</td><td>₹${esc(o.amount)}</td><td><span class="pill ${esc(o.status)}">${esc(o.status)}</span></td><td>₹${esc(o.amountRefunded)}</td><td>${esc(when(o.createdAt))}</td></tr>`).join("") || `<tr><td colspan="5" class="muted">No orders.</td></tr>`;
  summarize(j.orders);
  loadDigest().catch(() => {}); // the order list should not wait on the summary
  await loadApprovals();
  document.querySelectorAll("#o-rows tr.click").forEach(tr => { tr.onclick = () => act(() => detail(tr.dataset.id)); tr.onkeydown = e => { if (e.key === "Enter") tr.onclick(); }; });
}
function summarize(orders) {
  const n = x => parseFloat(x) || 0, c = st => orders.filter(o => st.includes(o.status)).length;
  const paid = orders.filter(o => o.status === "PAID").reduce((a, o) => a + n(o.amount), 0);
  $("s-count").textContent = orders.length;
  $("s-paid").textContent = "₹" + paid.toLocaleString("en-IN", { minimumFractionDigits: 2, maximumFractionDigits: 2 });
  $("s-open").textContent = c(["CREATED", "PROCESSING"]);
  $("s-fail").textContent = c(["FAILED", "EXPIRED"]);
}
$("o-refresh").onclick = () => act(loadOrders);
$("o-status").onchange = () => act(loadOrders);

async function detail(id) {
  const o = await api("GET", "/gw/v1/orders/" + encodeURIComponent(id));
  const refunds = (o.refunds || []).map(r => `<tr><td>${esc(r.refundId)}</td><td>₹${esc(r.amount)}</td><td><span class="pill ${esc(r.status)}">${esc(r.status)}</span></td><td>${esc(r.reason)}</td></tr>`).join("");
  const hooks = (o.webhooks || []).map(w => `<tr><td>${esc(w.event)}</td><td><span class="pill ${esc(w.status)}">${esc(w.status)}</span></td><td>${esc(w.attempts)}</td><td>${esc(w.lastError)}</td></tr>`).join("");
  const d = $("o-detail"); d.classList.remove("hidden");
  d.innerHTML = `<h2 style="margin-top:18px">${esc(o.orderId)} · ₹${esc(o.amount)} · <span class="pill ${esc(o.status)}">${esc(o.status)}</span></h2>
    <p class="muted">${esc(o.message)} Order id ${esc(o.id)}</p>
    ${refunds ? `<table aria-label="Refunds for this order"><thead><tr><th>Refund</th><th>Amount</th><th>Status</th><th>Reason</th></tr></thead><tbody>${refunds}</tbody></table>` : ""}
    ${o.status === "PAID" ? `<form id="r-form" class="row" style="margin-top:12px">
      <label>Refund amount (₹, empty for all that is left)<input id="r-amt" inputmode="decimal"></label>
      <label>Reason<input id="r-reason" maxlength="100"></label>
      <label>Your UPI PIN<input id="r-pin" type="password" inputmode="numeric" maxlength="12" autocomplete="off" required></label>
      <button class="primary" type="submit">Refund</button></form>
      <p class="muted">The PIN is used for this one refund and is never stored.</p>` : ""}
    ${hooks ? `<h2 style="margin-top:12px">Webhooks for this order</h2><table aria-label="Webhooks for this order"><thead><tr><th>Event</th><th>Status</th><th>Tries</th><th>Last error</th></tr></thead><tbody>${hooks}</tbody></table>` : ""}`;
  const f = $("r-form");
  if (f) f.onsubmit = e => { e.preventDefault(); act(async () => {
    const pin = $("r-pin").value; $("r-pin").value = "";
    const v = await api("POST", "/gw/v1/orders/" + encodeURIComponent(id) + "/refunds", { refundId: "dash-" + Date.now().toString(36), amount: $("r-amt").value.trim(), reason: $("r-reason").value.trim(), pin });
    if (v.request) say("Refund of ₹" + (v.request.amountPaise / 100).toFixed(2) + " is waiting for a second person to approve it. No money has moved yet.");
    else say("Refund " + v.status.toLowerCase() + ".", v.status === "FAILED");
    await detail(id); await loadOrders();
  }); };
}

// ---- refund approvals (ADR-047)
async function loadApprovals() {
  const j = await api("GET", "/gw/v1/refund-requests");
  const box = $("o-approvals"); box.replaceChildren();
  const waiting = (j.requests || []).filter(r => r.status === "PENDING");
  if (!waiting.length) return;
  const h = document.createElement("h2"); h.textContent = "Refunds waiting for approval (" + waiting.length + ")"; box.append(h);
  for (const r of waiting) {
    const row = document.createElement("div"); row.className = "approval";
    const txt = document.createElement("div");
    txt.textContent = "₹" + (r.amountPaise / 100).toFixed(2) + " on order " + r.orderId + ", asked by " + r.requestedBy + (r.reason ? " (" + r.reason + ")" : "") + " · " + when(r.at);
    const pin = document.createElement("input"); pin.type = "password"; pin.inputMode = "numeric"; pin.placeholder = "Shop UPI PIN"; pin.autocomplete = "off"; pin.setAttribute("aria-label", "Shop UPI PIN to approve");
    const ok = document.createElement("button"); ok.className = "primary"; ok.type = "button"; ok.textContent = "Approve";
    const no = document.createElement("button"); no.type = "button"; no.textContent = "Reject";
    ok.onclick = () => act(async () => { const p = pin.value; pin.value = ""; await api("POST", "/gw/v1/refund-requests/" + encodeURIComponent(r.id) + "/approve", { pin: p }); say("Approved: the refund is on its way."); await loadOrders(); });
    no.onclick = () => act(async () => { await api("POST", "/gw/v1/refund-requests/" + encodeURIComponent(r.id) + "/reject"); say("Rejected. No money moved."); await loadOrders(); });
    row.append(txt, pin, ok, no); box.append(row);
  }
  const note = document.createElement("p"); note.className = "muted"; note.textContent = "Someone other than the person who asked approves, with the shop's UPI PIN. The PIN is used once and never stored."; box.append(note);
}

// ---- links
async function loadLinks() {
  const j = await api("GET", "/gw/v1/links");
  $("l-rows").innerHTML = j.links.map(l => `<tr><td><a href="${esc(l.url)}" target="_blank" rel="noopener">${esc(l.linkId)}</a><div class="muted">${esc(l.note)}</div></td><td>₹${esc(l.amount)}</td><td><span class="pill ${esc(l.status)}">${esc(l.status)}</span></td><td>${esc(when(l.expiresAt))}</td><td>
    <button data-copy="${esc(l.url)}">Copy link</button> ${l.status === "ACTIVE" ? `<button data-cancel="${esc(l.id)}">Cancel</button>` : ""}</td></tr>`).join("") || `<tr><td colspan="5" class="muted">No links yet.</td></tr>`;
  document.querySelectorAll("[data-copy]").forEach(b => b.onclick = () => navigator.clipboard.writeText(b.dataset.copy).then(() => say("Link copied.")));
  document.querySelectorAll("[data-cancel]").forEach(b => b.onclick = () => act(async () => { await api("POST", "/gw/v1/links/" + encodeURIComponent(b.dataset.cancel) + "/cancel"); await loadLinks(); }));
}
$("l-form").onsubmit = e => { e.preventDefault(); act(async () => {
  const days = Math.max(1, Math.min(90, parseInt($("l-days").value, 10) || 7));
  await api("POST", "/gw/v1/links", { linkId: $("l-ref").value.trim(), amount: $("l-amt").value.trim(), note: $("l-note").value.trim(), ttlSeconds: days * 86400 });
  $("l-ref").value = ""; $("l-amt").value = ""; $("l-note").value = ""; say("Link created."); await loadLinks();
}); };

// ---- webhooks
async function loadHooks() {
  const st = $("h-status").value;
  const j = await api("GET", "/gw/v1/webhooks" + (st ? "?status=" + encodeURIComponent(st) : ""));
  $("h-rows").innerHTML = j.webhooks.map(w => `<tr><td>${esc(w.event)}</td><td>${esc(w.orderId)}</td><td><span class="pill ${esc(w.status)}">${esc(w.status)}</span></td><td>${esc(w.attempts)}</td><td>${esc(w.lastError)}</td><td>${w.status !== "DELIVERED" ? `<button data-resend="${esc(w.id)}|${esc(w.deliveryId)}">Send again</button>` : ""}</td></tr>`).join("") || `<tr><td colspan="6" class="muted">No webhooks.</td></tr>`;
  document.querySelectorAll("[data-resend]").forEach(b => b.onclick = () => act(async () => { const [o, d] = b.dataset.resend.split("|"); await api("POST", "/gw/v1/orders/" + encodeURIComponent(o) + "/webhooks/" + encodeURIComponent(d) + "/resend"); say("Queued again."); await loadHooks(); }));
}
$("h-refresh").onclick = () => act(loadHooks);
$("h-status").onchange = () => act(loadHooks);
$("h-ping").onclick = () => act(async () => { const j = await api("POST", "/gw/v1/webhooks/test"); say(j.delivered ? "Your endpoint answered." : "Your endpoint did not accept it: " + j.detail, !j.delivered); });

// ---- keys
// ---- security: Google connect / disconnect (ADR-040) and passkeys (ADR-042)
const toBuf = s => Uint8Array.from(atob(s.replace(/-/g, "+").replace(/_/g, "/").padEnd(Math.ceil(s.length / 4) * 4, "=")), c => c.charCodeAt(0)).buffer;
const fromBuf = b => btoa(String.fromCharCode(...new Uint8Array(b))).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
async function authPost(path, body) { // a wrong code is an answer to show here, not a reason to sign out
  const r = await fetch(path, { method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json", "X-CSRF": CSRF }, body: JSON.stringify(body || {}), cache: "no-store" });
  const j = await r.json().catch(() => ({}));
  if (!r.ok) throw new Error(j.error || ("Error " + r.status));
  return j;
}
let codeAction = null;
function askCode(label, fn) { $("se-code-go").textContent = label; $("se-code").value = ""; $("se-code-form").classList.remove("hidden"); $("se-code").focus(); codeAction = fn; }
$("se-code-form").onsubmit = e => { e.preventDefault(); act(async () => { const c = $("se-code").value.trim(); if (!c) throw new Error("Enter a code."); await codeAction(c); $("se-code-form").classList.add("hidden"); await loadSecurity(); }); };
async function loadSecurity() {
  const me = await (await fetch("/auth/me", { credentials: "same-origin", cache: "no-store" })).json();
  if (!me.csrf) return toLogin();
  const em = $("se-email"); em.textContent = me.email + " ";
  if (me.mailAvailable) {
    const pill = document.createElement("span"); pill.className = "pill " + (me.emailVerified ? "ACTIVE" : "PENDING"); pill.textContent = me.emailVerified ? "confirmed" : "not confirmed"; em.append(pill);
    if (!me.emailVerified) {
      const again = document.createElement("button"); again.type = "button"; again.textContent = "Send the link again";
      again.onclick = () => act(async () => { await authPost("/auth/email/send"); say("Sent. Open the link in the email to confirm it. A confirmed email lets you reset a forgotten password."); });
      em.append(" ", again);
    }
  }
  $("se-pw").innerHTML = me.password ? '<span class="pill ACTIVE">set</span>' : '<span class="pill">none</span> this account signs in with Google';
  $("se-google").innerHTML = me.google ? '<span class="pill ACTIVE">connected</span>' : (me.googleAvailable ? '<span class="pill">not connected</span>' : '<span class="pill">not available on this server</span>');
  const box = $("se-actions"); box.replaceChildren();
  if (me.googleAvailable && !me.google) {
    const b = document.createElement("button"); b.className = "primary"; b.type = "button"; b.textContent = "Connect Google";
    b.onclick = () => act(async () => { const j = await authPost("/auth/google/link"); location.assign(j.url); });
    box.append(b);
  }
  const activity = await (await fetch("/auth/activity", { credentials: "same-origin", cache: "no-store" })).json().catch(() => ({ events: [] }));
  const words = { signin: "Signed in", signin_failed: "Wrong answer", first_step: "First step", locked: "Locked for a while", signup: "Account made", enrolled: "Authenticator set up",
    signout: "Signed out", google_linked: "Google connected", google_unlinked: "Google disconnected", google_link_started: "Google connect started", passkey_added: "Passkey added", passkey_removed: "Passkey removed" };
  $("se-act").innerHTML = (activity.events || []).map(e => `<tr><td>${esc(when(e.at))}</td><td>${esc(words[e.kind] || e.kind)}</td><td>${esc(e.factor || "")}</td><td><span class="pill ${e.ok ? "ACTIVE" : "FAILED"}">${e.ok ? "ok" : "refused"}</span></td><td>${esc((e.agent ? e.agent + " · " : "") + (e.addr || ""))}</td></tr>`).join("") || '<tr><td colspan="5" class="muted">Nothing yet.</td></tr>';
  const pk = $("se-pk"); pk.replaceChildren();
  if (!me.passkeysAvailable) pk.textContent = "not available on this server";
  else if (!me.passkeys.length) pk.textContent = "none yet";
  for (const p of me.passkeys || []) {
    const line = document.createElement("div"), rm = document.createElement("button");
    line.textContent = p.name + " · added " + new Date(p.added * 1000).toLocaleDateString() + " ";
    rm.type = "button"; rm.textContent = "Remove";
    rm.onclick = () => askCode("Remove passkey", async c => { await authPost("/auth/passkey/remove", { id: p.id, code: c }); say("Passkey removed."); });
    line.append(rm); pk.append(line);
  }
  if (me.passkeysAvailable && window.PublicKeyCredential && (me.passkeys || []).length < 10) {
    const b = document.createElement("button"); b.type = "button"; b.textContent = "Add a passkey";
    b.onclick = () => act(async () => {
      const o = await authPost("/auth/passkey/register/begin");
      let cred;
      try {
        cred = await navigator.credentials.create({ publicKey: { ...o, challenge: toBuf(o.challenge), user: { ...o.user, id: toBuf(o.user.id) },
          excludeCredentials: o.excludeCredentials.map(c => ({ type: c.type, id: toBuf(c.id) })) } });
      } catch (x) { throw new Error(x.name === "NotAllowedError" ? "No passkey was made." : x.message); }
      const answer = { clientDataJSON: fromBuf(cred.response.clientDataJSON), attestationObject: fromBuf(cred.response.attestationObject), name: "Passkey " + new Date().toLocaleDateString() };
      say("Almost there: enter a code to save the passkey.");
      askCode("Save passkey", async c => { await authPost("/auth/passkey/register/finish", { ...answer, code: c }); say("Passkey added. You can use it instead of a code when you sign in."); });
    });
    box.append(b);
  }
  if (me.google && me.password) {
    const b = document.createElement("button"); b.type = "button"; b.textContent = "Disconnect Google";
    b.onclick = () => askCode("Disconnect Google", async c => { await authPost("/auth/google/unlink", { code: c }); say("Google is disconnected."); });
    box.append(b);
  }
}
const gMessages = { linked: "That Google account is already connected to an account.", unverified: "Google has not verified that email address.",
  locked: "Too many tries. Wait a few minutes.", expired: "That took too long. Try again.", cancelled: "Connecting Google was cancelled.", failed: "Connecting Google did not work." };
function googleReturn() { // after Google, the server sends the browser back here with a one-step token in the fragment
  const h = new URLSearchParams(location.hash.slice(1)), g = h.get("g");
  if (!g) return false;
  history.replaceState(null, "", location.pathname);
  show("security");
  if (g === "link" && h.get("t")) { const t = h.get("t"); say("Google said yes. Enter a code to finish connecting it."); askCode("Connect Google", async c => { await authPost("/auth/google/confirm-link", { token: t, code: c }); say("Google is connected. You can now sign in with it, followed by your code."); }); }
  else if (g === "error") say(gMessages[h.get("m")] || gMessages.failed, true);
  return true;
}

// ---- team (ADR-046)
const ROLES = ["owner", "admin", "finance", "support", "developer"];
async function loadTeam() {
  const j = await (await fetch("/auth/team", { credentials: "same-origin", cache: "no-store" })).json();
  const manager = j.role === "owner" || j.role === "admin";
  $("tm-form").classList.toggle("hidden", !manager);
  $("tm-limit").classList.toggle("hidden", !manager);
  const st = await api("GET", "/gw/v1/settings");
  $("tm-over").value = st.refundApprovalOverPaise ? st.refundApprovalOver : "";
  const body = $("tm-rows"); body.replaceChildren();
  for (const m of j.members || []) {
    const tr = document.createElement("tr");
    const td = t => { const c = document.createElement("td"); if (t instanceof Node) c.append(t); else c.textContent = t; tr.append(c); return c; };
    td(m.email + (m.email === j.you ? " (you)" : ""));
    const canTouch = manager && m.email !== j.you && (j.role === "owner" || m.role !== "owner");
    if (canTouch) {
      const sel = document.createElement("select");
      for (const r of ROLES) { if (j.role !== "owner" && r === "owner") continue; const o = document.createElement("option"); o.value = r; o.textContent = r; o.selected = r === m.role; sel.append(o); }
      sel.onchange = () => act(async () => { await authPost("/auth/team/role", { email: m.email, role: sel.value }); say(m.email + " is now " + sel.value + "."); await loadTeam(); });
      td(sel);
    } else td(m.role);
    const st = document.createElement("span"); st.className = "pill " + (m.joined ? "ACTIVE" : "PENDING"); st.textContent = m.joined ? "joined" : "invited"; td(st);
    td([m.google ? "Google" : "", m.passkeys ? m.passkeys + " passkey" + (m.passkeys > 1 ? "s" : "") : ""].filter(Boolean).join(", "));
    if (canTouch) {
      const rm = document.createElement("button"); rm.type = "button"; rm.textContent = m.joined ? "Remove" : "Cancel invite";
      rm.onclick = () => act(async () => { if (!confirm("Remove " + m.email + " from this shop? They are signed out at once.")) return; await authPost("/auth/team/remove", { email: m.email }); say(m.email + " was removed."); await loadTeam(); });
      td(rm);
    } else td("");
    body.append(tr);
  }
}
$("tm-limit").onsubmit = e => { e.preventDefault(); act(async () => {
  const st = await api("POST", "/gw/v1/settings", { refundApprovalOver: $("tm-over").value.trim() });
  say(st.refundApprovalOverPaise ? "Refunds above ₹" + st.refundApprovalOver + " now need a second person." : "Every refund is made by one person again.");
}); };
$("tm-form").onsubmit = e => { e.preventDefault(); act(async () => {
  const j = await authPost("/auth/team/invite", { email: $("tm-email").value.trim(), role: $("tm-role").value });
  const box = $("tm-link"); box.classList.remove("hidden");
  box.innerHTML = `<p><b>${j.mailed ? "Invite sent by email." : "Send this link to them yourself."}</b> It works once, for 7 days.</p><div class="secret" id="tm-secret"></div>`;
  $("tm-secret").textContent = j.link; $("tm-email").value = "";
  await loadTeam();
}); };

// ---- customers and products (ADR-049)
const rupee = p => "₹" + (p / 100).toLocaleString("en-IN", { minimumFractionDigits: 2, maximumFractionDigits: 2 });
async function loadCatalog() {
  const c = await api("GET", "/gw/v1/customers?q=" + encodeURIComponent($("cu-q").value.trim()));
  $("cu-rows").innerHTML = c.customers.map(x => `<tr><td>${esc(x.name)}</td><td>${esc(x.email)}</td><td>${esc(x.phone)}</td><td>${esc(x.vpa)}</td><td>${esc(x.gstin)}</td></tr>`).join("") || `<tr><td colspan="5" class="muted">No customers yet.</td></tr>`;
  const p = await api("GET", "/gw/v1/products?all=true");
  $("pr-rows").innerHTML = p.products.map(x => `<tr><td>${esc(x.name)}${x.active ? "" : ' <span class="pill EXPIRED">archived</span>'}</td><td>${esc(rupee(x.pricePaise))}${x.unit ? " / " + esc(x.unit) : ""}</td><td>${esc(x.gstRate)}%</td><td>${esc(x.hsn)}</td><td><button type="button" data-arch="${esc(x.id)}" data-on="${x.active ? 0 : 1}">${x.active ? "Archive" : "Restore"}</button></td></tr>`).join("") || `<tr><td colspan="5" class="muted">No products yet.</td></tr>`;
  document.querySelectorAll("[data-arch]").forEach(b => b.onclick = () => act(async () => {
    const x = p.products.find(y => y.id === b.dataset.arch);
    await api("POST", "/gw/v1/products/" + encodeURIComponent(x.id), { name: x.name, description: x.description || "", price: (x.pricePaise / 100).toFixed(2), unit: x.unit || "", gstRate: x.gstRate, hsn: x.hsn || "", active: b.dataset.on === "1" });
    await loadCatalog();
  }));
}
let cuTimer = 0;
$("cu-q").oninput = () => { clearTimeout(cuTimer); cuTimer = setTimeout(() => act(loadCatalog), 250); };
$("cu-form").onsubmit = e => { e.preventDefault(); act(async () => {
  await api("POST", "/gw/v1/customers", { name: $("cu-name").value.trim(), email: $("cu-email").value.trim(), phone: $("cu-phone").value.trim(), vpa: $("cu-vpa").value.trim(), gstin: $("cu-gstin").value.trim() });
  for (const id of ["cu-name", "cu-email", "cu-phone", "cu-vpa", "cu-gstin"]) $(id).value = "";
  say("Customer added."); await loadCatalog();
}); };
$("pr-form").onsubmit = e => { e.preventDefault(); act(async () => {
  await api("POST", "/gw/v1/products", { name: $("pr-name").value.trim(), price: $("pr-price").value.trim(), gstRate: Number($("pr-gst").value), hsn: $("pr-hsn").value.trim(), unit: $("pr-unit").value.trim() });
  for (const id of ["pr-name", "pr-price", "pr-hsn", "pr-unit"]) $(id).value = "";
  say("Product added."); await loadCatalog();
}); };

// ---- invoices (ADR-050)
let ivProducts = [];
function lineRow() {
  const row = document.createElement("div"); row.className = "row ivline";
  const sel = document.createElement("select"); sel.innerHTML = ivProducts.map(p => `<option value="${esc(p.id)}">${esc(p.name)} · ${esc(rupee(p.pricePaise))} + ${esc(p.gstRate)}%</option>`).join("");
  const qty = document.createElement("input"); qty.type = "number"; qty.min = "1"; qty.value = "1"; qty.setAttribute("aria-label", "Quantity");
  const rm = document.createElement("button"); rm.type = "button"; rm.textContent = "Remove"; rm.onclick = () => { row.remove(); sumLines(); };
  const l1 = document.createElement("label"); l1.textContent = "Product"; l1.append(sel);
  const l2 = document.createElement("label"); l2.textContent = "Qty"; l2.append(qty);
  sel.onchange = qty.oninput = sumLines;
  row.append(l1, l2, rm); return row;
}
function sumLines() {
  let t = 0;
  document.querySelectorAll(".ivline").forEach(r => { const p = ivProducts.find(x => x.id === r.querySelector("select").value); const q = Number(r.querySelector("input").value) || 0; if (p) t += p.pricePaise * q * (1 + p.gstRate / 100); });
  $("iv-sum").textContent = t ? "About " + rupee(Math.round(t)) + " with GST" : "";
}
async function loadInvoices() {
  const [iv, cu, pr, st] = await Promise.all([api("GET", "/gw/v1/invoices"), api("GET", "/gw/v1/customers"), api("GET", "/gw/v1/products"), api("GET", "/gw/v1/settings")]);
  ivProducts = pr.products;
  $("iv-cust").innerHTML = cu.customers.map(c => `<option value="${esc(c.id)}">${esc(c.name)}</option>`).join("") || `<option value="">Add a customer first</option>`;
  if (!document.querySelector(".ivline") && ivProducts.length) $("iv-lines").append(lineRow());
  const b = st.billing || {}; $("bl-name").value = b.legalName || ""; $("bl-gstin").value = b.gstin || ""; $("bl-state").value = b.state || ""; $("bl-addr").value = b.address || ""; $("bl-prefix").value = b.invoicePrefix || "";
  $("iv-rows").innerHTML = iv.invoices.map(v => `<tr><td>${esc(v.number || "Draft")}</td><td>${esc(v.to.name)}</td><td>${esc(rupee(v.totalPaise))}</td><td><span class="pill ${esc({ DRAFT: "CREATED", ISSUED: "PENDING", PAID: "PAID", VOID: "CANCELLED" }[v.status])}">${esc(v.status.toLowerCase())}</span></td><td>${esc(v.dueAt && !String(v.dueAt).startsWith("0001") ? new Date(v.dueAt).toLocaleDateString() : "")}</td><td>
    ${v.status === "DRAFT" ? `<button data-iv="issue" data-id="${esc(v.id)}">Issue</button>` : ""}
    ${v.status === "ISSUED" ? `<button data-iv="remind" data-id="${esc(v.id)}">Remind</button>` : ""}
    ${v.status !== "PAID" && v.status !== "VOID" ? `<button data-iv="void" data-id="${esc(v.id)}">Void</button>` : ""}
    ${v.status !== "DRAFT" ? `<a href="/invoice/${esc(v.id)}" target="_blank" rel="noopener">Open</a>` : ""}</td></tr>`).join("") || `<tr><td colspan="6" class="muted">No invoices yet.</td></tr>`;
  document.querySelectorAll("[data-iv]").forEach(btn => btn.onclick = () => act(async () => {
    const id = btn.dataset.id, what = btn.dataset.iv;
    if (what === "void" && !confirm("Void this invoice? Its number stays used and its payment link stops.")) return;
    const j = await api("POST", "/gw/v1/invoices/" + encodeURIComponent(id) + "/" + what);
    if (what === "remind") {
      const box = $("iv-share"); box.classList.remove("hidden");
      box.innerHTML = `<p>${j.mailed ? "Emailed the customer." : esc(j.note || "No email was sent.")} Share it another way:</p><p><a id="iv-wa" target="_blank" rel="noopener">Share on WhatsApp</a> · <span class="secret" id="iv-page"></span></p>`;
      $("iv-wa").href = j.whatsapp; $("iv-page").textContent = j.page;
    } else say(what === "issue" ? "Issued " + j.number + ". The customer can open and pay it." : "Voided.");
    await loadInvoices();
  }));
}
$("iv-add").onclick = () => { if (!ivProducts.length) return say("Add a product first, on Customers & products.", true); $("iv-lines").append(lineRow()); };
$("iv-form").onsubmit = e => { e.preventDefault(); act(async () => {
  const lines = [...document.querySelectorAll(".ivline")].map(r => ({ productId: r.querySelector("select").value, qty: Number(r.querySelector("input").value) }));
  await api("POST", "/gw/v1/invoices", { customerId: $("iv-cust").value, lines, notes: $("iv-notes").value.trim(), dueDays: Number($("iv-due").value) });
  $("iv-lines").replaceChildren(); $("iv-notes").value = ""; say("Draft saved. Issue it to give it a number and a payment link."); await loadInvoices();
}); };
$("bl-form").onsubmit = e => { e.preventDefault(); act(async () => {
  await api("POST", "/gw/v1/billing", { legalName: $("bl-name").value.trim(), gstin: $("bl-gstin").value.trim(), state: $("bl-state").value.trim(), address: $("bl-addr").value.trim(), invoicePrefix: $("bl-prefix").value.trim() });
  say("Billing details saved. New invoices will use them.");
}); };


// ---- invoice from a message (ADR-074)
let ivmProposal = null;
$("ivm-read").onclick = () => act(async () => {
  const j = await api("POST", "/gw/v1/invoices/propose", { text: $("ivm-text").value });
  const p = ivmProposal = j.proposal, out = $("ivm-out");
  const who = p.customer ? "Customer: " + p.customer : p.newCustomer ? "New customer: " + [p.newCustomer.name, p.newCustomer.email, p.newCustomer.phone].filter(Boolean).join(", ") : "Customer: not found";
  const lines = p.lines.map(l => `${l.qty} × ${l.name}` + (l.productId ? " (from your catalogue)" : l.price ? ` at ₹${l.price} + 18% GST` : " (no price)"));
  out.replaceChildren();
  const add = (tag, text, cls) => { const e = document.createElement(tag); e.textContent = text; if (cls) e.className = cls; out.append(e); return e; };
  add("p", who);
  const ul = document.createElement("ul"); lines.forEach(t => { const li = document.createElement("li"); li.textContent = t; ul.append(li); }); out.append(ul);
  if (p.dueDays) add("p", "Due in " + p.dueDays + " days", "muted");
  for (const q of p.questions || []) add("p", "Check: " + q, "muted");
  for (const u of p.unread || []) add("p", "Could not read: " + u, "muted");
  const ok = p.lines.length && p.lines.every(l => l.productId || l.price) && (p.customerId || (p.newCustomer && p.newCustomer.name !== "New customer"));
  const save = document.createElement("button"); save.type = "button"; save.className = "primary"; save.textContent = "Save as draft invoice"; save.disabled = !ok;
  save.onclick = () => act(async () => {
    let cid = ivmProposal.customerId;
    if (!cid) { const c = await api("POST", "/gw/v1/customers", { name: ivmProposal.newCustomer.name, email: ivmProposal.newCustomer.email, phone: ivmProposal.newCustomer.phone, gstin: ivmProposal.newCustomer.gstin }); cid = c.id; }
    await api("POST", "/gw/v1/invoices", { customerId: cid, dueDays: ivmProposal.dueDays || 15, lines: ivmProposal.lines.map(l => l.productId ? { productId: l.productId, qty: l.qty } : { name: l.name, price: l.price, qty: l.qty }) });
    out.replaceChildren(); $("ivm-text").value = ""; say("Draft invoice saved. Check it below, then issue it."); await loadInvoices();
  });
  out.append(save);
  if (!ok) add("p", "Answer the checks above first, or make the invoice by hand below.", "muted");
});

// ---- daily summary and follow-ups (ADR-073)
async function loadDigest() {
  const d = await api("GET", "/gw/v1/digest");
  $("dg-head").textContent = "· " + d.taken + " from " + d.paid + " paid";
  $("dg-lines").replaceChildren(...d.lines.map(l => { const li = document.createElement("li"); li.textContent = l; return li; }));
  const f = await api("GET", "/gw/v1/followups");
  $("fu").classList.toggle("hidden", !f.followUps.length);
  $("fu-count").textContent = f.followUps.length;
  $("fu-list").replaceChildren(...f.followUps.map(x => {
    const box = document.createElement("div"); box.className = "fu";
    const h = document.createElement("p"); h.innerHTML = "<b></b>"; h.firstChild.textContent = x.title + (x.to ? " · " + x.to : "");
    const t = document.createElement("p"); t.className = "muted"; t.textContent = x.text;
    const row = document.createElement("div"); row.className = "row";
    const wa = document.createElement("a"); wa.className = "btn"; wa.href = x.whatsapp; wa.target = "_blank"; wa.rel = "noopener"; wa.textContent = "Open in WhatsApp";
    row.append(wa);
    if (x.action === "remind_invoice") { const r = document.createElement("button"); r.type = "button"; r.textContent = "Send reminder"; r.onclick = () => act(async () => { const j = await api("POST", "/gw/v1/invoices/" + encodeURIComponent(x.target) + "/remind"); say(j.mailed ? "Reminder emailed." : "Mail is not set up; use the WhatsApp link."); }); row.append(r); }
    const dm = document.createElement("button"); dm.type = "button"; dm.textContent = "Dismiss"; dm.onclick = () => act(async () => { await api("POST", "/gw/v1/followups/dismiss", { key: x.key }); await loadDigest(); }); row.append(dm);
    box.append(h, t, row); return box;
  }));
}

// ---- ask your books (ADR-072): now the Ask AI panel, in console-account.js (ADR-098)
// ---- profile (ADR-098): drawn by console-account.js
function loadProfile() { return window.profileLoad(); }
// ---- go live (ADR-101): drawn by console-account.js
function loadActivate() { return window.activateLoad(); }

// ---- rules (ADR-070)
const ruleEvents = { "order.paid": "paid", "order.failed": "failed", "order.expired": "expired", "order.reversed": "reversed" };
function ruleForm() {
  const n = parseInt($("ru-count").value, 10);
  const when = { event: $("ru-event").value };
  if ($("ru-over").value.trim()) when.amountOver = $("ru-over").value.trim();
  if ($("ru-payer").value.trim()) when.payerLike = $("ru-payer").value.trim();
  if (Number.isFinite(n)) when.repeat = { count: n, window: $("ru-window").value };
  if ($("ru-mk").value.trim()) { when.metaKey = $("ru-mk").value.trim(); when.metaValue = $("ru-mv").value; }
  const then = {};
  if ($("ru-tag").value.trim()) then.tag = $("ru-tag").value.trim().toLowerCase();
  if ($("ru-hold").checked) then.hold = true;
  if ($("ru-notify").checked) then.notify = true;
  if ($("ru-refund").checked) then.proposeRefund = true;
  return { name: $("ru-name").value.trim() || "Rule", enabled: true, when, then };
}
const whenText = w => ["order " + (ruleEvents[w.event] || w.event), w.amountOver && "over " + w.amountOver, w.payerLike && "payer " + w.payerLike, w.repeat && "payment " + w.repeat.count + "+ in " + w.repeat.window, w.metaKey && w.metaKey + " = " + w.metaValue].filter(Boolean).join(", ");
const thenText = t => [t.tag && "tag " + t.tag, t.hold && "hold payouts", t.notify && "notify", t.proposeRefund && "propose refund"].filter(Boolean).join(", ");
async function loadSuggestions() { // ADR-075: suggestions with their backtest; a person makes the rule
  const j = await api("GET", "/gw/v1/rules/suggestions"), box = $("ru-sug"); box.replaceChildren();
  if (!j.suggestions.length) return;
  const h = document.createElement("h2"); h.className = "sub"; h.textContent = "Suggested from your history"; box.append(h);
  for (const x of j.suggestions) {
    const card = document.createElement("div"); card.className = "fu";
    const p = document.createElement("p"); p.innerHTML = "<b></b>"; p.firstChild.textContent = x.rule.name;
    const w = document.createElement("p"); w.className = "muted"; w.textContent = x.why + ` On your past orders it would have matched ${x.backtest.matched} of ${x.backtest.considered}.`;
    const b = document.createElement("button"); b.type = "button"; b.textContent = "Make this rule";
    b.onclick = () => act(async () => { await api("POST", "/gw/v1/rules", x.rule); say("Rule made."); await loadRules(); });
    card.append(p, w, b); box.append(card);
  }
}
async function loadRules() {
  loadSuggestions().catch(() => {});
  const j = await api("GET", "/gw/v1/rules");
  $("ru-rows").innerHTML = j.rules.map(r => `<tr><td>${esc(r.name)}</td><td>${esc(whenText(r.when))}</td><td>${esc(thenText(r.then))}</td><td>${esc(r.matched)}</td>
    <td><input type="checkbox" data-ru-on="${esc(r.id)}" ${r.enabled ? "checked" : ""} aria-label="Rule ${esc(r.name)} is on"></td><td><button data-ru-del="${esc(r.id)}">Delete</button></td></tr>`).join("") || `<tr><td colspan="6" class="muted">No rules yet.</td></tr>`;
  document.querySelectorAll("[data-ru-on]").forEach(c => c.onchange = () => act(async () => { const r = j.rules.find(x => x.id === c.dataset.ruOn); await api("POST", "/gw/v1/rules/" + encodeURIComponent(r.id), { ...r, enabled: c.checked }); say(c.checked ? "Rule on." : "Rule off."); await loadRules(); }));
  document.querySelectorAll("[data-ru-del]").forEach(b => b.onclick = () => act(async () => { await api("POST", "/gw/v1/rules/" + encodeURIComponent(b.dataset.ruDel) + "/delete"); say("Rule deleted."); await loadRules(); }));
}
$("ru-test").onclick = () => act(async () => {
  const j = await api("POST", "/gw/v1/rules/backtest", ruleForm()), a = j.actions || {};
  $("ru-report").textContent = `Of ${j.considered} past orders where this happened, the rule would have matched ${j.matched}` + (j.matched ? ` (${Object.entries(a).map(([k, v]) => v + " " + k).join(", ")}). First: ${j.orders.map(o => o.orderId + " " + o.amount + " " + o.currency).slice(0, 5).join("; ")}.` : ".") + " Nothing was changed.";
});
$("ru-form").onsubmit = e => { e.preventDefault(); act(async () => { await api("POST", "/gw/v1/rules", ruleForm()); $("ru-form").reset(); $("ru-report").textContent = ""; say("Rule saved. It runs on the next order event."); await loadRules(); }); };

// ---- brand and receipt (ADR-066)
const hex = /^#([0-9a-fA-F]{3}|[0-9a-fA-F]{6})$/;
const long6 = h => h.length === 4 ? "#" + [...h.slice(1)].map(c => c + c).join("") : h.toLowerCase();
function brandForm() {
  const r = $("br-radius").dataset.set === "1" ? parseInt($("br-radius").value, 10) : undefined;
  return { name: $("br-name").value.trim(), logoUrl: $("br-logo").value.trim(), color: $("br-color-t").value.trim(), color2: $("br-color2-t").value.trim(), radius: r,
    font: $("br-font").value, appearance: $("br-appearance").value, receiptNote: $("br-note").value.trim(), support: $("br-support").value.trim() };
}
function preview() {
  const b = brandForm(), p = $("br-preview");
  const ink = h => { const c = [1, 3, 5].map(i => parseInt(long6(h).slice(i, i + 2), 16) / 255).map(v => v <= .03928 ? v / 12.92 : Math.pow((v + .055) / 1.055, 2.4)); return .2126 * c[0] + .7152 * c[1] + .0722 * c[2] > .4 ? "#091e10" : "#fff"; };
  const a1 = hex.test(b.color) ? long6(b.color) : "#067b3e";
  p.style.setProperty("--pa", a1); p.style.setProperty("--pa2", hex.test(b.color2) ? long6(b.color2) : a1); p.style.setProperty("--pink", ink(a1));
  p.style.setProperty("--pr", (b.radius ?? 16) + "px");
  p.style.fontFamily = { rounded: 'ui-rounded, "Nunito", system-ui, sans-serif', serif: 'Georgia, serif', mono: 'ui-monospace, Menlo, monospace' }[b.font] || "";
  $("pv-name").textContent = b.name || "Your shop";
  const logo = p.querySelector(".pv-logo"); logo.textContent = "₹";
  if (/^https:\/\/[^\s"'<>]+$/.test(b.logoUrl)) { const i = document.createElement("img"); i.alt = ""; i.referrerPolicy = "no-referrer"; i.onerror = () => { logo.textContent = "₹"; }; i.src = b.logoUrl; logo.replaceChildren(i); }
  $("pv-note").textContent = b.receiptNote.replaceAll("{shop}", b.name || "Your shop").replaceAll("{amount}", "₹499.00").replaceAll("{order}", "order_…");
  $("pv-support").textContent = b.support ? "Need help? " + b.support : "";
  $("br-radius-v").textContent = (b.radius ?? 16) + " px";
}
function fillBrand(b) {
  $("br-name").value = b.name || ""; $("br-logo").value = b.logoUrl || "";
  $("br-color-t").value = b.color || ""; $("br-color").value = hex.test(b.color || "") ? long6(b.color) : "#067b3e";
  $("br-color2-t").value = b.color2 || ""; $("br-color2").value = hex.test(b.color2 || "") ? long6(b.color2) : "#1a8446";
  $("br-radius").value = b.radius ?? 16; $("br-radius").dataset.set = b.radius === undefined || b.radius === null ? "" : "1";
  $("br-font").value = b.font || ""; $("br-appearance").value = b.appearance || "";
  $("br-note").value = b.receiptNote || ""; $("br-support").value = b.support || "";
  preview();
}
async function loadBrand() { const j = await api("GET", "/gw/v1/brand"); fillBrand(j.brand || {}); drawDomain(await api("GET", "/gw/v1/domain")); }
for (const [pick, text] of [["br-color", "br-color-t"], ["br-color2", "br-color2-t"]]) {
  $(pick).oninput = () => { $(text).value = $(pick).value; preview(); };
  $(text).oninput = () => { if (hex.test($(text).value.trim())) $(pick).value = long6($(text).value.trim()); preview(); };
}
$("br-radius").oninput = () => { $("br-radius").dataset.set = "1"; preview(); };
for (const id of ["br-name", "br-logo", "br-font", "br-appearance", "br-note", "br-support"]) $(id).addEventListener("input", preview);
$("br-form").onsubmit = e => { e.preventDefault(); act(async () => {
  const b = brandForm();
  for (const c of [b.color, b.color2]) if (c && !hex.test(c)) throw new Error("A colour looks like #067b3e.");
  if (b.logoUrl && !/^https:\/\//.test(b.logoUrl)) throw new Error("The logo must be an https address.");
  const j = await api("POST", "/gw/v1/brand", b); fillBrand(j.brand || {});
  say("Brand saved. Checkout, payment links and receipts use it now.");
}); };
$("br-reset").onclick = () => act(async () => { const j = await api("POST", "/gw/v1/brand", {}); fillBrand(j.brand || {}); say("Back to the default look."); });

// ---- custom domain (ADR-066)
function drawDomain(j) {
  const box = $("dm-state"), d = j.domain;
  box.replaceChildren();
  const p = (text, cls) => { const e = document.createElement("p"); if (cls) e.className = cls; e.textContent = text; box.append(e); return e; };
  p("Your customer pages are at " + (j.base || location.origin), "muted");
  if (!d) return;
  $("dm-name").value = d.domain;
  if (d.status === "VERIFIED") p("✓ " + d.domain + " is verified and in use.", "good");
  else {
    p("Add this TXT record at your DNS provider, then verify:");
    const rec = document.createElement("div"); rec.className = "secret"; rec.textContent = d.txtName + "  TXT  " + d.txtValue; box.append(rec);
    p("Also point " + d.domain + " at this gateway with a CNAME. The operator serves it over HTTPS.", "muted");
  }
  const row = document.createElement("div"); row.className = "row"; row.style.marginTop = "10px";
  if (d.status !== "VERIFIED") { const v = document.createElement("button"); v.type = "button"; v.className = "primary"; v.textContent = "Verify"; v.onclick = () => act(async () => { try { drawDomain(await api("POST", "/gw/v1/domain/verify")); say("Verified. New links use " + d.domain + "."); } catch (e) { throw new Error(e.message); } }); row.append(v); }
  const x = document.createElement("button"); x.type = "button"; x.textContent = "Stop using it"; x.onclick = () => act(async () => { drawDomain(await api("POST", "/gw/v1/domain/remove")); $("dm-name").value = ""; say("Back to the gateway's address."); });
  row.append(x); box.append(row);
}
$("dm-form").onsubmit = e => { e.preventDefault(); act(async () => drawDomain(await api("POST", "/gw/v1/domain", { domain: $("dm-name").value.trim() }))); };

// ---- subscriptions (ADR-051)
async function loadSubs() {
  const [pl, sb] = await Promise.all([api("GET", "/gw/v1/plans"), api("GET", "/gw/v1/subscriptions")]);
  const name = id => (pl.plans.find(p => p.id === id) || {}).name || id;
  $("pl-rows").innerHTML = pl.plans.map(p => `<tr><td>${esc(p.name)}</td><td>${esc(rupee(p.amountPaise))}</td><td>${p.interval === "WEEKLY" ? "week" : "month"}</td><td>${p.trialDays ? esc(p.trialDays) + " days" : ""}</td></tr>`).join("") || `<tr><td colspan="4" class="muted">No plans yet.</td></tr>`;
  $("sb-plan").innerHTML = pl.plans.filter(p => p.active).map(p => `<option value="${esc(p.id)}">${esc(p.name)} · ${esc(rupee(p.amountPaise))}</option>`).join("");
  const pill = { PENDING_APPROVAL: "PENDING", TRIALING: "CREATED", ACTIVE: "ACTIVE", PAST_DUE: "FAILED", PAUSED: "PROCESSING", CANCELLED: "CANCELLED", ENDED: "EXPIRED" };
  $("sb-rows").innerHTML = sb.subscriptions.map(x => `<tr><td>${esc(x.payer)}</td><td>${esc(name(x.planId))}</td><td><span class="pill ${pill[x.status] || ""}">${esc(x.status.replace("_", " ").toLowerCase())}</span></td><td>${esc(x.nextChargeAt && !String(x.nextChargeAt).startsWith("0001") && /ACTIVE|TRIALING|PAST_DUE/.test(x.status) ? when(x.nextChargeAt) : "")}</td><td class="muted">${esc(x.note)}</td><td>
    ${/ACTIVE|TRIALING/.test(x.status) ? `<button data-sb="pause" data-id="${esc(x.id)}">Pause</button>` : ""}${x.status === "PAUSED" ? `<button data-sb="resume" data-id="${esc(x.id)}">Resume</button>` : ""}
    ${/ACTIVE|TRIALING|PAST_DUE|PAUSED|PENDING/.test(x.status) ? `<button data-sb="cancel" data-id="${esc(x.id)}">Cancel</button>` : ""}</td></tr>`).join("") || `<tr><td colspan="6" class="muted">No subscriptions yet.</td></tr>`;
  document.querySelectorAll("[data-sb]").forEach(b => b.onclick = () => act(async () => {
    if (b.dataset.sb === "cancel" && !confirm("Cancel now? No more charges will be taken.")) return;
    await api("POST", "/gw/v1/subscriptions/" + encodeURIComponent(b.dataset.id) + "/" + b.dataset.sb); await loadSubs();
  }));
}
$("pl-form").onsubmit = e => { e.preventDefault(); act(async () => {
  await api("POST", "/gw/v1/plans", { name: $("pl-name").value.trim(), amount: $("pl-amt").value.trim(), interval: $("pl-int").value, trialDays: Number($("pl-trial").value) || 0 });
  $("pl-name").value = ""; $("pl-amt").value = ""; say("Plan added."); await loadSubs();
}); };
$("sb-form").onsubmit = e => { e.preventDefault(); act(async () => {
  await api("POST", "/gw/v1/subscriptions", { planId: $("sb-plan").value, payer: $("sb-payer").value.trim() });
  $("sb-payer").value = ""; say("Asked. The customer approves the autopay in their UPI app; the first charge follows."); await loadSubs();
}); };

// ---- statements (ADR-052)
function stRange() {
  const today = new Date(), from = new Date(Date.now() - 29 * 864e5), d = x => x.toISOString().slice(0, 10);
  if (!$("st-from").value) $("st-from").value = d(from);
  if (!$("st-to").value) $("st-to").value = d(today);
  return "from=" + encodeURIComponent($("st-from").value) + "&to=" + encodeURIComponent($("st-to").value);
}
async function loadStatement() {
  const j = await api("GET", "/gw/v1/reports/statement?" + stRange());
  $("st-sum").innerHTML = [["Paid", j.paidPaise, "paid"], ["Refunded", j.refundedPaise, "fail"], ["Net", j.netPaise, "all"], ["Waiting for a bank", j.inDoubtPaise, "open"]]
    .map(([k, v, c]) => `<div class="stat ${c}"><span>${k}</span><b>${esc(rupee(v))}</b></div>`).join("");
  $("st-rows").innerHTML = j.rows.slice().reverse().map(r => `<tr><td>${esc(when(r.at))}</td><td>${r.kind === "PAYMENT" ? "Payment" : "Refund"}</td><td>${esc(r.orderId)}</td><td>${esc(r.payer)}</td><td><span class="pill ${r.status === "SETTLED" ? "PAID" : "PENDING"}">${r.status === "SETTLED" ? "done" : "waiting"}</span></td><td>${esc(rupee(r.amountPaise))}</td></tr>`).join("") || `<tr><td colspan="6" class="muted">Nothing in these dates.</td></tr>`;
}
$("st-form").onsubmit = e => { e.preventDefault(); act(loadStatement); };
document.querySelectorAll("[data-st]").forEach(b => b.onclick = () => act(async () => {
  const r = await fetch("/gw/v1/reports/statement?" + stRange() + "&format=" + b.dataset.st, { credentials: "same-origin", headers: TEST ? { "X-OpenUPI-Mode": "test" } : {} });
  if (!r.ok) throw new Error((await r.json().catch(() => ({}))).error || "Could not make the file.");
  const a = document.createElement("a"); a.href = URL.createObjectURL(await r.blob());
  a.download = "statement-" + $("st-from").value + "-to-" + $("st-to").value + "." + b.dataset.st; a.click(); URL.revokeObjectURL(a.href);
}));

// ---- sellers and splits (ADR-053)
async function loadSplits() {
  const [sl, sp] = await Promise.all([api("GET", "/gw/v1/sellers"), api("GET", "/gw/v1/splits")]);
  const name = id => (sl.sellers.find(x => x.id === id) || {}).name || id;
  $("sl-rows").innerHTML = sl.sellers.map(x => `<tr><td>${esc(x.name)}</td><td>${esc(x.vpa)}</td><td><code>${esc(x.id)}</code></td></tr>`).join("") || `<tr><td colspan="3" class="muted">No sellers yet.</td></tr>`;
  const pill = { DUE: "PENDING", WAITING: "CREATED", PAYING: "PROCESSING", PAID: "PAID", FAILED: "FAILED" };
  $("sp-rows").innerHTML = sp.splits.map(x => `<tr><td>${esc(x.orderId)}</td><td>${esc(name(x.sellerId))}</td><td>${esc(rupee(x.amountPaise))}</td><td><span class="pill ${pill[x.state] || ""}">${esc(x.state.toLowerCase())}</span></td></tr>`).join("") || `<tr><td colspan="4" class="muted">No split orders yet.</td></tr>`;
}
$("sl-form").onsubmit = e => { e.preventDefault(); act(async () => { await api("POST", "/gw/v1/sellers", { name: $("sl-name").value.trim(), vpa: $("sl-vpa").value.trim() }); $("sl-name").value = $("sl-vpa").value = ""; say("Seller added."); await loadSplits(); }); };
$("sp-form").onsubmit = e => { e.preventDefault(); act(async () => {
  const pin = $("sp-pin").value; $("sp-pin").value = "";
  const j = await api("POST", "/gw/v1/splits/payout", { pin });
  say(j.payouts.length ? j.payouts.filter(p => p.state === "PAID").length + " of " + j.payouts.length + " parts paid." : "Nothing is due.");
  await loadSplits();
}); };

// ---- bills and cash (ADR-092)
// Declared as functions, not consts: the tab can be opened from the address (#books) while the
// script is still starting, before a const further down exists.
function inr(p) { return "₹" + (p / 100).toLocaleString("en-IN", { minimumFractionDigits: 2, maximumFractionDigits: 2 }); }
function cellOf(txt, cls) { const td = document.createElement("td"); td.textContent = txt; if (cls) td.className = cls; return td; }
async function loadBooks() {
  const [f, b, vs, rec] = await Promise.all([api("GET", "/gw/v1/forecast"), api("GET", "/gw/v1/bills"), api("GET", "/gw/v1/vendors"), api("GET", "/gw/v1/bills/recurring")]);
  drawVendors(vs.vendors, rec.recurring);
  $("bk-bal-now").textContent = f.balance ? `Running forward from ${inr(f.balance.amountPaise)}, ${f.balance.source === "bank" ? "your bank's figure" : "as you entered it"} on ${new Date(f.balance.asOf).toLocaleDateString()}.` : "Your bank balance is not known here. Enter it to see it run forward.";
  const flags = $("bk-flags");
  flags.replaceChildren(...f.flags.map(x => { const p = document.createElement("p"); p.className = "approval"; p.textContent = (x.level === "alert" ? "Needs a look: " : "Worth a look: ") + x.text; return p; }));
  $("bk-days").replaceChildren(...f.days.map(d => {
    const tr = document.createElement("tr");
    tr.append(cellOf(new Date(d.day + "T00:00:00").toLocaleDateString(undefined, { weekday: "short", day: "numeric", month: "short" })), cellOf(inr(d.in)), cellOf(d.out ? inr(d.out) : "—"),
      cellOf(inr(d.net), d.net < 0 ? "err" : ""), cellOf(d.balance === undefined ? "—" : inr(d.balance), d.balance < 0 ? "err" : ""), cellOf((d.notes || []).join(" · ")));
    return tr;
  }));
  $("bk-basis").textContent = f.basis + " A usual day lately: " + inr(f.typicalDayPaise) + ".";
  const rows = b.bills.map(x => {
    const tr = document.createElement("tr"), pill = document.createElement("span");
    pill.className = "pill " + ({ PAID: "PAID", OPEN: "PENDING", PAYING: "PROCESSING", FAILED: "FAILED", DECLINED: "CANCELLED" }[x.status] || "");
    pill.textContent = x.status.toLowerCase();
    const st = document.createElement("td"); st.append(pill);
    if (x.reason && x.status === "FAILED") { const why = document.createElement("div"); why.className = "muted"; why.textContent = x.reason; st.append(why); }
    tr.append(cellOf(new Date(x.due).toLocaleDateString()), cellOf(x.vendor + " · " + x.payTo), cellOf(inr(x.amountPaise)), st, cellOf(x.addedBy.startsWith("agent:") ? "an agent" : x.addedBy));
    const act2 = document.createElement("td");
    if (x.status === "OPEN" || x.status === "FAILED") {
      const pin = document.createElement("input"); pin.type = "password"; pin.inputMode = "numeric"; pin.placeholder = "Shop PIN"; pin.setAttribute("aria-label", "Shop UPI PIN for " + x.vendor); pin.style.maxWidth = "110px";
      const pay = document.createElement("button"); pay.type = "button"; pay.textContent = "Pay";
      const no = document.createElement("button"); no.type = "button"; no.textContent = "Decline";
      pay.onclick = () => act(async () => { if (!pin.value) throw new Error("Type the shop's UPI PIN to pay this bill."); const r = await api("POST", "/gw/v1/bills/" + encodeURIComponent(x.id) + "/pay", { pin: pin.value }); pin.value = ""; say(r.status === "PAID" ? "Paid " + x.vendor + "." : "Sent; it shows as " + r.status.toLowerCase() + "."); await loadBooks(); });
      no.onclick = () => act(async () => { await api("POST", "/gw/v1/bills/" + encodeURIComponent(x.id) + "/decline"); say("Declined. Nothing was paid."); await loadBooks(); });
      act2.append(pin, " ", pay, " ", no);
    }
    tr.append(act2);
    return tr;
  });
  $("bk-bills").replaceChildren(...(rows.length ? rows : [(() => { const tr = document.createElement("tr"); const td = cellOf("No bills yet. Add one below, or let an agent with the bills:write scope add them."); td.colSpan = 6; tr.append(td); return tr; })()]));
}
$("bk-form").addEventListener("submit", e => { e.preventDefault(); act(async () => {
  await api("POST", "/gw/v1/bills", { vendor: $("bk-vendor").value.trim(), payTo: $("bk-payto").value.trim(), amount: $("bk-amount").value.trim(), due: $("bk-due").value, note: $("bk-note").value.trim() });
  for (const id of ["bk-vendor", "bk-payto", "bk-amount", "bk-due", "bk-note"]) $(id).value = "";
  say("Bill added."); await loadBooks();
}); });

// ---- saved vendors, recurring bills and the balance (ADR-102)
let VENDORS = [];
function drawVendors(vendors, recurring) {
  VENDORS = vendors;
  const empty = (n, text) => { const tr = document.createElement("tr"); const td = cellOf(text); td.colSpan = n; tr.append(td); return tr; };
  $("bk-vendors").replaceChildren(...(vendors.length ? vendors.map(v => { const tr = document.createElement("tr"); tr.append(cellOf(v.name), cellOf(v.payTo), cellOf(v.note || ""), cellOf(v.addedBy)); return tr; })
    : [empty(4, "No saved vendors yet.")]));
  $("bk-vendor-list").replaceChildren(...vendors.map(v => { const o = document.createElement("option"); o.value = v.name; return o; }));
  const sel = $("bk-rec-vendor"); sel.replaceChildren(...vendors.map(v => { const o = document.createElement("option"); o.value = v.id; o.textContent = v.name; return o; }));
  if (!vendors.length) { const o = document.createElement("option"); o.value = ""; o.textContent = "Save a vendor first"; sel.append(o); }
  $("bk-rec").replaceChildren(...(recurring.length ? recurring.map(r => {
    const tr = document.createElement("tr"), stop = document.createElement("td");
    if (r.active) { const b = document.createElement("button"); b.type = "button"; b.textContent = "Stop"; b.onclick = () => act(async () => { await api("POST", "/gw/v1/bills/recurring/" + encodeURIComponent(r.id) + "/stop"); say("Stopped. Bills already made stay."); await loadBooks(); }); stop.append(b); }
    else stop.append("stopped");
    tr.append(cellOf(r.vendor), cellOf(inr(r.amountPaise)), cellOf(r.every), cellOf(r.active ? new Date(r.nextDue).toLocaleDateString() : "—"), cellOf(r.note || ""), stop);
    return tr;
  }) : [empty(6, "No recurring bills.")]));
}
// Picking a saved vendor's name fills in its UPI address.
$("bk-vendor").addEventListener("change", () => { const v = VENDORS.find(x => x.name === $("bk-vendor").value); if (v) $("bk-payto").value = v.payTo; });
$("bk-v-form").addEventListener("submit", e => { e.preventDefault(); act(async () => {
  await api("POST", "/gw/v1/vendors", { name: $("bk-v-name").value.trim(), payTo: $("bk-v-payto").value.trim(), note: $("bk-v-note").value.trim() });
  for (const id of ["bk-v-name", "bk-v-payto", "bk-v-note"]) $(id).value = "";
  say("Vendor saved."); await loadBooks();
}); });
$("bk-rec-form").addEventListener("submit", e => { e.preventDefault(); act(async () => {
  if (!$("bk-rec-vendor").value) throw new Error("Save the vendor below first.");
  await api("POST", "/gw/v1/bills/recurring", { vendorId: $("bk-rec-vendor").value, amount: $("bk-rec-amount").value.trim(), every: $("bk-rec-every").value, firstDue: $("bk-rec-first").value, note: $("bk-rec-note").value.trim() });
  for (const id of ["bk-rec-amount", "bk-rec-first", "bk-rec-note"]) $(id).value = "";
  say("Recurring bill started. Each one appears above a week before it is due."); await loadBooks();
}); });
$("bk-bal-form").addEventListener("submit", e => { e.preventDefault(); act(async () => {
  await api("POST", "/gw/v1/balance", { amount: $("bk-bal").value.trim(), asOf: $("bk-bal-date").value });
  $("bk-bal").value = ""; say("The forecast now runs your balance forward."); await loadBooks();
}); });

// ---- disputes (ADR-054)
async function loadDisputes() {
  const j = await api("GET", "/gw/v1/disputes");
  const box = $("dp-list"); box.replaceChildren();
  if (!j.disputes.length) { const p = document.createElement("p"); p.className = "muted"; p.textContent = j.connected === false ? "Disputes are not connected on this server yet (the operator sets BACKOFFICE_URL)." : "No disputes. Good."; box.append(p); return; }
  for (const d of j.disputes) {
    const card = document.createElement("div"); card.className = "approval";
    const open = !/REFUNDED|REJECTED|UPHELD/.test(d.status);
    const head = document.createElement("div");
    head.textContent = "Order " + (d.orderId || d.txnId) + " · " + rupee(d.amountPaise) + " · " + d.reason.replace(/_/g, " ").toLowerCase() + " · " + d.status.toLowerCase() + (open ? " · answer by " + when(d.dueAt) : "") + (d.note ? " · “" + d.note + "”" : "");
    card.append(head);
    for (const e of d.evidence || []) { const p = document.createElement("div"); p.className = "muted"; p.textContent = e; card.append(p); }
    if (open) {
      const t = document.createElement("textarea"); t.placeholder = "Your evidence"; t.maxLength = 1000; t.rows = 3; t.style.flex = "1 1 100%";
      const dr = document.createElement("button"); dr.type = "button"; dr.textContent = "Draft a reply from my records";
      const hint = document.createElement("div"); hint.className = "muted";
      dr.onclick = () => act(async () => { // ADR-075: a draft to edit; nothing is sent until Add
        const x = await api("GET", "/gw/v1/disputes/" + encodeURIComponent(d.id) + "/draft");
        t.value = x.draft.slice(0, 1000); hint.textContent = (x.missing || []).length ? "To make it stronger: " + x.missing.join(" ") : "Check it, change anything in [brackets], then Add.";
      });
      const b = document.createElement("button"); b.type = "button"; b.textContent = "Add";
      b.onclick = () => act(async () => { await api("POST", "/gw/v1/disputes/" + encodeURIComponent(d.id) + "/evidence", { text: t.value.trim() }); say("Added to the dispute."); await loadDisputes(); });
      card.append(t, dr, b, hint);
    }
    box.append(card);
  }
}

// ---- test mode
function applyMode() {
  $("testmode").checked = TEST;
  document.body.classList.toggle("testing", TEST);
  document.querySelector(".demo-strip").innerHTML = SHOP.sandbox ? "<b>Sandbox</b><span>· test payments only · the simulator answers · live payments open after activation</span>" : TEST ? "<b>Test mode</b><span>· test orders only · the simulator answers · no money moves</span>" : "<b>Demo network</b><span>· demo banks and shops · no real money moves</span>";
}
$("testmode").onchange = () => {
  TEST = $("testmode").checked;
  try { sessionStorage.setItem("openupi.testmode", TEST ? "1" : "0"); } catch (e) { /* not remembered */ }
  applyMode(); show("orders");
};
fetch("/gw/v1/events").then(r => r.json()).then(j => {
  for (const [sc, d] of Object.entries(j.scopes || {}).sort()) {
    const l = document.createElement("label"); l.className = "check"; l.style.flexDirection = "row"; l.title = d;
    const c = document.createElement("input"); c.type = "checkbox"; c.value = sc; l.append(c, document.createTextNode(" " + sc)); $("ap-scopes").append(l);
  }
  const box = $("rk-scopes");
  for (const [s, d] of Object.entries(j.scopes || {}).sort()) {
    const l = document.createElement("label"); l.className = "check"; l.style.flexDirection = "row";
    const c = document.createElement("input"); c.type = "checkbox"; c.value = s; c.style.minHeight = "0";
    l.append(c, " " + s + " · " + d); box.append(l);
  }
}).catch(() => {});
$("rk-form").onsubmit = e => { e.preventDefault(); act(async () => {
  const scopes = [...document.querySelectorAll("#rk-scopes input:checked")].map(c => c.value);
  const j = await api("POST", "/gw/v1/keys/restricted", { name: $("rk-name").value.trim(), scopes });
  const n = $("k-new"); n.classList.remove("hidden");
  n.innerHTML = `<p><b>Copy this restricted key now. It is shown only once.</b> Scopes: ${esc(j.scopes.join(", "))}</p><div class="secret" id="k-secret"></div>`;
  $("k-secret").textContent = j.key; $("rk-name").value = "";
  await loadKeys();
}); };
$("k-test").onclick = () => act(async () => {
  const j = await api("POST", "/gw/v1/keys/test");
  const n = $("k-new"); n.classList.remove("hidden");
  n.innerHTML = `<p><b>Copy your test key now. It is shown only once.</b></p><div class="secret" id="k-secret"></div><p class="muted">${esc(j.note)}</p>`;
  $("k-secret").textContent = j.key;
  await loadKeys();
});
applyMode();

// ---- shop QR
async function loadShopQR() {
  const j = await api("GET", "/gw/v1/shop/qr?format=link");
  $("sq-vpa").textContent = j.vpa; $("sq-link").textContent = j.link;
  $("sq-img").src = "/gw/v1/shop/qr"; $("sq-dl").href = "/gw/v1/shop/qr";
}

async function loadMCP() { // ADR-077
  const j = await api("GET", "/gw/v1/agent/audit");
  $("mcp-rows").innerHTML = j.calls.slice(0, 30).map(c => `<tr><td>${esc(when(c.at))}</td><td><code>${esc(c.tool)}</code></td><td>${esc(c.agent.split(":").pop())}</td><td><span class="pill ${c.outcome === "ok" ? "PAID" : c.outcome === "denied" ? "FAILED" : "PENDING"}">${esc(c.outcome)}</span>${c.reason ? `<div class="muted">${esc(c.reason)}</div>` : ""}</td></tr>`).join("") || `<tr><td colspan="4" class="muted">No AI tool has connected.</td></tr>`;
}
async function loadApps() {
  loadMCP().catch(() => {});
  const j = await api("GET", "/gw/v1/apps");
  $("ap-rows").innerHTML = j.installed.map(a => `<tr><td>${esc(a.name)}</td><td>${esc(a.scopes.join(", "))}</td><td>${esc(a.by)}<div class="muted">${esc(when(a.at))}</div></td><td>${a.webhooks ? "yes" : "no"}</td><td><button data-ap-rm="${esc(a.appId)}">Remove</button></td></tr>`).join("") || `<tr><td colspan="5" class="muted">No apps added.</td></tr>`;
  $("ap-mine").innerHTML = j.mine.map(a => `<tr><td>${esc(a.name)}</td><td><code>${esc(a.id)}</code></td><td>${a.listed ? "yes" : "waiting for review"}</td></tr>`).join("") || `<tr><td colspan="3" class="muted">None yet.</td></tr>`;
  document.querySelectorAll("[data-ap-rm]").forEach(b => b.onclick = () => act(async () => { await api("POST", "/gw/v1/apps/" + encodeURIComponent(b.dataset.apRm) + "/uninstall"); say("App removed. Its access ended."); await loadApps(); }));
}
$("ap-form").onsubmit = e => { e.preventDefault(); act(async () => {
  const scopes = [...document.querySelectorAll("#ap-scopes input:checked")].map(c => c.value);
  const j = await api("POST", "/gw/v1/apps", { name: $("ap-name").value.trim(), homepage: $("ap-home").value.trim(), description: $("ap-desc").value.trim(),
    redirectUris: $("ap-redirects").value.split(/\s+/).filter(Boolean), scopes, webhookUrl: $("ap-hook").value.trim() });
  const n = $("ap-new"); n.classList.remove("hidden");
  n.innerHTML = `<p><b>Copy these now. They are shown only once.</b></p><p class="muted">Client id</p><div class="secret" id="ap-cid"></div><p class="muted">Client secret</p><div class="secret" id="ap-sec"></div>` + (j.webhookSecret ? `<p class="muted">Webhook secret</p><div class="secret" id="ap-whs"></div>` : "");
  $("ap-cid").textContent = j.clientId; $("ap-sec").textContent = j.clientSecret; if (j.webhookSecret) $("ap-whs").textContent = j.webhookSecret;
  $("ap-form").reset(); await loadApps();
}); };
async function loadKeys() {
  loadRequests().catch(() => {}); // the keys table should not wait on the log
  loadApps().catch(() => {});
  const j = await api("GET", "/gw/v1/keys");
  $("k-rows").innerHTML = j.keys.map(k => `<tr><td>${esc(k.name || k.id)}${k.scopes && k.scopes.length ? `<div class="muted">${esc(k.scopes.join(", "))}</div>` : ""}</td><td><span class="pill ${k.mode === "test" ? "PENDING" : "ACTIVE"}">${esc(k.mode)}</span></td><td>${esc(k.source)}</td><td><span class="pill ${k.active ? "ACTIVE" : "EXPIRED"}">${k.active ? "active" : "ended"}</span></td><td>${esc(when(k.expiresAt) || "Does not expire")}</td></tr>`).join("");
}
async function loadRequests() {
  const st = $("rq-status").value;
  const j = await api("GET", "/gw/v1/requests" + (st ? "?status=" + encodeURIComponent(st) : ""));
  const pill = c => c < 300 ? "PAID" : c < 500 ? "PENDING" : "FAILED";
  $("rq-rows").innerHTML = j.requests.map(r => `<tr><td>${esc(when(r.at))}</td><td><code>${esc(r.method)} ${esc(r.path)}</code>${r.error ? `<div class="muted">${esc(r.code && !r.error.startsWith(r.code) ? r.code + ": " : "")}${esc(r.error)}</div>` : ""}</td><td><span class="pill ${pill(r.status)}">${esc(r.status)}</span></td><td>${esc(r.keyId)}</td><td>${esc(r.durationMs)} ms</td><td><code>${esc(r.id)}</code></td></tr>`).join("") || `<tr><td colspan="6" class="muted">No calls with a key yet.</td></tr>`;
}
$("rq-refresh").onclick = () => act(loadRequests);
$("rq-status").onchange = () => act(loadRequests);
$("k-form").onsubmit = e => { e.preventDefault(); act(async () => {
  const grace = parseInt($("k-grace").value, 10);
  const j = await api("POST", "/gw/v1/keys/rotate", { graceHours: Number.isFinite(grace) ? grace : 24 });
  const n = $("k-new"); n.classList.remove("hidden");
  n.innerHTML = `<p><b>Copy your new key now. It is shown only once.</b></p><div class="secret" id="k-secret"></div><p class="muted">${esc(j.note)}</p>`;
  $("k-secret").textContent = j.key;
  await loadKeys();
}); };
