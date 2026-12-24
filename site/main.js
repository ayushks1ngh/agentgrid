// Agentgrid landing: the menus, the live agent trace, the feature visuals, the agent chat, the
// autonomy ladder and the connect tabs. Everything on the page reads without this script; it only
// adds motion and interaction. With reduced motion, every visual shows one finished, still state.
//
// To change the page's repeated content, edit the data near the top of this file:
//   MENU      the nav dropdowns (desktop) and the phone menu, rendered from one list
//   ART       the small animated drawings on the menu cards
//   VIZ       the live visual inside each feature card (index.html picks one with data-viz="…")
//   RUNS      the payments the hero trace plays
//   LEVELS    the autonomy ladder; SDK: the code tabs
(() => {
  "use strict";
  const $ = id => document.getElementById(id);
  const root = document.documentElement;
  const calm = matchMedia("(prefers-reduced-motion: reduce)").matches;
  const sleep = ms => new Promise(r => setTimeout(r, ms));
  const esc = s => String(s).replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&quot;");
  root.classList.add("js");

  // ================================ content ================================

  // Each top-level entry is a plain link (href only) or a dropdown (columns, and an optional aside of cards).
  // An item without href shows as plain text marked "soon".
  const MENU = [
    { label: "Product", href: "#product",
      columns: [
        { title: "Core primitives", items: [
          { icon: "reserve", title: "Agent reserves", desc: "Money a payer blocks at their bank for one agent", href: "#f-reserves" },
          { icon: "key", title: "Signed agent identity", desc: "Ed25519 on every request; replays refused", href: "#f-identity" },
          { icon: "approve", title: "Approvals", desc: "Over the cap, the payer decides with their PIN", href: "#f-approvals" },
          { icon: "ladder", title: "Autonomy levels", desc: "L0 to L3, set per capability, earned on evaluations", href: "#trust" },
        ] },
        { title: "Features", items: [
          { icon: "402", title: "Pay per call", desc: "Answer HTTP 402 and get a sealed receipt", href: "#f-x402" },
          { icon: "cart", title: "One-tap agent checkout", desc: "An agent pays a shop order in one call", href: "#f-checkout" },
          { icon: "token", title: "One-time payment tokens", desc: "One payee, one exact amount, then spent", href: "#f-checkout" },
          { icon: "plug", title: "MCP for any agent", desc: "Pay, check the reserve, wait for approval", href: "#f-mcp" },
        ] },
      ],
      aside: { cards: [
        { art: "grid", title: "agentgrid.md", desc: "The rules an agent pays by, in one file it can read before its first payment.", href: "/agentgrid.md", more: "Read the file" },
      ] } },
    { label: "Solutions", href: "#agents",
      columns: [
        { title: "Use cases", items: [
          { icon: "shop", title: "Shops on UPI", desc: "QR, links and GST invoices in 8 languages", href: "#rails" },
          { icon: "cart", title: "Agent commerce", desc: "Agents buy from a reserve the payer's bank holds", href: "#agents" },
          { icon: "402", title: "Pay-per-call APIs", desc: "Charge agents per request over HTTP 402", href: "#f-x402" },
          { icon: "ledger", title: "Finance ops", desc: "Bills, forecasts and chasing, decided by people", href: "#platform" },
        ] },
      ],
      aside: { title: "Built for", cards: [
        { art: "nodes", title: "AI agents", desc: "Reserves, signed requests and MCP for agent builders", href: "#agents" },
        { art: "dots", title: "Platforms", desc: "Embed agent payments for your own users", href: "#developers" },
      ] } },
    { label: "Resources", href: "/docs",
      columns: [
        { title: "Learn", items: [
          { icon: "doc", title: "Docs", desc: "Guides for shops and agents, end to end", href: "/docs" },
          { icon: "code", title: "API reference", desc: "Every endpoint and field", href: "https://app.agentgrid.site/docs" },
          { icon: "box", title: "SDKs on GitHub", desc: "Node, Python, Go, PHP and Java", href: "https://github.com/ayushks1ngh/agentgrid-sdk" },
        ] },
        { title: "Updates", items: [
          { icon: "list", title: "Changelog", desc: "What changed, release by release", href: "https://app.agentgrid.site/changelog" },
          { icon: "api", title: "Status", desc: "Sandbox uptime and incidents", href: "https://app.agentgrid.site/status" },
        ] },
      ] },
    { label: "Docs", href: "/docs" },
    { label: "Developers", href: "#developers" },
  ];

  // Small drawings for the menu cards. Each returns markup; CSS animates it.
  const ART = {
    grid: () => `<span class="art art-grid">${Array.from({ length: 36 }, (_, i) => `<i style="--i:${i}"></i>`).join("")}</span>`,
    nodes: () => `<svg class="art art-nodes" viewBox="0 0 200 64"><path class="ln" d="M24 32H76M76 32L124 14M76 32L124 50M124 14H176M124 50H176"/><path class="trv" d="M24 32H76L124 14H176"/><path class="trv t2" d="M24 32H76L124 50H176"/><circle cx="24" cy="32" r="5" class="hub"/><circle cx="76" cy="32" r="4"/><circle cx="124" cy="14" r="4"/><circle cx="124" cy="50" r="4"/><circle cx="176" cy="14" r="4" class="ok"/><circle cx="176" cy="50" r="4" class="amb"/></svg>`,
    dots: () => `<span class="art art-dots">${Array.from({ length: 36 }, (_, i) => `<i style="--i:${(i % 12) + Math.floor(i / 12)}"></i>`).join("")}</span>`,
  };

  // Feature-card visuals. Each takes the reduced-motion flag and returns its starting markup.
  const RESERVE_CELLS = 100, RESERVE = 2000;            // ₹2,000 drawn as 100 cells of ₹20
  const SIGNED_LOG = [                                   // [path, note, refused?]
    ["POST /agent/v1/pay", "nonce 3c1e…a9"], ["GET /agent/v1/reserve", "nonce 88b0…14"],
    ["POST /agent/v1/x402/pay", "nonce f02a…7c"], ["POST /agent/v1/pay", "replay refused", true],
    ["POST /agent/v1/checkout", "nonce 6d4b…e0"], ["POST /agent/v1/tokens", "nonce 12fe…3b"],
    ["GET /agent/v1/approvals/…", "nonce a71c…d2"],
  ];
  const X402_LINES = [                                   // [direction, text, tone]
    ["→", "GET /v1/search"], ["←", "402 · pay ₹0.50 to api@bank", "amb"],
    ["→", "POST /agent/v1/x402/pay"], ["←", "receipt sealed", "ok"],
    ["→", "GET /v1/search · X-Payment"], ["←", "200 OK", "ok"],
  ];
  const MCP_TOOLS = ["pay", "pay_order", "pay_api_call", "make_payment_token", "reserve_status", "approval_status"];
  const VIZ = {
    reserve: () => `<div class="vr-top"><span>agt_groceries</span><span class="vr-left"><b data-r="left">₹1,520</b> of ₹2,000</span></div>
      <div class="vr-grid">${Array.from({ length: RESERVE_CELLS }, (_, i) => `<i${i >= RESERVE_CELLS - 24 ? ' class="x"' : ""}></i>`).join("")}</div>
      <div class="vr-foot"><span data-r="last">−₹480 · rajustores@bank</span><span>cap ₹1,000 · ends in 7 days</span></div>`,
    log: () => `<div class="vl-win">${[0, 1].map(() => `<ul class="vl-list">${SIGNED_LOG.map(([p, n, bad]) =>
        `<li${bad ? ' class="bad"' : ""}><i class="${bad ? "no" : "ok"}"></i><span>${esc(p)}</span><em>${esc(n)}</em></li>`).join("")}</ul>`).join("")}</div>
      <p class="vl-foot"><code>/.well-known/agent-keys</code></p>`,
    approve: () => `<div class="phone" data-state="${calm ? "done" : "pending"}">
      <p class="ph-head"><span>Approval needed</span><span class="ph-agent">agt_groceries</span></p>
      <p class="ph-amt">₹1,200.00</p><p class="ph-to">to rajustores@bank · above your ₹1,000 cap</p>
      <p class="ph-status"><span class="st-wait">Waiting for you</span><span class="st-ok">Approved with PIN · paid</span></p></div>`,
    x402: () => `<p class="vx-badge"><span class="b402">402</span><span class="arrow">→</span><span class="b200">200</span></p>
      <ol class="vx-lines">${X402_LINES.map(([d, t, c]) => `<li${c ? ` class="${c}"` : ""}><span class="dir">${d}</span><span>${esc(t)}</span></li>`).join("")}</ol>`,
    order: () => `<div class="order" data-state="${calm ? "done" : "open"}">
      <p class="or-head"><span>Raju Stores</span><span class="or-id">order_9QX4…</span></p>
      <p class="or-row"><span>Groceries · 6 items</span><b>₹480.00</b></p>
      <p class="or-status"><span class="st-wait">Awaiting payment</span><span class="st-ok">PAID</span></p>
      <p class="or-by">paid by <code>agt_7f2c…</code> via Agentgrid</p></div>`,
    mcp: () => `<p class="vm-cmd"><span class="pr">$</span> <span data-r="type">claude mcp add --transport http agentgrid-pay https://…/agent/mcp</span><span class="caret"></span></p>
      <ul class="vm-chips">${MCP_TOOLS.map(t => `<li>${t}</li>`).join("")}</ul>`,
  };

  // ================================ app links ================================

  // Links into the payment app take its address from <meta name="openupi:app">; data-app holds
  // the path inside the app ("/login", "/login#signup", or empty for the app itself). An empty
  // address hides every such link.
  const app = (document.querySelector('meta[name="openupi:app"]')?.content || "").trim().replace(/\/+$/, "");
  for (const a of document.querySelectorAll("[data-app]")) {
    if (app) a.href = app + (a.dataset.app || ""); else a.hidden = true;
  }

  // The nav gets a hairline once the page scrolls.
  const header = document.querySelector(".nav");
  const onScroll = () => header.classList.toggle("scrolled", scrollY > 8);
  addEventListener("scroll", onScroll, { passive: true }); onScroll();

  // ================================ menus ================================

  const icon = (name, cls = "") => `<svg class="${cls}" aria-hidden="true"><use href="#i-${name}"/></svg>`;
  const ext = href => /^https?:/.test(href) ? ' rel="noopener"' : "";
  const itemHTML = it => {
    const body = `<span class="ico">${icon(it.icon)}</span><span class="mi-t"><b>${esc(it.title)}${it.href ? "" : " <small>soon</small>"}</b><span>${esc(it.desc)}</span></span>`;
    return it.href ? `<a class="mi" href="${esc(it.href)}"${ext(it.href)}>${body}</a>` : `<div class="mi static">${body}</div>`;
  };
  const cardHTML = c => `<a class="mcard" href="${esc(c.href)}"${ext(c.href)}><span class="mcard-art" aria-hidden="true">${ART[c.art]?.() || ""}</span>
    <b>${esc(c.title)}</b><span>${esc(c.desc)}</span>${c.more ? `<span class="mcard-more">${esc(c.more)} <span aria-hidden="true">→</span></span>` : ""}</a>`;

  function renderDesktop(list) {
    list.innerHTML = MENU.map((m, n) => {
      if (!m.columns) return `<li><a class="menu-link" href="${esc(m.href)}">${esc(m.label)}</a></li>`;
      const id = "mp-" + n;
      const cols = m.columns.map(c => `<div class="panel-col"><p class="panel-label">${esc(c.title)}</p><ul>${c.items.map(it => `<li>${itemHTML(it)}</li>`).join("")}</ul></div>`).join("");
      const aside = m.aside ? `<div class="panel-aside">${m.aside.title ? `<p class="panel-label">${esc(m.aside.title)}</p>` : ""}${m.aside.cards.map(cardHTML).join("")}</div>` : "";
      const width = m.columns.length * 270 + (m.aside ? 250 : 0) + 22;
      const grid = `repeat(${m.columns.length}, minmax(0, 1fr))${m.aside ? " 230px" : ""}`;
      return `<li class="has-panel"><button class="menu-btn" type="button" aria-expanded="false" aria-controls="${id}">${esc(m.label)}${icon("chev", "chev")}</button>
        <div class="panel" id="${id}" style="width:min(${width}px, calc(100vw - 32px)); grid-template-columns:${grid}">${cols}${aside}</div></li>`;
    }).join("");
  }
  function renderPhone(body) {
    body.innerHTML = MENU.map(m => {
      if (!m.columns) return `<a class="mnav-link" href="${esc(m.href)}">${esc(m.label)}</a>`;
      const cols = m.columns.map(c => `<p class="panel-label">${esc(c.title)}</p>${c.items.map(itemHTML).join("")}`).join("");
      const aside = m.aside ? (m.aside.title ? `<p class="panel-label">${esc(m.aside.title)}</p>` : "") + m.aside.cards.map(c => itemHTML({ ...c, icon: "box" })).join("") : "";
      return `<details><summary>${esc(m.label)}${icon("chev", "chev")}</summary>${cols}${aside}</details>`;
    }).join("");
  }
  renderDesktop($("menu-list"));
  renderPhone($("mnav-body"));

  // Dropdowns: open on hover (mouse), click, or keyboard; close on leave, outside click, Escape.
  const drops = [...document.querySelectorAll(".has-panel")];
  let openLi = null, leaveTimer = 0;
  const btnOf = li => li.querySelector(".menu-btn");
  // Keep every panel, open or closed, inside the viewport, so none can cause a sideways scroll.
  const place = () => {
    for (const panel of document.querySelectorAll(".panel")) {
      panel.style.left = "";
      const over = panel.getBoundingClientRect().right - (root.clientWidth - 16);
      if (over > 0) panel.style.left = (parseFloat(getComputedStyle(panel).left) - over) + "px";
    }
  };
  place();
  let placeTimer = 0;
  addEventListener("resize", () => { clearTimeout(placeTimer); placeTimer = setTimeout(place, 100); });
  document.fonts?.ready.then(place);
  function openDrop(li, by) {
    clearTimeout(leaveTimer);
    if (openLi && openLi !== li) closeDrop(openLi);
    li.classList.add("open"); li.dataset.by = by;
    btnOf(li).setAttribute("aria-expanded", "true");
    openLi = li;
  }
  function closeDrop(li) {
    li.classList.remove("open");
    btnOf(li).setAttribute("aria-expanded", "false");
    if (openLi === li) openLi = null;
  }
  for (const li of drops) {
    const btn = btnOf(li);
    li.addEventListener("pointerenter", e => { if (e.pointerType === "mouse") openDrop(li, openLi === li ? li.dataset.by : "hover"); });
    li.addEventListener("pointerleave", e => {
      if (e.pointerType !== "mouse" || li.dataset.by !== "hover") return;
      leaveTimer = setTimeout(() => closeDrop(li), 160);
    });
    btn.addEventListener("click", () => {
      // A click on a menu that hover just opened keeps it open, rather than closing it under the pointer.
      if (li.classList.contains("open") && li.dataset.by === "hover") { li.dataset.by = "click"; return; }
      li.classList.contains("open") ? closeDrop(li) : openDrop(li, "click");
    });
    btn.addEventListener("keydown", e => {
      if (e.key !== "ArrowDown") return;
      e.preventDefault(); openDrop(li, "key");
      li.querySelector(".panel a")?.focus();
    });
    li.addEventListener("keydown", e => {
      if (e.key === "Escape" && li.classList.contains("open")) { e.stopPropagation(); closeDrop(li); btn.focus(); }
    });
    li.addEventListener("focusout", e => { if (e.relatedTarget && !li.contains(e.relatedTarget)) closeDrop(li); });
    for (const a of li.querySelectorAll(".panel a")) a.addEventListener("click", () => closeDrop(li));
  }
  document.addEventListener("click", e => { if (openLi && !openLi.contains(e.target)) closeDrop(openLi); });
  document.addEventListener("keydown", e => {
    if (e.key === "Escape" && openLi) { const b = btnOf(openLi); closeDrop(openLi); b.focus(); }
  });

  // The full-screen menu on phones, with focus kept inside the bar and the menu while it is open.
  const burger = document.querySelector(".burger"), mnav = $("mnav");
  const focusables = () => [...header.querySelectorAll("a[href], button, summary")].filter(el => el.offsetParent !== null && !el.hidden);
  function setMenu(open) {
    burger.setAttribute("aria-expanded", String(open));
    burger.setAttribute("aria-label", open ? "Close menu" : "Open menu");
    mnav.hidden = !open;
    root.classList.toggle("menu-open", open);
    if (open) mnav.querySelector("summary, a")?.focus();
  }
  burger.addEventListener("click", () => setMenu(mnav.hidden));
  for (const a of mnav.querySelectorAll("a")) a.addEventListener("click", () => setMenu(false));
  header.addEventListener("keydown", e => {
    if (mnav.hidden) return;
    if (e.key === "Escape") { setMenu(false); burger.focus(); return; }
    if (e.key !== "Tab") return;
    const f = focusables(), first = f[0], last = f[f.length - 1];
    if (e.shiftKey && document.activeElement === first) { e.preventDefault(); last.focus(); }
    else if (!e.shiftKey && document.activeElement === last) { e.preventDefault(); first.focus(); }
  });
  matchMedia("(min-width: 960px)").addEventListener("change", e => { if (e.matches && !mnav.hidden) setMenu(false); });

  // ================================ motion helpers ================================

  // Visuals run only while they are on screen and the tab is visible.
  const shown = new Map(), waiting = new Map();
  const wake = el => { const w = waiting.get(el); if (w) { waiting.delete(el); w.forEach(r => r()); } };
  const io = new IntersectionObserver(es => es.forEach(e => {
    shown.set(e.target, e.isIntersecting);
    if (e.isIntersecting && !document.hidden) wake(e.target);
  }), { rootMargin: "60px" });
  document.addEventListener("visibilitychange", () => {
    if (!document.hidden) for (const [el, v] of shown) if (v) wake(el);
  });
  const seen = el => shown.get(el) && !document.hidden ? Promise.resolve()
    : new Promise(r => { if (!waiting.has(el)) waiting.set(el, []); waiting.get(el).push(r); });
  const tick = async (el, ms) => { await sleep(ms); await seen(el); };
  const watch = el => { if (el) io.observe(el); return el; };
  const forever = fn => { (async () => { for (;;) await fn(); })(); };

  // ================================ hero trace ================================

  const hex = n => Array.from({ length: n }, () => Math.floor(Math.random() * 16).toString(16)).join("");
  const RUNS = [
    { agent: "agt_groceries", tool: "pay", amt: "₹480.00",
      notes: { call: "The agent pays Raju Stores for this week's groceries.", identity: "Ed25519 signature valid, timestamp fresh, nonce never used.",
        policy: "<b>Within the reserve.</b> An allowed payee, under the ₹1,000 cap, before the end date.", human: "Under the cap, so no approval is needed.",
        core: "The payer's bank holds the debit first, then the credit lands.", audit: "<b>Paid.</b> The receipt is sealed with the PSP's published key." } },
    { agent: "agt_groceries", tool: "pay", amt: "₹1,200.00", human: true,
      notes: { call: "A bigger basket: the agent tries to pay ₹1,200.", identity: "Signature, timestamp and nonce all check out.",
        policy: "Over the ₹1,000 per-payment cap: the bank answers <b>NEEDS_APPROVAL</b>.", human: "<b>Waiting for the payer.</b> They approve with their UPI PIN, which the agent never sees.",
        core: "Approved, so the bank holds the debit, then credits the shop.", audit: "<b>Paid after approval.</b> The receipt is sealed." } },
    { agent: "agt_groceries", tool: "pay", amt: "₹90.00", deny: "policy",
      notes: { call: "The agent tries to pay a shop the payer never listed.", identity: "A valid, signed request.",
        policy: "<b>Refused by the bank.</b> This payee is not on the reserve's list.", audit: "The refusal is recorded too. No money moved." } },
    { agent: "agt_groceries", tool: "pay", amt: "₹480.00", deny: "identity",
      notes: { call: "The same signed request arrives a second time.", identity: "<b>Replay refused.</b> That nonce has already been used.",
        audit: "Recorded. The request never reached the bank." } },
  ];
  const trace = watch(document.querySelector(".trace"));
  const steps = [...document.querySelectorAll("#tr-steps li")];
  const note = $("tr-note");
  const order = steps.map(li => li.dataset.s);

  async function play(p) {
    $("tr-agent").textContent = p.agent; $("tr-tool").textContent = p.tool; $("tr-amt").textContent = p.amt;
    $("tr-hash").textContent = "…";
    steps.forEach(li => { li.className = ""; li.querySelector(".ms").textContent = ""; });
    note.innerHTML = "&nbsp;";
    const denyAt = p.deny ? order.indexOf(p.deny) : -1;
    let t = 0;
    for (const [i, li] of steps.entries()) {
      await seen(trace);
      const s = li.dataset.s, ms = li.querySelector(".ms");
      steps.forEach(x => x.classList.remove("now"));
      if (denyAt >= 0 && i > denyAt && s !== "audit") { li.classList.add("passed"); ms.textContent = "—"; continue; }
      if (s === "human" && !p.human) { li.classList.add("passed"); ms.textContent = "not needed"; note.innerHTML = p.notes.human; await sleep(700); continue; }
      if (s === "human") {
        li.classList.add("wait", "now"); ms.textContent = "pending"; note.innerHTML = p.notes.human;
        await tick(trace, 2600);
        li.classList.remove("wait"); t += 2400;
      }
      t += 8 + Math.round(Math.random() * (s === "core" ? 180 : 40));
      const denied = i === denyAt;
      li.classList.add(denied ? "deny" : "on", "now");
      ms.textContent = denied ? "refused" : s === "human" ? "approved" : s === "audit" && denyAt >= 0 ? "logged" : t + " ms";
      if (p.notes[s]) note.innerHTML = p.notes[s];
      await tick(trace, 1000);
    }
    steps.forEach(x => x.classList.remove("now"));
    $("tr-hash").textContent = denyAt >= 0 ? "none" : "rcpt_" + hex(4) + "…" + hex(4);
  }
  if (calm) { // no motion: one finished payment
    steps.forEach((li, i) => {
      li.classList.add(li.dataset.s === "human" ? "passed" : "on");
      li.querySelector(".ms").textContent = ["4 ms", "6 ms", "19 ms", "not needed", "142 ms", "151 ms"][i];
    });
    note.innerHTML = RUNS[0].notes.audit;
  } else {
    let i = 0;
    forever(async () => { await play(RUNS[i]); i = (i + 1) % RUNS.length; await tick(trace, 2600); });
  }

  // ================================ 01: feature visuals ================================

  for (const el of document.querySelectorAll(".viz[data-viz]")) {
    const kind = el.dataset.viz;
    if (!VIZ[kind]) continue;
    el.classList.add("viz-" + kind);
    el.innerHTML = VIZ[kind]();
    if (!calm) watch(el);
  }
  const vizOf = kind => calm ? null : document.querySelector(`.viz-${kind}`);
  const rupees = n => "₹" + n.toLocaleString("en-IN");

  // The reserve meter drains as the agent pays.
  const vr = vizOf("reserve");
  if (vr) {
    const cells = [...vr.querySelectorAll(".vr-grid i")], per = RESERVE / RESERVE_CELLS;
    const left = vr.querySelector("[data-r=left]"), last = vr.querySelector("[data-r=last]");
    const PAYS = [[480, "rajustores@bank"], [260, "milkbooth@bank"], [120, "api@bank"], [340, "rajustores@bank"]];
    forever(async () => {
      cells.forEach(c => c.className = ""); left.textContent = rupees(RESERVE); last.textContent = "reserve " + rupees(RESERVE) + " · PIN entered once";
      let spent = 0;
      await tick(vr, 1400);
      for (const [amt, to] of PAYS) {
        const n = amt / per, batch = cells.slice(cells.length - spent - n, cells.length - spent);
        batch.forEach(c => c.classList.add("go"));
        last.textContent = "−" + rupees(amt) + " · " + to;
        await tick(vr, 550);
        batch.forEach(c => { c.classList.remove("go"); c.classList.add("x"); });
        spent += n; left.textContent = rupees(RESERVE - spent * per);
        await tick(vr, 1500);
      }
      await tick(vr, 2200);
    });
  }

  // The approval and checkout cards flip between waiting and done.
  for (const [kind, start, wait, done] of [["approve", "pending", 2800, 2600], ["order", "open", 2400, 2800]]) {
    const v = vizOf(kind);
    if (!v) continue;
    const card = v.querySelector("[data-state]");
    forever(async () => { card.dataset.state = start; await tick(v, wait); card.dataset.state = "done"; await tick(v, done); });
  }

  // 402, then 200, one line at a time.
  const vx = vizOf("x402");
  if (vx) {
    const lines = [...vx.querySelectorAll(".vx-lines li")];
    vx.classList.add("play");
    forever(async () => {
      lines.forEach(l => l.classList.remove("in"));
      await tick(vx, 700);
      for (const l of lines) { l.classList.add("in"); await tick(vx, 650); }
      await tick(vx, 2600);
    });
  }

  // The MCP command types itself, then the tools light up.
  const vm = vizOf("mcp");
  if (vm) {
    const out = vm.querySelector("[data-r=type]"), full = out.textContent;
    const chips = [...vm.querySelectorAll(".vm-chips li")];
    vm.classList.add("play");
    forever(async () => {
      out.textContent = ""; chips.forEach(c => c.classList.remove("in"));
      await tick(vm, 500);
      for (let i = 1; i <= full.length; i += 2) { out.textContent = full.slice(0, i); await sleep(26); }
      out.textContent = full;
      await tick(vm, 400);
      for (const c of chips) { c.classList.add("in"); await tick(vm, 220); }
      await tick(vm, 3200);
    });
  }

  // ================================ 02: the agent chat ================================

  // It plays once, the first time it is seen.
  const chat = calm ? null : watch($("chat"));
  if (chat) {
    const items = [...chat.querySelectorAll(".chat-body li")];
    chat.classList.add("play");
    (async () => {
      await seen(chat);
      const gaps = [200, 700, 600, 700, 900, 800];
      for (const [i, li] of items.entries()) { await sleep(gaps[i] || 600); li.classList.add("in"); }
    })();
  }

  // ---- 04: the autonomy ladder ----
  const LEVELS = [
    ["L0 · Manual", "The agent is off for this capability. People do the work by hand, with the same tools and the same audit.", "During an incident, the operator turns the dispute agent off with the kill switch."],
    ["L1 · Suggest", "The agent reads and explains. It can say what it would do, but it cannot prepare a change.", "The transaction copilot explains why a payment is pending."],
    ["L2 · Act with review", "The agent prepares the change in full: amounts, evidence, the runbook step. Nothing happens until a person approves it, and two people for anything above the limit.", "A refund proposal joins the two-person approval queue."],
    ["L3 · Autonomous, narrow", "Only for classes fixed in code, and only when evaluations clear the bar. Upholding a dispute, restarts, risk rules and onboarding can never reach L3.", "Rejecting a duplicate dispute under the cap, when rules-based triage agrees."],
  ];
  const rungs = [...document.querySelectorAll(".ladder [role=tab]")];
  function level(i) {
    rungs.forEach((b, j) => { b.setAttribute("aria-selected", String(i === j)); b.tabIndex = i === j ? 0 : -1; });
    $("lp-title").textContent = LEVELS[i][0]; $("lp-body").textContent = LEVELS[i][1];
    $("lp-ex").innerHTML = "<span>Example</span>"; $("lp-ex").append(LEVELS[i][2]);
  }
  rungs.forEach((b, i) => {
    b.addEventListener("click", () => level(i));
    b.addEventListener("keydown", e => {
      const n = e.key === "ArrowRight" ? (i + 1) % 4 : e.key === "ArrowLeft" ? (i + 3) % 4 : e.key === "Home" ? 0 : e.key === "End" ? 3 : -1;
      if (n >= 0) { e.preventDefault(); level(n); rungs[n].focus(); }
    });
  });

  // ---- 05: connect tabs: MCP and the SDKs ----
  // One pass over the raw code, so a // inside a string stays part of the string.
  const TOKEN = /("[^"\n]*"|'[^'\n]*')|(\/\/[^\n]*|#[^\n]*)|\b(import|from|const|await|new|return|func|package|use|require|var|if|nil)\b/g;
  const hl = src => {
    let out = "", at = 0;
    for (const m of src.matchAll(TOKEN)) {
      out += esc(src.slice(at, m.index));
      const cls = m[1] ? "s" : m[2] ? "c" : "k";
      out += `<span class="${cls}">${esc(m[0])}</span>`;
      at = m.index + m[0].length;
    }
    return out + esc(src.slice(at));
  };
  const SDK = {
    mcp: ['claude mcp add --transport http agentgrid-pay https://<psp-host>/agent/mcp --header "Authorization: Bearer aat_..."', `// Tools an agent gets on its payer's reserve:
reserve_status      // what is left, the cap, the payees
pay                 // pay a UPI address
pay_order           // pay a shop's checkout order
pay_api_call        // pay an API that answered 402
make_payment_token  // one payee, one exact amount
approval_status     // did the payer approve?

// Shops get an MCP server of their own, with a restricted key:
// list_orders, sales_summary, propose_refund, propose_rule.
// No tool acts by itself, and every call is audited.`],
    node: ["npm install agentgrid", `import { GatewayClient } from "agentgrid";
// Helpers for agents that pay: import { AgentClient } from "agentgrid/agent";

const gw = new GatewayClient({
  baseUrl: "https://pay.example",
  apiKey: process.env.GATEWAY_KEY,
});

// Same order id and amount = same order. Retrying is safe.
const order = await gw.createOrder({
  orderId: "ORD-1001", amount: "499.00", note: "T-shirt",
});

// Send the customer, or their agent, to order.checkoutUrl.`],
    python: ["pip install agentgrid-pay", `from agentgrid_pay import GatewayClient

gw = GatewayClient("https://pay.example", "gk_test_...", webhook_secret="whsec_...")

# Same order id and amount = same order. Retrying is safe.
order = gw.create_order("ORD-1001", "499.00", note="T-shirt")

# In your webhook handler:
event = gw.verify_webhook(request_body_bytes, request_headers)`],
    go: ["go get github.com/ayushks1ngh/agentgrid-sdk/go", `import agentgrid "github.com/ayushks1ngh/agentgrid-sdk/go"

gw := agentgrid.New("https://pay.example", "gk_test_...")

// Same order id and amount = same order. Retrying is safe.
order, err := gw.CreateOrder(ctx, agentgrid.OrderInput{
	OrderID: "ORD-1001",
	Amount:  "499.00",
})`],
    php: ["composer require agentgrid/sdk", `use Agentgrid\\GatewayClient;

$gw = new GatewayClient('https://pay.example', 'gk_test_...', 'whsec_...');

// Same order id and amount = same order. Retrying is safe.
$order = $gw->createOrder('ORD-1001', '499.00', 'T-shirt');

$event = $gw->verifyWebhook(
    file_get_contents('php://input'), getallheaders());`],
    java: ["site.agentgrid:agentgrid-sdk:0.2.0", `import site.agentgrid.sdk.GatewayClient;

GatewayClient gw = new GatewayClient(
    "https://pay.example", "gk_test_...", "whsec_...");

// Same order id and amount = same order. Retrying is safe.
var order = gw.createOrder("ORD-1001", "499.00", "T-shirt");`],
  };
  const tabs = [...document.querySelectorAll(".tabs [role=tab]")];
  function showTab(name) {
    tabs.forEach(t => { const on = t.dataset.tab === name; t.setAttribute("aria-selected", String(on)); t.tabIndex = on ? 0 : -1; });
    $("install-cmd").textContent = SDK[name][0];
    document.querySelector("#code-sample code").innerHTML = hl(SDK[name][1]);
  }
  tabs.forEach(t => t.addEventListener("click", () => showTab(t.dataset.tab)));
  document.querySelector(".tabs").addEventListener("keydown", e => {
    const i = tabs.findIndex(t => t.getAttribute("aria-selected") === "true");
    const n = e.key === "ArrowRight" ? (i + 1) % tabs.length : e.key === "ArrowLeft" ? (i - 1 + tabs.length) % tabs.length
      : e.key === "Home" ? 0 : e.key === "End" ? tabs.length - 1 : -1;
    if (n >= 0) { e.preventDefault(); showTab(tabs[n].dataset.tab); tabs[n].focus(); }
  });
  showTab("mcp");
  $("copy").addEventListener("click", async () => {
    const b = $("copy");
    try { await navigator.clipboard.writeText($("install-cmd").textContent); b.textContent = "Copied"; }
    catch { getSelection().selectAllChildren($("install-cmd")); b.textContent = "Selected"; }
    setTimeout(() => (b.textContent = "Copy"), 1600);
  });
})();
