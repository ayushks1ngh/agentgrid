// Makes what the pages need to show something real: an order, an invoice and a signed-in shop
// account. Written to .state.json for the tests.
const fs = require("node:fs");
const path = require("node:path");
const { totp } = require("./totp.js");

module.exports = async config => {
  const base = config.projects[0].use.baseURL;
  const key = { Authorization: "Bearer dev-shop-key", "Content-Type": "application/json" };
  const post = async (p, body, headers = key) => {
    const r = await fetch(base + p, { method: "POST", headers, body: JSON.stringify(body) });
    if (!r.ok) throw new Error(`${p}: ${r.status} ${await r.text()}`);
    return r.json();
  };
  const order = await post("/gw/v1/orders", { orderId: "browser-1", amount: "499.00", note: "Blue kurta", ttlSeconds: 3600 });
  await post("/gw/v1/billing", { legalName: "Dev Shop Pvt Ltd", gstin: "27AAAPL1234C1ZV", state: "27", address: "12 MG Road, Pune", prefix: "DEV" });
  const cust = await post("/gw/v1/customers", { name: "Asha Traders", email: "asha@example.com", state: "27" });
  const inv = await post("/gw/v1/invoices", { customerId: (cust.customer || cust).id, dueDays: 15, notes: "Thank you",
    lines: [{ name: "Cotton tee", price: "499.00", gstRate: 5, hsn: "6109", qty: 2 }, { name: "Kurta", price: "899.00", gstRate: 12, hsn: "6211", qty: 1 }] });
  const id = (inv.invoice || inv).id;
  await post(`/gw/v1/invoices/${id}/issue`, {});
  // A shop account: the sign-up routes take JSON from this site only.
  const site = { "Content-Type": "application/json", Origin: base, "Sec-Fetch-Site": "same-origin" };
  const password = "Browser-test-" + Math.random().toString(36).slice(2);
  const signup = await post("/auth/signup", { email: "owner@browser.test", password, shopId: "dev-shop", apiKey: "dev-shop-key" }, site);
  const secret = new URL(signup.otpauth).searchParams.get("secret");
  // Enrolling signs in: its session cookie is shared by every run of the console test, since an
  // authenticator code works once and the runs happen in parallel.
  // The cookie notice has had its answer, so it does not sit over what the tests click (ADR-097).
  const consent = { name: "ag_consent", value: encodeURIComponent("1:essential"), domain: "localhost", path: "/", httpOnly: false, secure: false, sameSite: "Lax", expires: -1 };
  const enrol = async (token, secret, file) => {
    const r = await fetch(base + "/auth/enrol", { method: "POST", headers: site, body: JSON.stringify({ token, code: totp(secret) }) });
    if (!r.ok) throw new Error("enrol: " + r.status);
    const cookies = r.headers.getSetCookie().map(c => {
      const [pair, ...attrs] = c.split(";").map(x => x.trim());
      const [name, ...v] = pair.split("=");
      return { name, value: v.join("="), domain: "localhost", path: "/", httpOnly: attrs.some(a => /^httponly$/i.test(a)), secure: false, sameSite: "Lax", expires: -1 };
    });
    if (!cookies.length) throw new Error("enrol set no session cookie");
    fs.writeFileSync(path.join(__dirname, file), JSON.stringify({ cookies: [...cookies, consent], origins: [] }));
    // Answer the welcome questions (ADR-086) so their popup does not cover the console in tests.
    const jar = cookies.map(c => c.name + "=" + c.value).join("; ");
    const me = await (await fetch(base + "/auth/me", { headers: { Cookie: jar } })).json();
    const pr = await fetch(base + "/auth/profile", { method: "POST", headers: { ...site, Cookie: jar, "X-CSRF": me.csrf }, body: JSON.stringify({ lang: "en", use: "shop", business: business }) });
    if (!pr.ok) throw new Error("profile: " + pr.status + " " + await pr.text());
  };
  let business = "";
  await enrol(signup.token, secret, ".session.json");
  // A second person who signs up with no shop: they get a sandbox shop (ADR-096), for Go live.
  const sb = await post("/auth/signup", { email: "sandbox@browser.test", password }, site);
  business = "Browser Chai";
  await enrol(sb.token, new URL(sb.otpauth).searchParams.get("secret"), ".session-sandbox.json");
  fs.writeFileSync(path.join(__dirname, ".state.json"), JSON.stringify({ checkout: new URL(order.checkoutUrl).pathname, invoice: "/invoice/" + id }));
};
