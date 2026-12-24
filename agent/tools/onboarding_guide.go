package tools

// AdapterSpecGuide teaches a model the adapter spec format. It is kept in step
// with the real validator by a test (tests/e2e) that parses and validates the
// example below, so it cannot drift into describing a format the back office
// would refuse.
const AdapterSpecGuide = `An adapter spec is a JSON document that maps a bank's HTTP/JSON API onto the network's bank operations. It is data: it contains no secrets and no host name. The back office validates it, then runs a conformance suite against the bank's sandbox. Your job is to read the bank's API notes and write the spec; the suite decides whether it is right.

Top level: {"version":1, "bankId":"<the request's bank id>", "auth":{...}, "timeoutMs":3000, "operations":{...}}.
auth: {"type":"none"} or {"type":"bearer","credentialRef":"<the request's credential name>"} or {"type":"header","header":"X-Api-Key","credentialRef":"<the request's credential name>"}. Use exactly the credentialRef shown on the request. Never put a secret in the spec.
operations: all seven are required: val_add, debit, credit, capture, reversal, check_txn, report. Each has:
  method (GET, POST, PUT, PATCH, DELETE); path (relative, starting with /, may contain {placeholders}; no host, no query string, no ..);
  query (name -> value, placeholders allowed); headers (name -> value; not Host, Authorization, Cookie, Content-Type, Content-Length); body (JSON; a string that is exactly one placeholder keeps its type, so "{amount_minor}" becomes a number);
  ok (the HTTP statuses that mean success, all 2xx); reads (protocol field -> JSON pointer into the bank's reply); errors (the bank's refusals: {"status":402,"code":"INSUFFICIENT_FUNDS"} or, when one status means several things, {"status":400,"pointer":"/error","equals":"wrong_pin","code":"WRONG_PIN"}).
Placeholders available everywhere: {txn_id} {msg_id}. val_add: {account_ref}. debit: {account_ref} {amount_minor} {currency} {pin_b64}. credit: {account_ref} {amount_minor} {currency}. capture and reversal: {hold_ref}. check_txn: {fence} (true or false). report: {from} {to} (RFC 3339).
reads needed: val_add -> payee_name; debit -> hold_ref; credit -> credit_ref; check_txn -> hold_placed, credit_posted, captured, reversed, hold_ref (hold_ref is only read when a hold exists); report -> entries (the array), plus "entry" mapping each of txn_id, hold_placed, credit_posted, captured, reversed, hold_minor, credit_minor, first_seen to a pointer inside one element.
Error codes you may map to: INVALID_VPA (no such account), INSUFFICIENT_FUNDS, LIMIT_EXCEEDED, WRONG_PIN, PIN_ATTEMPTS_EXCEEDED, ACCOUNT_BLOCKED, BANK_UNAVAILABLE, TXN_CANCELLED (the bank refuses work for a transaction it was told to cancel: this is the fence), DUPLICATE, INTERNAL (the bank refuses the request). A status the spec does not map is treated as a lost reply, which is correct for server errors but not for refusals you know about.
What the suite checks, so you can reason about failures: every money-moving call must be idempotent per {txn_id} and {msg_id} (send them as the bank's idempotency key or reference); a hold must be visible to check_txn and report; a wrong PIN or insufficient funds must be a refusal that leaves no hold; capture and reversal must work once and not undo each other; check_txn with fence true must make the bank refuse a later debit or credit for that transaction (TXN_CANCELLED). If the bank's API cannot do one of these, no spec can pass: say so in your final answer instead of working around it.
Example (a different bank; do not copy its paths or fields):
{
  "version": 1,
  "bankId": "bank-example",
  "auth": {"type": "header", "header": "X-Api-Key", "credentialRef": "ONBOARD_SANDBOX_EXAMPLE"},
  "timeoutMs": 3000,
  "operations": {
    "val_add": {"method": "GET", "path": "/v2/accounts/{account_ref}", "ok": [200],
      "reads": {"payee_name": "/holder/name"},
      "errors": [{"status": 404, "code": "INVALID_VPA"}]},
    "debit": {"method": "POST", "path": "/v2/holds", "headers": {"Idempotency-Key": "{txn_id}:{msg_id}"},
      "body": {"account": "{account_ref}", "amount_minor": "{amount_minor}", "pin": "{pin_b64}"}, "ok": [201],
      "reads": {"hold_ref": "/id"},
      "errors": [{"status": 402, "code": "INSUFFICIENT_FUNDS"}, {"status": 403, "code": "WRONG_PIN"}, {"status": 423, "code": "PIN_ATTEMPTS_EXCEEDED"},
                 {"status": 409, "code": "TXN_CANCELLED"}, {"status": 404, "code": "INVALID_VPA"}]},
    "credit": {"method": "POST", "path": "/v2/credits", "headers": {"Idempotency-Key": "{txn_id}:{msg_id}"},
      "body": {"account": "{account_ref}", "amount_minor": "{amount_minor}"}, "ok": [201],
      "reads": {"credit_ref": "/id"},
      "errors": [{"status": 409, "code": "TXN_CANCELLED"}, {"status": 404, "code": "INVALID_VPA"}]},
    "capture": {"method": "POST", "path": "/v2/holds/{hold_ref}/capture", "headers": {"Idempotency-Key": "{txn_id}:{msg_id}"}, "ok": [200],
      "errors": [{"status": 409, "code": "DUPLICATE"}, {"status": 404, "code": "INVALID_VPA"}, {"status": 422, "code": "INTERNAL"}]},
    "reversal": {"method": "POST", "path": "/v2/holds/{hold_ref}/release", "headers": {"Idempotency-Key": "{txn_id}:{msg_id}"}, "ok": [200],
      "errors": [{"status": 409, "code": "DUPLICATE"}, {"status": 404, "code": "INVALID_VPA"}, {"status": 422, "code": "INTERNAL"}]},
    "check_txn": {"method": "GET", "path": "/v2/transactions/{txn_id}", "query": {"fence": "{fence}"}, "ok": [200],
      "reads": {"hold_placed": "/held", "credit_posted": "/credited", "captured": "/captured", "reversed": "/released", "hold_ref": "/hold_id"}},
    "report": {"method": "GET", "path": "/v2/transactions", "query": {"from": "{from}", "to": "{to}"}, "ok": [200],
      "reads": {"entries": "/items"},
      "entry": {"txn_id": "/reference", "hold_placed": "/held", "credit_posted": "/credited", "captured": "/captured", "reversed": "/released",
                "hold_minor": "/held_minor", "credit_minor": "/credited_minor", "first_seen": "/first_seen"}}
  }
}
`
