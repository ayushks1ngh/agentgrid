// Pure helpers for the payer page: searching and filtering payments, recent payees, and the rows of a
// receipt. They touch no DOM, so they can be tested with node (psp/app/jstest) and used by the page.
(function (root) {
  "use strict";

  const rupees = minor => '₹' + (minor / 100).toLocaleString('en-IN', { minimumFractionDigits: 2, maximumFractionDigits: 2 });

  // The four groups a customer thinks in. Anything the switch has not settled is "pending": never "failed".
  function statusGroup(state) {
    switch (state) {
      case 'SUCCESS': return 'paid';
      case 'REVERSED': return 'refunded';
      case 'DECLINED': case 'FAILED': return 'failed';
      default: return 'pending';
    }
  }

  // matches reports whether a payment fits a typed search: any part of an address, the note, the
  // reference, or the amount ("250", "250.50" and "₹250.50" all find ₹250.50).
  function matches(p, q) {
    q = String(q || '').trim().toLowerCase().replace(/^₹/, '');
    if (!q) return true;
    const amount = (p.amount / 100).toFixed(2);
    const hay = [p.from, p.to, p.note, p.txnId, amount, amount.replace(/\.00$/, '')].join('\n').toLowerCase();
    return hay.includes(q);
  }

  // since and until are YYYY-MM-DD (inclusive) in the browser's time; empty means no bound.
  function filterPayments(list, { q = '', status = 'all', since = '', until = '' } = {}) {
    const day = p => { const d = new Date(p.createdAt); return isNaN(d) ? '' : d.getFullYear() + '-' + String(d.getMonth() + 1).padStart(2, '0') + '-' + String(d.getDate()).padStart(2, '0'); };
    return list.filter(p => (status === 'all' || statusGroup(p.state) === status) && matches(p, q) &&
      (!since || day(p) >= since) && (!until || day(p) <= until));
  }

  // csvCell keeps a spreadsheet from running a cell as a formula, and quotes it.
  function csvCell(v) {
    let s = String(v ?? '');
    if (/^[=+\-@\t\r]/.test(s) && !/^-?\d+(\.\d+)?$/.test(s)) s = "'" + s; // a plain number is safe and stays a number
    return '"' + s.replace(/"/g, '""') + '"';
  }

  // passbookCSV is the shown payments as a CSV a spreadsheet opens.
  function passbookCSV(list, me) {
    const rows = [['Date', 'Direction', 'Other party', 'Amount (Rs)', 'Status', 'Note', 'Reference']];
    for (const p of list) {
      const out = p.from === me;
      rows.push([p.createdAt, out ? 'sent' : 'received', out ? p.to : p.from, ((out ? -1 : 1) * p.amount / 100).toFixed(2), statusGroup(p.state), p.note || '', p.txnId]);
    }
    return rows.map(r => r.map(csvCell).join(',')).join('\r\n') + '\r\n';
  }

  function counts(list) {
    const c = { all: list.length, paid: 0, pending: 0, failed: 0, refunded: 0 };
    for (const p of list) c[statusGroup(p.state)]++;
    return c;
  }

  const MAX_PAYEES = 6;

  // rememberPayee puts a payee first in a stored list of recent payees, once, case-insensitively.
  function rememberPayee(stored, vpa) {
    vpa = String(vpa || '').trim();
    if (!vpa.includes('@')) return stored.slice(0, MAX_PAYEES);
    const rest = stored.filter(v => v.toLowerCase() !== vpa.toLowerCase());
    return [vpa, ...rest].slice(0, MAX_PAYEES);
  }

  // recentPayees are the people the signed-in user paid, newest first: from this session's payments
  // (only ones that were not declined or failed: a mistyped address is not a payee) then from what the
  // browser remembered.
  function recentPayees(payments, from, stored) {
    const seen = new Set(), out = [];
    const add = v => { const k = String(v).toLowerCase(); if (v && !seen.has(k) && k !== String(from).toLowerCase()) { seen.add(k); out.push(v); } };
    const mine = payments.filter(p => p.from === from && statusGroup(p.state) !== 'failed')
      .sort((a, b) => String(b.createdAt).localeCompare(String(a.createdAt)));
    for (const p of mine) add(p.to);
    for (const v of stored || []) add(v);
    return out.slice(0, MAX_PAYEES);
  }

  // receiptRows is what a receipt shows, as [label, value] pairs. A payment that is not settled says so
  // and says not to pay again; a receipt never claims more than the switch has said.
  function receiptRows(p, when) {
    const g = statusGroup(p.state);
    const status = { paid: 'Paid', refunded: 'Returned to you', failed: 'Did not go through', pending: 'Not confirmed yet' }[g];
    const rows = [
      ['Amount', rupees(p.amount)],
      ['From', p.from],
      ['To', p.to],
      ['Status', status],
    ];
    if (p.note) rows.push(['Note', p.note]);
    rows.push(['Reference', p.txnId], ['Started', when ? when(p.createdAt) : String(p.createdAt)]);
    if (g === 'pending') rows.push(['What to do', 'Do not pay again. Check the status in a moment; the banks are still confirming.']);
    else if (g === 'failed' && p.message) rows.push(['Why', p.message]);
    return rows;
  }

  // insights groups the payer's settled payments by kind (each biller's category, else
  // "People and shops") and by month, newest month last, for the last `months` months.
  function insights(list, me, billerCategory, months = 6, now = new Date()) {
    const byCategory = new Map(), byMonth = new Map();
    const key = d => d.getFullYear() + '-' + String(d.getMonth() + 1).padStart(2, '0');
    for (let i = months - 1; i >= 0; i--) byMonth.set(key(new Date(now.getFullYear(), now.getMonth() - i, 1)), 0);
    for (const p of list) {
      if (p.from !== me || p.state !== 'SUCCESS') continue;
      const cat = billerCategory[String(p.to).toLowerCase()] || 'People and shops';
      byCategory.set(cat, (byCategory.get(cat) || 0) + p.amount);
      const k = key(new Date(p.createdAt));
      if (byMonth.has(k)) byMonth.set(k, byMonth.get(k) + p.amount);
    }
    return { byCategory: [...byCategory].sort((a, b) => b[1] - a[1]), byMonth: [...byMonth] };
  }

  // dueReminders: bill reminders whose day is within `ahead` days (or past this month) and not yet
  // paid to that biller this month.
  function dueReminders(reminders, payments, me, now = new Date(), ahead = 3) {
    const month = now.getFullYear() * 12 + now.getMonth();
    return reminders.filter(r => {
      const paid = payments.some(p => p.from === me && p.state === 'SUCCESS' && String(p.to).toLowerCase() === r.biller.toLowerCase() &&
        (d => d.getFullYear() * 12 + d.getMonth())(new Date(p.createdAt)) === month);
      return !paid && r.day - now.getDate() <= ahead;
    }).map(r => ({ ...r, inDays: r.day - now.getDate() }));
  }

  const api = { rupees, statusGroup, matches, filterPayments, counts, rememberPayee, recentPayees, receiptRows, passbookCSV, csvCell, insights, dueReminders };
  if (typeof module !== 'undefined' && module.exports) module.exports = api;
  else root.PayerLib = api;
})(typeof window !== 'undefined' ? window : globalThis);
