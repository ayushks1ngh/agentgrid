# Terms of Service for Shops

**Effective:** [EFFECTIVE DATE]

These terms apply to businesses ("you", "the shop") that use Agentgrid, the payments platform run by Agentgrid ("we", "us"). Agentgrid covers the gateway API, the console, checkout, payment links, invoices, subscriptions and related tools. By creating a shop account, or by using an API key, you accept these terms and our Privacy Policy.

## 1. Important: no real money moves today

1. Agentgrid runs on a demo network with demo banks. Payments, refunds and payouts on it do not move real money.
2. Accepting real payments needs a payment system licensed by the Reserve Bank of India, either our own authorisation or a licensed bank or payment aggregator partner. Until we tell you in writing that live payments are available, you must not present Agentgrid to customers as a way to pay with real money.
3. When live payments start, the partner's terms will also apply, and these terms will be updated.

## 2. Eligibility

1. You must be a business or a sole proprietor, at least 18, and able to enter a contract under Indian law.
2. You must give accurate business details, such as your legal name, GSTIN where you have one, address and UPI address, and keep them current.
3. We may ask for documents to verify your business. Live payments will need the KYC our licensed partner requires.

## 3. Your account

1. Every account signs in with a password and an authenticator code, or with Google followed by the code. You can add passkeys.
2. Keep your sign-in details, recovery codes, API keys and webhook secrets secret. You are responsible for what happens with them.
3. Give each team member their own account with the right role: owner, admin, finance, support or developer. Do not share accounts.
4. Tell us at once at [SECURITY EMAIL] if you think your account or keys are compromised. You can rotate keys yourself in the console.

## 4. Test mode and live mode

1. Test keys create test orders that are kept apart from live orders. They pay through a simulator, so you can try declines, slow banks and payments still being confirmed.
2. Test data may be removed at any time.

## 5. How payments work, and what you must do

1. **An order is paid only when Agentgrid says it is paid.** Confirm a payment through the API, or through a signed webhook followed by a check with the API, before you hand over goods. A webhook alone proves who sent it, not that money arrived.
2. **Pending is not failed.** When a bank does not answer in time, the payment stays pending ("DEEMED") until the bank confirms the outcome. It is never shown as failed while it might still succeed. Do not ask the customer to pay again while a payment is pending.
3. **Retries are safe.** Creating an order again with the same order id and amount returns the same order.
4. **Refunds** go back to the payer's UPI address and need your shop's UPI PIN each time. You can require a second person to approve refunds above an amount you set. You cannot refund more than was paid.
5. **Disputes.** When a payer disputes a payment, you will see it in the console and can add evidence before the deadline shown. The payment network operator decides the dispute. You must follow its outcome.
6. **Your customers.** You are responsible for your products, prices, delivery, invoices, taxes and customer service. You must show customers your refund and cancellation policy.

## 6. Fees

[FEES — to be set before live payments.] Today the platform is free to use on the demo network. We will give 30 days' notice before any fee starts or changes.

## 7. Businesses we do not serve

You must not use Agentgrid for:

1. anything illegal in India, or where you sell;
2. gambling, betting or lotteries not licensed in India;
3. adult content and services;
4. weapons, explosives, narcotics, or drugs sold without a prescription;
5. counterfeit, stolen or infringing goods;
6. crypto-assets trading or exchange services;
7. pyramid or multi-level schemes, and "get rich quick" offers;
8. money transfer, lending or deposit-taking without the required licence;
9. collecting money for another business ("payment facilitation") without our written approval;
10. any business a licensed partner or regulator tells us to stop.

## 8. Apps you install

Apps from other developers work under their own terms. They get only the access you approve on the consent screen. You can remove an app at any time, which ends its access at once. We review listed apps, but we do not guarantee them.

## 9. Your data

You own your shop's data. You allow us to use it to provide Agentgrid as described in the Privacy Policy. For your customers' personal data that you put into Agentgrid, you are the Data Fiduciary under the DPDP Act and we process it for you. You must have the right to share it with us.

## 10. Suspension and closing

1. You may stop using Agentgrid at any time. To close your account, write to [GRIEVANCE EMAIL]. There is no button for this yet.
2. We may suspend or close your account, or hold live payouts, with notice. We may act without notice if you break these terms, if we suspect fraud or prohibited business, if a licensed partner or regulator asks us to, or if your account is a risk to others.
3. After closing, we keep the records the law requires (see the Privacy Policy).

## 11. Our service

1. We work to keep Agentgrid available and accurate, but we do not promise it will never be interrupted or contain errors. The status page shows current problems.
2. We may change features. We will give at least 30 days' notice before removing a feature you use, or before ending a dated API version, unless security or the law needs a faster change.

## 12. Liability

1. To the extent the law allows, we are not liable for indirect or consequential loss, or for lost profits, revenue, goodwill or data.
2. Our total liability to you in any 12 months is limited to the greater of the fees you paid us in that period and INR [LIABILITY CAP AMOUNT].
3. Nothing in these terms limits liability for fraud, or for anything the law does not allow to be limited.

## 13. Indemnity

You will compensate us for claims by customers, regulators or partners that arise from your business, your products, your breach of these terms, or your misuse of personal data.

## 14. Governing law and disputes

These terms are governed by the laws of India. Before going to court, both sides will try to settle a dispute by talking for 30 days. The courts at [CITY FOR COURTS] have exclusive jurisdiction.

## 15. Changes and notices

1. We may update these terms. We will email you 15 days before a material change takes effect. If you keep using Agentgrid after that date, you accept the change.
2. Notices to us go to [LEGAL EMAIL]. Notices to you go to the shop owner's email.

Agentgrid, [REGISTERED ADDRESS]. [CIN/GSTIN].
