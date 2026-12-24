const $ = id => document.getElementById(id);
const { statusGroup, filterPayments, counts, rememberPayee, recentPayees, receiptRows } = PayerLib;
const rupees = minor => '₹' + (minor / 100).toLocaleString('en-IN', { minimumFractionDigits: 2, maximumFractionDigits: 2 });

const names = {};
const initial = s => (s || '?').trim().charAt(0).toUpperCase();
function dayLabel(iso) {
  const d = new Date(iso), n = new Date(), y = new Date(n); y.setDate(n.getDate() - 1);
  const same = (a, b) => a.toDateString() === b.toDateString();
  return same(d, n) ? 'Today' : same(d, y) ? 'Yesterday' : d.toLocaleDateString('en-IN', { day: 'numeric', month: 'short', year: 'numeric' });
}
// A message under a field: the field is marked invalid for screen readers and cleared when edited.
function invalid(ids, msgEl, text) {
  msgEl.className = 'err'; msgEl.textContent = text;
  for (const id of ids) { const f = $(id); f.setAttribute('aria-invalid', 'true'); f.addEventListener('input', () => f.removeAttribute('aria-invalid'), { once: true }); }
  $(ids[0]).focus();
}
const okAmount = v => /^\d+(\.\d{1,2})?$/.test(v.trim()) && parseFloat(v) > 0;
const okAddress = v => /^[^@\s]+@[^@\s]+$/.test(v.trim());
const okPin = v => /^\d{4,6}$/.test(v);
// busy: a spinner on the button while a request is in flight
const busy = (b, on) => { b.disabled = on; b.classList.toggle('busy', on); };

const kind = s => ({ SUCCESS: 'ok', DECLINED: 'bad', FAILED: 'bad', REVERSED: 'info', DEEMED: 'wait', UNKNOWN: 'wait' }[s] || 'wait');
const label = s => ({ SUCCESS: 'Paid', DECLINED: 'Declined', FAILED: 'Failed', REVERSED: 'Refunded', DEEMED: 'Pending', UNKNOWN: 'No answer', SENDING: 'Sending' }[s] || 'In progress');
const settled = s => ['SUCCESS', 'DECLINED', 'FAILED', 'REVERSED'].includes(s);

// devHeaders: when the paying address is locked to a phone (ADR-058), ask the phone first.
async function devHeaders(vpa) {
  if (!window.OpenUPIDevice) return {};
  const proof = await OpenUPIDevice.proofFor(vpa);
  return proof ? { 'X-Device-Proof': proof } : {};
}
async function api(path, opts) {
  const r = await fetch(path, opts);
  const body = await r.json().catch(() => ({}));
  if (!r.ok) throw new Error(body.error || r.statusText);
  return body;
}

function el(tag, cls, text) {
  const e = document.createElement(tag);
  if (cls) e.className = cls;
  if (text !== undefined) e.textContent = text; // never innerHTML: names and notes are user input
  return e;
}

// ---- payments: search, filter, receipts, recent payees
const view = { all: [], q: '', status: 'all', limit: 20 };
const openReceipts = new Set(); // receipts the person opened stay open across the 2-second refresh
const STATUS_TABS = [['all', 'All'], ['paid', 'Paid'], ['pending', 'Pending'], ['failed', 'Failed']];

function recentKey() { return 'openupi.recent.' + $('from').value; }
function storedPayees() { try { return JSON.parse(localStorage.getItem(recentKey()) || '[]'); } catch (e) { return []; } }
function savePayee(vpa) { try { localStorage.setItem(recentKey(), JSON.stringify(rememberPayee(storedPayees(), vpa))); } catch (e) { /* private window: the chips just stay empty */ } }

function renderRecent() {
  const box = $('recent');
  box.replaceChildren();
  for (const v of recentPayees(view.all, $('from').value, storedPayees())) {
    const b = el('button', null, v);
    b.type = 'button';
    b.setAttribute('aria-label', 'Pay ' + v);
    b.onclick = () => { $('to').value = v; $('amount').focus(); };
    box.append(b);
  }
}

function renderTabs() {
  const c = counts(view.all), bar = $('pfilter');
  bar.replaceChildren();
  for (const [key, text] of STATUS_TABS) {
    const b = el('button', null, `${text} (${c[key]})`);
    b.type = 'button';
    b.setAttribute('aria-pressed', String(view.status === key));
    b.onclick = () => { view.status = key; view.limit = 20; paint(); };
    bar.append(b);
  }
}

function receipt(p) {
  const d = el('details', 'receipt');
  d.open = openReceipts.has(p.txnId);
  d.addEventListener('toggle', () => { if (d.open) openReceipts.add(p.txnId); else openReceipts.delete(p.txnId); });
  d.append(el('summary', null, 'Receipt'));
  const dl = el('dl');
  for (const [k, v] of receiptRows(p, t => new Date(t).toLocaleString())) dl.append(el('dt', null, k), el('dd', null, v));
  const copy = el('button', null, 'Copy reference'); copy.type = 'button';
  copy.onclick = () => navigator.clipboard.writeText(p.txnId).then(() => { copy.textContent = 'Copied'; setTimeout(() => { copy.textContent = 'Copy reference'; }, 1500); }, () => { copy.textContent = 'Could not copy'; });
  d.append(dl, copy);
  return d;
}

function paint() {
  renderTabs();
  renderRecent();
  const list = $('list');
  list.replaceChildren();
  const me = $('from').value;
  const shown = filterPayments(view.all, { q: view.q, status: view.status, since: $('psince').value, until: $('puntil').value });
  $('pcount').textContent = view.all.length ? (shown.length === view.all.length ? '' : `Showing ${shown.length} of ${view.all.length}`) : '';
  $('psub').textContent = view.all.length ? `${view.all.length} in all` : '';
  if (!view.all.length) { list.append(el('li', 'empty', 'No payments yet. Send one from the form to see it here.')); $('pmore').hidden = true; return; }
  if (!shown.length) { list.append(el('li', 'empty', 'No payments match.')); $('pmore').hidden = true; return; }
  let lastDay = '';
  for (const p of shown.slice(0, view.limit)) {
    const day = dayLabel(p.createdAt);
    if (day !== lastDay) { list.append(el('li', 'grp', day)); lastDay = day; }
    const incoming = p.to === me && p.from !== me, mine = p.from === me, paid = p.state === 'SUCCESS';
    const other = mine ? p.to : incoming ? p.from : p.to;
    const li = el('li', 'tx' + (statusGroup(p.state) === 'pending' ? ' attention' : ''));
    const top = el('div', 'tx-top');
    const av = el('span', 'avatar' + (incoming && paid ? ' in' : ''), initial(names[other] || other));
    av.setAttribute('aria-hidden', 'true');
    const mid = el('div'); mid.style.minWidth = '0';
    const title = mine ? 'To ' : incoming ? 'From ' : '';
    mid.append(el('div', 'tx-name', mine || incoming ? title + (names[other] || other) : `${p.from} → ${p.to}`),
      el('div', 'tx-sub', [names[other] ? other : '', p.note].filter(Boolean).join(' · ') || (mine || incoming ? ' ' : '')));
    const right = el('div', 'tx-right');
    right.append(el('span', 'amount' + (incoming && paid ? ' in' : '') + (!paid && settled(p.state) ? ' void' : ''), (paid ? (mine ? '−' : incoming ? '+' : '') : '') + rupees(p.amount)), el('span', 'badge b-' + kind(p.state), label(p.state)));
    top.append(av, mid, right);
    li.append(top);
    if (!(paid && p.message === 'Paid.')) li.append(el('div', 'tx-msg', p.message)); // the badge already says Paid
    if (p.error) li.append(el('div', 'tx-msg err', p.error));
    if (!settled(p.state)) {
      const a = el('div', 'actions');
      for (const [name, op] of [['Check status', 'refresh'], ['Retry (same payment)', 'retry']]) {
        const b = el('button', null, name);
        b.type = 'button';
        b.onclick = async () => { busy(b, true); try { await api(`/api/payments/${p.txnId}/${op}`, { method: 'POST' }); } catch (e) { $('msg').textContent = e.message; $('msg').className = 'err'; } load(); };
        a.append(b);
      }
      li.append(a);
    }
    li.append(receipt(p), el('div', 'meta', `${p.txnId} · ${new Date(p.createdAt).toLocaleTimeString()}`));
    list.append(li);
  }
  $('pmore').hidden = shown.length <= view.limit;
}

function render(payments) {
  const sig = JSON.stringify(payments.map(p => [p.txnId, p.state, p.message, p.error]));
  if (sig === view.sig) return; // the page polls every 2 s: do not rebuild what has not changed
  view.sig = sig; view.all = payments; paint();
}

$('psearch').oninput = () => { view.q = $('psearch').value; view.limit = 20; paint(); };
$('pmore').onclick = () => { view.limit += 20; paint(); };
$('psince').onchange = $('puntil').onchange = () => { view.limit = 20; paint(); };
$('pcsv').onclick = () => {
  const shown = filterPayments(view.all, { q: view.q, status: view.status, since: $('psince').value, until: $('puntil').value });
  const a = el('a'); a.href = URL.createObjectURL(new Blob([PayerLib.passbookCSV(shown, $('from').value)], { type: 'text/csv' }));
  a.download = 'openupi-payments-' + ($('psince').value || 'all') + '.csv'; a.click(); URL.revokeObjectURL(a.href);
};
$('from').onchange = () => { renderRecent(); paint(); };

const ckind = s => ({ APPROVED: 'ok', DECLINED: 'bad', EXPIRED: 'bad', REJECTED: 'bad' }[s] || 'wait');
const cdone = c => c.state !== 'PENDING' && !(c.state === 'APPROVED' && c.paymentState !== 'SUCCESS' && c.paymentState !== 'DECLINED' && c.paymentState !== 'FAILED' && c.paymentState !== 'REVERSED');

function renderCollects(items) {
  const list = $('clist');
  // Keep a half-typed PIN: only rebuild when something changed.
  const sig = JSON.stringify(items.map(c => [c.key, c.state, c.paymentState, c.message, c.error]));
  if (list.dataset.sig === sig) return;
  if (list.contains(document.activeElement) && document.activeElement.tagName === 'INPUT') return;
  list.dataset.sig = sig;
  list.replaceChildren();
  if (!items.length) { list.append(el('li', 'empty', 'No requests yet.')); return; }
  for (const c of items) {
    const li = el('li');
    const top = el('div', 'row');
    top.append(el('span', 'amount', rupees(c.amount)), el('span', 'badge b-' + ckind(c.state), c.direction === 'incoming' ? 'Asked of you' : 'You asked'));
    li.append(top, el('div', 'who', c.direction === 'incoming' ? `${c.payee} asks ${c.payer}${c.note ? ' · ' + c.note : ''}` : `You (${c.payee}) ask ${c.payer}${c.note ? ' · ' + c.note : ''}`),
      el('div', null, c.message));
    if (c.error) li.append(el('div', 'who err', c.error));
    if (c.direction === 'incoming' && c.state === 'PENDING') {
      const pin = el('input'); pin.type = 'password'; pin.placeholder = 'PIN'; pin.inputMode = 'numeric'; pin.size = 8;
      const send = approve => async () => {
        try { await api(`/api/collects/${c.key}/respond`, { method: 'POST', headers: { 'Content-Type': 'application/json', ...(approve ? await devHeaders(c.payer || $('from').value) : {}) }, body: JSON.stringify({ approve, pin: pin.value }) }); }
        catch (e) { $('cmsg').className = 'err'; $('cmsg').textContent = e.message; }
        list.dataset.sig = ''; load();
      };
      const yes = el('button', 'primary', 'Approve'), no = el('button', null, 'Decline');
      yes.onclick = send(true); no.onclick = send(false);
      const a = el('div', 'actions'); a.append(pin, yes, no); li.append(a);
    }
    if (!cdone(c)) {
      const b = el('button', null, 'Check status');
      b.onclick = async () => { b.disabled = true; try { await api(`/api/collects/${c.key}/refresh`, { method: 'POST' }); } catch (e) { /* shown on next refresh */ } list.dataset.sig = ''; load(); };
      const a = el('div', 'actions'); a.append(b); li.append(a);
    }
    li.append(el('div', 'meta', `${c.id}${c.expiresAt && !c.expiresAt.startsWith('0001') ? ' · valid until ' + new Date(c.expiresAt).toLocaleTimeString() : ''}`));
    list.append(li);
  }
}


const mkind = s => ({ ACTIVE: 'ok', DECLINED: 'bad', EXPIRED: 'bad', REJECTED: 'bad', REVOKED: 'info' }[s] || 'wait');
const mlabel = s => ({ ACTIVE: 'Active', PENDING: 'Waiting', DECLINED: 'Declined', EXPIRED: 'Ended', REJECTED: 'Not accepted', REVOKED: 'Stopped' }[s] || s);
const freq = f => ({ DAILY: 'a day', WEEKLY: 'a week', MONTHLY: 'a month' }[f] || f);

function renderMandates(items) {
  const list = $('mlist');
  // Keep a half-typed PIN or charge: only rebuild when something changed.
  const sig = JSON.stringify(items.map(m => [m.key, m.state, m.message, m.error]));
  if (list.dataset.sig === sig) return;
  if (list.contains(document.activeElement) && document.activeElement.tagName === 'INPUT') return;
  list.dataset.sig = sig;
  list.replaceChildren();
  if (!items.length) { list.append(el('li', 'empty', 'No autopay yet.')); return; }
  const fail = e => { $('mmsg').className = 'err'; $('mmsg').textContent = e.message; };
  const post = (path, body) => api(path, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body || {}) });
  const button = (text, cls, run) => {
    const b = el('button', cls, text);
    b.onclick = async () => { b.disabled = true; try { await run(); } catch (e) { fail(e); } list.dataset.sig = ''; load(); };
    return b;
  };
  for (const m of items) {
    const incoming = m.direction === 'incoming';
    const li = el('li');
    const top = el('div', 'row');
    top.append(el('span', 'amount', 'up to ' + rupees(m.max) + ' ' + freq(m.frequency)), el('span', 'badge b-' + mkind(m.state), mlabel(m.state)));
    li.append(top,
      el('div', 'who', incoming ? `${m.payee} asks to collect from ${m.payer}${m.note ? ' · ' + m.note : ''}` : `You (${m.payee}) collect from ${m.payer}${m.note ? ' · ' + m.note : ''}`),
      el('div', null, m.message));
    if (m.error) li.append(el('div', 'who err', m.error));
    const a = el('div', 'actions');
    if (incoming && m.state === 'PENDING') {
      const pin = el('input'); pin.type = 'password'; pin.placeholder = 'PIN'; pin.inputMode = 'numeric'; pin.size = 8;
      a.append(pin,
        button('Allow', 'primary', async () => api(`/api/mandates/${m.key}/respond`, { method: 'POST', headers: { 'Content-Type': 'application/json', ...(await devHeaders(m.payer || $('from').value)) }, body: JSON.stringify({ approve: true, pin: pin.value }) })),
        button('Decline', null, () => post(`/api/mandates/${m.key}/respond`, { approve: false })));
    }
    if (incoming && m.state === 'ACTIVE') a.append(button('Stop autopay', null, () => post(`/api/mandates/${m.key}/revoke`)));
    if (!incoming && m.state === 'ACTIVE') {
      const amt = el('input'); amt.inputMode = 'decimal'; amt.placeholder = '₹ amount'; amt.size = 9;
      a.append(amt, button('Collect now', 'primary', async () => {
        const p = await post(`/api/mandates/${m.key}/charge`, { amount: amt.value });
        $('mmsg').className = p.state === 'SUCCESS' ? '' : 'err'; $('mmsg').textContent = p.message;
      }));
    }
    if (m.state === 'PENDING') a.append(button('Check status', null, () => post(`/api/mandates/${m.key}/refresh`)));
    if (a.children.length) li.append(a);
    li.append(el('div', 'meta', `${m.id}${m.validUntil && !m.validUntil.startsWith('0001') ? ' · until ' + new Date(m.validUntil).toLocaleDateString() : ''}`));
    list.append(li);
  }
}

$('mform').onsubmit = async ev => {
  ev.preventDefault();
  const msg = $('mmsg'), go = $('mgo');
  msg.className = '';
  if (!okAddress($('mpayer').value)) return invalid(['mpayer'], msg, 'Enter an address like name@bank.');
  if (!okAmount($('mmax').value)) return invalid(['mmax'], msg, 'Enter the most per payment, like 500.00.');
  msg.textContent = 'Sending…'; busy(go, true);
  try {
    const m = await api('/api/mandates', { method: 'POST', headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ payer: $('mpayer').value.trim(), payee: $('mpayee').value, max: $('mmax').value, frequency: $('mfreq').value, days: Number($('mdays').value), note: $('mnote').value }) });
    msg.textContent = m.message;
    if (m.state === 'REJECTED') msg.className = 'err';
  } catch (e) { msg.className = 'err'; msg.textContent = e.message; }
  busy(go, false); $('mlist').dataset.sig = '';
  load();
};

async function load() {
  try { render(await api('/api/payments')); } catch (e) { /* retried on the next tick */ }
  try { renderCollects(await api('/api/collects')); } catch (e) { /* retried on the next tick */ }
  try { renderMandates(await api('/api/mandates')); } catch (e) { /* retried on the next tick */ }
}

$('cform').onsubmit = async ev => {
  ev.preventDefault();
  const msg = $('cmsg'), go = $('cgo');
  msg.className = '';
  if (!okAddress($('cpayer').value)) return invalid(['cpayer'], msg, 'Enter an address like name@bank.');
  if (!okAmount($('camount').value)) return invalid(['camount'], msg, 'Enter an amount like 100.00.');
  msg.textContent = 'Sending…'; busy(go, true);
  try {
    const c = await api('/api/collects', { method: 'POST', headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ payer: $('cpayer').value.trim(), payee: $('cpayee').value, amount: $('camount').value, note: $('cnote').value, ttlSeconds: Number($('cttl').value) }) });
    msg.textContent = c.message;
    if (c.state === 'REJECTED') msg.className = 'err';
  } catch (e) { msg.className = 'err'; msg.textContent = e.message; }
  busy(go, false); $('clist').dataset.sig = '';
  load();
};

$('form').onsubmit = async ev => {
  ev.preventDefault();
  const msg = $('msg'), go = $('go');
  msg.className = '';
  for (const id of ['to', 'amount', 'pin']) $(id).removeAttribute('aria-invalid');
  if (!okAmount($('amount').value)) return invalid(['amount'], msg, 'Enter an amount like 250.00.');
  if (!okAddress($('to').value)) return invalid(['to'], msg, 'Enter an address like name@bank.');
  const lite = useLite();
  if (!lite && !okPin($('pin').value)) return invalid(['pin'], msg, 'Enter your 4 to 6 digit PIN.');
  msg.textContent = 'Sending…'; busy(go, true);
  if (!lite && ORDER && ORDER.to === $('to').value.trim() && ORDER.amount === $('amount').value.trim()) {
    // A shop's order code: pay that order through checkout, so the shop sees it paid and it cannot be paid twice.
    try {
      const o = await api('/gw/v1/public/orders/' + encodeURIComponent(ORDER.id) + '/pay', { method: 'POST', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ from: $('from').value, pin: $('pin').value }) });
      msg.textContent = o.message || ('Order ' + o.status.toLowerCase() + '.');
      msg.className = o.status === 'PAID' ? 'ok' : (o.status === 'PROCESSING' ? 'wait' : 'err');
      if (o.status !== 'PROCESSING') ORDER = null;
    } catch (e) { msg.className = 'err'; msg.textContent = e.message; }
    $('pin').value = '';
    busy(go, false);
    load();
    return;
  }
  try {
    const p = await api('/api/payments', { method: 'POST', headers: { 'Content-Type': 'application/json', ...(await devHeaders($('from').value)) },
      body: JSON.stringify({ from: $('from').value, to: $('to').value.trim(), amount: $('amount').value, pin: lite ? '' : $('pin').value, note: $('note').value, lite }) });
    msg.textContent = p.message;
    $('pin').value = '';
    if (lite) renderLite();
    if (settled(p.state) && p.state !== 'SUCCESS') msg.className = 'err';
    else if (p.state === 'SUCCESS') { msg.className = 'ok'; offerShare(p); }
    else if (!settled(p.state)) msg.className = 'wait';
    if (statusGroup(p.state) !== 'failed') savePayee($('to').value.trim());
  } catch (e) { msg.className = 'err'; msg.textContent = e.message; }
  busy(go, false);
  load();
};

$('qform').onsubmit = async ev => {
  ev.preventDefault();
  const box = $('qshow');
  box.replaceChildren();
  const qs = new URLSearchParams({ vpa: $('qvpa').value });
  if ($('qamount').value.trim()) qs.set('amount', $('qamount').value.trim());
  try {
    const { link } = await api('/api/qr/link?' + qs);
    const img = el('img'); img.src = '/api/qr/image?' + qs; img.alt = 'QR code to pay ' + $('qvpa').value; img.width = 220; img.height = 220;
    box.append(img, el('div', 'meta', link));
  } catch (e) { box.append(el('div', 'err', e.message)); }
};

// ---- installable app (ADR-056): offline shell, a share sheet for receipts, codes shared to the app
if ('serviceWorker' in navigator) navigator.serviceWorker.register('/sw.js').catch(() => { /* the app works without it */ });
function onlineState() {
  let bar = document.getElementById('offline');
  if (navigator.onLine) { if (bar) bar.remove(); return; }
  if (!bar) { bar = el('div', 'offline', 'You are offline. Payments need a connection; nothing is sent until you are back.'); bar.id = 'offline'; bar.setAttribute('role', 'status'); document.body.prepend(bar); }
}
window.addEventListener('online', onlineState); window.addEventListener('offline', onlineState); onlineState();
function offerShare(p) {
  if (!navigator.share) return;
  const b = el('button', 'share', 'Share receipt'); b.type = 'button';
  b.onclick = () => navigator.share({ title: 'Payment receipt', text: `Paid ${rupeesOf(p.amount)} to ${p.to} on Agentgrid (demo network). Reference ${p.txnId}.` }).catch(() => { /* the person closed the sheet */ });
  $('msg').append(' ', b);
}
const rupeesOf = minor => '₹' + (minor / 100).toLocaleString('en-IN', { minimumFractionDigits: 2, maximumFractionDigits: 2 });
// A upi://pay link shared to the app from another app (Web Share Target) fills the payment form.
(() => {
  const q = new URLSearchParams(location.search);
  const shared = [q.get('url'), q.get('text'), q.get('title')].find(v => v && /upi:\/\/pay\?/i.test(v));
  if (!shared) return;
  history.replaceState(null, '', location.pathname);
  const link = shared.match(/upi:\/\/pay\?[^\s]+/i)[0];
  setTimeout(() => useLink(link), 0);
})();

// ORDER is set when a scanned code is a shop's order on this network (address, amount and reference all match).
let ORDER = null;
for (const id of ['to', 'amount']) $(id).addEventListener('input', () => { ORDER = null; });
async function useLink(raw) {
  const msg = $('smsg');
  msg.className = ''; msg.textContent = ''; ORDER = null;
  try {
    const l = await api('/api/qr/resolve', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ link: raw }) });
    $('to').value = l.payee;
    $('amount').value = l.amount || '';
    $('note').value = l.note || '';
    // The address is the identity. The name is whatever the code's author wrote.
    msg.textContent = `Paying ${l.payee}` + (l.payeeName ? ` (the code calls them “${l.payeeName}”, not verified)` : '') + (l.amount ? '' : '. Enter an amount.') + ' Check the address, then enter your PIN above.';
    if (l.order) { ORDER = { id: l.order, to: l.payee, amount: l.amount }; msg.textContent += ' This is a shop order: paying it marks the order paid.'; }
    $('pin').focus();
  } catch (e) { msg.className = 'err'; msg.textContent = e.message; }
}
$('sform').onsubmit = ev => { ev.preventDefault(); useLink($('slink').value); };
$('sfile').onchange = async () => {
  const f = $('sfile').files[0];
  if (!f) return;
  if (!('BarcodeDetector' in window)) { $('smsg').className = 'err'; $('smsg').textContent = 'This browser cannot read pictures of codes; paste the link instead.'; return; }
  try {
    const codes = await new BarcodeDetector({ formats: ['qr_code'] }).detect(await createImageBitmap(f));
    if (!codes.length) throw new Error('No code found in that picture.');
    $('slink').value = codes[0].rawValue;
    useLink(codes[0].rawValue);
  } catch (e) { $('smsg').className = 'err'; $('smsg').textContent = e.message; }
};

// ---- the assistant: read-only questions about the signed-in customer's own payments
for (const q of ['Why is my last payment pending?', 'How much did I spend this month?', 'Find payments to bob@beta', 'Why did my payment fail?']) {
  const b = el('button', null, q); b.type = 'button';
  b.onclick = () => { $('aq').value = q; $('aform').requestSubmit(); };
  $('asamples').append(b);
}
$('aform').onsubmit = async ev => {
  ev.preventDefault();
  const out = $('aout'), go = $('ago');
  out.className = 'wide'; out.textContent = 'Looking…'; go.disabled = true;
  try {
    const r = await api('/api/assistant/ask', { method: 'POST', headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ payer: $('from').value, question: $('aq').value }) });
    out.textContent = r.answer;
    if (r.draft) {
      // A draft is only a suggestion for the form: nothing is sent until you enter your PIN and press Pay.
      const d = r.draft, box = el('div', 'draft');
      box.append(el('div', null, `Pay ₹${d.amount} to ${d.payee}${d.payeeName ? ' (' + d.payeeName + ')' : ''}${d.note ? ' · ' + d.note : ''}`));
      const fill = el('button', 'primary', 'Fill the payment form'); fill.type = 'button';
      fill.onclick = () => { $('to').value = d.payee; $('amount').value = d.amount; $('note').value = d.note || ''; $('pin').focus(); $('msg').className = ''; $('msg').textContent = 'Check the address and the amount, then enter your PIN above and press Pay.'; };
      box.append(fill); out.append(box);
    }
    if (r.tools && r.tools.length) out.append(el('div', 'src', 'Looked at: ' + r.tools.join(', ') + (r.engine === 'rules' ? ' · basic helper, not a language model' : '')));
  } catch (e) { out.className = 'wide err'; out.textContent = e.message; }
  go.disabled = false;
};

// ---- contacts: kept in this browser, per paying account
function ctKey() { return 'openupi.contacts.' + $('from').value; }
function ctLoad() { try { return JSON.parse(localStorage.getItem(ctKey()) || '[]'); } catch (e) { return []; } }
function ctSave(list) { try { localStorage.setItem(ctKey(), JSON.stringify(list)); return true; } catch (e) { return false; } }
function avatar(name) { return el('span', 'avatar', (name || '?').trim().charAt(0).toUpperCase()); }
function renderContacts() {
  const ul = $('ctlist'), items = ctLoad();
  ul.replaceChildren();
  if (!items.length) { ul.append(el('li', 'empty', 'No contacts yet.')); return; }
  for (const c of items) {
    const li = el('li');
    const who = el('div', 'who-row'), t = el('div');
    t.append(el('b', null, c.name), el('small', null, c.vpa));
    who.append(avatar(c.name), t);
    const a = el('div', 'actions');
    const pay = el('button', 'primary', 'Pay'); pay.type = 'button';
    pay.setAttribute('aria-label', 'Pay ' + c.name);
    pay.onclick = () => { $('to').value = c.vpa; $('send').scrollIntoView(); $('amount').focus(); };
    const del = el('button', null, 'Remove'); del.type = 'button';
    del.setAttribute('aria-label', 'Remove ' + c.name);
    del.onclick = () => { ctSave(ctLoad().filter(x => x.vpa !== c.vpa)); renderContacts(); };
    a.append(pay, del);
    li.append(who, a);
    ul.append(li);
  }
}
$('ctform').onsubmit = ev => {
  ev.preventDefault();
  const name = $('ctname').value.trim(), vpa = $('ctvpa').value.trim(), msg = $('ctmsg');
  msg.className = '';
  if (!/^[^@\s]+@[^@\s]+$/.test(vpa)) { msg.className = 'err'; msg.textContent = 'An address looks like name@bank.'; return; }
  const list = ctLoad().filter(x => x.vpa !== vpa);
  list.unshift({ name, vpa });
  if (!ctSave(list)) { msg.className = 'err'; msg.textContent = 'This browser would not keep the contact (private window?).'; return; }
  msg.textContent = 'Saved.';
  $('ctname').value = ''; $('ctvpa').value = '';
  renderContacts();
};
$('from').addEventListener('change', renderContacts);

// ---- spending: worked out in the page from the payments already shown; only settled payments count
const DAY = 86400000;
function renderSpending() {
  const me = $('from').value, now = Date.now();
  const mine = view.all.filter(p => p.from === me && p.state === 'SUCCESS');
  const sum = ms => mine.filter(p => now - Date.parse(p.createdAt) <= ms).reduce((t, p) => t + p.amount, 0);
  const stats = $('spstats'), bars = $('spbars');
  stats.replaceChildren(); bars.replaceChildren();
  $('spnone').hidden = mine.length > 0;
  if (!mine.length) return;
  for (const [label, v] of [['Last 7 days', sum(7 * DAY)], ['Last 30 days', sum(30 * DAY)], ['All time', sum(Infinity)]]) {
    const d = el('div', 'stat'); d.append(el('b', null, rupees(v)), el('span', null, label)); stats.append(d);
  }
  const by = new Map();
  for (const p of mine) by.set(p.to, (by.get(p.to) || 0) + p.amount);
  const top = [...by].sort((a, b) => b[1] - a[1]).slice(0, 5), max = top[0][1];
  for (const [to, v] of top) {
    const row = el('div', 'bar'); row.setAttribute('role', 'listitem');
    const track = el('div', 'track'), fill = el('div', 'fill'); fill.style.width = Math.max(4, Math.round(v / max * 100)) + '%';
    track.append(fill);
    row.append(el('span', 'name', to), track, el('span', 'val', rupees(v)));
    bars.append(row);
  }
}
// ---- by kind and by month (ADR-057): which payee is a biller comes from the services catalogue
let billerCat = {}, billerList = [];
fetch('/api/services/billers').then(r => r.json()).then(j => {
  const names = Object.fromEntries((j.categories || []).map(c => [c.id, c.name]));
  billerList = j.billers || [];
  billerCat = Object.fromEntries(billerList.map(b => [String(b.vpa).toLowerCase(), names[b.category] || b.category]));
  $('rembiller').replaceChildren(...billerList.map(b => { const o = el('option', null, b.name); o.value = b.vpa; return o; }));
  renderSpending(); renderReminders();
}).catch(() => { /* services are off: the kinds just say people and shops */ });
function barsInto(box, rows) {
  box.replaceChildren();
  const max = Math.max(1, ...rows.map(r => r[1]));
  for (const [label, v] of rows) {
    const row = el('div', 'bar'); row.setAttribute('role', 'listitem');
    const track = el('div', 'track'), fill = el('div', 'fill'); fill.style.width = (v ? Math.max(4, Math.round(v / max * 100)) : 0) + '%';
    track.append(fill); row.append(el('span', 'name', label), track, el('span', 'val', rupees(v))); box.append(row);
  }
}
function renderInsights() {
  const ins = PayerLib.insights(view.all, $('from').value, billerCat);
  barsInto($('spcats'), ins.byCategory);
  barsInto($('spmonths'), ins.byMonth.map(([m, v]) => [new Date(m + '-01T00:00:00').toLocaleDateString('en-IN', { month: 'short', year: 'numeric' }), v]));
}

// ---- bill reminders: kept in this browser per paying account; shown when a bill is near
function remKey() { return 'openupi.reminders.' + $('from').value; }
function loadRem() { try { return JSON.parse(localStorage.getItem(remKey()) || '[]'); } catch (e) { return []; } }
function saveRem(list) { try { localStorage.setItem(remKey(), JSON.stringify(list)); } catch (e) { /* not kept in a private window */ } }
function renderReminders() {
  const ul = $('remlist'), list = loadRem(), due = PayerLib.dueReminders(list, view.all || [], $('from').value);
  ul.replaceChildren();
  if (!list.length) { ul.append(el('li', 'empty', 'No bill reminders yet.')); return; }
  for (const r of list) {
    const d = due.find(x => x.biller === r.biller && x.identifier === r.identifier);
    const li = el('li', d ? 'due' : null);
    li.append(el('span', null, (r.name || r.biller) + ' · ' + r.identifier + ' · day ' + r.day + (d ? (d.inDays > 0 ? ' · due in ' + d.inDays + ' days' : d.inDays === 0 ? ' · due today' : ' · overdue') : '')));
    const pay = el('a', 'btn', 'Pay'); pay.href = '/services#bills';
    const rm = el('button', null, 'Remove'); rm.type = 'button';
    rm.onclick = () => { saveRem(loadRem().filter(x => !(x.biller === r.biller && x.identifier === r.identifier))); renderReminders(); };
    li.append(' ', pay, ' ', rm); ul.append(li);
  }
}
$('remform').onsubmit = ev => {
  ev.preventDefault();
  const b = billerList.find(x => x.vpa === $('rembiller').value), id = $('remid').value.trim(), day = Math.min(28, Math.max(1, Number($('remday').value) || 1));
  if (!b || !id) return;
  saveRem([...loadRem().filter(x => !(x.biller === b.vpa && x.identifier === id)), { biller: b.vpa, name: b.name, identifier: id, day }]);
  $('remid').value = ''; renderReminders();
};
$('from').addEventListener('change', renderReminders);

// ---- offers from shops: words only; a code is used at the shop's own checkout
function renderOffers() {
  fetch('/api/offers', { cache: 'no-store' }).then(r => r.json()).then(j => {
    const ul = $('offlist'); ul.replaceChildren();
    if (!(j.offers || []).length) { ul.append(el('li', 'empty', 'No offers right now.')); return; }
    for (const o of j.offers) {
      const li = el('li');
      li.append(el('b', null, o.shop + ': ' + o.title));
      if (o.details) li.append(el('div', 'hint', o.details));
      li.append(el('div', 'hint', (o.code ? 'Code ' + o.code + ' · ' : '') + 'until ' + new Date(o.until).toLocaleDateString('en-IN')));
      ul.append(li);
    }
  }).catch(() => {});
}
renderOffers();

// ---- device lock (ADR-058)
async function renderDevice() {
  if (!$('from').value) { setTimeout(renderDevice, 300); return; } // the payers are still loading
  const st = window.OpenUPIDevice ? await OpenUPIDevice.state($('from').value) : { on: false };
  const p = $('devstate'), b = $('devbind');
  if (!st.on) { p.textContent = 'Not available on this server (it needs https).'; b.hidden = true; return; }
  if (!OpenUPIDevice.available()) { p.textContent = 'This browser cannot use a fingerprint or face check.'; b.hidden = true; return; }
  p.textContent = st.bound ? $('from').value + ' is locked to a phone: every payment also asks for your fingerprint, face or phone PIN.' : 'Lock ' + $('from').value + ' to this phone: every payment will also ask for your fingerprint, face or phone PIN, as well as the UPI PIN.';
  b.textContent = st.bound ? 'Add this phone too' : 'Lock to this phone'; b.hidden = false;
}
$('devbind').onclick = async () => {
  try { await OpenUPIDevice.bind($('from').value); $('devstate').textContent = 'Locked.'; } catch (e) { $('devstate').textContent = e.message; }
  renderDevice();
};
$('from').addEventListener('change', renderDevice); renderDevice();

const _render = render;
render = payments => { _render(payments); renderSpending(); renderInsights(); renderReminders(); };
$('from').addEventListener('change', renderSpending);

// ---- split a bill: one request per person for their share; paise are shared out so the parts add up
$('splitform').onsubmit = async ev => {
  ev.preventDefault();
  const msg = $('splitmsg'), go = $('splitgo');
  msg.className = '';
  const total = Math.round(parseFloat($('stotal').value) * 100);
  const people = [...new Set($('swith').value.split(',').map(x => x.trim()).filter(Boolean))].filter(v => v !== $('from').value);
  if (!(total > 0)) { msg.className = 'err'; msg.textContent = 'Enter the total.'; return; }
  if (!people.length) { msg.className = 'err'; msg.textContent = 'List at least one other person.'; return; }
  const n = people.length + ($('sme').checked ? 1 : 0), base = Math.floor(total / n);
  let extra = total - base * n; // the remainder goes to the first people, a paisa each
  go.disabled = true; msg.textContent = 'Sending…';
  let ok = 0; const failed = [];
  for (const who of people) {
    const share = base + (extra-- > 0 ? 1 : 0);
    try {
      const c = await api('/api/collects', { method: 'POST', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ payer: who, payee: $('from').value, amount: (share / 100).toFixed(2), note: ('Split: ' + $('snote').value).trim().slice(0, 80), ttlSeconds: 86400 }) });
      if (c.state === 'REJECTED') failed.push(`${who}: ${c.message}`); else ok++;
    } catch (e) { failed.push(`${who}: ${e.message}`); }
  }
  go.disabled = false;
  msg.className = failed.length ? 'err' : '';
  msg.textContent = `Asked ${ok} of ${people.length} for about ${rupees(Math.floor(total / n))} each.` + (failed.length ? ' Not sent: ' + failed.join('; ') : '');
  $('clist').dataset.sig = ''; load();
};

// ---- scan with the camera: the browser reads the code, the form is only filled
let camStream = null, camTimer = 0;
function stopCam() {
  clearInterval(camTimer); camTimer = 0;
  if (camStream) camStream.getTracks().forEach(t => t.stop());
  camStream = null; $('svideo').srcObject = null; $('cam').classList.remove('on');
}
$('scamstop').onclick = stopCam;
$('scam').onclick = async () => {
  const msg = $('smsg'); msg.className = 'err';
  if (!('BarcodeDetector' in window) || !navigator.mediaDevices || !navigator.mediaDevices.getUserMedia) { msg.textContent = 'This browser cannot read codes with the camera; paste the link or choose a picture instead.'; return; }
  try {
    camStream = await navigator.mediaDevices.getUserMedia({ video: { facingMode: 'environment' } });
  } catch (e) { msg.textContent = 'The camera was not allowed or is not available. Paste the link or choose a picture instead.'; return; }
  msg.className = ''; msg.textContent = 'Point the camera at a code.';
  const v = $('svideo'); v.srcObject = camStream; await v.play().catch(() => {});
  $('cam').classList.add('on');
  const det = new BarcodeDetector({ formats: ['qr_code'] });
  camTimer = setInterval(async () => {
    try {
      const codes = await det.detect(v);
      if (codes.length) { const raw = codes[0].rawValue; stopCam(); $('slink').value = raw; useLink(raw); }
    } catch (e) { /* keep trying */ }
  }, 400);
};

(async () => {
  try {
    const c = await api('/api/config');
    $('psp').textContent = 'PSP ' + c.pspId; $('psp2').textContent = 'PSP ' + c.pspId;
    for (const u of c.users) {
      names[u.vpa] = u.name;
      $('from').append(new Option(`${u.name} (${u.vpa})`, u.vpa));
      $('cpayee').append(new Option(`${u.name} (${u.vpa})`, u.vpa));
      $('mpayee').append(new Option(`${u.name} (${u.vpa})`, u.vpa));
      $('qvpa').append(new Option(`${u.name} (${u.vpa})`, u.vpa));
      $('vpas').append(new Option(u.name, u.vpa));
    }
    if (c.users.length > 1) { $('to').value = c.users[1].vpa; $('cpayer').value = c.users[1].vpa; $('mpayer').value = c.users[1].vpa; }
  } catch (e) { $('psp').textContent = 'offline'; $('psp2').textContent = 'offline'; }
  renderContacts();
  load();
  setInterval(load, 2000);
})();

// ---- UPI Lite (ADR-059): up to ₹500 with no PIN, from a balance at the payer's bank.
let LITE = null;
const minorOf = v => Math.round(Number(String(v).replace(/,/g, '')) * 100);
// useLite: the Lite box is shown, ticked, and the amount fits both the per-payment limit and the balance.
function useLite() {
  if ($('litepay').hidden || !$('uselite').checked || !LITE) return false;
  const m = minorOf($('amount').value);
  return m > 0 && m <= LITE.maxPayment && m <= LITE.balance;
}
function syncLitePay() {
  const shown = !!(LITE && LITE.enabled && LITE.balance > 0);
  $('litepay').hidden = !shown;
  if (!shown) { $('pinrow').hidden = false; return; }
  const m = minorOf($('amount').value);
  const fits = m > 0 && m <= LITE.maxPayment && m <= LITE.balance;
  $('uselite').disabled = !fits && m > 0;
  $('litehint').textContent = 'Lite balance ' + rupees(LITE.balance) + (m > LITE.maxPayment ? ' · over ₹500, use your PIN' : (m > LITE.balance ? ' · not enough in Lite' : ''));
  $('pinrow').hidden = $('uselite').checked && fits;
}
async function renderLite() {
  if (!$('from').value) { setTimeout(renderLite, 300); return; }
  try { LITE = await api('/api/lite?payer=' + encodeURIComponent($('from').value)); }
  catch (e) { LITE = null; $('litestate').textContent = 'UPI Lite is not available right now: ' + e.message; $('liteform').hidden = true; syncLitePay(); return; }
  if (!LITE.enabled) {
    $('litestate').textContent = 'UPI Lite pays up to ₹500 with no PIN. Lock ' + $('from').value + ' to this phone (above) to use it.';
    $('liteform').hidden = true;
  } else {
    $('litestate').textContent = 'Lite balance ' + rupees(LITE.balance) + ' of ' + rupees(LITE.maxBalance) + ' · spent today ' + rupees(LITE.spentToday) + '. Payments up to ' + rupees(LITE.maxPayment) + ' need no PIN.';
    $('liteform').hidden = false;
    $('liteback').disabled = LITE.balance <= 0;
  }
  syncLitePay();
}
$('liteform').onsubmit = async ev => {
  ev.preventDefault();
  const msg = $('litemsg'), go = $('litego');
  msg.className = '';
  if (!okAmount($('liteamt').value)) return invalid(['liteamt'], msg, 'Enter an amount like 500.00.');
  if (!okPin($('litepin').value)) return invalid(['litepin'], msg, 'Enter your 4 to 6 digit PIN.');
  busy(go, true); msg.textContent = 'Adding…';
  try {
    const r = await api('/api/lite/topup', { method: 'POST', headers: { 'Content-Type': 'application/json', ...(await devHeaders($('from').value)) },
      body: JSON.stringify({ payer: $('from').value, amount: $('liteamt').value, pin: $('litepin').value }) });
    const words = { OK: 'Added. Lite balance is now ' + rupees(r.balance) + '.', LIMIT_EXCEEDED: 'Lite holds at most ₹2,000; add less.',
      INSUFFICIENT_FUNDS: 'Your account does not have that much.', WRONG_PIN: 'That PIN is wrong.', PIN_ATTEMPTS_EXCEEDED: 'Too many wrong PINs: your bank has locked the account.' };
    msg.textContent = words[r.code] || ('The bank said ' + r.code + '.');
    msg.className = r.code === 'OK' ? 'ok' : 'err';
    if (r.code === 'OK') $('liteamt').value = '';
  } catch (e) { msg.className = 'err'; msg.textContent = e.message; }
  $('litepin').value = '';
  busy(go, false);
  renderLite();
};
$('liteback').onclick = async () => {
  const msg = $('litemsg');
  try {
    const r = await api('/api/lite/withdraw', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ payer: $('from').value }) });
    msg.className = 'ok'; msg.textContent = 'Moved back to your bank account. Lite balance is now ' + rupees(r.balance) + '.';
  } catch (e) { msg.className = 'err'; msg.textContent = e.message; }
  renderLite();
};
$('uselite').addEventListener('change', syncLitePay);
$('amount').addEventListener('input', syncLitePay);
$('from').addEventListener('change', renderLite); renderLite();

// ---- AI agents that pay from a reserve at the payer's bank (ADR-087) ----
async function renderAgents() {
  const me = $('from').value, list = $('aglist');
  if (!me) { setTimeout(renderAgents, 300); return; }
  let agents;
  try { agents = await api('/api/agents?payer=' + encodeURIComponent(me)); }
  catch (e) { list.replaceChildren(Object.assign(document.createElement('li'), { className: 'empty', textContent: 'Agents are not available right now: ' + e.message })); return; }
  if (!agents.length) { list.replaceChildren(Object.assign(document.createElement('li'), { className: 'empty', textContent: 'No agents yet.' })); return; }
  const words = { ACTIVE: 'can pay', EXPIRED: 'expired', RELEASED: 'stopped', UNKNOWN: 'not found at your bank' };
  list.replaceChildren(...agents.map(a => {
    const li = document.createElement('li'), row = document.createElement('div'), name = document.createElement('b'), tag = document.createElement('small');
    row.className = 'agent-row';
    const status = a.revoked ? 'RELEASED' : a.status;
    tag.textContent = words[status] || status.toLowerCase(); tag.className = status === 'ACTIVE' ? '' : 'off';
    name.append(a.name, tag);
    const meta = document.createElement('span'); meta.className = 'meta';
    meta.textContent = rupees(a.remaining) + ' left · spent ' + rupees(a.spent) + ' · up to ' + rupees(a.perPayment) + ' a payment'
      + (a.expires ? ' · until ' + new Date(a.expires * 1000).toLocaleDateString() : '') + (a.payees.length ? ' · only ' + a.payees.join(', ') : ' · any payee');
    const pays = document.createElement('span'); pays.className = 'pays';
    pays.textContent = a.payments.length ? 'Recent: ' + a.payments.slice(0, 3).map(p => rupees(p.amount) + ' to ' + p.to + ' (' + p.state.toLowerCase() + ')').join(' · ') : 'No payments yet. Agent id ' + a.id;
    row.append(name, meta, pays);
    li.append(row);
    if (status === 'ACTIVE' || status === 'EXPIRED') {
      const stop = document.createElement('button'); stop.type = 'button'; stop.textContent = 'Stop and return money';
      stop.onclick = async () => {
        busy(stop, true);
        try { await api('/api/agents/revoke', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ payer: me, id: a.id }) }); }
        catch (e) { $('agmsg').className = 'err'; $('agmsg').textContent = e.message; }
        renderAgents();
      };
      li.append(stop);
    }
    return li;
  }));
}
$('agform').onsubmit = async ev => {
  ev.preventDefault();
  const msg = $('agmsg'), go = $('aggo');
  msg.className = '';
  if (!$('agname').value.trim()) return invalid(['agname'], msg, 'Give the agent a name.');
  if (!/^[A-Za-z0-9_-]{43}=?$/.test($('agkey').value.trim())) return invalid(['agkey'], msg, 'Paste the agent\'s Ed25519 public key (43 characters, base64url).');
  if (!okAmount($('agamt').value)) return invalid(['agamt'], msg, 'Enter how much to block, like 2000.00.');
  if (!okAmount($('agper').value)) return invalid(['agper'], msg, 'Enter the most one payment may take, like 500.00.');
  if (!okPin($('agpin').value)) return invalid(['agpin'], msg, 'Enter your 4 to 6 digit PIN.');
  busy(go, true); msg.textContent = 'Asking your bank…';
  try {
    const made = await api('/api/agents', { method: 'POST', headers: { 'Content-Type': 'application/json', ...(await devHeaders($('from').value)) },
      body: JSON.stringify({ payer: $('from').value, name: $('agname').value.trim(), publicKey: $('agkey').value.trim(), amount: $('agamt').value,
        perPayment: $('agper').value, days: +$('agdays').value || 7, payees: $('agpayees').value.split(',').map(x => x.trim()).filter(Boolean), pin: $('agpin').value }) });
    msg.className = 'ok'; msg.textContent = 'Done. Your bank has blocked the money; the agent can pay within your limits.';
    if (made.accessToken) { // shown once: for an MCP client such as Claude Code that cannot sign each request (ADR-091)
      const cmd = 'claude mcp add --transport http agentgrid-pay ' + location.origin + '/agent/mcp --header "Authorization: Bearer ' + made.accessToken + '"';
      const box = document.createElement('div'), p = document.createElement('p'), code = document.createElement('code'), copy = document.createElement('button');
      p.textContent = 'To connect an MCP client, run this once. The token is shown only now; it can do no more than this agent\'s reserve allows.';
      code.textContent = cmd; code.style.cssText = 'display:block;white-space:pre-wrap;word-break:break-all;padding:10px;margin:6px 0;border-radius:8px;background:var(--raised)';
      copy.type = 'button'; copy.textContent = 'Copy';
      copy.onclick = async () => { try { await navigator.clipboard.writeText(cmd); copy.textContent = 'Copied'; } catch (e) { getSelection().selectAllChildren(code); copy.textContent = 'Selected'; } };
      box.append(p, code, copy); msg.append(box);
    }
    for (const id of ['agname', 'agkey', 'agamt', 'agper', 'agpayees']) $(id).value = '';
  } catch (e) { msg.className = 'err'; msg.textContent = e.message; }
  $('agpin').value = '';
  busy(go, false);
  renderAgents();
};
// Purchases an agent asked for above its cap, or to a payee it may not pay, wait here (ADR-088).
async function renderApprovals() {
  const me = $('from').value, box = $('agapprovals');
  if (!me) { setTimeout(renderApprovals, 300); return; }
  let list = [];
  try { list = await api('/api/agents/approvals?payer=' + encodeURIComponent(me)); } catch (e) { box.hidden = true; return; }
  const pending = list.filter(a => a.state === 'PENDING');
  box.hidden = !pending.length;
  box.replaceChildren(...pending.map(ap => {
    const li = document.createElement('li'), row = document.createElement('div'), b = document.createElement('b'), meta = document.createElement('span');
    row.className = 'agent-row';
    b.textContent = ap.agentName + ' wants to pay ' + rupees(ap.amount) + ' to ' + ap.to;
    meta.className = 'meta'; meta.textContent = 'It needs you because it is ' + ap.reason + '.' + (ap.note ? ' Note: ' + ap.note : '');
    const pinIn = document.createElement('input'); pinIn.type = 'password'; pinIn.inputMode = 'numeric'; pinIn.placeholder = 'UPI PIN'; pinIn.setAttribute('aria-label', 'UPI PIN to approve');
    row.append(b, meta, pinIn);
    const act = document.createElement('div'); act.style.display = 'flex'; act.style.gap = '8px';
    const yes = document.createElement('button'); yes.type = 'button'; yes.textContent = 'Approve and pay';
    const no = document.createElement('button'); no.type = 'button'; no.textContent = 'Decline';
    const decide = async approve => {
      if (approve && !okPin(pinIn.value)) { pinIn.focus(); $('agmsg').className = 'err'; $('agmsg').textContent = 'Enter your PIN to approve.'; return; }
      busy(yes, true); busy(no, true);
      try {
        const r = await api('/api/agents/approvals/decide', { method: 'POST', headers: { 'Content-Type': 'application/json', ...(approve ? await devHeaders(me) : {}) },
          body: JSON.stringify({ payer: me, id: ap.id, approve, pin: pinIn.value }) });
        $('agmsg').className = 'ok'; $('agmsg').textContent = r.state === 'APPROVED' ? 'Approved and sent.' : 'Declined. Nothing was paid.';
      } catch (e) { $('agmsg').className = 'err'; $('agmsg').textContent = e.message; }
      renderApprovals(); renderAgents();
    };
    yes.onclick = () => decide(true); no.onclick = () => decide(false);
    act.append(yes, no);
    li.append(row, act);
    return li;
  }));
}
setInterval(() => { if (!document.hidden) renderApprovals(); }, 10000);
$('from').addEventListener('change', renderApprovals); renderApprovals();
$('from').addEventListener('change', renderAgents); renderAgents();

