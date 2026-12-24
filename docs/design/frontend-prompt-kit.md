# Frontend prompt kit

Everything a designer (or a design tool) needs to design every page of OpenUPI for **web** and **mobile**. Paste the **Global brief** first, then one **page block**. The lists are taken from the pages as built (2026-10-30); if a page changes, change its block here.

> OpenUPI is a demo/learning network: demo banks, demo billers, no real money. Say "demo" wherever a biller, bank or balance is shown. Never design a screen that implies real money moves.

---

## 0. Global brief (paste this first)

**Product.** A UPI-style payments network with a customer payer app, a services page (bills, recharge), a hosted checkout for shops, a shop console, a merchant counter, and an operator console. Later, AI agents help (explain a payment, reconcile, triage), but a person always confirms anything that moves money.

**Voice.** Plain, short, honest. A status is always a **word as well as a colour**. Never call an unanswered payment "failed": it is **Pending** until the bank answers.

**Look.** Indigo-to-violet accent gradient, 16px card radius, 12px control radius, 48px inputs, pill badges, a coloured status stripe on list rows, soft shadow. Light and dark (follows the system). One sticky header with a logo mark. Calm, trustworthy, fintech.

**Tokens (existing).** `--accent #4f46e5` / dark `#8b8cff`, `--accent-2 #7c3aed`; ok `#0f7a43`, bad `#b42318`, wait `#8a5a00`, info `#34508a`; page bg `#f3f4fa` / dark `#0c0e19`; system font stack, 15px base.

**Rules for every screen.**
- Mobile first at **360px**; no horizontal page scroll; tables scroll sideways inside their card.
- Inputs are 16px on phones (no zoom on focus); touch targets 44px; visible focus ring; every control reachable by keyboard; respect reduced motion.
- Empty, loading, error and success state for every list and form.
- PIN fields are password-type, numeric keypad, never shown or stored; clear after every submit.
- Money is rupees with Indian digit grouping (₹1,23,456.00), tabular numerals.
- Addresses (name@bank) are the identity; show them, mark names from QR codes as "not verified".
- Anything a person types is shown as text, never as markup.

**Deliverables per page.** Web layout (≥960px), mobile layout (360px), both themes, every state in the matrix, and a component list.

---

## 1. Shared components

| Component | Variants / states |
|---|---|
| Header | brand mark + name, section nav (pills; scrolls sideways on phone), right-hand chip (PSP id or Sign out) |
| Card | default, hero (accent top border), dashed (empty/inactive) |
| Form field | label above, input, select, search with clear (×), file picker, checkbox row, password PIN; states: default, focus, error, disabled |
| Buttons | primary (gradient), secondary, text/link, chip (pill), segmented control, small tinted (table actions), disabled |
| Status badge | Paid/Approved/Active (green), Failed/Declined/Expired (red), Pending/Waiting/No answer (amber), Refunded/Stopped (blue) |
| List row | amount, badge, who → who, message, small mono id/time, actions row, "Receipt" disclosure |
| Receipt panel | Amount, From, To, Status, Reference, Started, "Copy reference" (→ "Copied") |
| Stat tile | big number + caption (3-up on web, scrolls or 2-up on phone) |
| Bar row | name, bar, value (top payees) |
| Banner | success, error, info; inline under a form |
| Empty state | dashed card with one line ("No payments yet.") |
| Table | sticky header, row hover, right-aligned numbers, scroll inside card |
| Countdown pill | mm:ss to expiry |
| QR panel | white tile, the link in small mono text beneath |
| Dialog/overlay | checkout framed over a shop page, Close button |

---

## 2. Payer app (`/`)

**Purpose.** A customer pays, requests, scans, splits and watches payments.

**Header.** Brand, nav (Pay, Requests, Autopay, Payments, Ask), PSP chip.

**Sections, in mobile order:** Send money, Requests, Payments, Spending, Request money, Split a bill, QR code, Contacts, Autopay, Ask about your payments, Services.
**Web layout:** left column = actions (send, request, split, QR, contacts, autopay, assistant); right column = activity (requests, payments, spending); Services shelf full width underneath.

| Section | Fields | Buttons | States / notes |
|---|---|---|---|
| Send money | Pay from (select of accounts), Pay to (address, suggestions), Recent payees (chips), Amount ₹ (large), PIN, Note (optional) | **Pay**; recent-payee chips | "Sending…", Paid, wrong PIN ("Wrong PIN." in red), over limit, not enough money, pending |
| Request money | Ask (address), To pay me as (select), Amount, Valid for (2 min / 30 min / 24 h), Note | **Send request** | "Waiting for X to approve", rejected, bad address |
| Split a bill | Total ₹, Split between (addresses, comma separated), "I am one of the people sharing" checkbox, What for | **Send the requests** | "Asked N of M for about ₹X each", per-person failures listed |
| QR code | Receive as, Amount (optional) | **Show my code**; Scan: paste link field, picture picker, **Fill the payment form**, **Scan with the camera**, **Stop the camera** | QR tile + link; camera preview; "browser cannot read codes" fallback; "Paying X (the code calls them “Y”, not verified)" |
| Contacts | Name, Address | **Save contact**; per row **Pay**, **Remove** | empty "No contacts yet."; saved in this browser only |
| Autopay | Ask, To pay me as, Most per payment ₹, How often (Daily/Weekly/Monthly), Runs for (7/30/90 days, 1 year), Note | **Ask for autopay**; per item **Allow** (+PIN), **Decline**, **Stop autopay**, **Collect now** (+amount), **Check status** | badges Waiting/Active/Declined/Ended/Stopped; "up to ₹500.00 a week until 29 Nov 2026" |
| Requests | — | per item **Approve** (+PIN), **Decline**, **Check status** | "Asked of you" vs "You asked"; Approved and paid; expired |
| Payments | Search (name, amount, note, reference); filter segments **All / Paid / Pending / Failed** with counts | **Receipt** (disclosure), **Copy reference**, **Check status**, **Retry (same payment)**, **Show more** | "Showing N of M"; "No payments match."; pending rows highlighted |
| Spending | — | — | 3 stat tiles (7 days, 30 days, all time), top-5 payee bars, empty "Nothing paid yet" |
| Ask about your payments | Your question | **Ask**; example-question chips ("Why is my last payment pending?", "How much did I spend this month?", "Find payments to bob@beta", "Why did my payment fail?") | answer panel, "Looked at: …", a **payment draft** card with **Fill the payment form** (never sends); read-only helper, say so |
| Services shelf | — | 10 cards, each with **Open**: Pay bills, Mobile and DTH recharge, Credit card bills, FASTag recharge, Scheduled payments, Rewards and cashback, Split a bill, Scan with the camera, Contacts, Spending summary | links to the services page or to a section above |

**Mobile specifics.** Bottom tab bar is welcome (Pay, Activity, Services, Ask) in place of the header nav; Send money is the first thing on screen; amount keypad friendly; PIN as a bottom sheet is acceptable; pull-to-refresh for lists (the page polls every 2 s).

---

## 3. Services (`/services`)

**Purpose.** Pay demo bills and recharges, schedule a payment, see rewards. Header: brand "OpenUPI Services", nav (Bills, Recharge, Cards, FASTag, Scheduled, Rewards), **Back to payments**.

| Section | Fields | Buttons | States / notes |
|---|---|---|---|
| Pay as | Customer (select), PIN is per payment | — | banner: every biller is a **demo biller**, nothing is real |
| Pay bills | category segments (Electricity, Gas, Water, Broadband), Biller (select, "(demo biller)"), customer identifier (label and hint change per biller, e.g. "Consumer number, 8 to 12 digits"), Amount (defaults to amount due, part-pay allowed, never above due), PIN | **Fetch bill**, **Pay** | bill card: customer name, amount due, due day, "simulated" note |
| Recharge | Mobile or DTH, biller, number, plan (fixed amounts), PIN | **Pay** | plan list |
| Credit card bills | Card biller, last 4 digits, amount, PIN | **Fetch bill**, **Pay** | |
| FASTag top-up | Biller, vehicle number, amount (within min/max), PIN | **Pay** | amount limits shown |
| Scheduled payments | Pay to, Amount, On (date/time), Note, PIN | **Schedule payment**; per item **Cancel**, **Check status** | Scheduled, Executing, Paid, Failed (reason), Pending, Cancelled; "no PIN is stored" note |
| Rewards | — | — | points balance, history, earning rules, "points are not money" |

Every payment result shows in words, with **Check status** and **Retry (same payment)** when pending.

---

## 4. Hosted checkout (`/checkout/{id}`, also framed by the SDK)

**Purpose.** A shop's customer pays one order. Must work as a full page and inside an iframe overlay on the shop's site. Shop can brand it (name, colour, logo).

**Layout.** Centered card: shop name/logo, big amount, order summary (Paying, For, Amount), countdown pill, status banner with icon.

| Step / state | Elements |
|---|---|
| Phone check (optional) | "Your phone, with country code", **Send me a code**, "The 6-digit code", **Verify**; wrong code, too many tries, cannot send |
| Pay | "Your UPI address", "UPI PIN", **Pay ₹499.00** |
| Paying / confirming | "Confirming your payment", pulsing icon, never says failed while in doubt |
| Paid | "Payment received", **Continue to {shop}**, auto-redirect after ~5 s (`?order=…&status=paid`) |
| Failed | "The payment didn't go through", the reason, form stays for another try |
| Expired | "This order has expired", countdown reached 0:00 |
| Cancelled | "This order was cancelled. Nothing was charged." |
| Reversed/refunded | "Refunded" |
| Cannot open | "This payment page could not be opened" |
| Framed | **Close** button; reports paid back to the shop's page |

Mobile: full-screen sheet, sticky pay button, numeric keypad for PIN and OTP.

---

## 5. Shop console (`/console`)

**Sign in.** Centered card: API key field, **Sign in** (key stays in memory; reload signs out).
**Header.** Brand, tabs (Orders, Payment links, Webhooks, API keys), **Refresh**, **Sign out**.

| Tab | Content | Buttons / fields |
|---|---|---|
| Orders | 4 summary tiles (orders, total paid, in progress, failed/expired); status filter; table (reference, amount, status, refunded, created); order detail with payments, refunds, webhook history | Status select; row click; **Refund** form: amount, reason, shop PIN (wrong PIN shows Failed; right PIN Processed; over-refund refused) |
| Payment links | list (reference, amount, status Paid/Cancelled), copy link | **Create link** (Reference, Amount ₹, Note, Valid for days); per link **Copy**, **Cancel** |
| Webhooks | deliveries (event, order, status Delivered/Retrying/Abandoned, tries, last detail) | status filter; **Resend**; **Send a test webhook** ("no webhook address" message) |
| API keys | list of keys (no secrets), created, ends | **Make a new key** with "Keep the old keys working for (hours, 0 = end now)"; new key shown **once** in a highlighted box with Copy |

Phone: tabs become a scrollable pill bar; tables scroll inside cards.

---

## 6. Merchant counter (`/merchant`)

**Purpose.** A shop till for trying the network. Header: brand, PSP chip, links to Payer app and Shop console.

| Section | Fields | Buttons | States |
|---|---|---|---|
| New order | Shop account (select), Order reference, Amount ₹ (large), Customer address (to send a request) | **Show payment code**, **Send request instead** | QR panel with link |
| Requests sent | — | — | Waiting for customer, Paying, Paid, Declined, Expired; striped rows |

---

## 7. Operator console (backoffice port 8090)

**Sign in.** Admin token + your name (a person is recorded on every change), **Connect**; shown in session storage only. Layout: **left sidebar** on web, scrollable top tabs on phone. Banner area for "done" or the server's error.

| Tab | What it shows | Actions |
|---|---|---|
| Overview | stat tiles (transactions, open exceptions, closed cycles, notify pending, notify dead); tables Transactions by state, Disputes by status | — |
| Transactions | filter by state (e.g. DEEMED); table (Txn, State, Amount, From, To, PSP, Updated) | click a Txn id → step history (#, When, From, To, Because, Code) with **close** |
| Exceptions | open reconciliation exceptions (including `SHOP_` kinds), suggested advice | **Run reconciliation** |
| Disputes | list by status | raise a dispute (txn id), triage, decide (a different person must decide) |
| Autonomy | what agents did on their own (last 7 days), evaluation reports | **Register report** |
| Onboarding | onboarding requests for banks/PSPs | **File request** |
| Incidents | incidents and runbooks | run an approved runbook |
| Proposals | what agents propose | **Approve**, **Reject** (a person, with their name) |
| Settlement | cycles, each bank's net position (sums to zero) | **Close due cycles** |
| Risk | rules in force, version | change a rule, **Backtest** ("nothing is applied") |
| Shops | each shop's paid amount, latest orders, payer shown as `a***@alpha`, no keys/PINs/phones | **Check orders against the switch and settlement** |
| Notifications | dead-lettered notifications | retry |

Dense tables, sticky headers, clear destructive-action wording, everything keyboard reachable.

---

## 8. Cross-page state matrix

| State | Wording | Colour | Rule |
|---|---|---|---|
| Paid / SUCCESS | Paid | green | final |
| Pending / DEEMED | Pending | amber | not failed; offer Check status and Retry (same payment) |
| No answer / UNKNOWN | No answer | amber | |
| Declined / FAILED | Declined / Failed + reason | red | final |
| Refunded / REVERSED | Refunded | blue | |
| Waiting (request, autopay) | Waiting | amber | |
| Expired / Ended | Expired / Ended | red/grey | |
| Cancelled / Stopped | Cancelled / Stopped | blue/grey | |
| Offline | "offline" chip | grey | page retries by itself |

---

## 9. Prompt templates

**Whole product.** "Design OpenUPI, a demo UPI payments network, using the Global brief. Produce the payer app, services page, hosted checkout, shop console, merchant counter and operator console for web (≥960px) and mobile (360px), light and dark, with every state in the state matrix."

**One page.** "Using the Global brief and shared components, design the *<page>* for web and mobile. Use exactly the sections, fields, buttons and states in its block. Show empty, loading, error and success states. Keep the accent gradient, card radius and badge colours."

**Mobile app (native feel).** "Turn the payer app and services page into a mobile app: bottom tab bar (Pay, Activity, Services, Ask), Send money first, PIN as a bottom sheet with numeric keypad, pull-to-refresh, QR scanner full screen, haptic-style confirmation on Paid, offline state."

**Marketing/landing (optional).** "A landing page for developers: what the gateway does (orders, hosted checkout, signed webhooks, refunds, payment links), a 10-line code sample, a demo-network disclaimer, and a Get API key call to action."

**Developer docs site (optional).** "Docs for the shop API and SDK: Quickstart, Orders, Webhooks (signature verification), Refunds, Links, Errors, Test mode, with copyable code in Node and curl."

---

## 10. Design references and the payer-app prompt

**Inspiration (do not copy).** Stripe's marketing and console pages: a soft multi-colour gradient wash behind white cards, hairline borders, tight tracking, tabular numerals, calm hierarchy, a left rail on wide screens, payment rows with clear status pills, and a checkout with a large amount. Take the feel, not the assets, wording or brand marks. Linear's visual hierarchy is the second reference.

**Payer app prompt.** "Design and implement the OpenUPI Payer App from the Global brief and the Payer app block. Premium fintech product, Stripe-quality payment experience, Linear-quality hierarchy, indigo/violet accent system, excellent typography and whitespace, carefully designed transaction rows, a beautiful payment form and amount input, refined navigation and responsive layouts. Implement 1440 px desktop and 360 px mobile, light and dark, every functional requirement in the brief, loading, empty, success, error and pending states, reusable components, and keep the existing backend working: no static mockups. First establish the visual direction and layout, then implement, then open the app in a browser, inspect screenshots and refine. Do not move to another page until the payer app passes visual QA."

## 11. UI quality standards (every page must pass)

**Visual:** no generic AI-generated layouts; consistent spacing and typography; strong hierarchy; proper alignment; balanced whitespace; consistent radii; thoughtful colour; no clutter.

**Responsive:** 360 px mobile, 768 px tablet, 1024 px laptop, 1440 px desktop; no unintended horizontal overflow; touch-friendly controls.

**Interaction:** every button works; every form validates; loading and disabled states exist; success and error feedback is clear; keyboard navigation works; reduced motion is respected.

**OpenUPI rules:** identify the network as a demo; never imply real money moves; never show an unanswered payment as Failed (Pending stays Pending until confirmed); status always has text, not only colour; never store or display PINs.

**Acceptance:** a page is complete only when browser inspection is done on mobile and desktop, in light and dark, with every important state checked and no obvious visual defect left.
