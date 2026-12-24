const $ = id => document.getElementById(id);
const rupees = minor => '₹' + (minor / 100).toLocaleString('en-IN', { minimumFractionDigits: 2, maximumFractionDigits: 2 });
const kind = s => ({ APPROVED: 'ok', DECLINED: 'bad', EXPIRED: 'bad', REJECTED: 'bad' }[s] || 'wait');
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
const say = (text, bad) => { $('msg').className = bad ? 'err' : ''; $('msg').textContent = text; };

$('oform').onsubmit = async ev => {
  ev.preventDefault();
  const box = $('code');
  box.replaceChildren();
  const qs = new URLSearchParams({ vpa: $('shop').value, amount: $('amount').value.trim(), note: $('ref').value.trim(), ref: $('ref').value.trim() });
  try {
    const { link } = await api('/api/qr/link?' + qs);
    const img = el('img'); img.src = '/api/qr/image?' + qs; img.alt = 'QR code for order ' + $('ref').value; img.width = 220; img.height = 220;
    box.append(img, el('div', 'meta', link));
    say('Ready. The customer scans this in their payer app.');
  } catch (e) { say(e.message, true); }
};

$('req').onclick = async () => {
  const btn = $('req');
  if (!$('customer').value.trim()) { say('Enter the customer address to send a request.', true); return; }
  btn.disabled = true; say('Sending…');
  try {
    const c = await api('/api/collects', { method: 'POST', headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ payer: $('customer').value.trim(), payee: $('shop').value, amount: $('amount').value, note: $('ref').value, ttlSeconds: 1800 }) });
    say(c.message, c.state === 'REJECTED');
  } catch (e) { say(e.message, true); }
  btn.disabled = false; $('clist').dataset.sig = ''; load();
};

function render(items) {
  const list = $('clist');
  const mine = items.filter(c => c.direction !== 'incoming');
  const sig = JSON.stringify(mine.map(c => [c.key, c.state, c.paymentState, c.message]));
  if (list.dataset.sig === sig) return;
  list.dataset.sig = sig;
  list.replaceChildren();
  if (!mine.length) { list.append(el('li', 'empty', 'No requests yet.')); return; }
  for (const c of mine) {
    const li = el('li'), top = el('div', 'row');
    const paid = c.state === 'APPROVED' && c.paymentState === 'SUCCESS';
    top.append(el('span', 'amount', rupees(c.amount)), el('span', 'badge b-' + (paid ? 'ok' : kind(c.state)), paid ? 'Paid' : c.state === 'APPROVED' ? 'Paying' : c.state === 'PENDING' ? 'Waiting for customer' : c.state));
    li.append(top, el('div', 'who', `${c.payer}${c.note ? ' · ' + c.note : ''}`), el('div', null, c.message));
    if (c.error) li.append(el('div', 'who err', c.error));
    li.append(el('div', 'meta', c.id));
    list.append(li);
  }
}
async function load() { try { render(await api('/api/collects')); } catch (e) { /* retried on the next tick */ } }

(async () => {
  try {
    const c = await api('/api/config');
    $('psp').textContent = 'PSP ' + c.pspId;
    for (const u of c.users) { $('shop').append(new Option(`${u.name} (${u.vpa})`, u.vpa)); $('vpas').append(new Option(u.name, u.vpa)); }
    if (c.users.length > 1) $('customer').value = c.users[0].vpa;
  } catch (e) { $('psp').textContent = 'offline'; }
  load();
  setInterval(load, 2000);
})();
