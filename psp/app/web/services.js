"use strict";
const $ = id => document.getElementById(id);
function el(tag, cls, text) {
  const e = document.createElement(tag);
  if (cls) e.className = cls;
  if (text !== undefined) e.textContent = text;
  return e;
}
const rupees = minor => '₹' + (minor / 100).toLocaleString('en-IN', { minimumFractionDigits: 2, maximumFractionDigits: 2 });
async function api(path, opts) {
  const r = await fetch(path, opts);
  let body = null;
  try { body = await r.json(); } catch (e) { /* not JSON */ }
  if (!r.ok) throw new Error((body && body.error) || ('Request failed (' + r.status + ')'));
  return body;
}
const post = (path, data) => api(path, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(data || {}) });
// A payment from an address locked to a phone (ADR-058) asks the phone first.
const payPost = async (path, data) => {
  const proof = window.OpenUPIDevice ? await OpenUPIDevice.proofFor(data.from) : '';
  return api(path, { method: 'POST', headers: { 'Content-Type': 'application/json', ...(proof ? { 'X-Device-Proof': proof } : {}) }, body: JSON.stringify(data) });
};
const badgeFor = s => ({ SUCCESS: 'b-ok', PAID: 'b-ok', DECLINED: 'b-bad', FAILED: 'b-bad', REVERSED: 'b-info', CANCELLED: 'b-info', SCHEDULED: 'b-info' }[s] || 'b-wait');
const wordFor = s => ({ SUCCESS: 'Paid', DECLINED: 'Declined', FAILED: 'Failed', REVERSED: 'Refunded', DEEMED: 'Pending', UNKNOWN: 'No answer', SENDING: 'Sending' }[s] || s.charAt(0) + s.slice(1).toLowerCase());
const user = () => $('payas-user').value;

let CAT = {}, BILLERS = [], REFRESH_REWARDS = () => {};

// ---- the payment result, in words; pending is shown as pending
function showResult(box, p, biller) {
  box.textContent = '';
  const note = el('div', 'note');
  const row = el('div', 'row');
  row.append(el('strong', '', rupees(p.amount) + ' to ' + biller));
  const badge = el('span', 'badge ' + badgeFor(p.state), wordFor(p.state));
  row.append(badge);
  note.append(row);
  const msg = el('div', p.state === 'DECLINED' || p.state === 'FAILED' ? 'err' : '', p.message || '');
  note.append(msg);
  if (p.state === 'SUCCESS') note.append(el('p', 'fine', 'Demo biller: no real bill was settled.'));
  note.append(el('div', 'meta', p.txnId));
  if (['DEEMED', 'UNKNOWN', 'SENDING'].includes(p.state)) {
    const act = el('div', 'actions');
    const check = el('button', '', 'Check status');
    check.type = 'button';
    check.onclick = async () => {
      try { showResult(box, await post('/api/payments/' + p.txnId + '/refresh'), biller); REFRESH_REWARDS(); }
      catch (e) { msg.textContent = e.message; msg.className = 'err'; }
    };
    act.append(check);
    if (p.state === 'UNKNOWN') {
      const retry = el('button', '', 'Retry (same payment)');
      retry.type = 'button';
      retry.onclick = async () => {
        try { showResult(box, await post('/api/payments/' + p.txnId + '/retry'), biller); REFRESH_REWARDS(); }
        catch (e) { msg.textContent = e.message; msg.className = 'err'; }
      };
      act.append(retry);
    }
    note.append(act);
  }
  box.append(note);
}

// ---- one form for every kind of service, built from the catalogue
function mountService(bodyId, catIds) {
  const body = $(bodyId);
  let cat = catIds[0], plan = '', pollTimer = 0;
  const seg = el('div', 'seg');
  seg.setAttribute('role', 'group');
  const holder = el('div');
  if (catIds.length > 1) {
    body.append(seg);
  }
  body.append(holder);

  function draw() {
    seg.textContent = '';
    for (const id of catIds) {
      const b = el('button', '', CAT[id].name);
      b.type = 'button';
      b.setAttribute('aria-pressed', String(id === cat));
      b.onclick = () => { cat = id; plan = ''; clearInterval(pollTimer); draw(); };
      seg.append(b);
    }
    const c = CAT[cat];
    const billers = BILLERS.filter(b => b.category === cat);
    holder.textContent = '';
    const form = el('form');
    form.autocomplete = 'off';
    const lb = el('label', '', 'Biller ');
    const sel = el('select');
    for (const b of billers) sel.append(Object.assign(el('option', '', b.name + ' (demo biller)'), { value: b.id }));
    lb.append(sel);
    const li = el('label', '', c.idLabel);
    const idIn = el('input');
    idIn.placeholder = c.idHint;
    idIn.maxLength = 24;
    idIn.required = true;
    idIn.autocomplete = 'off';
    li.append(idIn);
    form.append(lb, li);

    const billbox = el('div', 'billbox');
    billbox.setAttribute('role', 'status');
    const amountIn = el('input');
    amountIn.inputMode = 'decimal';
    amountIn.maxLength = 12;
    let fetchBtn = null;
    if (c.kind === 'bill') {
      fetchBtn = el('button', '', 'Fetch bill');
      fetchBtn.type = 'button';
      fetchBtn.onclick = async () => {
        billbox.textContent = '';
        try {
          const bill = await api('/api/services/bill?biller=' + encodeURIComponent(sel.value) + '&identifier=' + encodeURIComponent(idIn.value));
          billbox.append(el('div', 'row'));
          const r = billbox.firstChild;
          r.append(el('strong', '', bill.customer + ' · ' + bill.biller), el('span', 'badge b-info', 'Simulated'));
          billbox.append(el('div', 'amount', rupees(bill.amount) + ' due'), el('div', 'who', 'Due on day ' + bill.dueDay + ' of the month. ' + bill.note));
          amountIn.placeholder = (bill.amount / 100).toFixed(2);
        } catch (e) { billbox.append(el('div', 'err', e.message)); }
      };
      const lf = el('label', 'wide', 'Bill');
      lf.append(fetchBtn);
      form.append(lf, billbox);
      const la = el('label', '', 'Amount (₹), blank pays all of it');
      la.append(amountIn);
      form.append(la);
    } else if (c.kind === 'plan') {
      const plans = el('div', 'plans');
      const chosen = () => (billerByID(sel.value).plans || []);
      const drawPlans = () => {
        plans.textContent = '';
        for (const p of chosen()) {
          const b = el('button');
          b.type = 'button';
          b.append(el('span', '', p.name + ' · ' + p.validity), el('strong', '', rupees(p.amount)));
          b.setAttribute('aria-pressed', String(p.id === plan));
          b.onclick = () => { plan = p.id; drawPlans(); };
          plans.append(b);
        }
      };
      sel.onchange = drawPlans;
      drawPlans();
      form.append(plans);
    } else {
      const la = el('label', '', 'Top-up amount (₹)');
      amountIn.placeholder = 'between ' + rupees($('payas').dataset.min / 1) + ' and ' + rupees($('payas').dataset.max / 1);
      amountIn.required = true;
      la.append(amountIn);
      form.append(la);
    }

    const lp = el('label', '', 'PIN ');
    const pin = el('input');
    pin.type = 'password';
    pin.inputMode = 'numeric';
    pin.placeholder = 'demo PIN is 1234';
    pin.required = true;
    pin.autocomplete = 'off';
    lp.append(pin);
    const go = el('button', 'primary', c.kind === 'plan' ? 'Recharge' : (c.kind === 'topup' ? 'Add money' : 'Pay'));
    go.type = 'submit';
    const result = el('div', 'result');
    result.setAttribute('role', 'status');
    result.setAttribute('aria-live', 'polite');
    form.append(lp, go, result);
    form.onsubmit = async ev => {
      ev.preventDefault();
      if (c.kind === 'plan' && !plan) { result.textContent = ''; result.append(el('div', 'err', 'Choose a plan first.')); return; }
      go.disabled = true;
      result.textContent = '';
      try {
        const p = await payPost('/api/services/pay', { from: user(), pin: pin.value, billerId: sel.value, identifier: idIn.value, planId: plan, amount: amountIn.value });
        showResult(result, p, billerByID(sel.value).name);
        REFRESH_REWARDS();
      } catch (e) {
        result.append(el('div', 'err', e.message));
      } finally {
        pin.value = '';
        go.disabled = false;
      }
    };
    holder.append(form);
  }
  draw();
  return draw;
}
const billerByID = id => BILLERS.find(b => b.id === id);

// ---- scheduled payments
let schedSig = '';
async function loadScheduled() {
  const list = await api('/api/services/scheduled?user=' + encodeURIComponent(user()));
  const sig = JSON.stringify(list);
  if (sig === schedSig) return;
  schedSig = sig;
  const ul = $('slist');
  ul.textContent = '';
  if (!list.length) { ul.append(Object.assign(el('li', 'empty'), { textContent: 'Nothing scheduled.' })); return; }
  for (const s of list) {
    const li = el('li');
    const row = el('div', 'row');
    row.append(el('span', 'amount', rupees(s.amount)), el('span', 'badge ' + badgeFor(s.state), wordFor(s.state)));
    li.append(row, el('div', 'who', 'To ' + s.to + ' on ' + new Date(s.dueAt).toLocaleString('en-IN')));
    if (s.note) li.append(el('div', 'who', s.note));
    li.append(el('div', s.state === 'FAILED' ? 'err' : '', s.message));
    const act = el('div', 'actions');
    if (s.state === 'SCHEDULED') {
      const c = el('button', '', 'Cancel');
      c.type = 'button';
      c.onclick = async () => {
        c.disabled = true;
        try { await post('/api/services/scheduled/' + s.id + '/cancel'); } catch (e) { $('smsg').textContent = e.message; $('smsg').className = 'err'; }
        schedSig = ''; loadScheduled();
      };
      act.append(c);
    }
    if (s.state === 'PENDING' && s.paymentTxnId) {
      const c = el('button', '', 'Check status');
      c.type = 'button';
      c.onclick = async () => { try { await post('/api/payments/' + s.paymentTxnId + '/refresh'); } catch (e) { /* shown on next poll */ } schedSig = ''; loadScheduled(); REFRESH_REWARDS(); };
      act.append(c);
    }
    if (act.children.length) li.append(act);
    li.append(el('div', 'meta', s.id + (s.paymentTxnId ? ' · ' + s.paymentTxnId : '')));
    ul.append(li);
  }
}

$('sform').onsubmit = async ev => {
  ev.preventDefault();
  const msg = $('smsg');
  msg.className = '';
  msg.textContent = '';
  const due = new Date($('sdue').value);
  if (isNaN(due)) { msg.className = 'err'; msg.textContent = 'Choose a date and time.'; return; }
  $('sgo').disabled = true;
  try {
    const s = await payPost('/api/services/scheduled', { from: user(), to: $('sto').value, amount: $('samount').value, pin: $('spin').value, note: $('snote').value, dueAt: due.toISOString() });
    msg.textContent = 'Scheduled: ' + rupees(s.amount) + ' to ' + s.to + ' on ' + new Date(s.dueAt).toLocaleString('en-IN') + '.';
    $('samount').value = '';
    schedSig = '';
    loadScheduled();
  } catch (e) {
    msg.className = 'err';
    msg.textContent = 'Not scheduled: ' + e.message;
  } finally {
    $('spin').value = '';
    $('sgo').disabled = false;
  }
};

// ---- rewards
let rewardSig = '';
async function loadRewards() {
  const r = await api('/api/services/rewards?user=' + encodeURIComponent(user()));
  const sig = JSON.stringify(r);
  if (sig === rewardSig) return;
  rewardSig = sig;
  $('balance').textContent = r.balance + (r.balance === 1 ? ' point' : ' points');
  $('rules').textContent = 'Earn per ₹100 paid: ' + r.rules.filter(x => x.pointsPer100 > 0).map(x => x.name + ' ' + x.pointsPer100).join(', ') + '. ' + r.note;
  const ul = $('rlist');
  ul.textContent = '';
  if (!r.history.length) { ul.append(el('li', 'empty', 'No points yet.')); return; }
  for (const e of r.history) {
    const li = el('li');
    const row = el('div', 'row');
    row.append(el('span', 'amount', '+' + e.points), el('span', 'badge b-ok', 'Earned'));
    li.append(row, el('div', 'who', e.biller + ' · ' + rupees(e.amount) + ' · ' + new Date(e.earnedAt).toLocaleString('en-IN')), el('div', 'meta', e.txnId));
    ul.append(li);
  }
}
REFRESH_REWARDS = () => { loadRewards().catch(() => {}); };

function setMinDue() {
  const d = new Date(Date.now() + 2 * 60000);
  d.setMinutes(d.getMinutes() - d.getTimezoneOffset());
  $('sdue').min = d.toISOString().slice(0, 16);
}

async function start() {
  try {
    const cfg = await api('/api/config');
    $('psp').textContent = 'Served by ' + cfg.pspId; for (const c of document.querySelectorAll('.pspchip')) c.textContent = 'PSP ' + cfg.pspId;
    for (const u of cfg.users) $('payas-user').append(Object.assign(el('option', '', u.name + ' (' + u.vpa + ')'), { value: u.vpa }));
    const cat = await api('/api/services/billers');
    for (const c of cat.categories) CAT[c.id] = c;
    BILLERS = cat.billers;
    $('payas').dataset.min = cat.topupMin;
    $('payas').dataset.max = cat.topupMax;
    mountService('bills-body', ['electricity', 'gas', 'water', 'broadband']);
    mountService('recharge-body', ['mobile', 'dth']);
    mountService('cards-body', ['creditcard']);
    mountService('fastag-body', ['fastag']);
    setMinDue();
    $('payas-user').onchange = () => { schedSig = ''; rewardSig = ''; loadScheduled().catch(() => {}); loadRewards().catch(() => {}); };
    const tick = () => { loadScheduled().catch(() => {}); loadRewards().catch(() => {}); };
    tick();
    setInterval(tick, 5000);
  } catch (e) {
    $('psp').textContent = 'Could not load: ' + e.message;
    $('psp').className = 'err';
  }
}
start();

