"use strict";
const test = require("node:test");
const assert = require("node:assert/strict");
const L = require("../web/payerlib.js");

const P = (o) => ({ txnId: "t" + Math.random(), from: "alice@alpha", to: "bob@beta", amount: 25050, note: "", state: "SUCCESS", createdAt: "2026-10-28T09:00:00Z", message: "", ...o });

test("statusGroup never calls an unsettled payment failed", () => {
  for (const s of ["SENDING", "UNKNOWN", "DEEMED", "INITIATED", "HELD", "CAPTURED", ""]) assert.equal(L.statusGroup(s), "pending", s);
  assert.equal(L.statusGroup("SUCCESS"), "paid");
  assert.equal(L.statusGroup("REVERSED"), "refunded");
  assert.equal(L.statusGroup("DECLINED"), "failed");
  assert.equal(L.statusGroup("FAILED"), "failed");
});

test("search finds by address, note, reference and amount in the ways people type them", () => {
  const p = P({ to: "Gym@gymco", note: "March fees", txnId: "abc123", amount: 25050 });
  for (const q of ["gym", "GYMCO", "march", "abc12", "250.50", "₹250.50", "250", "  250.5 "]) assert.ok(L.matches(p, q), q);
  for (const q of ["bob", "251", "xyz", "₹999"]) assert.ok(!L.matches(p, q), q);
  assert.ok(L.matches(p, ""));
  assert.ok(L.matches(P({ amount: 25000 }), "250"), "a whole-rupee amount is found by its whole number");
});

test("filters combine and counts match what is listed", () => {
  const ps = [P({ state: "SUCCESS", to: "a@x" }), P({ state: "DEEMED", to: "b@x" }), P({ state: "DECLINED", to: "c@x" }), P({ state: "REVERSED", to: "d@x" }), P({ state: "UNKNOWN", to: "e@x" })];
  assert.deepEqual(L.counts(ps), { all: 5, paid: 1, pending: 2, failed: 1, refunded: 1 });
  assert.equal(L.filterPayments(ps, { status: "pending" }).length, 2);
  assert.equal(L.filterPayments(ps, { status: "pending", q: "b@x" }).length, 1);
  assert.equal(L.filterPayments(ps, {}).length, 5);
  assert.equal(L.filterPayments(ps, { q: "nobody" }).length, 0);
});

test("remembering a payee keeps six, newest first, without duplicates", () => {
  let s = [];
  for (const v of ["a@x", "b@x", "c@x", "d@x", "e@x", "f@x", "g@x"]) s = L.rememberPayee(s, v);
  assert.deepEqual(s, ["g@x", "f@x", "e@x", "d@x", "c@x", "b@x"]);
  assert.deepEqual(L.rememberPayee(s, "C@X").slice(0, 2), ["C@X", "g@x"], "a repeat moves to the front and is not duplicated");
  assert.equal(L.rememberPayee(s, "C@X").filter(v => v.toLowerCase() === "c@x").length, 1);
  assert.deepEqual(L.rememberPayee(["a@x"], "not-an-address"), ["a@x"], "a value with no @ is not a payee");
});

test("recent payees are the signed-in user's, newest first, never themselves, never a failed attempt", () => {
  const ps = [
    P({ to: "old@x", createdAt: "2026-10-27T09:00:00Z" }),
    P({ to: "new@x", createdAt: "2026-10-28T09:00:00Z" }),
    P({ to: "typo@x", state: "DECLINED", createdAt: "2026-10-28T10:00:00Z" }),
    P({ from: "bob@beta", to: "someoneelse@x" }),
    P({ to: "alice@alpha" }),
  ];
  assert.deepEqual(L.recentPayees(ps, "alice@alpha", ["kept@x", "NEW@x"]), ["new@x", "old@x", "kept@x"]);
});

test("a receipt says what is known and does not overclaim", () => {
  const rows = r => Object.fromEntries(L.receiptRows(r, t => "at " + t));
  assert.equal(rows(P({ state: "SUCCESS" })).Status, "Paid");
  assert.equal(rows(P({ state: "SUCCESS" })).Amount, "₹250.50");
  const pend = rows(P({ state: "DEEMED" }));
  assert.equal(pend.Status, "Not confirmed yet");
  assert.match(pend["What to do"], /Do not pay again/);
  assert.equal(rows(P({ state: "DECLINED", message: "Wrong PIN" })).Why, "Wrong PIN");
  assert.equal(rows(P({ state: "REVERSED" })).Status, "Returned to you");
  assert.equal(rows(P({ note: "lunch" })).Note, "lunch");
  assert.equal(rows(P({})).Note, undefined);
});

test("the passbook filters by date and exports a safe CSV", () => {
  const ps = [
    { from: "alice@alpha", to: "bob@beta", amount: 2500, state: "SUCCESS", createdAt: "2026-10-05T10:00:00", txnId: "t1", note: "=HYPERLINK(\"x\")" },
    { from: "carol@gamma", to: "alice@alpha", amount: 1000, state: "SUCCESS", createdAt: "2026-10-20T10:00:00", txnId: "t2" },
  ];
  assert.equal(L.filterPayments(ps, { since: "2026-10-10" }).length, 1);
  assert.equal(L.filterPayments(ps, { until: "2026-10-05" }).length, 1);
  assert.equal(L.filterPayments(ps, { since: "2026-10-01", until: "2026-10-31" }).length, 2);
  const csv = L.passbookCSV(ps, "alice@alpha");
  assert.match(csv, /"sent","bob@beta","-25.00"/);
  assert.match(csv, /"received","carol@gamma","10.00"/);
  assert.match(csv, /"'=HYPERLINK\(""x""\)"/);
  assert.doesNotMatch(csv, /,"=HYPERLINK/);
});

test("insights group settled payments by kind and month", () => {
  const now = new Date(2026, 9, 31);
  const ps = [
    { from: "a@x", to: "sunrise-power@beta", amount: 1000, state: "SUCCESS", createdAt: new Date(2026, 9, 3).toISOString() },
    { from: "a@x", to: "bob@beta", amount: 500, state: "SUCCESS", createdAt: new Date(2026, 8, 3).toISOString() },
    { from: "a@x", to: "bob@beta", amount: 9999, state: "FAILED", createdAt: new Date(2026, 9, 3).toISOString() },
    { from: "z@x", to: "bob@beta", amount: 7777, state: "SUCCESS", createdAt: new Date(2026, 9, 3).toISOString() },
  ];
  const r = L.insights(ps, "a@x", { "sunrise-power@beta": "Electricity" }, 3, now);
  assert.deepEqual(r.byCategory, [["Electricity", 1000], ["People and shops", 500]]);
  assert.deepEqual(r.byMonth, [["2026-08", 0], ["2026-09", 500], ["2026-10", 1000]]);
});

test("a bill reminder is due near its day until that biller is paid this month", () => {
  const rs = [{ biller: "sunrise-power@beta", day: 20 }, { biller: "metro-water@beta", day: 28 }];
  const now = new Date(2026, 9, 18);
  assert.deepEqual(L.dueReminders(rs, [], "a@x", now).map(r => r.biller), ["sunrise-power@beta"]);
  const paid = [{ from: "a@x", to: "sunrise-power@beta", state: "SUCCESS", amount: 1, createdAt: new Date(2026, 9, 2).toISOString() }];
  assert.equal(L.dueReminders(rs, paid, "a@x", now).length, 0);
  const lastMonth = [{ from: "a@x", to: "sunrise-power@beta", state: "SUCCESS", amount: 1, createdAt: new Date(2026, 8, 25).toISOString() }];
  assert.equal(L.dueReminders(rs, lastMonth, "a@x", now).length, 1);
});
