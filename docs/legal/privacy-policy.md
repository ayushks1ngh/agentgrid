# Privacy Policy

**Effective:** [EFFECTIVE DATE]

This policy explains how Agentgrid ("we", "us") handles personal data when you use OpenUPI. Agentgrid is our payments platform. It includes the shop console and gateway, checkout pages, invoices and payment links, the payer app, and agentgrid.site.

Agentgrid does not move real money today. It runs on a demo network with demo banks. This policy also covers how we will handle data once live payments start through a licensed partner.

## 1. Who we are

Agentgrid, [REGISTERED ADDRESS], [CIN/GSTIN]. For anything in this policy, write to our Grievance Officer (section 11).

For data a shop gives us about its own customers, such as the shop's customer list and invoices, the shop decides why that data is used. We handle it on the shop's behalf. The shop's own privacy notice also applies to those customers.

## 2. Data we collect

### 2.1 Shops and their team members

| Data | Where it comes from |
|---|---|
| Email address, password (stored only as a hash), authenticator secret (stored encrypted), recovery codes (stored as hashes), passkeys (public keys only) | You, when you sign up or add a sign-in method |
| Your Google account identifier and email, if you sign in with Google | Google, with your consent |
| Your role in the shop, and invitations | The shop's owner or admin |
| Sign-in history: when, the result, the method used, your IP address and a short browser name | Recorded on each sign-in attempt |
| Shop details: name, UPI address, billing name, GSTIN, state, address, brand settings, custom domain | You |
| API keys (stored as hashes) and a log of the last 500 API calls per key: time, path, status and request id, never the request body | Created as you use the API |
| Your messages to the shop assistant and to the WhatsApp number linked to your shop | You |

### 2.2 People who pay a shop ("payers")

| Data | Where it comes from |
|---|---|
| Your UPI address (VPA) and the name your bank has for it | You and your bank |
| Payment records: amount, shop, time, status, reference and refunds | Created when you pay |
| Your phone number, if checkout asks for a one-time code | You |
| On the payer app: payees you saved, payment requests, reminders, and a device passkey if you lock your address to a phone (public key only) | You |
| If you use UPI Lite: your Lite balance and today's Lite spending, which your bank holds and tells us when you ask | Your bank |
| Questions you ask the payment assistant | You |

**We never store your UPI PIN.** It goes to your bank to approve one payment and is not kept by us.

### 2.3 A shop's customers

A shop can add its customers to Agentgrid to send them invoices: name, email, phone, UPI address, GSTIN and state. We store this for the shop.

### 2.4 Visitors

Our pages load no advertising or analytics trackers, and no fonts or scripts from other sites. We use:

- one cookie that keeps you signed in. It is required, and lasts until you sign out or it expires;
- browser storage for your chosen theme (`openupi.theme`) and language (`openupi.lang`). These stay on your device.

## 3. Why we use it

| Purpose | Data |
|---|---|
| Running payments, refunds, payment links, invoices and subscriptions | Payment records, UPI addresses, shop and customer details |
| Keeping accounts secure: sign-in, second factor, spotting misuse | Sign-in data and history, device passkeys |
| Telling people things they asked for: verification and reset emails, checkout codes, invoice reminders, a shop's daily summary | Email address, phone number |
| Answering questions through the assistants | Your question and the records it needs (section 5) |
| Settlement, reconciliation and disputes with banks and the payment network | Payment records |
| Meeting legal duties, such as keeping payment records and answering lawful requests | As the law requires |
| Fixing problems and improving the service | The API request log and error reports, without request bodies |

We do not sell personal data, and we do not use it for advertising.

## 4. Our legal basis (India's DPDP Act, 2023)

- **Consent** for optional features: Google sign-in, the assistants, WhatsApp messages, and saved payees on the payer app. You can withdraw consent at any time (section 8). This does not affect anything done before.
- **Legitimate uses** where the Act allows them without separate consent: data you give us so that we can do what you asked (for example, making a payment you start), and complying with law, court orders and our payment-record duties.

## 5. The assistants and AI models

The shop assistant ("ask your books"), the payer's payment assistant, and the customer-support agent on checkout answer from the asker's own records only, through read-only tools.

When a shop turns on an AI model provider, the question and the records needed to answer it are sent to that provider. For a shop, that means its orders and payments. For a payer, it means their own payments. The provider currently configured is [MODEL PROVIDER, e.g. NVIDIA API]. When no provider is turned on, built-in rules answer and nothing leaves OpenUPI.

The assistants never approve payments or move money. Any change they suggest waits for a person to approve it.

## 6. Who we share data with

- **Banks and the payment network:** your bank, the shop's bank, and the switch that routes payments between them, to carry out and settle payments.
- **The shop you pay:** your payment and the details needed to deliver your order. Shops also see disputes about their payments.
- **Apps a shop installs:** only the data the shop allowed when it installed the app. Apps must follow our App Review Policy and Developer Terms.
- **Service providers who process data for us, under contract:**
  - email delivery: Brevo;
  - WhatsApp messages: Twilio;
  - sign-in with Google: Google;
  - AI model provider, when the assistants are switched to a model: NVIDIA (today's choice; section 5);
  - hosting and network: [HOSTING PROVIDER] and Cloudflare.
- **Authorities**, when the law requires it.

## 7. How long we keep data

- **Payment records:** for [RETENTION PERIOD — counsel], as payment and tax laws require.
- **Accounts:** while the account is open, then deleted or anonymised within [ACCOUNT RETENTION — counsel], except records we must keep by law.
- **Sign-in history:** [SIGN-IN LOG RETENTION — counsel].
- **API request log:** the last 500 calls per key; older entries drop off.

## 8. Your rights

Under the DPDP Act you can:

1. get a summary of your personal data and how it is used;
2. have inaccurate data corrected or completed;
3. have data erased when it is no longer needed and no law requires us to keep it;
4. withdraw consent you gave;
5. name someone to act for you if you die or cannot act ("nomination");
6. complain to our Grievance Officer, and then to the Data Protection Board of India.

To use any of these rights, write to [GRIEVANCE EMAIL] from the email on your account, or include your UPI address if you are a payer. We may ask you to confirm who you are. We answer within [RESPONSE TIME — counsel, e.g. 30 days].

You can already do some things yourself:

- **Shops:** see and change sign-in methods, see your sign-in history, download statements, and remove installed apps.
- **Payers:** see your payments and download them as a file from the payer app.

## 9. Security

- Passwords, keys and recovery codes are stored only as hashes. Authenticator secrets are encrypted.
- Every shop account needs a second factor.
- Webhooks are signed.
- Pages run only our own scripts.

No system is perfectly secure. If a breach affects your data, we will tell you and the Data Protection Board as the law requires.

## 10. Children

Agentgrid is not meant for children under 18. Shop accounts are for adults. We do not knowingly collect a child's data without a parent's verifiable consent, as the DPDP Act requires. If you think we have, write to us and we will delete it.

## 11. Grievance Officer

[GRIEVANCE OFFICER NAME]
Agentgrid, [REGISTERED ADDRESS]
Email: [GRIEVANCE EMAIL]

We acknowledge complaints within [ACKNOWLEDGEMENT TIME — counsel, e.g. 48 hours].

## 12. Data outside India

Some service providers may process data outside India. We send data abroad only where Indian law allows it. Payment data that RBI rules require to be stored in India will be stored in India once live payments start.

## 13. Changes

We will post changes here with a new effective date. We will tell shops by email before a material change takes effect.
