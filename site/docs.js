// Agentgrid docs: copy buttons, the prompt and SDK tabs, the sidebar filter and highlight, and the
// phone menu. The page reads in full without this script.
(() => {
  "use strict";
  const $ = id => document.getElementById(id);
  const esc = s => String(s).replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;");

  async function copy(text, btn, label) {
    try { await navigator.clipboard.writeText(text); } catch { return; }
    const was = btn.querySelector("span") || btn;
    const old = was.textContent;
    was.textContent = label || "Copied";
    btn.classList.add("done");
    setTimeout(() => { was.textContent = old; btn.classList.remove("done"); }, 1400);
  }

  // The prompt box: what to paste into an agent, or the command to run.
  const PROMPTS = {
    agent: 'Set me up to pay with Agentgrid. Fetch <a href="/agentgrid.md">https://agentgrid.site/agentgrid.md</a> and follow it.',
    cli: 'claude mcp add --transport http agentgrid-pay https://app.agentgrid.site/agent/mcp --header "Authorization: Bearer aat_..."',
  };
  const ptabs = [...document.querySelectorAll(".prompt-head [role=tab]")];
  function showPrompt(name) {
    ptabs.forEach(t => { const on = t.dataset.p === name; t.setAttribute("aria-selected", String(on)); t.tabIndex = on ? 0 : -1; });
    $("prompt-text").innerHTML = name === "cli" ? esc(PROMPTS.cli) : PROMPTS.agent;
    $("prompt-copy").querySelector("span").textContent = name === "cli" ? "Copy command" : "Copy prompt";
  }
  ptabs.forEach(t => t.addEventListener("click", () => showPrompt(t.dataset.p)));
  $("prompt-copy").addEventListener("click", e => copy($("prompt-text").textContent, e.currentTarget));

  // Copy buttons on code blocks: data-copy names an element, or empty copies the block's code.
  document.querySelectorAll("[data-copy]").forEach(b => b.addEventListener("click", () => {
    const id = b.dataset.copy;
    const text = id ? $(id).textContent : b.closest(".code").querySelector("pre").textContent;
    copy(text, b);
  }));

  // SDK samples.
  const SDK = {
    node: ["npm install agentgrid", `import { GatewayClient } from "agentgrid";

const gw = new GatewayClient({
  baseUrl: "https://app.agentgrid.site",
  apiKey: process.env.AGENTGRID_KEY,
});

// Same order id and amount = same order. Retrying is safe.
const order = await gw.createOrder({
  orderId: "ORD-1001", amount: "499.00", note: "T-shirt",
});

// Send the customer, or their agent, to order.checkoutUrl.`],
    python: ["pip install agentgrid-pay", `from agentgrid_pay import GatewayClient

gw = GatewayClient("https://app.agentgrid.site", "gk_test_...", webhook_secret="whsec_...")

# Same order id and amount = same order. Retrying is safe.
order = gw.create_order("ORD-1001", "499.00", note="T-shirt")

# In your webhook handler:
event = gw.verify_webhook(request_body_bytes, request_headers)`],
    go: ["go get github.com/ayushks1ngh/agentgrid-sdk/go", `import agentgrid "github.com/ayushks1ngh/agentgrid-sdk/go"

gw := agentgrid.New("https://app.agentgrid.site", "gk_test_...")

// Same order id and amount = same order. Retrying is safe.
order, err := gw.CreateOrder(ctx, agentgrid.OrderInput{
	OrderID: "ORD-1001",
	Amount:  "499.00",
})`],
    php: ["composer require agentgrid/sdk", `use Agentgrid\\GatewayClient;

$gw = new GatewayClient('https://app.agentgrid.site', 'gk_test_...', 'whsec_...');

// Same order id and amount = same order. Retrying is safe.
$order = $gw->createOrder('ORD-1001', '499.00', 'T-shirt');

$event = $gw->verifyWebhook(file_get_contents('php://input'), getallheaders());`],
    java: ["site.agentgrid:agentgrid-sdk:0.2.0", `import site.agentgrid.sdk.GatewayClient;

GatewayClient gw = new GatewayClient("https://app.agentgrid.site", "gk_test_...", "whsec_...");

// Same order id and amount = same order. Retrying is safe.
var order = gw.createOrder("ORD-1001", "499.00", "T-shirt");`],
  };
  // Comments grey, strings green; nothing else, so the code stays readable.
  const hl = src => esc(src).split("\n").map(line => {
    const m = line.match(/^(.*?)(\s*(?:\/\/|#(?!\[)).*)$/);
    const body = m && !/["'][^"']*$/.test(m[1]) ? m[1] : line;
    const tail = body === line ? "" : m[2];
    return body.replace(/("[^"]*"|'[^']*')/g, '<span class="s">$1</span>') + (tail ? `<span class="c">${tail}</span>` : "");
  }).join("\n");
  const ltabs = [...document.querySelectorAll(".code-tabs [role=tab]")];
  function showLang(name) {
    ltabs.forEach(t => { const on = t.dataset.lang === name; t.setAttribute("aria-selected", String(on)); t.tabIndex = on ? 0 : -1; });
    $("sdk-install").textContent = SDK[name][0];
    $("sdk-sample").innerHTML = hl(SDK[name][1]);
  }
  ltabs.forEach(t => t.addEventListener("click", () => showLang(t.dataset.lang)));
  document.querySelectorAll("[data-sdk]").forEach(a => a.addEventListener("click", () => showLang(a.dataset.sdk)));
  for (const list of [ptabs, ltabs]) {
    list[0].parentElement.addEventListener("keydown", e => {
      const i = list.findIndex(t => t.getAttribute("aria-selected") === "true");
      const n = e.key === "ArrowRight" ? (i + 1) % list.length : e.key === "ArrowLeft" ? (i - 1 + list.length) % list.length : -1;
      if (n >= 0) { e.preventDefault(); list[n].click(); list[n].focus(); }
    });
  }
  showLang("node");

  // Pills inside a card link to their own section.
  document.querySelectorAll("[data-go]").forEach(p => p.addEventListener("click", e => {
    e.preventDefault(); e.stopPropagation(); location.hash = p.dataset.go;
  }));

  // Sidebar: highlight the section in view, and filter by the search box.
  const links = [...document.querySelectorAll(".side a[href^='#']")];
  const byId = new Map(links.map(a => [a.getAttribute("href").slice(1), a]));
  const seen = new Set();
  const io = new IntersectionObserver(entries => {
    entries.forEach(en => en.isIntersecting ? seen.add(en.target.id) : seen.delete(en.target.id));
    const first = [...byId.keys()].find(id => seen.has(id));
    if (first) links.forEach(a => a.classList.toggle("on", a === byId.get(first)));
  }, { rootMargin: "-80px 0px -60% 0px" });
  byId.forEach((_, id) => { const el = $(id); if (el) io.observe(el); });

  const q = $("q");
  q.addEventListener("input", () => {
    const term = q.value.trim().toLowerCase();
    document.querySelectorAll(".side a").forEach(a => {
      const id = (a.getAttribute("href") || "").slice(1);
      const text = (a.textContent + " " + ($(id)?.textContent || "")).toLowerCase();
      a.classList.toggle("hide", !!term && !text.includes(term));
    });
  });
  q.addEventListener("keydown", e => {
    if (e.key !== "Enter") return;
    const hit = document.querySelector(".side a:not(.hide)[href^='#']");
    if (hit) { location.hash = hit.getAttribute("href"); q.blur(); }
  });
  addEventListener("keydown", e => {
    if (e.key === "/" && !/INPUT|TEXTAREA/.test(document.activeElement.tagName)) { e.preventDefault(); q.focus(); }
  });

  // Phone menu.
  const btn = $("menu-btn");
  const setNav = open => { document.body.classList.toggle("nav-open", open); btn.setAttribute("aria-expanded", String(open)); };
  btn.addEventListener("click", () => setNav(!document.body.classList.contains("nav-open")));
  $("side").addEventListener("click", e => { if (e.target.closest("a")) setNav(false); });
  addEventListener("keydown", e => { if (e.key === "Escape") setNav(false); });
})();
