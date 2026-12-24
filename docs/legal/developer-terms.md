# Developer Terms

These terms apply to anyone who registers an app to connect to OpenUPI. OpenUPI is a payments platform run by Agentgrid ("we", "us"). By registering an app, or by using an app's client id or secret, you ("the developer") accept these terms. If you register on behalf of a company, you confirm that you may bind it.

## 1. Definitions

1. **API** means the OpenUPI gateway API, OAuth endpoints and webhooks.
2. **App** means software you register that a shop installs through OAuth.
3. **Shop** means a business with an OpenUPI account.
4. **Shop Data** means any data your app receives about a shop or the shop's customers, including orders, payments, refunds, customers and payer details.
5. **Personal Data** has the meaning given in the Digital Personal Data Protection Act, 2023 ("DPDP Act").

## 2. Your licence to use the API

1. We grant you a limited, non-exclusive, non-transferable, revocable licence to use the API to build and run your app for shops that install it. The licence lasts as long as these terms.
2. The OpenUPI SDKs are licensed separately under Apache-2.0. These terms govern your use of the API, not the SDK code.
3. We keep all rights we do not grant here.

## 3. What you must not do

1. Use the API in a way the App Review Policy forbids, or for a business the Shop Terms prohibit.
2. Ask for scopes your app does not need, or use a scope for a purpose the shop was not told about.
3. Get around a limit, scope or security control, or try to reach data a shop did not grant.
4. Store UPI PINs or one-time codes, or ask shops or payers for them. OpenUPI never gives these to apps.
5. Sell, rent or share Shop Data, or use it to serve anyone other than the shop it came from.
6. Pretend to be Agentgrid, OpenUPI, a bank or NPCI, or imply that we endorse your app.
7. Reverse engineer the platform, test its security without our written permission, or put a heavy load on it on purpose.
8. Use the API to move real money for anyone. Live money on OpenUPI needs a licensed partner (see the Shop Terms). You must not hold yourself out as a payment system operator.

## 4. Data protection

1. **Your role.** For the data your app receives, you will usually act for the shop. Under the DPDP Act, that means the shop is the Data Fiduciary and you are its Data Processor. If your app decides for itself why or how Personal Data is processed, you are a Data Fiduciary for that processing, and the DPDP Act's duties apply to you directly. You are responsible for working out which role applies and meeting its duties.
2. **Purpose.** You will process Shop Data only to provide your app's features to that shop, and only as the shop instructs.
3. **Security.** You will protect Shop Data with reasonable security safeguards, at least those in the App Review Policy (secrets on servers, verified webhooks, HTTPS).
4. **Incidents.** You will tell us at [SECURITY EMAIL] within 72 hours of becoming aware of a breach that affects Shop Data. You will also tell the affected shops and do what the law requires of you, which may include notifying the Data Protection Board of India.
5. **Deletion.** You will delete Shop Data within 30 days after a shop removes your app, or after these terms end, unless the law requires you to keep it.
6. **Transfers abroad.** If you process Shop Data outside India, you will do so only where the law allows it.
7. **Your privacy policy.** You will publish a privacy policy that accurately describes your processing, and keep it current.

## 5. Our obligations and limits

1. We will provide the API as documented at `/docs` and `/openapi.json`. We may change it. We will give at least 30 days' notice of a change that breaks a dated API version (ADR-055), unless security or the law needs a faster change.
2. We may set and change rate limits.
3. We do not guarantee that the API will always be available or free of errors.
4. OpenUPI does not move real money today. Live payments depend on a licensed partner (see the Shop Terms).

## 6. Suspension and termination

1. You may stop at any time by deleting your app and telling us.
2. We may suspend your app's listing or access, or end these terms, with notice. We may do so without notice if you breach these terms, if a shop or payer is at risk, or if the law or a regulator requires it.
3. When these terms end, your licence ends, the app's keys stop working, and section 4.5 (deletion) applies.
4. Sections 4, 7, 8, 9 and 10 survive the end of these terms.

## 7. Liability

1. The API is provided "as is". To the extent the law allows, we give no warranty that it is fit for a particular purpose.
2. To the extent the law allows, neither party is liable for indirect or consequential loss, or for lost profits, revenue or data.
3. Our total liability under these terms in any 12 months is limited to the greater of the fees you paid us in that period and INR [LIABILITY CAP AMOUNT]. Today we charge developers nothing.
4. These limits do not apply to fraud, or to anything the law does not allow to be limited.

## 8. Indemnity

You will compensate us for claims by shops, payers or regulators that arise from your app, from your breach of these terms, or from your handling of Shop Data. We will tell you about such a claim promptly and let you take part in defending it.

## 9. Governing law and disputes

These terms are governed by the laws of India. The courts at [CITY FOR COURTS] have exclusive jurisdiction.

## 10. Other terms

1. We may update these terms. We will give 15 days' notice of material changes by email. If you keep using the API after a change takes effect, you accept the new terms.
2. You may not transfer these terms without our written consent.
3. If a clause is unenforceable, the rest of the terms still apply.
4. Notices to us go to [LEGAL EMAIL]. Notices to you go to the email on your OpenUPI account.

Agentgrid, [REGISTERED ADDRESS]. [CIN/GSTIN].
