# App Review Policy

Agentgrid runs OpenUPI. Shops can connect third-party apps to their OpenUPI account through OAuth (ADR-071). Any app can be installed by a shop that is given its install link. Only apps that pass this review appear on the public app directory at `/apps`.

This policy says what an app must meet to be listed, how we review it, and how we act on complaints.

## 1. What a listed app must meet

### 1.1 Data use

1. An app may use a shop's data only to provide the features its listing describes to that shop.
2. An app may ask only for the scopes those features need. For example, an accounting tool that reads orders asks for `orders:read`, not `refunds:write`.
3. An app must not sell, rent or share a shop's data, or the data of the shop's customers, with anyone else. This includes advertisers, data brokers and other apps.
4. An app must not use one shop's data to serve another shop, to build profiles of payers, or to train models that are offered to others.
5. An app must delete a shop's data within 30 days after the shop removes the app, unless the law requires it to keep that data longer.
6. Payer details an app receives, such as UPI addresses and phone numbers, are personal data. The app must handle them as the Developer Terms and India's Digital Personal Data Protection Act, 2023 require.

### 1.2 Security

1. The client secret and the webhook secret must be kept on a server. They must never appear in a browser, a mobile app bundle, a public repository or a log.
2. The app must check the signature on every webhook before acting on it. It must also check that the order really is paid by reading it from the API before shipping goods.
3. Every redirect address and webhook address must use HTTPS. The only exception is `http://localhost`, for development.
4. The app must use PKCE (S256) when installing. OpenUPI refuses installs without it.
5. The app must tell us about a security incident affecting shops' data within 72 hours of finding it, as the Developer Terms require.

### 1.3 Honest listing

1. The name, description and homepage must describe what the app really does and who makes it.
2. An app must not imply that Agentgrid or OpenUPI made, endorses or guarantees it.
3. The listing must not copy another product's name or look.

### 1.4 Contacts we need

Every app sent for review must give us:

1. a support contact that a shop can reach, by email or a web form;
2. a privacy policy URL that explains what the app does with shops' and payers' data;
3. a contact for security reports.

OpenUPI does not yet store these with the app, so the developer sends them with the review request. They are recorded with the review decision.

## 2. How review works

1. **Ask for review.** The developer registers the app in the console (API keys → Build an app), then writes to [REVIEW EMAIL] with the app's client id and the contacts in 1.4.
2. **What we check.**
   - The scopes asked for match the features described.
   - The redirect and webhook addresses are HTTPS and belong to the developer.
   - The privacy policy exists and covers shops' and payers' data.
   - We install the app on a test shop. We check that the consent screen shows the right maker and scopes, that the app works, and that it stops working when removed.
   - The listing text is accurate.
3. **Timeline.** We aim to answer within 10 working days. A request for changes restarts the clock when the developer replies.
4. **Decision.** If the app passes, the operator lists it (`POST /gw/ops/apps/{id}/list` with `{"listed": true}`). If it does not pass, we say why in writing.
5. **Changes after listing.** If a listed app adds scopes or changes what it does with data, it must be reviewed again before the change reaches shops.

## 3. Complaints and enforcement

1. **Who can complain.** Anyone can complain about an app: a shop, a payer or another developer. Write to [GRIEVANCE EMAIL] and name the app.
2. **What happens.** We acknowledge within 2 working days and tell the developer, unless telling them would put people at risk. The developer has 7 days to respond. In urgent cases, such as active misuse of data or a security breach, we act first and ask later.
3. **What we can do.**
   - **Remove the app from the directory.** The operator sets `{"listed": false}` on the same route. The app disappears from `/apps` at once. Shops that already installed it keep it.
   - **Ask shops to remove it.** Each shop's owner or admin can remove an app at any time from the console (`POST /gw/v1/apps/{id}/uninstall`). Removal revokes that app's key for the shop at once and stops its webhooks, including ones already queued.
   - **Cut the app off everywhere.** OpenUPI has no single operator switch for this yet. Until it does, it is a manual operator step: revoke each installation's key, or block the app at the edge. See "Gaps" below.
   - **End the developer's access.** Under the Developer Terms.
4. **Appeals.** A developer can appeal a decision once, in writing, within 14 days. Someone who did not make the first decision reviews the appeal.

## 4. Changes to this policy

We will post changes here and tell developers of listed apps by email at least 15 days before a change that affects them takes effect, unless the change is needed sooner for security or the law.

## Gaps between this policy and the product (for the owner)

- **No operator-wide suspension.** Delisting hides an app from the directory but does not stop installed copies. Revoking every installation, or blocking an app's client id, needs code: for example `POST /gw/ops/apps/{id}/suspend`, which would revoke all its keys and refuse new installs.
- **No support, privacy or security contact fields on an app.** Section 1.4 collects them by email until `AppReg` has fields for them and the directory shows them.
- **No re-review trigger.** Nothing stops a listed app from asking a shop for scopes it registered later without review. Registration could clear `Listed` when scopes change.
- **No per-app rate limit** beyond the key's own (ADR-071, "Not covered").
