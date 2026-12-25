// Every page, at every width and theme in playwright.config.js. A page passes when it draws with
// no script error and nothing refused by the security policy (ADR-080), scrolls only up and down,
// and takes its colours from tokens.css (ADR-079).
const { test, expect } = require("@playwright/test");
const fs = require("node:fs");
const path = require("node:path");

const state = () => JSON.parse(fs.readFileSync(path.join(__dirname, ".state.json"), "utf8"));

// The background each theme's tokens give (tokens.css), as the browser reports it.
const BG = { dark: "rgb(8, 9, 11)" };

// What a page must show once its script has run: proof the script ran.
const PAGES = [
  { name: "landing", path: () => "/", ready: "h1" },
  { name: "payer app", path: () => "/app", ready: "#from option" },
  { name: "services", path: () => "/services", ready: "#bills" },
  { name: "merchant counter", path: () => "/merchant", ready: "#oform" },
  { name: "docs", path: () => "/docs", ready: "#nav a" },
  { name: "status", path: () => "/status", ready: "text=The payment network is not answering" },
  { name: "changelog", path: () => "/changelog", ready: "h1" },
  { name: "apps", path: () => "/apps", ready: "text=No apps are listed yet" },
  { name: "not found", path: () => "/nope", ready: "text=There is no page here" },
  { name: "login", path: () => "/login", ready: "form" },
  { name: "checkout", path: s => s.checkout, ready: "text=₹499.00" },
  { name: "invoice", path: s => s.invoice, ready: "text=INV/" },
  { name: "invoice in Hindi", path: s => s.invoice + "?lang=hi", ready: "text=टैक्स इनवॉइस" },
];

// watch collects what goes wrong while a page loads and runs.
function watch(page) {
  const problems = [];
  page.on("pageerror", e => problems.push("script error: " + e.message));
  page.on("console", m => {
    if (m.type() !== "error") return;
    const t = m.text();
    // The payer app and status page ask a switch that is deliberately absent; a failed fetch is expected.
    if (/Failed to load resource|net::ERR_|status of 5\d\d|status of 4\d\d/.test(t)) return;
    problems.push("console: " + t);
  });
  return problems;
}

async function checkLayout(page, theme) {
  // The set width, not innerWidth: a phone zooms out to fit wide content, which would hide it.
  const width = page.viewportSize().width;
  const m = await page.evaluate(width => ({
    scroll: document.documentElement.scrollWidth, width,
    bg: getComputedStyle(document.body).backgroundColor,
    wide: [...document.querySelectorAll("body *")].filter(e => {
      const r = e.getBoundingClientRect();
      if (r.width === 0 || r.right <= width + 1) return false;
      // Inside a box that scrolls sideways on purpose (tables, code) is fine.
      for (let p = e.parentElement; p; p = p.parentElement) { const o = getComputedStyle(p).overflowX; if (o === "auto" || o === "scroll" || o === "hidden") return false; }
      return getComputedStyle(e).position !== "fixed";
    }).slice(0, 3).map(e => e.tagName.toLowerCase() + (e.id ? "#" + e.id : "") + (e.className && typeof e.className === "string" ? "." + e.className.split(" ")[0] : "")),
  }), width);
  expect(m.scroll, `the page scrolls sideways (${m.scroll}px in ${m.width}px): ${m.wide.join(", ")}`).toBeLessThanOrEqual(m.width + 1);
  if (theme) expect(m.bg, "the page's background is not the theme's").toBe(BG[theme]);
}

const theme = () => "dark"; // dark only (ADR-097): a light system setting still draws dark

for (const p of PAGES) {
  test(`${p.name} draws without errors, sideways scroll or the wrong theme`, async ({ page }, info) => {
    const problems = watch(page);
    await page.goto(p.path(state()));
    await expect(page.locator(p.ready).first()).toBeAttached({ timeout: 10_000 });
    // Checkout and invoice may wear a shop's brand, but not a background.
    await checkLayout(page, p.name === "checkout" ? "" : theme(info));
    expect(problems).toEqual([]);
  });
}

test("the login page says nothing until something is tried", async ({ page }) => {
  await page.goto("/login");
  await page.waitForTimeout(1000); // the passkey offer is made and, in this browser, refused
  await expect(page.locator("#in-msg")).toHaveText("");
});

test("every page is dark, with no theme switch (ADR-097)", async ({ page }) => {
  await page.goto("/app");
  await expect(page.locator("html")).toHaveAttribute("data-theme", "dark");
  await expect(page.locator(".theme-toggle")).toHaveCount(0);
});

test.describe("signed in", () => {
  test.use({ storageState: path.join(__dirname, ".session.json") });

test("a signed-in shop's console draws every section", async ({ page }, info) => {
  const problems = watch(page);
  await page.goto("/console");
  await expect(page.locator("#o-rows tr").first()).toBeAttached({ timeout: 10_000 });
  await checkLayout(page, theme(info));
  const tabs = await page.locator("[data-tab]").evaluateAll(els => [...new Set(els.map(e => e.dataset.tab))]);
  expect(tabs.length).toBeGreaterThan(10);
  for (const tab of tabs) {
    await page.evaluate(t => { location.hash = t; }, tab);
    await expect(page.locator(`section#${tab}`)).toBeVisible();
    await expect(page.locator(`#tabs [data-tab=${tab}]`), "the menu shows where you are").toBeInViewport();
    await checkLayout(page);
  }
  expect(problems).toEqual([]);
});
});
