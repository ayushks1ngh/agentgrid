// The console's top bar and account pages (ADR-098): Ask AI as a panel beside the page, Support and
// notification menus, the account menu, the Profile page, and the password and device controls on
// Sign-in and security. It shares the page with console.js ($, api, act, say, show, CSRF, ME, SHOP).
"use strict";

// ---- menus: one open at a time; Escape or a click elsewhere closes it
const MENUS = [["help-open", "help-menu"], ["bell", "bell-menu"], ["me", "me-menu"]];
function closeMenus(except) {
  for (const [b, m] of MENUS) if (b !== except) { $(m).classList.add("hidden"); $(b).setAttribute("aria-expanded", "false"); }
}
for (const [b, m] of MENUS) {
  $(b).addEventListener("click", e => {
    e.stopPropagation();
    const open = $(m).classList.contains("hidden");
    closeMenus(b);
    $(m).classList.toggle("hidden", !open);
    $(b).setAttribute("aria-expanded", String(open));
    if (open) { const first = $(m).querySelector("a,button"); if (first) first.focus(); if (b === "bell") loadBell(); }
  });
  $(m).addEventListener("keydown", e => {
    const items = [...$(m).querySelectorAll("a,button")];
    const i = items.indexOf(document.activeElement);
    if (e.key === "ArrowDown") { e.preventDefault(); items[(i + 1) % items.length].focus(); }
    if (e.key === "ArrowUp") { e.preventDefault(); items[(i - 1 + items.length) % items.length].focus(); }
    if (e.key === "Escape") { closeMenus(); $(b).focus(); }
  });
  $(m).addEventListener("click", e => { if (e.target.closest("a,button")) closeMenus(); });
}
document.addEventListener("click", e => { if (!e.target.closest(".tb-pop")) closeMenus(); });
// Escape closes an open menu wherever focus is (an empty bell has nothing inside to focus).
document.addEventListener("keydown", e => {
  if (e.key !== "Escape") return;
  const open = MENUS.find(([, m]) => !$(m).classList.contains("hidden"));
  if (open) { closeMenus(); $(open[0]).focus(); }
});
document.querySelectorAll("#me-menu [data-go]").forEach(b => b.addEventListener("click", () => show(b.dataset.go)));
document.addEventListener("click", e => { // cookie preferences, from the menu, the profile or the footer
  if (e.target.closest("[data-cookie-settings]") && window.agCookies) { e.preventDefault(); window.agCookies.open(); }
});

// ---- who is signed in: the avatar, the menu header and the profile card
function initials(name, email) {
  const src = (name || "").trim() || (email || "").split("@")[0];
  const parts = src.split(/[\s._-]+/).filter(Boolean);
  return ((parts[0] || "?")[0] + (parts.length > 1 ? parts[parts.length - 1][0] : "")).toUpperCase();
}
function paintMe() {
  const name = (ME.profile && ME.profile.name) || "";
  const ini = initials(name, ME.email);
  for (const id of ["me-avatar", "me-big", "pf-avatar"]) $(id).textContent = ini;
  $("me-name").textContent = name || (ME.email || "").split("@")[0] || "You";
  $("who").textContent = [ME.email, (SHOP && SHOP.name) || ME.shopId, ME.role || "owner"].filter(Boolean).join(" · ");
}
async function refreshMe() {
  const me = await (await fetch("/auth/me", { credentials: "same-origin", cache: "no-store" })).json().catch(() => ({}));
  if (!me.csrf) return toLogin();
  CSRF = me.csrf; ME = me; paintMe();
  return me;
}
// console.js loads the account first; paint as soon as it has.
(function waitForMe(n) { if (ME && ME.email) paintMe(); else if (n < 100) setTimeout(() => waitForMe(n + 1), 100); })(0);

// ---- notifications: what is waiting on a person, from the shop's books
async function loadBell() {
  let j = { items: [] };
  try { j = await api("GET", "/gw/v1/notifications"); } catch (e) { /* the bell stays quiet */ }
  const list = $("bell-list"); list.textContent = "";
  $("bell-dot").classList.toggle("hidden", !j.items.length);
  if (!j.items.length) { const p = document.createElement("p"); p.className = "menu-empty"; p.textContent = "Nothing is waiting on you."; list.append(p); return; }
  for (const it of j.items) {
    const b = document.createElement("button"); b.type = "button"; b.setAttribute("role", "menuitem");
    b.append(it.text);
    const s = document.createElement("small"); s.textContent = "Open " + (document.querySelector(`#tabs [data-tab="${it.tab}"] .lbl`) || {}).textContent;
    b.append(s);
    b.addEventListener("click", () => show(it.tab));
    list.append(b);
  }
}
setTimeout(loadBell, 1200);
setInterval(() => { if (!document.hidden) loadBell(); }, 60000);

// ---- Ask AI: a panel beside the page; the conversation lasts until it is cleared or the page closes
const ai = $("ai");
function setAI(open) {
  ai.hidden = !open;
  document.body.classList.toggle("ai-on", open);
  $("ai-open").setAttribute("aria-expanded", String(open));
  if (open) $("ai-q").focus(); else $("ai-open").focus();
}
$("ai-open").addEventListener("click", () => setAI(ai.hidden));
$("ai-close").addEventListener("click", () => setAI(false));
document.addEventListener("click", e => { if (e.target.closest("[data-ai-open]")) setAI(true); });
addEventListener("keydown", e => {
  if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "i") { e.preventDefault(); setAI(ai.hidden); }
  if (e.key === "Escape" && !ai.hidden && ai.contains(document.activeElement)) setAI(false);
});
function bubble(kind, text, note) {
  $("ai-hello").classList.add("hidden");
  const d = document.createElement("div"); d.className = "ai-msg " + kind; d.textContent = text;
  if (note) { const s = document.createElement("small"); s.textContent = note; d.append(s); }
  $("ai-log").append(d); $("ai-log").scrollTop = $("ai-log").scrollHeight;
  return d;
}
let asking = false;
async function ask(q) {
  q = q.trim(); if (!q || asking) return;
  asking = true; $("ai-q").value = "";
  bubble("me", q);
  const wait = bubble("bot wait", "Looking at your books…");
  try {
    const j = await api("POST", "/gw/v1/assistant", { question: q });
    wait.remove();
    bubble("bot", j.answer, (j.tools && j.tools.length ? "Looked at: " + j.tools.join(", ") + ". " : "") + "It only reads; a person makes any change.");
  } catch (e) {
    wait.remove();
    if (e.message !== "signed out") bubble("bot bad", e.message);
  } finally { asking = false; }
}
$("ai-form").addEventListener("submit", e => { e.preventDefault(); ask($("ai-q").value); });
$("ai-q").addEventListener("keydown", e => { if (e.key === "Enter" && !e.shiftKey) { e.preventDefault(); ask($("ai-q").value); } });
$("ai-chips").addEventListener("click", e => { const b = e.target.closest("button"); if (b) ask(b.textContent); });
$("ai-new").addEventListener("click", () => {
  $("ai-log").querySelectorAll(".ai-msg").forEach(m => m.remove());
  $("ai-hello").classList.remove("hidden"); $("ai-q").focus();
});

// ---- Profile
const PF_LANGS = [["en", "English"], ["hi", "हिन्दी · Hindi"], ["ta", "தமிழ் · Tamil"], ["bn", "বাংলা · Bengali"], ["mr", "मराठी · Marathi"], ["te", "తెలుగు · Telugu"], ["gu", "ગુજરાતી · Gujarati"], ["kn", "ಕನ್ನಡ · Kannada"]];
for (const [v, t] of PF_LANGS) { const o = document.createElement("option"); o.value = v; o.textContent = t; $("pf-lang").append(o); }
window.profileLoad = async function () {
  const me = await refreshMe(); if (!me) return;
  const p = me.profile || {};
  $("pf-name").value = p.name || "";
  $("pf-email").value = me.email + (me.emailVerified ? "  ✓ verified" : "");
  $("pf-lang").value = p.lang || "en";
  $("pf-use").value = p.use || "shop";
  $("pf-agent").value = p.agent || "";
  $("pf-title").textContent = p.name || me.email.split("@")[0];
  $("pf-sub").textContent = me.email;
  $("pf-shop").textContent = (SHOP && SHOP.name) || me.shopId;
  $("pf-shopid").textContent = me.shopId;
  $("pf-role").textContent = (me.role || "owner").replace(/^./, c => c.toUpperCase());
  $("pf-mode").textContent = SHOP && SHOP.sandbox ? "Sandbox: test payments only, until activation" : (TEST ? "Test mode" : "Live");
};
$("pf-form").addEventListener("submit", e => { e.preventDefault(); act(async () => {
  const p = (ME && ME.profile) || {};
  const out = await authPost("/auth/profile", { name: $("pf-name").value.trim(), lang: $("pf-lang").value, use: $("pf-use").value,
    agent: $("pf-agent").value, business: p.business || "" });
  ME.profile = out; paintMe(); await window.profileLoad();
  say("Profile saved.");
}); });

// ---- Sign-in and security: change the password, sign out other browsers
$("pw-form").addEventListener("submit", e => { e.preventDefault(); act(async () => {
  const cur = $("pw-cur").value, next = $("pw-new").value, code = $("pw-code").value.trim();
  if (!cur || !next || !code) throw new Error("Fill in your current password, a new one and a code.");
  await authPost("/auth/password/change", { current: cur, password: next, code });
  $("pw-form").reset(); await refreshMe();
  say("Password changed. Every other browser is signed out.");
}); });
$("se-end").addEventListener("click", () => askCode("Sign out other browsers", async code => {
  await authPost("/auth/sessions/end-others", { code }); await refreshMe();
  say("Every other browser is signed out. This one stays signed in.");
}));

// ---- Go live (ADR-101): a sandbox shop's request to the operator
const ACT_FIELDS = ["legalName", "businessType", "pan", "gstin", "phone", "sells", "website", "address", "city", "stateName", "pinCode", "accountHolder", "accountNumber", "ifsc"];
const ACT_STATES = {
  none: ["Your shop is in the sandbox", "Test payments only. Send the details below to go live."],
  draft: ["Draft saved", "Finish the form and send it for review when you are ready."],
  submitted: ["With the operator", "We are checking your details. The shop stays in the sandbox until then."],
  changes_requested: ["The operator asked for a change", ""],
  approved: ["Your shop is live", "Live keys and live mode are open: switch off Test mode at the top to see live orders."],
  rejected: ["The request was not approved", ""],
  live: ["Your shop is live", "This shop was set up live by the operator."],
};
window.activateLoad = async function () {
  const j = await api("GET", "/gw/v1/activation");
  const [title, sub] = ACT_STATES[j.state] || ["", ""];
  const st = $("act-status"); st.textContent = ""; st.className = "act-status" + (j.state === "approved" || j.state === "live" ? " ok" : "");
  const b = document.createElement("b"); b.textContent = title; st.append(b);
  const note = j.activation && j.activation.note;
  for (const line of [sub, note ? "Operator: " + note : ""]) if (line) { const p = document.createElement("span"); p.className = "muted"; p.textContent = line; st.append(p); }
  const x = j.activation || {};
  for (const f of ACT_FIELDS) $("act-" + f).value = x[f] || "";
  const editable = j.sandbox && (j.state === "none" || j.state === "draft" || j.state === "changes_requested");
  $("act-form").classList.toggle("hidden", !editable);
};
async function sendActivation(submit) {
  const body = { submit };
  for (const f of ACT_FIELDS) body[f] = $("act-" + f).value.trim();
  if (submit && !$("act-agree").checked) throw new Error("Confirm that the details are true and the account is the business's.");
  await api("POST", "/gw/v1/activation", body);
  await window.activateLoad();
  say(submit ? "Sent for review. We will tell you here when the operator answers." : "Draft saved.");
}
$("act-form").addEventListener("submit", e => { e.preventDefault(); act(() => sendActivation(true)); });
$("act-draft").addEventListener("click", () => act(() => sendActivation(false)));
$("sandbox-badge").addEventListener("click", () => show("activate"));
