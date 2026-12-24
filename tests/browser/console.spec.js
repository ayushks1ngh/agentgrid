// The console as a person uses it (ADR-097 to ADR-102): the top bar, Ask AI, the account menu and
// profile, the bell, the footer, the books, and a sandbox shop asking to go live. Each test clicks
// through the real page against the in-memory pspd that playwright.config.js starts.
const { test, expect } = require("@playwright/test");
const path = require("node:path");

function watch(page) {
  const problems = [];
  page.on("pageerror", e => problems.push("script error: " + e.message));
  return problems;
}

const isoDay = days => { const d = new Date(Date.now() + days * 864e5); return d.toISOString().slice(0, 10); };

test.describe("the console", () => {
  test.use({ storageState: path.join(__dirname, ".session.json") });

  test("an old /dashboard link opens the console", async ({ page }) => {
    await page.goto("/dashboard");
    await expect(page).toHaveURL(/\/console/);
    await expect(page.locator("#tabs")).toBeVisible();
  });

  test("Ask AI opens beside the page and answers from the shop's books", async ({ page }) => {
    const problems = watch(page);
    await page.goto("/console#orders");
    await expect(page.locator("#o-rows tr").first()).toBeAttached({ timeout: 10_000 });
    await page.locator("#ai-open").click();
    await expect(page.locator("#ai")).toBeVisible();
    await expect(page.locator("#ai-open")).toHaveAttribute("aria-expanded", "true");
    await page.locator("#ai-chips button").first().click();
    await expect(page.locator(".ai-msg.me")).toHaveCount(1);
    const reply = page.locator(".ai-msg.bot:not(.wait)").first();
    await expect(reply).toBeVisible({ timeout: 15_000 });
    expect((await reply.textContent()).trim().length).toBeGreaterThan(5);
    await page.locator("#ai-new").click();
    await expect(page.locator(".ai-msg")).toHaveCount(0);
    await page.locator("#ai-close").click();
    await expect(page.locator("#ai")).toBeHidden();
    expect(problems).toEqual([]);
  });

  test("the account menu leads to the profile, and a name is kept", async ({ page }) => {
    await page.goto("/console#orders");
    await page.locator("#me").click();
    await expect(page.locator("#me-menu")).toBeVisible();
    await expect(page.locator("#who")).toContainText("owner@browser.test");
    await page.locator('#me-menu [data-go="profile"]').click();
    await expect(page.locator("section#profile")).toBeVisible();
    await expect(page.locator("#pf-email")).toHaveValue(/owner@browser\.test/);
    await page.locator("#pf-name").fill("Browser Owner");
    await page.locator("#pf-form button[type=submit]").click();
    await expect(page.locator("#msg")).toContainText("Profile saved");
    await expect(page.locator("#me-avatar")).toHaveText("BO");
    await page.reload();
    await expect(page.locator("#me-avatar")).toHaveText("BO");
  });

  test("the bell says what waits, or that nothing does", async ({ page }) => {
    await page.goto("/console#orders");
    await page.locator("#bell").click();
    await expect(page.locator("#bell-menu")).toBeVisible();
    await expect(page.locator("#bell-list")).not.toBeEmpty();
    await page.keyboard.press("Escape");
    await expect(page.locator("#bell-menu")).toBeHidden();
  });

  test("the footer opens cookie preferences", async ({ page }) => {
    await page.goto("/console#orders");
    await page.locator(".cfoot .ck-pref").scrollIntoViewIfNeeded();
    await page.locator(".cfoot .ck-pref").click();
    await expect(page.locator("#ag-ck")).toBeVisible();
    await expect(page.locator("#ag-ck-prefs")).toBeVisible();
  });

  test("on a phone, tables are cards with each value labelled; on a desktop, a table", async ({ page }, info) => {
    await page.goto("/console#orders");
    const cell = page.locator("#o-rows tr").first().locator("td").nth(1);
    await expect(cell).toHaveAttribute("data-label", "Amount");
    const phone = info.project.name.startsWith("phone");
    expect(await cell.evaluate(td => getComputedStyle(td).display)).toBe(phone ? "block" : "table-cell");
    await expect(page.locator("#orders thead")).toHaveCSS("position", phone ? "absolute" : "static");
    // The day-by-day forecast stays a grid on every screen.
    await page.goto("/console#books");
    await expect(page.locator("#bk-days tr").first()).toBeAttached({ timeout: 10_000 });
    expect(await page.locator("#bk-days td").first().evaluate(td => getComputedStyle(td).display)).toBe("table-cell");
  });

  test("bills: a saved vendor, a recurring bill, and the balance run forward", async ({ page }, info) => {
    const problems = watch(page);
    const vendor = "Dairy " + info.project.name; // each project its own vendor: names are unique per shop
    await page.goto("/console#books");
    await expect(page.locator("#bk-days tr").first()).toBeAttached({ timeout: 10_000 });
    await page.locator("#bk-v-name").fill(vendor);
    await page.locator("#bk-v-payto").fill("dairy-" + info.project.name + "@bank");
    await page.locator("#bk-v-form button[type=submit]").click();
    await expect(page.locator("#bk-vendors")).toContainText(vendor);

    await page.locator("#bk-rec-vendor").selectOption({ label: vendor });
    await page.locator("#bk-rec-amount").fill("100.00");
    await page.locator("#bk-rec-every").selectOption("weekly");
    await page.locator("#bk-rec-first").fill(isoDay(2));
    await page.locator("#bk-rec-form button[type=submit]").click();
    await expect(page.locator("#bk-rec")).toContainText(vendor);
    // Due within a week, so its first bill is already there to pay.
    await expect(page.locator("#bk-bills")).toContainText(vendor);

    await page.locator("#bk-bal").fill("5000.00");
    await page.locator("#bk-bal-form button[type=submit]").click();
    await expect(page.locator("#bk-bal-now")).toContainText("Running forward");
    await expect(page.locator("#bk-days tr").first().locator("td").nth(4)).not.toHaveText("—");
    expect(problems).toEqual([]);
  });
});

test.describe("a sandbox shop", () => {
  test.use({ storageState: path.join(__dirname, ".session-sandbox.json") });

  test("sends its details to go live, and waits for the operator", async ({ page }, info) => {
    // One project sends it: the shop is shared, and a request under review cannot be sent twice.
    test.skip(info.project.name !== "desktop-dark", "sent once, from one project");
    const problems = watch(page);
    await page.goto("/console#orders");
    await expect(page.locator("#sandbox-badge")).toBeVisible();
    await page.locator("#sandbox-badge").click();
    await expect(page.locator("section#activate")).toBeVisible();
    await expect(page.locator("#act-status")).toContainText("sandbox");
    const fill = { legalName: "Browser Chai LLP", pan: "ABCDE1234F", phone: "+919876543210", sells: "Tea", address: "12 MG Road",
      city: "Pune", stateName: "Maharashtra", pinCode: "411001", accountHolder: "Browser Chai LLP", accountNumber: "123456789012", ifsc: "HDFC0001234" };
    for (const [k, v] of Object.entries(fill)) await page.locator("#act-" + k).fill(v);
    await page.locator("#act-businessType").selectOption("llp");
    await page.locator("#act-submit").click();
    await expect(page.locator("#msg")).toContainText("Confirm"); // the declaration comes first
    await page.locator("#act-agree").check();
    await page.locator("#act-submit").click();
    await expect(page.locator("#act-status")).toContainText("With the operator");
    await expect(page.locator("#act-form")).toBeHidden();
    expect(problems).toEqual([]);
  });

  test("still cannot see a live switch", async ({ page }) => {
    await page.goto("/console#orders");
    await expect(page.locator("#sandbox-badge")).toBeVisible();
    await expect(page.locator(".modeswitch")).toBeHidden();
  });
});
