"use strict";
const $ = (id) => document.getElementById(id);
const store = { get: (k) => { try { return sessionStorage.getItem(k) || ""; } catch { return ""; } },
                set: (k, v) => { try { sessionStorage.setItem(k, v); } catch {} } };
$("token").value = store.get("token"); $("who").value = store.get("who");

function el(tag, attrs, ...kids) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (k === "onclick") e.onclick = v; else if (k === "class") e.className = v; else e.setAttribute(k, v);
  }
  for (const k of kids.flat()) e.append(k instanceof Node ? k : document.createTextNode(k ?? ""));
  return e;
}
async function api(method, path, body) {
  const r = await fetch(path, { method, headers: { Authorization: "Bearer " + $("token").value, "X-Admin-User": $("who").value,
    "Content-Type": "application/json" }, body: body ? JSON.stringify(body) : undefined });
  const j = await r.json().catch(() => ({}));
  if (!r.ok) throw new Error(j.error || r.statusText);
  return j;
}
const money = (m) => (m / 100).toLocaleString(undefined, { minimumFractionDigits: 2 });
const when = (t) => (t && !t.startsWith("0001") ? new Date(t).toLocaleString() : "");
function table(cols, rows) {
  return el("div", { class: "tbl" }, el("table", {},
    el("thead", {}, el("tr", {}, cols.map((c) => el("th", {}, c[0])))),
    el("tbody", {}, rows.length ? rows.map((r) => el("tr", {}, cols.map((c) => { const v = c[1](r);
      return v instanceof Node ? el("td", {}, v) : el("td", c[2] ? { class: "num" } : {}, v); })))
      : el("tr", {}, el("td", { class: "mut", colspan: cols.length }, "nothing here")))));
}
function say(text, bad) { const m = $("msg"); m.textContent = text; m.className = bad ? "err" : "ok"; }
async function act(fn, done) { try { await fn(); say("done"); done(); } catch (e) { say(e.message, true); } }

const tabs = {
  async Overview() {
    const o = await api("GET", "/api/overview");
    const card = (k, v) => el("div", { class: "card" }, el("b", {}, String(v)), k);
    return [el("div", { class: "cards" }, card("transactions", o.txns), card("open exceptions", o.openExceptions),
      card("closed cycles", o.closedCycles), card("notify pending", o.notifyPending), card("notify dead", o.notifyDead)),
      el("h3", {}, "Transactions by state"), table([["State", (r) => r[0]], ["Count", (r) => r[1], 1]], Object.entries(o.txnsByState)),
      el("h3", {}, "Disputes by status"), table([["Status", (r) => r[0]], ["Count", (r) => r[1], 1]], Object.entries(o.disputesByStatus))];
  },
  async Transactions() {
    const state = el("input", { placeholder: "state, e.g. DEEMED", size: 18 });
    const agentsOnly = el("input", { type: "checkbox", id: "tx-agents", style: "width:16px;height:16px;min-height:0;padding:0;margin:0 6px 0 0;vertical-align:-2px" });
    const box = el("div"); const load = async () => { box.replaceChildren(table([
      ["Txn", (r) => el("button", { class: "link", onclick: () => act(() => detail(r.TxnID), () => {}) }, r.TxnID)], ["State", (r) => r.State], ["Amount", (r) => money(r.Amount), 1], ["From", (r) => r.Remitter],
      ["To", (r) => r.Beneficiary], ["PSP", (r) => r.PSP], ["Agent", (r) => r.Agent ? el("code", { title: "Paid from this AI agent's reserve at the payer's bank" }, r.Agent) : ""], ["Updated", (r) => when(r.UpdatedAt)]],
      await api("GET", "/api/txns?state=" + encodeURIComponent(state.value) + (agentsOnly.checked ? "&agent=only" : ""))));
    };
    // The step history of one payment: what the switch did, in order.
    const pane = el("div");
    const detail = async (id) => {
      const [t, steps] = await Promise.all([api("GET", "/api/txns/" + encodeURIComponent(id)), api("GET", "/api/txns/" + encodeURIComponent(id) + "/steps")]);
      pane.replaceChildren(el("h3", {}, "Payment ", el("code", {}, id)),
        el("p", { class: "mut" }, `${t.State} · ${money(t.Amount)} · ${t.Remitter} → ${t.Beneficiary} · ${t.PSP}` + (t.Agent ? ` · asked for by AI agent ${t.Agent}, from its reserve; the payer's bank checked it` : "")),
        table([["#", (r) => r.Seq, 1], ["When", (r) => when(r.At)], ["From", (r) => r.From], ["To", (r) => r.To], ["Because", (r) => r.Trigger], ["Code", (r) => r.Code]], steps),
        el("button", { onclick: () => pane.replaceChildren() }, "close"));
      pane.scrollIntoView({ block: "nearest" });
    };
    await load();
    return [el("div", { class: "row" }, state, el("label", { for: "tx-agents", style: "display:flex;align-items:center" }, agentsOnly, " AI agent payments only"), el("button", { onclick: () => act(load, () => {}) }, "Filter")), box, pane];
  },
  async Exceptions() {
    const box = el("div"); const load = async () => box.replaceChildren(table([
      ["Kind", (r) => r.Kind], ["Txn", (r) => el("code", {}, r.TxnID)], ["Bank", (r) => r.Bank], ["Amount", (r) => money(r.Amount), 1],
      ["Action", (r) => r.Action], ["Status", (r) => r.Status], ["Detail", (r) => r.Detail], ["Opened", (r) => when(r.OpenedAt)]],
      await api("GET", "/api/exceptions"))); await load();
    const run = (path, label) => el("button", { onclick: () => act(async () => { const r = await api("POST", path); say(JSON.stringify(r)); await load(); }, () => {}) }, label);
    return [el("div", { class: "row" }, run("/api/reconcile", "Run reconciliation (last 24h)"), run("/api/exceptions/auto-resolve", "Auto-resolve")), box];
  },
  async Disputes() {
    const box = el("div"); const reload = () => show("Disputes");
    const rows = await api("GET", "/api/disputes");
    const txn = el("input", { placeholder: "txn id", size: 34 });
    const reason = el("select", {}, ["PAYER_DEBITED_NOT_CREDITED", "WRONG_AMOUNT", "DUPLICATE_CHARGE", "UNAUTHORISED", "OTHER"].map((x) => el("option", {}, x)));
    const post = (id, what, body) => el("button", { onclick: () => act(() => api("POST", `/api/disputes/${id}/${what}`, body), reload) }, what);
    box.append(table([["Dispute", (r) => el("code", {}, r.ID)], ["Txn", (r) => el("code", {}, r.TxnID)], ["Reason", (r) => r.Reason],
      ["Amount", (r) => money(r.Amount), 1], ["Status", (r) => r.Status + (r.Escalated ? " (escalated)" : "")],
      ["Triage", (r) => r.Recommendation ? `${r.Recommendation.Outcome} ${r.Recommendation.Remedy}: ${r.Recommendation.Reason}` : ""],
      ["History", (r) => r.History.map((h) => `${h.By}: ${h.What}`).join(" | ")],
      ["Do", (r) => el("div", { class: "row" },
        r.Status === "OPEN" ? post(r.ID, "triage") : "",
        r.Status === "INVESTIGATING" ? [el("button", { onclick: () => act(() => api("POST", `/api/disputes/${r.ID}/decide`, { outcome: "UPHOLD", note: "console" }), reload) }, "uphold"),
          el("button", { onclick: () => act(() => api("POST", `/api/disputes/${r.ID}/decide`, { outcome: "REJECT", note: "console" }), reload) }, "reject")] : "",
        r.Status === "UPHELD" ? post(r.ID, "confirm-refund") : "")]], rows));
    return [el("div", { class: "row" }, txn, reason, el("button", { onclick: () => act(() => api("POST", "/api/disputes", { txnId: txn.value, reason: reason.value }), reload) }, "Raise dispute")),
      el("p", { class: "mut" }, "The person who decides must differ from the person who raised it."), box];
  },
  async Autonomy() {
    const a = await api("GET", "/api/autonomy");
    const post = (path, body) => act(() => api("POST", path, body || {}), () => show("Autonomy"));
    const rep = el("textarea", { id: "au-eval", rows: 4, cols: 70, placeholder: 'Paste an evaluation report from `evalrun -register` here' });
    const g = a.gate;
    const hours = (ns) => Math.round(ns / 3.6e12) + "h";
    return [el("p", { class: "mut" }, "Most agent work is suggest-and-approve. A few narrow, low-risk kinds can earn the right to be approved by the system itself, and only on the word of two people, a record people agreed with, and an evaluation of exactly this agent configuration. It loses the right at once if anything fails, is flagged, or the configuration changes. Money-moving, restarting, risk-rule and onboarding work never qualifies."),
      el("p", { class: "mut" }, `Gate: at least ${g.MinDecided} human decisions in ${hours(g.Window)}, ${(g.MinApproval * 100).toFixed(0)}% approved (lower bound ${(g.MinWilsonLower * 100).toFixed(0)}%), no failures, an evaluation of at least ${g.MinEvalCases} cases at ${(g.MinEvalRate * 100).toFixed(0)}% that got every "propose nothing" case right, no older than ${hours(g.EvalMaxAge)}. Limits: ${a.caps.PerHour} an hour, ${a.caps.PerDay} a day; rejections only up to ${a.caps.MaxRejectAmount} minor units.`),
      table([["Capability", (r) => el("code", {}, r.Name)], ["Level", (r) => r.Level + (r.Level === "REVIEW" && r.Approvals && r.Approvals.length ? ` (promotion approved by ${r.Approvals.join(", ")})` : "")],
        ["Record", (r) => `${r.Gate.Stats.DecidedByPeople} decided, ${r.Gate.Stats.Approved} approved, ${r.Gate.Stats.Rejected} rejected, ${r.Gate.Stats.Failed} failed, ${r.Gate.Stats.Flagged} flagged`],
        ["Gate", (r) => r.Gate.Met ? "met" : r.Gate.Reasons.join("\n")],
        ["Recent", (r) => (r.Events || []).map((e) => `${when(e.At)} ${e.By} ${e.Kind}: ${e.Detail}`).join("\n")],
        ["Do", (r) => !r.Eligible ? "" : el("div", { class: "row" },
          r.Level === "REVIEW" ? el("button", { onclick: () => post(`/api/autonomy/capabilities/${encodeURIComponent(r.Name)}/promote`) }, "approve promotion") : "",
          r.Level === "AUTONOMOUS" || (r.Approvals && r.Approvals.length) ? el("button", { onclick: () => post(`/api/autonomy/capabilities/${encodeURIComponent(r.Name)}/demote`, { reason: "demoted from the console" }) }, "demote") : "")]], a.capabilities),
      el("h3", {}, "Done by the system on its own (last 7 days)"),
      table([["Proposal", (r) => el("code", {}, r.ProposalID)], ["Capability", (r) => r.Capability], ["When", (r) => when(r.At)], ["Outcome", (r) => r.Outcome + (r.Result ? ": " + r.Result : "")],
        ["Review", (r) => r.Flagged ? `FLAGGED by ${r.FlaggedBy}: ${r.FlagNote}` : el("button", { onclick: () => post(`/api/autonomy/actions/${r.ProposalID}/flag`, { note: "wrong, see the proposal" }) }, "flag as wrong (demotes)")]], a.actions),
      el("h3", {}, "Evaluation reports"),
      table([["When", (r) => when(r.At)], ["Configuration", (r) => el("code", {}, r.Fingerprint)], ["Model", (r) => r.Model], ["Registered by", (r) => r.RegisteredBy],
        ["Results", (r) => Object.entries(r.ByCapability).map(([k, v]) => `${k}: ${v.Passed}/${v.Cases}` + (v.Abstentions ? ` (${v.AbstentionsPassed}/${v.Abstentions} abstentions)` : "")).join("\n")]], a.evals),
      el("div", { class: "row" }, rep, el("button", { onclick: () => act(() => api("POST", "/api/autonomy/evals", JSON.parse($("au-eval").value)), () => show("Autonomy")) }, "Register report"))];
  },
  async Onboarding() {
    const rows = await api("GET", "/api/onboarding");
    const f = (id, ph, val) => { const e = el("input", { id, placeholder: ph, size: 22 }); if (val) e.value = val; return e; };
    const notes = el("textarea", { id: "ob-notes", rows: 4, cols: 60, placeholder: "Paste the bank's API documentation here (it is treated as untrusted text)" });
    const fx = el("input", { id: "ob-fx", size: 90, value: '{"richAccount":"acct-rich","poorAccount":"acct-poor","pinAccount":"acct-pin","payeeAccount":"acct-payee","payeeName":"Payee","unknownAccount":"acct-nobody","amount":1000,"pin":"1234","wrongPin":"0000"}' });
    const file = () => act(() => api("POST", "/api/onboarding", { bankId: $("ob-id").value, name: $("ob-name").value, sandboxUrl: $("ob-url").value,
      credentialRef: $("ob-cred").value, notes: $("ob-notes").value, fixtures: JSON.parse($("ob-fx").value) }), () => show("Onboarding"));
    const key = el("input", { id: "ob-key", size: 46, placeholder: "the bank's Ed25519 public key (base64), from the bank" });
    const decide = (id, what) => el("button", { onclick: () => act(() => api("POST", `/api/onboarding/${id}/${what}`, what === "approve" ? { publicKey: key.value } : {}), () => show("Onboarding")) }, what);
    const checks = (a) => !a.Report ? (a.SpecError || "") : a.Report.Results.filter((x) => x.Status !== "PASS").map((x) => `${x.ID}: ${x.Detail}`).join("\n") || "all checks passed";
    return [el("p", { class: "mut" }, "A new bank is onboarded in four steps: a person files the request here; an agent (or a person) writes an adapter spec from the bank's API notes; the back office runs the conformance suite against the sandbox; two different people approve a spec that passes, and a package is written for the deployment pipeline. Nothing is registered live."),
      el("div", { class: "row" }, f("ob-id", "bank id, e.g. bank-c"), f("ob-name", "bank name"), f("ob-url", "sandbox URL"), f("ob-cred", "ONBOARD_SANDBOX_…")),
      el("div", { class: "row" }, notes), el("div", { class: "row" }, fx, el("button", { onclick: file }, "File request")),
      el("h3", {}, "Requests"), el("div", { class: "row" }, key),
      table([["Request", (r) => el("code", {}, r.ID)], ["Bank", (r) => `${r.BankID} (${r.Name})`], ["Status", (r) => r.Status + (r.Status === "READY" ? ` — approved by ${(r.Approvals || []).length} of ${r.Required}` : "")],
        ["Attempts", (r) => r.Attempts.map((a, i) => `#${i + 1} ${a.By}: ${checks(a)}`).join("\n")],
        ["Package", (r) => r.PackageDir || ""],
        ["Do", (r) => ["SUBMITTED", "NEEDS_WORK", "READY"].includes(r.Status) ? el("div", { class: "row" }, r.Status === "READY" ? decide(r.ID, "approve") : "", decide(r.ID, "reject")) : ""]], rows)];
  },
  async Incidents() {
    const [rows, books] = await Promise.all([api("GET", "/api/incidents"), api("GET", "/api/runbooks").catch(() => [])]);
    // The catalogue's JSON uses lower-case names (it is a file people edit); incidents use Go's.
    const steps = (rb) => rb.steps.map((s) => s.op + (s.params ? "(" + Object.values(s.params).join(",") + ")" : "")).join(" → ");
    return [el("p", { class: "mut" }, "Incidents are opened by the monitor from measurements, not by agents. An agent may suggest one of these runbooks (see Proposals); a person approves it, and runbooks that restart something need two different people."),
      table([["Incident", (r) => el("code", {}, r.ID)], ["Kind", (r) => r.Kind + (r.Subject ? " · " + r.Subject : "")], ["Severity", (r) => r.Severity],
        ["Status", (r) => r.Status + (r.Escalated ? " (escalated to " + r.EscalatedTo + ")" : "")], ["Summary", (r) => r.Summary],
        ["Timeline", (r) => r.Timeline.map((h) => `${when(h.At)} ${h.By}: ${h.What}`).join("\n")], ["Opened", (r) => when(r.OpenedAt)]], rows),
      el("h3", {}, "Runbooks"),
      table([["Runbook", (r) => el("code", {}, r.id)], ["For", (r) => r.appliesTo.join(", ") + (r.subjects ? " (" + r.subjects.join(", ") + ")" : "")], ["Approvals", (r) => r.approvals, 1], ["Steps", steps], ["Title", (r) => r.title]], books)];
  },
  async Proposals() {
    const rows = await api("GET", "/api/proposals");
    const act2 = (id, what) => el("button", { onclick: () => act(() => api("POST", `/api/proposals/${id}/${what}`, {}), () => show("Proposals")) }, what);
    const risky = (r) => { if (r.Action !== "PUBLISH_RISK_RULES") return "";
      let ev = {}; try { ev = JSON.parse(r.Evidence); } catch {}
      return `Tested on ${ev.Replayed ?? "?"} past payments: it would newly decline ${ev.NewlyDeclined ?? "?"}, of which ${ev.NewlyDeclinedSucceeded ?? "?"} went through (${ev.Succeeded ?? "?"} did). By rule: ${JSON.stringify(ev.ByRule || {})}. Changes: ${(ev.Diff || []).map((d) => d.Kind + " " + d.ID + " (" + d.Summary + ")").join("; ")}. Version ${ev.CurrentVersion} -> ${ev.ProposedVersion}.`; };
    const what = (r) => r.Action === "PUBLISH_RISK_RULES" ? "publish risk rules" : r.Action === "ADVISE" ? "advise: " + r.Advice : r.Action === "RUN_RUNBOOK" ? "run " + r.Runbook : r.Action + (r.Remedy ? " (" + r.Remedy + ")" : "");
    return [el("p", { class: "mut" }, "Suggestions from agents. Nothing happens until a person approves; approving carries out the ordinary action as you, and fails if the dispute or exception has changed since the agent looked. The agent's words are shown as text only."),
      table([["Proposal", (r) => el("code", {}, r.ID)], ["About", (r) => `${r.Kind} ${r.SubjectID}`], ["Suggests", what],
        ["Rules-based triage", (r) => r.Rules === "NONE" ? "" : r.Rules === "AGREES" ? "agrees" : "DIFFERS: check carefully"],
        ["Agent says", (r) => r.Rationale + (r.Action === "PUBLISH_RISK_RULES" ? "\n" + risky(r) : "")], ["By", (r) => r.ProposedBy], ["Status", (r) => r.Status + (r.Status === "PENDING" && r.Required > 1 ? ` — approved by ${(r.Approvals || []).length} of ${r.Required} people${(r.Approvals || []).length ? " (" + r.Approvals.join(", ") + ")" : ""}` : r.DecidedBy ? ` (${r.DecidedBy}${r.Result ? ": " + r.Result : ""})` : "")],
        ["Expires", (r) => when(r.ExpiresAt)],
        ["Do", (r) => r.Status === "PENDING" ? el("div", { class: "row" }, act2(r.ID, "approve"), act2(r.ID, "reject")) : ""]], rows)];
  },
  async Settlement() {
    const box = el("div"); const reload = () => show("Settlement");
    const rows = await api("GET", "/api/settlement/cycles");
    box.append(table([["Cycle", (r) => r.CycleID], ["Txns", (r) => r.TxnCount, 1], ["Gross", (r) => money(r.Gross), 1],
      ["Net positions", (r) => Object.entries(r.Positions).map(([b, v]) => `${b}: ${money(v)}`).join(", ")], ["File", (r) => el("code", {}, r.FileKey)], ["Closed", (r) => when(r.ClosedAt)]], rows));
    return [el("div", { class: "row" }, el("button", { onclick: () => act(() => api("POST", "/api/settlement/close"), reload) }, "Close due cycles")), box];
  },
  async Risk() {
    const cur = await api("GET", "/api/risk/rules").catch((e) => ({ error: e.message }));
    if (cur.error) return [el("p", { class: "err" }, cur.error)];
    const result = el("div");
    const box = el("textarea", { rows: 12, cols: 80, spellcheck: "false" }); box.value = JSON.stringify(cur.raw, null, 2);
    const list = (title, rows) => rows && rows.length ? [el("h3", {}, title), table([["Txn", (r) => el("code", {}, r.txnId)], ["Amount", (r) => money(r.amount), 1],
      ["Now", (r) => r.before], ["Would be", (r) => r.after], ["Rule", (r) => r.rule]], rows)] : [];
    const run = async () => {
      let proposed; try { proposed = JSON.parse(box.value); } catch (e) { throw new Error("That is not valid JSON: " + e.message); }
      const r = await api("POST", "/api/risk/backtest", { rules: proposed });
      const skip = (label, ids) => ids && ids.length ? el("p", { class: "mut" }, `${label} not replayed (need VPAs or velocity): ${ids.join(", ")}`) : "";
      result.replaceChildren(
        el("div", { class: "cards" },
          el("div", { class: "card" }, el("b", {}, String(r.replayed)), "payments replayed"),
          el("div", { class: "card" }, el("b", {}, `${r.declinedBefore} → ${r.declinedAfter}`), "declined: in force → proposed"),
          el("div", { class: "card" }, el("b", {}, String(r.newlyDeclinedCount)), "newly declined"),
          el("div", { class: "card" }, el("b", {}, String(r.newlyAllowedCount)), "newly allowed")),
        skip("In force:", r.skippedCurrent), skip("Proposed:", r.skippedProposed), el("p", { class: "mut" }, r.note),
        ...list("Newly declined", r.newlyDeclined), ...list("Newly allowed", r.newlyAllowed), ...list("Declined with a different outcome", r.outcomeChanged));
    };
    return [el("h3", {}, `Rules in force: version ${cur.version}`),
      table([["Rule", (r) => el("code", {}, r.id)], ["Declines with", (r) => r.decline], ["When", (r) => JSON.stringify(r.match)], ["Why", (r) => r.description || ""]], cur.rules),
      el("h3", {}, "Try a change (nothing is applied)"),
      el("p", { class: "mut" }, "Edit the rules below and test them against the payments this console has seen. Raise the version number. To put new rules live, replace the rules file; the switch reloads it."),
      box, el("div", { class: "row" }, el("button", { onclick: () => act(run, () => {}) }, "Backtest")), result];
  },
  async Shops() {
    const g = await api("GET", "/api/gateway");
    if (!g.psps.length) return [el("p", { class: "mut" }, "No PSP is configured.")];
    const out = [el("div", { class: "row" }, el("button", { onclick: () => act(async () => {
      const s = await api("POST", "/api/shops/reconcile");
      say(`Looked at ${s.Orders} orders: ${s.Raised} to look at, ${s.Cleared} cleared` + (s.Unreadable && s.Unreadable.length ? `; could not read ${s.Unreadable.join(", ")}` : "") + ". Differences are on the Exceptions tab.");
    }, () => {}) }, "Check orders against the switch and settlement"),
      el("span", { class: "mut" }, "Raises exceptions for payments the PSP, the switch and settlement disagree about. It moves no money."))];
    for (const p of g.psps) {
      out.push(el("h3", {}, `PSP ${p.psp}`));
      if (p.error) { out.push(el("p", { class: "err" }, p.error)); continue; }
      const s = p.summary, t = s.orderTotals || {};
      out.push(el("div", { class: "cards" },
        ...["PAID", "PROCESSING", "CREATED", "FAILED", "EXPIRED", "REVERSED"].map((k) => el("div", { class: "card" }, el("b", {}, String(t[k] || 0)), k.toLowerCase()))),
        table([["Shop", (m) => m.name], ["Paid, 24h", (m) => money(m.paidLast24hPaise), 1], ["Orders, 24h", (m) => m.ordersLast24h, 1], ["Refunded", (m) => money(m.refundedPaise), 1],
          ["Webhooks pending", (m) => m.webhooks.PENDING || 0, 1], ["Abandoned", (m) => m.webhooks.ABANDONED ? el("b", { class: "err" }, String(m.webhooks.ABANDONED)) : "0", 1],
          ["Oldest pending", (m) => m.oldestPendingWebhookSeconds ? `${Math.round(m.oldestPendingWebhookSeconds / 60)} min` : ""], ["Links", (m) => m.activeLinks, 1]], s.merchants),
        el("h3", {}, "Latest orders"),
        table([["When", (o) => when(o.createdAt)], ["Shop", (o) => o.merchant], ["Order", (o) => el("code", {}, o.orderRef)], ["Amount", (o) => money(o.amountPaise), 1], ["Status", (o) => o.status], ["Payer", (o) => o.payer || ""]], s.recentOrders || []),
        el("h3", {}, "Console sign-ins"),
        s.signIns && s.signIns.length ? table([["When", (e) => when(e.at)], ["Account", (e) => e.email], ["Step", (e) => e.kind.replace(/_/g, " ")], ["Factor", (e) => e.factor || ""],
          ["Result", (e) => e.ok ? "ok" : el("b", { class: "err" }, "refused")], ["From", (e) => e.addr || ""], ["Browser", (e) => e.agent || ""]], s.signIns)
          : el("p", { class: "mut" }, "No sign-in activity yet."));
    }
    // Shops asking to go live (ADR-101): approve, send back with a note, or refuse with a reason.
    try {
      const acts = await api("GET", "/api/activations");
      const rows = [];
      for (const p of acts.psps) for (const a of p.activations || []) rows.push({ psp: p.psp, ...a });
      out.push(el("h3", {}, "Shops asking to go live"));
      if (!rows.length) out.push(el("p", { class: "mut" }, "No requests."));
      else {
        let said = "";
        const decide = (r, decision) => act(async () => {
          said = "";
          let note = "";
          if (decision !== "approve") {
            note = prompt(decision === "changes" ? "What should the shop change? They will see this." : "Why is it refused? The shop will see this.") || "";
            if (!note.trim()) return;
          } else if (!confirm(`Approve ${r.legalName} (${r.shopId})? It leaves the sandbox: live keys and live mode open.`)) return;
          await api("POST", `/api/activations/${encodeURIComponent(r.psp)}/${encodeURIComponent(r.shopId)}/decide`, { decision, note });
          said = `${r.legalName}: ${decision === "approve" ? "approved" : decision === "changes" ? "sent back for changes" : "refused"}.`;
        }, async () => { if (said) { await show("Shops"); say(said); } });
        out.push(table([["Sent", (r) => when(r.submittedAt || r.updated)], ["Shop", (r) => el("code", {}, r.shopId)], ["Business", (r) => `${r.legalName} · ${r.businessType.replace(/_/g, " ")}`],
          ["PAN / GSTIN", (r) => r.pan + (r.gstin ? " / " + r.gstin : "")], ["Address", (r) => `${r.address}, ${r.city}, ${r.stateName} ${r.pinCode}`], ["Sells", (r) => r.sells],
          ["Settles to", (r) => `${r.accountHolder} · ${r.accountNumber} · ${r.ifsc}`], ["By", (r) => r.submittedBy || ""], ["State", (r) => r.state.replace(/_/g, " ") + (r.note ? ` (${r.note})` : "")],
          ["", (r) => r.state === "submitted" ? el("div", { class: "row" },
            el("button", { onclick: () => decide(r, "approve") }, "Approve"),
            el("button", { onclick: () => decide(r, "changes") }, "Ask for changes"),
            el("button", { onclick: () => decide(r, "reject") }, "Refuse")) : ""]], rows));
        out.push(el("p", { class: "mut" }, "Check the PAN and GSTIN, that the account holder matches the business, and that what it sells is allowed. Account numbers are masked but for the last four digits."));
      }
    } catch (e) { out.push(el("p", { class: "err" }, "The requests to go live could not be read: " + e.message)); }
    return [...out, el("p", { class: "mut" }, "Payers are masked; keys, PINs, codes, passwords and phone numbers are never sent here. Shops manage their own orders and refunds on their console.")];
  },
  async Notifications() {
    return [el("h3", {}, "Dead-lettered notifications"), table([["PSP", (r) => r.PSP], ["Txn", (r) => el("code", {}, r.TxnID)], ["Attempts", (r) => r.Attempts, 1], ["Last error", (r) => r.LastErr]],
      await api("GET", "/api/notify/dead"))];
  },
};
let current = "Overview";
async function show(name) {
  current = name;
  $("tabs").replaceChildren(...Object.keys(tabs).map((t) => el("button", { class: t === name ? "on" : "", onclick: () => show(t) }, t)));
  // Nobody has given a token yet: a fresh page is not an error, so do not ask the server and show its refusal.
  if (!$("token").value) { $("view").replaceChildren(el("p", { class: "mut" }, "Enter the admin token and your name, then Connect.")); return; }
  try { $("view").replaceChildren(...[await tabs[name]()].flat()); } catch (e) { $("view").replaceChildren(el("p", { class: "err" }, e.message)); }
}
async function whoami() {
  try {
    const m = await api("GET", "/api/me");
    // With per-person credentials the name comes from the credential, not from this box.
    if (m.proved) { $("who").value = m.user; $("who").disabled = true; } else { $("who").disabled = false; }
  } catch { $("who").disabled = false; }
}
$("go").onclick = async () => { store.set("token", $("token").value); store.set("who", $("who").value); say(""); await whoami(); show(current); };
show(current);
