# Manual test sheet

What a person has to click through, because no browser has ever opened these pages. Everything a script
can check has been checked (see "Already checked" at the end); this sheet is for what it cannot: how the
pages look and behave in a real browser, at phone width, with a keyboard and a screen reader.

Start the stack:

```
make up                                   # switch, banks, PSP, back office, Postgres, Redpanda
```

Pages (default ports): payer app http://localhost:9000, merchant counter http://localhost:9000/merchant,
shop console http://localhost:9000/console, console http://localhost:8090 (token `dev-admin-token`).
Demo PIN for every account is **1234**. The development shop's API key is **dev-shop-key**.

Do each flow, tick it, and write down anything that looks or behaves wrong, with the browser and screen size.
Do it once at desktop width and once at phone width (browser devtools, 360 px wide). Do the checkout flow in a
dark colour scheme once too.

## 1. Payer app (http://localhost:9000)

- [ ] **Pay.** Pay 250.00 from Alice to Bob. Expect: "Paid", a Paid badge, the payment at the top of Payments.
- [ ] **Wrong PIN.** Pay with PIN 0000. Expect a clear declined message, nothing marked Paid.
- [ ] **Search and filters.** Type part of Bob's address, then an amount like 250, then a note. Expect the list to narrow and "Showing N of M". Press Paid, Pending, Failed: the counts in the buttons match what is listed. The pressed button looks pressed.
- [ ] **Receipt.** Open Receipt on a payment; let the page refresh itself for 5 seconds. Expect it stays open. "Copy reference" says Copied.
- [ ] **Recent payees.** After paying Bob, a chip with his address appears under "Pay to"; clicking it fills the field. Reload the page: the chip is still there.
- [ ] **Request money, Autopay, QR.** Send a request from Bob to Alice and approve it with the PIN. Ask for an autopay and allow it. Show a QR code, then paste its link into Scan.
- [ ] **More on the way.** The shelf is at the bottom third of the page, every card says "Not available yet", no button does anything, nothing looks clickable by accident. Check it at phone width.
- [ ] **Keyboard.** Tab through the page: every control is reachable, the focus ring is visible, Enter submits the forms.
- [ ] **Phone width.** No horizontal scrolling; inputs do not zoom the page when focused (on a real phone); buttons are easy to hit.

## 2. Checkout (the customer's page)

Make an order and open its link:

```
curl -s -X POST localhost:9000/gw/v1/orders -H 'Authorization: Bearer dev-shop-key' \
  -d '{"orderId":"M-1","amount":"99.00","returnUrl":"http://localhost:9000/merchant"}'
```

Open the `checkoutUrl` it returns.

- [ ] **Pay.** Enter `alice@alpha` and PIN 1234. Expect "Payment received", a "Continue to Dev Shop" link, and after about 5 seconds it goes to the shop page with `?order=…&status=paid` in the address.
- [ ] **Wrong PIN.** On a new order, use PIN 0000. Expect "The payment didn't go through" with the reason, and the form still there to try again.
- [ ] **Expiry.** On a new order, wait out its 5 minutes (or create it with `"ttlSeconds":60`). Expect the countdown to reach 0:00 and the page to change to "This order has expired" by itself.
- [ ] **Phone check.** Restart the PSP with `GATEWAY_OTP_REQUIRED=true` (`GATEWAY_NOTIFIER=log` is set in Compose); the code is printed in the PSP's log (`docker compose logs psp-alpha`). Expect the phone step first, the payment form only after the code is verified, and a wrong code refused.
- [ ] **Framed.** Open a page of your own with `<script src="http://localhost:9000/sdk/pay.js"></script><button data-openupi-order="ORDER_ID">Pay</button>`. Expect the checkout to open over your page, to report paid back to it, and Close to work.
- [ ] **Screen reader and keyboard.** The outcome heading is announced when it changes; the form can be filled and submitted with the keyboard only.

## 3. Shop console (http://localhost:9000/console)

- [ ] **Sign in** with `dev-shop-key`. A wrong key is refused with a clear message. Reload: you are signed out.
- [ ] **Orders.** The list shows the orders above; the status filter works; clicking one shows its details.
- [ ] **Refund.** Open a Paid order. Refund 10.00 with PIN 0000: it shows Failed. With 1234: Processed, and "Refunded" in the list updates. The PIN field is empty afterwards. Try to refund more than is left: a clear refusal.
- [ ] **Payment links.** Create a link, copy it, open it in another window: you reach a checkout. Pay it; the link shows Paid. Cancel a different link; opening it says it was cancelled.
- [ ] **Webhooks.** Without a webhook address "Send a test webhook" says so. (To see failures set the dev shop's `webhookUrl` in `platform/config/merchants.dev.json` to an address that answers 500 and restart.)
- [ ] **API keys.** Make a new key with a 0-hour grace. It is shown once; copy it; the page keeps working; the old key no longer signs in.
- [ ] **Phone width and dark mode.** Tables scroll sideways inside their card; nothing overlaps.

## 4. Console (http://localhost:8090)

- [ ] **Sign in** with the admin token and your name. Overview, Transactions, Exceptions and Disputes load.
- [ ] **Shops tab.** Shows Dev Shop with its paid amount and the latest orders; the payer looks like `a***@alpha`; no key, PIN or phone number anywhere. "Check orders against the switch and settlement" reports how many orders it looked at and raises nothing for fresh, agreeing orders (a differing one appears on the Exceptions tab with a `SHOP_` kind).
- [ ] **Per-person credentials.** Start with `ADMIN_USERS_FILE` set (see `docs/SECURITY.md`): the shared token is refused, a person's own token works, the "your name" box is locked to their name.
- [ ] **Incidents, Proposals, Autonomy, Onboarding.** Each tab loads without an error banner. (Agents have only ever run against scripted models.)

## What nobody can verify here

A real model used through the running system (the evaluations have run one; the product has not), a real WhatsApp or SMS provider, a cloud cluster, load numbers, and any licence or bank agreement. See `docs/FINISH.md`, section E.

## Already checked by scripts (so you can skip them)

`make test`, `make race`, `make vet`, `make lint`, `make breaking`, `make test-pg`, `make test-kafka`; `make smoke-gateway` (25 gateway checks against the real stack: orders, payment through the switch and banks, refunds with a wrong and a right PIN, links, key rotation, restart survival, the console's Shops data); the pages' scripts under `node --check`; the checkout page's real script run against a stub browser for every state; every element id each page's script uses exists in its markup.
