# Merchant gateway guide

The PSP serves shops: a shop's server makes **orders**, a customer pays on a **checkout page**, and the shop learns the result from a **signed webhook** or by reading the order. Design and limits are in ADR-032 (`DECISIONS.md`). This page is for the person running it and the developer integrating a shop.

An order is **paid only when the switch says its payment succeeded**. A payment in doubt keeps the order `PROCESSING`; it is never shown as failed or expired while in doubt.

## Running it

| Setting | Meaning |
|---|---|
| `MERCHANTS_FILE` | JSON list of shops: `{id, name, vpa, keySha256, webhookUrl, webhookSecret}`, plus optional branding (below). `keySha256` is the hex SHA-256 of the shop's first API key. Off without it. A development shop is in `platform/config/merchants.dev.json` (key `dev-shop-key`). |
| `brandName`, `brandColor`, `logoUrl` (per shop, in `MERCHANTS_FILE`) | Optional branding for that shop's checkout page. `brandName`: up to 60 characters, shown instead of the shop name. `brandColor`: `#rgb` or `#rrggbb` only; sets the page's accent colour (buttons, highlights). `logoUrl`: an `https` address of at most 300 characters, no credentials; a `data:` image is not allowed. Anything else stops the PSP at start with a message naming the shop and the field. Without branding the page is unchanged. The example shop `dev-shop-branded` (key `dev-brand-key`) is in `platform/config/merchants.dev.json`. The public order endpoint returns `"brand": {"name","color","logoUrl"}` (only the fields set; absent when none), and the page checks it again before use. |
| `GATEWAY_POSTGRES_URL` | Keeps orders, phone-code limits, queued webhooks, issued keys and links across restarts. Without it they are in memory. One PSP process per database, unless `PSP_HA` is on. |
| `PSP_HA` | `true` lets several copies share that database: one leads, the others pass requests to it and take over. Needs `AUTH_KEY` and `AGENT_RECORD_KEY`; see `.env.example` (ADR-109). |
| `GATEWAY_PUBLIC_URL` | Prefix for the links it hands out. |
| `GATEWAY_OTP_REQUIRED`, `GATEWAY_NOTIFIER` | Phone check before a customer may pay; see below. |

## Shop API

Every call carries `Authorization: Bearer <API key>`. Amounts are rupees as text (`"499.00"`); `amountPaise` is also returned.

| Call | What it does |
|---|---|
| `POST /gw/v1/orders` `{orderId, amount, note?, ttlSeconds?, returnUrl?, metadata?}` | Makes an order (valid 5 minutes by default; `ttlSeconds` from 60 to 3600). The same `orderId` and amount returns the same order, **unchanged: metadata sent on a repeat is ignored** (it is not an update, so a retry is always safe); another amount is `409 ORDER_AMOUNT_MISMATCH`. `metadata` is an object of string keys and string values: at most 10 keys, keys 1 to 40 characters, values up to 200; anything else is `400`. It is returned as `metadata` (`{}` when none) on every order read, and is in every webhook for the order. It is never shown to the customer. Returns `checkoutUrl`. |
| `POST /gw/v1/orders/{id}/cancel` | Cancels an order nobody has started paying (status `CREATED`); it becomes `CANCELLED`, final, the checkout page says so, a payment on it is refused, and `order.cancelled` is queued. Cancelling again returns the same order (`200`). Any other status (`PROCESSING`, `PAID`, `FAILED`, `EXPIRED`, `REVERSED`) is `409 ORDER_NOT_CANCELLABLE`; an order with a payment in doubt is never cancelled. `{id}` is the gateway id (`order_...`). |
| `GET /gw/v1/orders/{id}`, `GET /gw/v1/orders?status=&limit=` | Order(s): `CREATED PROCESSING PAID FAILED EXPIRED REVERSED CANCELLED`, refunds, webhook history. Always confirm a payment here before shipping. |
| `POST/GET /gw/v1/settings` `{refundApprovalOver}`, `GET /gw/v1/refund-requests`, `POST /gw/v1/refund-requests/{id}/approve` `{pin}` / `reject` | Two-person refunds (ADR-047): above the shop's amount a refund asked for on the console returns `202` with a request; another person approves with the PIN. Not applied to calls with the API key. |
| `POST /gw/v1/orders/{id}/refunds` `{refundId, amount?, reason?, pin}` | Returns money from the shop's VPA to the payer. Needs the shop's UPI PIN, used once and never stored; meant for the console. Same `refundId` is the same refund; over-refunding is `400 REFUND_EXCEEDS_PAYMENT`. |
| `POST /gw/v1/links` `{linkId, amount, note?, ttlSeconds?}`, `GET /gw/v1/links`, `POST /gw/v1/links/{id}/cancel` | Payment links to send to a customer (`/pay/{id}`); single use. |
| `GET /gw/v1/webhooks?status=`, `POST /gw/v1/orders/{id}/webhooks/{deliveryId}/resend`, `POST /gw/v1/webhooks/test` | See deliveries, send an abandoned one again, send a test ping. |
| `GET /gw/v1/keys`, `POST /gw/v1/keys/rotate` `{graceHours?}` | List keys (no secrets); make a new key (shown once; old ones end after the grace, default 24 hours). |

**Reference.** Browse and try the API at `/docs` (test keys only); the description is `/openapi.json` (ADR-060).

**API contract (ADR-055).** `GET /gw/v1/events` lists every webhook event, the versions and the scopes. Send `OpenUPI-Version: 2026-10-31` to pin a version. `POST /gw/v1/keys/restricted` `{name, scopes}` makes a key limited to scopes (`orders:read`, `orders:write`, `refunds:write`, …); `POST /gw/v1/keys/{id}/revoke` ends it.

**Disputes (ADR-054).** `GET /gw/v1/disputes` lists disputes about the shop's payments (from the back office, with `BACKOFFICE_URL` and `BACKOFFICE_PSP_TOKEN`); `POST /gw/v1/disputes/{id}/evidence` `{text}` adds the shop's evidence while it is undecided. The operator decides.

**Marketplace splits (ADR-053).** `POST /gw/v1/sellers` `{name, vpa}`; an order may carry `splits: [{seller, amount}]`; once it is paid, `POST /gw/v1/splits/payout` `{pin}` pays each part from the shop's account, once. `GET /gw/v1/splits` lists them.

**Statements (ADR-052).** `GET /gw/v1/reports/statement?from=2026-10-01&to=2026-10-31[&format=csv|xlsx]`: settled payments and refunds, net per day, and what is still waiting for a bank (not in the net).

**Subscriptions (ADR-051).** `POST /gw/v1/plans` `{name, amount, interval: WEEKLY|MONTHLY, trialDays}`; `POST /gw/v1/subscriptions` `{planId, payer | customerId}` asks the payer for an autopay mandate; then each period is charged under it. `POST /gw/v1/subscriptions/{id}/pause|resume|cancel|cancel_at_period_end`, and `/plan` `{planId}` to change plan with proration.

**Invoices (ADR-050).** `POST /gw/v1/billing` sets the shop's legal name, GSTIN, state, address and number prefix. `POST /gw/v1/invoices` `{customerId, lines:[{productId, qty} | {name, price, gstRate, hsn, qty}], notes, dueDays}` makes a draft; `/issue` numbers it (`PREFIX/2026-27/0001`) and makes a payment link; `/void`, `/remind` (email, WhatsApp link), `/pdf`. The customer opens `/invoice/{id}`.

**Customers and products (ADR-049).** `GET/POST /gw/v1/customers[/{id}]` `{name, email, phone, vpa, gstin, state, metadata}` and `GET/POST /gw/v1/products[/{id}]` `{name, description, price, unit, gstRate, hsn, active}`; price is before GST, rate one of 0, 5, 12, 18, 28.

**Test mode (ADR-048).** `POST /gw/v1/keys/test` gives a `gk_test_` key; its orders are test orders, kept apart from live ones and paid only by a simulator inside the PSP: payer `success@sandbox`, `decline@sandbox`, `nofunds@sandbox`, `slow@sandbox` (paid after 10 s), `deemed@sandbox` (no answer, paid after 30 s), PIN `0000` for a wrong PIN. Webhooks carry `livemode`.

**UPI QR.** An open order's public view has `upiLink`, the standard `upi://pay` link (shop address, amount, `tr` = the order id), and `GET /gw/v1/public/orders/{id}/qr` draws it; checkout shows both. `GET /gw/v1/shop/qr` (key or session; `?format=link` for JSON) is the shop's static code with no amount. On this demo network only the Agentgrid payer app can pay these codes; it pays the order through checkout (ADR-041).

Open `/console` for the same things as a web page. It needs a signed-in person: **create an account at `/login#signup`** with an email, a password (10+ characters), the shop id and one live API key of the shop (proof the shop is yours), then add the authenticator secret to an app (QR or typed) and enter its first code. You get ten one-time recovery codes, shown once. Every later sign-in is the password, then a 6-digit code (or a recovery code). With `GOOGLE_CLIENT_ID` set, *Continue with Google* can replace the password step (never the code); a first Google sign-in proves the shop the same way, and an existing account connects Google from the console's Security tab (ADR-040). Owners and admins invite teammates with a role (owner, admin, finance, support, developer) from the Team tab; each change on `/gw/v1` checks the person's role, while the API key is not limited (ADR-046). A passkey can answer the code step instead of a code once added on the Security tab (ADR-042; needs `GATEWAY_PUBLIC_URL` over https, or localhost). The session is an HttpOnly, SameSite=Strict cookie (12 hours at most, 2 hours idle); five wrong answers lock the account for 15 minutes. A signed-in person acts as their shop on `/gw/v1`; changes carry the session's CSRF token. The API key still works for servers. Set `AUTH_KEY` and `AUTH_FILE` to keep accounts across restarts (ADR-039).

**Checkout.** Send the customer to `checkoutUrl`, or embed it with `<script src="https://pay.example/sdk/pay.js"></script>`:

```html
<button data-openupi-button="order_..." data-amount="499.00"></button>   <!-- a styled "Pay ₹499.00 with UPI" button; opens checkout over your page -->
<div data-openupi-inline="order_..."></div>                             <!-- checkout inside your page, sized to fit -->
<button data-openupi-link="link_...">Pay</button>                        <!-- a payment link: no server code at all -->
<button data-openupi-order="order_...">Pay</button>                      <!-- your own element opens it -->
```

Results arrive as `openupi:status` and `openupi:paid` events on the element. Checkout speaks English and Hindi: it follows the customer's browser, remembers their choice, and takes `?lang=hi` on the checkout address. From script, use `OpenUPI.checkout({orderId, onSuccess, onStatus, onClose})`, `OpenUPI.mount(el, {orderId, ...})` (returns `{destroy}`) or `OpenUPI.button(el, {orderId | linkId, label})`. Any of these also take `theme: "light" | "dark"`; by default checkout matches your page. The SDK only believes messages from your gateway's own checkout in its own frame, and accepts only `order_…` and `link_…` ids. What reaches your page is the status and the order id, never the payer's address or PIN. That is for the screen: decide on your server, from the webhook or `GET /gw/v1/orders/{id}`.

## Webhooks

Events: `order.paid`, `order.failed`, `order.expired`, `order.reversed`, `order.cancelled`, `refund.processed`, `refund.failed` (and `ping`). Each is a JSON POST (an order's events carry its `metadata` object when it has one) with:

- `X-Gateway-Signature` — hex HMAC-SHA256 of the raw body with your webhook secret.
- `X-Gateway-Signature-V2` — hex HMAC-SHA256 of `timestamp + "." + body`. Prefer this, and reject a timestamp more than a few minutes old.
- `X-Gateway-Delivery-Id` — stable across retries: **deduplicate on it**. `X-Gateway-Event`, `X-Gateway-Timestamp` (fresh each try).

Verify against the raw bytes before parsing:

```js
const ok = crypto.timingSafeEqual(
  Buffer.from(req.headers["x-gateway-signature-v2"], "hex"),
  crypto.createHmac("sha256", SECRET).update(req.headers["x-gateway-timestamp"] + "." + rawBody).digest());
```

Answer with any 2xx. A failure is retried with the same body, growing waits, for one hour, then shown as `ABANDONED` (resend it from the console or the API). Webhooks for one order arrive in the order they happened. A valid signature proves who sent it, not that money arrived: confirm with `GET /gw/v1/orders/{id}`.

### Webhooks on your laptop

The gateway cannot reach `localhost`, so test webhooks can be pulled instead. With a **test key**:

```bash
go install github.com/ayushks1ngh/npci/sdk/go/cmd/agentgrid@latest   # or: go build ./sdk/go/cmd/agentgrid
agentgrid login --key gk_test_... --url https://pay.example
agentgrid listen --forward http://localhost:3000/webhook
agentgrid trigger order.paid        # also order.failed, order.processing
```

`listen` reads `GET /gw/v1/webhooks/stream` (server-sent events, test keys only) and posts each webhook to your address with the same raw body, `X-Gateway-Signature-V2`, `X-Gateway-Timestamp`, `X-Gateway-Event` and `X-Gateway-Delivery-Id`, so your signature check runs unchanged. The older `X-Gateway-Signature` is not forwarded. Live webhooks never go to the stream. The CLI refuses live keys; it saves the test key in `~/.config/openupi/config.json`, readable by you only.

## Request log, status and changelog

Every call made with a key gets a `Request-Id` response header and is kept in the shop's request log: `GET /gw/v1/requests?status=4xx&key=<key id>&limit=100`, and in the console under **API keys → Requests**. It keeps the last 500 calls per shop, in the mode of the key or view asking, and the gateway's error code and message for refusals. Bodies are never kept. It is in memory, so a restart empties it, and restricted keys cannot read it.

`/status` (and `GET /gw/v1/public/status`) shows API and checkout, payments, webhooks and test mode as operational, degraded or outage. Payments show degraded when a live payment has waited more than five minutes for its answer. The operator adds a note with `POST /gw/ops/status` and the ops token, for example `{"part":"webhooks","state":"degraded","message":"..."}`, and clears it with `"state":"operational"`. The ingress port does not serve this route. `/changelog` lists changes and each dated API version.

## Phone check (optional)

With `GATEWAY_OTP_REQUIRED=true` a customer must verify a phone before paying. The code is six digits, kept only as a hash, valid 5 minutes, five tries, three sends per order. The gateway names no messaging provider: it hands the text to a `Notifier`.

- `GATEWAY_NOTIFIER=log` prints the code to the log. **Development only.**
- `GATEWAY_NOTIFIER=http` posts to a **bridge** you run, which calls your WhatsApp, SMS or voice provider:

```
POST $GATEWAY_NOTIFIER_URL
Authorization: Bearer $GATEWAY_NOTIFIER_TOKEN          (if set)
X-Gateway-Timestamp, X-Gateway-Signature                (if GATEWAY_NOTIFIER_SECRET is set; hex HMAC-SHA256 of "timestamp.body")
{"to": "+919876543210", "text": "Your payment code is 123456. ...", "purpose": "checkout_otp"}
```

Answer 2xx once the message is handed to the provider; anything else tells the customer the code could not be sent. The address must be `https` (set `GATEWAY_NOTIFIER_INSECURE=true` only for a bridge on a trusted network); redirects are not followed; the code is never logged and the bridge's reply is never read into an error. Verify the signature in the bridge so only this gateway can make it send messages.

To write another adapter in Go, implement `app.Notifier` (`Send(ctx, phone, text) error`) and set `GatewayConfig.Notifier`; nothing else in the gateway changes.

## Brand and custom domain

In the console, **Brand & receipt** sets the name customers see, the logo (https), two accent colours, corner radius, font (system, rounded, serif, mono), light or dark, a receipt note shown once paid (`{shop}`, `{amount}` and `{order}` are filled in), and a support line. The same fields are `GET`/`POST /gw/v1/brand`. Each one you set wins over the operator's merchants file, which can set the same fields (`brandColor2`, `brandRadius`, `brandFont`, `brandAppearance`, `receiptNote`, `support`). Everything is plain text or a fixed choice, checked on the server and again on the page.

**Your own domain:**

1. Claim it (`POST /gw/v1/domain {"domain":"pay.yourshop.in"}`).
2. Publish the TXT record it gives you (`_openupi-verify.pay.yourshop.in` with `openupi-verify=…`).
3. Point the domain at the gateway with a CNAME.
4. Verify it (`POST /gw/v1/domain/verify`).

From then on, checkout, link and invoice addresses use your domain. That domain serves only your shop's checkout, links, invoices and the files they load; everything else there is 404. HTTPS for the domain is the operator's ingress (cert-manager, or Cloudflare for SaaS).

## Rules

In the console under **Rules**, or at `/gw/v1/rules`, a shop says "when an order is paid (or fails, expires, is reversed), and it is over an amount / the payer looks like `*@newbank` / it is the same payer's Nth payment within a window / a metadata value matches, then tag it, hold payouts to its sellers, send a `rule.matched` webhook, or propose a full refund". **Backtest** replays a rule over past orders and changes nothing. A held order's sellers are not paid until someone releases it (`POST /gw/v1/orders/{id}/release`). A proposed refund waits in the two-person queue for a person with the PIN. No rule declines a payment or moves money.

## Apps (OAuth)

Register an app (`POST /gw/v1/apps`, or the console under **API keys → Build an app**) with exact redirect addresses, the scopes it needs, and an optional webhook address. You get a client secret and a webhook secret, shown once.

1. To add the app to a shop, send its owner or admin to `/oauth/authorize?response_type=code&client_id=…&redirect_uri=…&scope=orders:read&state=…&code_challenge=…&code_challenge_method=S256` (PKCE S256 is required).
2. They sign in and see a consent page that lists exactly those scopes.
3. Exchange the code at `POST /oauth/token` (`grant_type=authorization_code`, `code`, `redirect_uri`, `code_verifier`, and `client_id`/`client_secret` in the form or Basic auth).

The token you get is a restricted key for that shop: it does only what its scopes allow, never manages keys or settings, and stops when the shop removes the app. With a webhook address, you get each installing shop's live webhooks there, signed with your webhook secret. A failing app never delays the shop's own webhooks. `/apps` lists only apps the operator has approved.

## AI tools (MCP)

Point any Model Context Protocol client at `POST https://pay.example/mcp` with a **restricted key** as the bearer token (full keys are refused). With `orders:read` it can list orders, read one, add up sales and see what needs attention. With `refunds:write`, `propose_refund` puts a refund in the approval queue for a person to approve with the PIN. With `orders:write`, `propose_rule` saves a rule switched off. Nothing through `/mcp` acts by itself. Every call, allowed or refused, is listed under **API keys → AI tools** and at `GET /gw/v1/agent/audit`.

## What it does not do

Cards, netbanking, wallets; settlement reports per shop; staff accounts and roles on the console; two-person approval for refunds; several PSP replicas against one database. Real money needs a licensed operator, bank agreements and an audit (see `RISKS_AND_ASSUMPTIONS.md`).
