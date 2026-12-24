"use strict";
// ---- sidebar height, command palette, shortcuts, quick filter and saved views (ADR-064).
// Everything here runs in the browser only; saved views are kept per browser and never sent.
const setHH = () => document.documentElement.style.setProperty("--hh", document.querySelector("header").offsetHeight + "px");
setHH(); addEventListener("resize", setHH);

const TABS = [...document.querySelectorAll("#tabs button")].map(b => ({ tab: b.dataset.tab, label: b.textContent, key: b.dataset.key }));
const current = () => (document.querySelector("#tabs button[aria-selected=true]") || {}).dataset?.tab || "orders";
const typing = e => e.target.closest("input, textarea, select, [contenteditable=true]");
const store = { get(k, d) { try { return JSON.parse(localStorage.getItem(k)) ?? d; } catch (e) { return d; } }, set(k, v) { try { localStorage.setItem(k, JSON.stringify(v)); } catch (e) { /* not remembered */ } } };

// Quick filter: narrows the rows already on screen as you type, with no trip to the server.
function quickFor(tab) { return document.querySelector("#" + tab + " .quick"); }
function applyQuick(tab) {
  const q = quickFor(tab); if (!q) return;
  const words = q.value.trim().toLowerCase().split(/\s+/).filter(Boolean);
  const body = $(tab).querySelector(".scroll tbody");
  for (const tr of body.rows) tr.classList.toggle("nomatch", words.length > 0 && !words.every(w => tr.textContent.toLowerCase().includes(w)));
}
// Saved views: the section's selects and the quick filter, under a name.
const VIEWS = "openupi.views";
function viewOf(tab) {
  const sel = {}; $(tab).querySelectorAll("select[id]").forEach(x => { if (x.value) sel[x.id] = x.value; });
  const q = quickFor(tab).value.trim();
  return { tab, sel, q, name: [...Object.values(sel), q && "“" + q + "”"].filter(Boolean).join(" · ") || "Everything" };
}
async function openView(v) {
  for (const [id, val] of Object.entries(v.sel || {})) { const x = document.getElementById(id); if (x) x.value = val; }
  $(v.tab).querySelectorAll("select[id]").forEach(x => { if (!(x.id in (v.sel || {}))) x.value = ""; });
  quickFor(v.tab).value = v.q || "";
  show(v.tab);
}
function drawChips(tab) {
  const box = $(tab).querySelector(".chips"); if (!box) return;
  box.replaceChildren(...store.get(VIEWS, []).map((v, i) => [v, i]).filter(([v]) => v.tab === tab).map(([v, i]) => {
    const c = document.createElement("span"); c.className = "chip";
    const go = document.createElement("button"); go.type = "button"; go.textContent = v.name; go.onclick = () => openView(v);
    const x = document.createElement("button"); x.type = "button"; x.textContent = "×"; x.setAttribute("aria-label", "Forget the view " + v.name);
    x.onclick = () => { const all = store.get(VIEWS, []); all.splice(i, 1); store.set(VIEWS, all); TABS.forEach(t => drawChips(t.tab)); };
    c.append(go, x); return c;
  }));
}
for (const { tab, label } of TABS) {
  const sec = $(tab), scroll = sec.querySelector(".scroll");
  if (!scroll || !scroll.querySelector("tbody") || tab === "profile") continue; // a few fixed rows: nothing to filter
  const bar = document.createElement("div"); bar.className = "quickbar";
  const q = document.createElement("input"); q.type = "search"; q.className = "quick"; q.placeholder = "Filter " + label.toLowerCase() + " shown"; q.title = "Press / to jump here"; q.setAttribute("aria-label", "Filter " + label.toLowerCase() + " shown");
  const save = document.createElement("button"); save.type = "button"; save.textContent = "Save view";
  const chips = document.createElement("div"); chips.className = "chips"; chips.setAttribute("aria-label", "Saved views");
  q.oninput = () => applyQuick(tab);
  save.onclick = () => { const v = viewOf(tab), all = store.get(VIEWS, []); if (!all.some(x => JSON.stringify(x) === JSON.stringify(v))) all.push(v); store.set(VIEWS, all.slice(-30)); drawChips(tab); say("Saved the view " + v.name + ". It is kept in this browser."); };
  bar.append(q, save, chips); scroll.before(bar);
  new MutationObserver(() => applyQuick(tab)).observe(scroll.querySelector("tbody"), { childList: true });
  drawChips(tab);
}

// Command palette.
const pal = $("pal"), palQ = $("pal-q"), palList = $("pal-list");
let palItems = [], palAt = 0;
function commands(q) {
  const out = TABS.map(t => ({ label: "Go to " + t.label, hint: "g " + t.key, run: () => show(t.tab) }));
  for (const v of store.get(VIEWS, [])) { const t = TABS.find(x => x.tab === v.tab); if (t) out.push({ label: "Open view: " + t.label + " · " + v.name, hint: "saved", run: () => openView(v) }); }
  out.push(
    { label: "Create a payment link", run: () => { show("links"); $("l-ref").focus(); } },
    { label: "Make a test key", run: () => { show("settings"); $("k-test").focus(); } },
    { label: "See requests made with your keys", run: () => { show("settings"); $("rq-rows").scrollIntoView({ block: "center" }); } },
    { label: TEST ? "Switch to live mode" : "Switch to test mode", hint: "mode", run: () => { $("testmode").checked = !TEST; $("testmode").onchange(); } },
    { label: "Open the API reference", hint: "new tab", run: () => open("/docs", "_blank", "noopener") },
    { label: "Open the status page", hint: "new tab", run: () => open("/status", "_blank", "noopener") },
    { label: "Open the changelog", hint: "new tab", run: () => open("/changelog", "_blank", "noopener") },
    { label: "Sign out", run: () => $("out").click() });
  const id = q.trim();
  if (/^order_[0-9a-f]{6,}$/.test(id)) out.unshift({ label: "Open order " + id, hint: "order", run: () => { show("orders"); act(() => detail(id)); } });
  else if (/^[A-Za-z0-9._-]{2,64}$/.test(id)) out.push({ label: "Find “" + id + "” in " + (TABS.find(t => t.tab === current()) || TABS[0]).label.toLowerCase(), hint: "filter", run: () => { const t = current(), f = quickFor(t); if (f) { f.value = id; applyQuick(t); f.focus(); } } });
  // Every typed letter must appear, in order; earlier and tighter matches rank first.
  const score = label => { const l = label.toLowerCase(), w = q.trim().toLowerCase(); if (!w) return 0; let at = -1, first = -1; for (const ch of w) { if (ch === " ") continue; at = l.indexOf(ch, at + 1); if (at < 0) return -1; if (first < 0) first = at; } return (l.includes(w) ? 0 : 100) + first + (at - first); };
  // An order id comes first and the plain filter last.
  return out.map(c => [c, c.hint === "order" ? -2 : c.hint === "filter" ? 1e6 : score(c.label)]).filter(([, sc]) => sc >= 0 || sc === -2).sort((a, b) => a[1] - b[1]).map(([c]) => c).slice(0, 12);
}
function drawPal() {
  palItems = commands(palQ.value); palAt = Math.min(palAt, Math.max(0, palItems.length - 1));
  palList.replaceChildren(...palItems.map((c, i) => {
    const li = document.createElement("li"); li.id = "pal-" + i; li.setAttribute("role", "option"); li.setAttribute("aria-selected", i === palAt);
    li.append(document.createTextNode(c.label)); if (c.hint) { const h = document.createElement("small"); h.textContent = c.hint; li.append(h); }
    li.onmousemove = () => { if (palAt !== i) { palAt = i; drawPal(); } }; li.onclick = () => choose(i);
    return li;
  }));
  if (!palItems.length) { const li = document.createElement("li"); li.className = "muted"; li.textContent = "Nothing matches."; palList.append(li); }
  palQ.setAttribute("aria-activedescendant", palItems.length ? "pal-" + palAt : "");
  palList.querySelector("[aria-selected=true]")?.scrollIntoView({ block: "nearest" });
}
function openPal() { if (pal.open) return; palQ.value = ""; palAt = 0; drawPal(); pal.showModal(); palQ.focus(); }
function choose(i) { const c = palItems[i]; if (!c) return; pal.close(); c.run(); }
palQ.oninput = () => { palAt = 0; drawPal(); };
palQ.onkeydown = e => {
  if (e.key === "ArrowDown") { e.preventDefault(); palAt = (palAt + 1) % Math.max(1, palItems.length); drawPal(); }
  else if (e.key === "ArrowUp") { e.preventDefault(); palAt = (palAt - 1 + palItems.length) % Math.max(1, palItems.length); drawPal(); }
  else if (e.key === "Enter") { e.preventDefault(); choose(palAt); }
};
pal.onclick = e => { if (e.target === pal) pal.close(); }; // a click on the backdrop
$("pal-open").onclick = openPal;
$("pal-open").querySelector("kbd").textContent = /Mac|iPhone|iPad/.test(navigator.platform) ? "⌘ K" : "Ctrl K";

// Shortcuts: Ctrl/⌘ K or ? opens the palette, / filters the list, g then a letter jumps.
let gAt = 0;
addEventListener("keydown", e => {
  if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "k") { e.preventDefault(); pal.open ? pal.close() : openPal(); return; }
  if (pal.open || typing(e) || e.ctrlKey || e.metaKey || e.altKey) return;
  if (e.key === "?") { e.preventDefault(); openPal(); return; }
  if (e.key === "/") { const f = quickFor(current()); if (f) { e.preventDefault(); f.focus(); f.select(); } return; }
  if (e.key === "g") { gAt = Date.now(); return; }
  if (Date.now() - gAt < 1200) { const t = TABS.find(x => x.key === e.key.toLowerCase()); gAt = 0; if (t) { e.preventDefault(); show(t.tab); $("tabs").querySelector(`[data-tab="${t.tab}"]`).focus(); } }
});
addEventListener("keydown", e => { if (e.key === "Escape" && !pal.open && e.target.classList?.contains("quick") && e.target.value) { e.target.value = ""; applyQuick(current()); } });
addEventListener("hashchange", () => { const t = location.hash.slice(1); if (loaders[t] && t !== current()) show(t); });

// On a phone a table becomes a stack of cards (ADR-103): each cell is labelled with its column's
// heading, which the stylesheet shows beside the value. Rows are redrawn often, so a watcher
// relabels them; a table without headings (a key and its value) is left as it is.
function labelTables() {
  for (const t of document.querySelectorAll("main table")) {
    const heads = [...(t.tHead?.rows[0]?.cells || [])].map(th => th.textContent.trim());
    if (!heads.length || t.classList.contains("nostack")) continue; // a day-by-day grid reads better as a grid
    t.classList.add("stack");
    for (const body of t.tBodies) for (const tr of body.rows) {
      let i = 0;
      for (const td of tr.cells) {
        const label = td.colSpan > 1 ? "" : heads[i] || "";
        if (td.dataset.label !== label) td.dataset.label = label;
        i += td.colSpan;
      }
    }
  }
}
let labelSoon = 0;
new MutationObserver(() => { if (!labelSoon) labelSoon = requestAnimationFrame(() => { labelSoon = 0; labelTables(); }); })
  .observe(document.querySelector("main") || document.body, { childList: true, subtree: true });
labelTables();
