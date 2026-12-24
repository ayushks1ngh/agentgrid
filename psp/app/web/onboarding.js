// The welcome questions on a first sign-in (ADR-086), as a popup over the console: one at a time,
// answered with the keyboard (arrows, a number, Enter, Esc to go back) or a tap. The answers pick
// the console's language and what it shows first; they are saved to the account, so the popup
// opens only until they are. Its own scope: the console's scripts share the page.
(() => {
"use strict";
const $ = id => document.getElementById(id);
const dlg = $("onb");
let me = null, at = 0, sel = 0;
const ans = { use: "", agent: "", lang: "", business: "" };

const AGENTS = { "claude-code": "Claude Code", cursor: "Cursor", codex: "Codex", copilot: "GitHub Copilot", other: "your coding agent", chat: "your chat assistant" };
const LANGS = [["en", "English", "English"], ["hi", "हिन्दी", "Hindi"], ["ta", "தமிழ்", "Tamil"], ["bn", "বাংলা", "Bengali"], ["mr", "मराठी", "Marathi"], ["te", "తెలుగు", "Telugu"], ["gu", "ગુજરાતી", "Gujarati"], ["kn", "ಕನ್ನಡ", "Kannada"]];

const QUESTIONS = [
  { key: "use", title: () => "What will you use Agentgrid for?", options: [
    ["shop", "Accept payments in my shop", "QR at the counter, payment links, GST invoices"],
    ["build", "Build payments into my app or site", "Orders, checkout and webhooks with an SDK"],
    ["agent", "Connect an AI agent to payments", "Let an agent read orders and propose refunds, with you deciding"],
    ["explore", "Just exploring the sandbox", "No real money moves"]] },
  { key: "agent", when: () => ans.use === "build" || ans.use === "agent", title: () => "Are you building with a coding agent?", options: [
    ["claude-code", "Claude Code"], ["cursor", "Cursor"], ["codex", "Codex"], ["copilot", "GitHub Copilot"], ["other", "Another coding agent"],
    ["chat", "A chat assistant", "ChatGPT, Claude, Gemini…"], ["none", "I'm not using a coding agent", "I'll use the SDKs and the API"]] },
  { key: "lang", title: () => "Which language should your console use?", sub: "Customers still see checkout in their own language.",
    options: LANGS.map(([c, own, en]) => [c, own, own === en ? "" : en]) },
  { key: "business", text: true, title: () => ans.use === "shop" ? "What is your shop called?" : "What is your business or project called?",
    sub: "It names your shop on the console and on checkout. You can change it later; leave it empty to skip.", placeholder: () => ans.use === "shop" ? "Chai Corner" : "Acme Labs" },
];
const live = () => QUESTIONS.filter(q => !q.when || q.when());

function el(tag, attrs, ...kids) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) if (v !== undefined) e.setAttribute(k, v);
  e.append(...kids.filter(k => k !== null && k !== undefined));
  return e;
}
const label = (q, v) => q.text ? (v || "Skipped") : (q.options.find(o => o[0] === v) || [, v])[1];

function trail() {
  const qs = live();
  $("onb-trail").replaceChildren(...qs.slice(0, at).map((q, i) => {
    const b = el("button", { type: "button", title: "Change this answer" }, label(q, ans[q.key]));
    b.onclick = () => { at = i; render(); };
    return b;
  }));
}

function render() {
  const qs = live();
  if (at >= qs.length) return finish();
  const q = qs[at];
  $("onb-progress").textContent = (at + 1) + " of " + (ans.use ? qs.length : QUESTIONS.length); // before the first answer, count the longest path
  trail();
  const sec = $("onb-q");
  sec.querySelectorAll(".sub, .box, .end, .msg").forEach(n => n.remove());
  sec.style.animation = "none"; void sec.offsetWidth; sec.style.animation = "";
  $("onb-title").textContent = q.title();
  if (q.sub) sec.append(el("p", { class: "sub" }, q.sub));
  const box = el("div", { class: "box" });
  if (q.text) {
    const inp = el("input", { id: "onb-input", "aria-labelledby": "onb-title", maxlength: "80", autocomplete: "organization", placeholder: q.placeholder() });
    inp.value = ans[q.key];
    const go = el("button", { type: "button", class: "go" }, "Continue");
    go.onclick = () => answer(inp.value.trim());
    inp.addEventListener("keydown", e => { if (e.key === "Enter") { e.preventDefault(); answer(inp.value.trim()); } });
    box.append(el("div", { class: "field" }, inp, go), keys(false));
    sec.append(box);
    inp.focus();
    return;
  }
  const cur = q.options.findIndex(o => o[0] === ans[q.key]);
  sel = cur >= 0 ? cur : (q.key === "lang" ? Math.max(0, q.options.findIndex(o => o[0] === browserLang())) : 0);
  const list = el("ol", { class: "opts", role: "listbox", "aria-labelledby": "onb-title", tabindex: "0" });
  q.options.forEach(([v, t, s], i) => {
    const li = el("li", { role: "option", id: "onb-o" + i, lang: q.key === "lang" ? v : undefined },
      el("span", { class: "car", "aria-hidden": "true" }, "›"), el("span", { class: "num" }, (i + 1) + "."), el("b", {}, t), s ? el("small", {}, s) : null);
    li.onclick = () => { sel = i; paint(list); answer(v); };
    li.onmousemove = () => { if (sel !== i) { sel = i; paint(list); } };
    list.append(li);
  });
  list.addEventListener("keydown", e => {
    const n = q.options.length;
    if (e.key === "ArrowDown") { sel = (sel + 1) % n; paint(list); e.preventDefault(); }
    else if (e.key === "ArrowUp") { sel = (sel - 1 + n) % n; paint(list); e.preventDefault(); }
    else if (e.key === "Enter" || e.key === " ") { answer(q.options[sel][0]); e.preventDefault(); }
    else if (/^[1-9]$/.test(e.key) && +e.key <= n) { sel = +e.key - 1; paint(list); answer(q.options[sel][0]); e.preventDefault(); }
  });
  box.append(list, keys(true, q.options.length));
  sec.append(box);
  paint(list);
  list.focus();
}
function paint(list) {
  [...list.children].forEach((li, i) => li.setAttribute("aria-selected", String(i === sel)));
  list.setAttribute("aria-activedescendant", "onb-o" + sel);
  list.children[sel]?.scrollIntoView({ block: "nearest" });
}
function keys(list, n) {
  const k = (key, text) => el("span", {}, el("kbd", {}, key), text);
  return el("div", { class: "keys", "aria-hidden": "true" },
    ...(list ? [k("↑↓", "to move"), k("1–" + n, "to pick"), k("↵", "to select")] : [k("↵", "to continue")]), at > 0 ? k("Esc", "to go back") : null);
}
function answer(v) {
  const q = live()[at];
  ans[q.key] = v;
  if (q.key === "use" && !(v === "build" || v === "agent")) ans.agent = "";
  if (q.key === "lang") document.documentElement.lang = v;
  at++;
  render();
}
// Esc goes back a question; it never closes the popup (the answers set up the console).
dlg.addEventListener("cancel", e => e.preventDefault());
dlg.addEventListener("keydown", e => {
  if (e.key !== "Escape") return;
  e.preventDefault();
  if (at > 0 && $("onb-title").dataset.done !== "1") { at--; render(); }
});
function browserLang() {
  for (const l of navigator.languages || [navigator.language || "en"]) { const c = l.slice(0, 2).toLowerCase(); if (LANGS.some(x => x[0] === c)) return c; }
  return "en";
}

async function finish() {
  $("onb-progress").textContent = "Done";
  trail();
  const sec = $("onb-q");
  sec.querySelectorAll(".sub, .box, .end, .msg").forEach(n => n.remove());
  $("onb-title").textContent = "Saving your answers…";
  try {
    const r = await fetch("/auth/profile", { method: "POST", credentials: "same-origin", cache: "no-store",
      headers: { "Content-Type": "application/json", "X-CSRF": me.csrf }, body: JSON.stringify(ans) });
    const j = await r.json().catch(() => ({}));
    if (!r.ok) throw new Error(j.error || "Your answers were not saved (" + r.status + ").");
  } catch (x) {
    $("onb-title").textContent = "That did not save.";
    const retry = el("button", { type: "button", class: "go" }, "Try again"); retry.onclick = finish;
    sec.append(el("p", { class: "msg", role: "alert" }, x.message), el("div", { class: "end" }, retry));
    return;
  }
  $("onb-title").dataset.done = "1";
  if (window.onShopNamed) window.onShopNamed(ans.business); // the console shows the new name at once
  const origin = location.origin, name = AGENTS[ans.agent];
  let tab = "orders";
  if (name) {
    tab = "settings";
    $("onb-title").textContent = ans.agent === "chat" ? "Connect your chat assistant to your shop." : "Have " + name + " connect your shop.";
    sec.append(el("p", { class: "sub" }, "First make a restricted key under Developers → API keys with the orders:read scope. Then paste this prompt" + (ans.agent === "chat" ? " where your assistant adds an MCP connector." : " into " + name + ".")));
    const text = `Connect this project to my Agentgrid sandbox shop over MCP.

Server: ${origin}/mcp
Header: Authorization: Bearer $AGENTGRID_KEY  (a restricted rk_test_ key; never a full gk_ key)
${ans.agent === "claude-code" ? `
Run:
claude mcp add --transport http agentgrid ${origin}/mcp --header "Authorization: Bearer $AGENTGRID_KEY"
` : ""}
Then call list_orders and sales_summary and tell me what you see.
Refunds and rules are proposals only: I approve them in the console.`;
    const pre = el("pre", { class: "prompt" }, text);
    const copy = el("button", { type: "button", class: "go ghost" }, "Copy prompt");
    copy.onclick = async () => { try { await navigator.clipboard.writeText(text); copy.textContent = "Copied"; } catch (e) { getSelection().selectAllChildren(pre); copy.textContent = "Selected"; } };
    pre.append(el("span", { class: "prompt-actions" }, copy));
    sec.append(el("div", { class: "box" }, pre));
  } else {
    const plan = {
      shop: ["Your shop is ready" + (ans.business ? ", " + ans.business : "") + ".", "shopqr", [["Show your QR at the counter", "Any UPI app can scan it."], ["Send a payment link", "On WhatsApp, SMS or email."], ["Make a GST invoice", "With a pay link on it."]]],
      build: ["Your sandbox is ready.", "settings", [["Create a test key", "Developers → API keys."], ["Create your first order", "npm install agentgrid, then createOrder."], ["Add a webhook", "Signed, ordered, with visible delivery."]]],
      agent: ["Your sandbox is ready.", "settings", [["Create a restricted key", "Developers → API keys, scope orders:read."], ["Connect your agent to " + origin + "/mcp", "It reads orders and proposes; you decide."], ["Review its proposals", "Refunds wait in the approval queue."]]],
      explore: ["Have a look around.", "orders", [["Make a test payment", "Open the payer app at /app, PIN 1234."], ["Watch it arrive", "Orders update as the payment moves."], ["Ask your books", "Type a question at the top of Orders."]]],
    }[ans.use];
    tab = plan[1];
    $("onb-title").textContent = plan[0];
    sec.append(el("p", { class: "sub" }, "Three things to try first:"),
      el("div", { class: "box" }, el("ol", { class: "steps" }, ...plan[2].map(([b, s]) => el("li", {}, el("div", {}, el("b", {}, b), el("span", {}, s)))))));
  }
  const open = el("button", { type: "button", class: "go" }, "Go to my console");
  open.onclick = () => { dlg.close(); document.body.classList.remove("onb-open"); location.hash = tab; };
  sec.append(el("div", { class: "end" }, open));
  open.focus();
}

// Open only for an account that has not answered yet.
fetch("/auth/me", { credentials: "same-origin", cache: "no-store" }).then(r => r.ok ? r.json() : null)
  .then(j => {
    if (!j) return; // the console handles a signed-out visitor
    const p = j.profile || {};
    if (p.onboarded && !String(p.onboarded).startsWith("0001")) return;
    me = j;
    for (const k of Object.keys(ans)) ans[k] = p[k] || "";
    document.body.classList.add("onb-open");
    dlg.showModal();
    render();
  })
  .catch(() => {});
})();
