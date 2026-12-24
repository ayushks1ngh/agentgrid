# Legal documents (drafts)

**These are drafts. A lawyer licensed in India must review them before any of them is published or relied on.** They were written to match what the code does today. Where the product falls short of a promise, the document says so or routes the request to the Grievance Officer, and the gap is listed below.

Real money also needs authorisation from the Reserve Bank of India, or a licensed bank or payment aggregator partner (`BUILD.md` P7.4). These documents do not replace that.

| Document | For | BUILD.md |
|---|---|---|
| [privacy-policy.md](privacy-policy.md) | Shops, team members, payers, shops' customers, visitors | P7.4 |
| [terms-of-service.md](terms-of-service.md) | Shops using the gateway and console | P7.4 |
| [terms-of-use-payers.md](terms-of-use-payers.md) | People paying a shop, and payer-app users | P7.4 |
| [app-review-policy.md](app-review-policy.md) | Developers who want an app listed in `/apps` | P5.6b |
| [developer-terms.md](developer-terms.md) | Anyone registering an app | P5.6b |

## Placeholders to fill

| Placeholder | Where |
|---|---|
| [REGISTERED ADDRESS] | all except the payer terms |
| [CIN/GSTIN] | privacy policy, shop terms, developer terms |
| [GRIEVANCE OFFICER NAME] | privacy policy |
| [GRIEVANCE EMAIL] | all |
| [SECURITY EMAIL], [LEGAL EMAIL], [REVIEW EMAIL] | developer terms, shop terms, app review policy |
| [CITY FOR COURTS] | all three sets of terms |
| [EFFECTIVE DATE] | privacy policy, shop terms, payer terms |
| [RETENTION PERIOD — counsel], [ACCOUNT RETENTION — counsel], [SIGN-IN LOG RETENTION — counsel] | privacy policy |
| [RESPONSE TIME — counsel], [ACKNOWLEDGEMENT TIME — counsel] | privacy policy |
| [LIABILITY CAP AMOUNT] | shop terms, developer terms |
| [FEES — to be set before live payments] | shop terms |
| [HOSTING PROVIDER] | privacy policy (email is Brevo, WhatsApp is Twilio and the AI model is NVIDIA, filled in from the current setup) |

## Where the product does not yet match the documents

| Promise | Today | Needed |
|---|---|---|
| Erasure, and closing an account | No route deletes an account or a payer's data | A delete flow that keeps legally required payment records |
| A copy of your data | Shops can download statements, payers can download their passbook; no full export | An export of account, sign-in history and saved data |
| Retention periods | Nothing deletes old records, except the 500-call request log | Scheduled pruning once counsel sets the periods |
| Cutting an app off everywhere | Delisting only hides an app from the directory; each shop must remove it | An operator route to suspend an app and revoke every installation |
| App support, privacy and security contacts | Collected by email | Fields on the app, shown in the directory |
| Re-review when an app changes scopes | Not enforced | Clear `listed` when registered scopes change |
| Nomination | Handled by email | Nothing more is required, but it is a manual process |
| Payment data stored in India | Depends on hosting (P7.1) | Choose an India region |
| Consent for optional features, recorded | Turning features on is an operator or shop setting; no per-person consent record | A consent record for the assistants and WhatsApp |
