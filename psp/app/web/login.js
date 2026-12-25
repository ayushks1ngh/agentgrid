"use strict";
const $ = id => document.getElementById(id);
const next = (() => { const n = new URLSearchParams(location.search).get("next"); return n === "/console" ? n : "/console"; })(); // only our own console
let challenge = "", enrolToken = "", recoveryMode = false;

async function post(path, body) {
  const r = await fetch(path, { method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body), cache: "no-store" });
  const j = await r.json().catch(() => ({}));
  if (!r.ok) { const e = new Error(j.error || ("Something went wrong (" + r.status + ")")); e.status = r.status; e.expired = !!j.expired; throw e; }
  return j;
}
function busy(btn, on) { btn.disabled = on; if (on) { btn.dataset.t = btn.textContent; btn.innerHTML = '<span class="spin"></span>Please wait'; } else if (btn.dataset.t) btn.textContent = btn.dataset.t; }
function show(id) { for (const s of ["step-in", "step-code", "step-join", "step-forgot", "step-reset", "step-gup", "step-enrol", "step-rec", "step-pk"]) $(s).classList.toggle("hidden", s !== id); const f = $(id).querySelector("input:not([type=checkbox])"); if (f) f.focus(); }
function submit(form, msg, fn) {
  form.onsubmit = async e => {
    e.preventDefault(); $(msg).textContent = "";
    const btn = form.querySelector("button.primary");
    for (const i of form.querySelectorAll("input")) i.removeAttribute("aria-invalid");
    if (!form.checkValidity()) { const bad = form.querySelector(":invalid"); bad.setAttribute("aria-invalid", "true"); bad.focus(); $(msg).textContent = bad.validationMessage || "Check this field."; return; }
    busy(btn, true);
    try { await fn(); } catch (x) { $(msg).textContent = x.message; } finally { busy(btn, false); }
  };
}

// "Keep me signed in" (ADR-085): one choice, remembered on this device, shown on every step that signs in.
const keepBoxes = [...document.querySelectorAll(".keepbox")];
const keep = () => keepBoxes[0].checked;
(() => { let v = null; try { v = localStorage.getItem("openupi.keep"); } catch (e) { /* storage off */ } if (v === "0") keepBoxes.forEach(b => (b.checked = false)); })();
keepBoxes.forEach(b => b.addEventListener("change", () => { keepBoxes.forEach(o => (o.checked = b.checked)); try { localStorage.setItem("openupi.keep", b.checked ? "1" : "0"); } catch (e) { /* storage off */ } }));

// Where to go once signed in: the console, which asks the welcome questions the first time (ADR-086).
function go() { location.replace(next); }

// tabs
function tab(up) {
  $("tab-in").setAttribute("aria-selected", String(!up)); $("tab-up").setAttribute("aria-selected", String(up));
  $("f-in").classList.toggle("hidden", up); $("f-up").classList.toggle("hidden", !up);
}
$("tab-in").onclick = () => tab(false); $("tab-up").onclick = () => tab(true);
if (location.hash === "#signup") tab(true);
for (const b of document.querySelectorAll(".show")) b.onclick = () => { const i = $(b.getAttribute("aria-controls")); const on = i.type === "password"; i.type = on ? "text" : "password"; b.textContent = on ? "Hide" : "Show"; };

// sign in: password, then code
submit($("f-in"), "in-msg", async () => {
  const j = await post("/auth/login", { email: $("in-email").value, password: $("in-pw").value });
  challenge = j.challenge; $("in-pw").value = ""; setMode(false); $("code").value = ""; show("step-code");
});
function setMode(rec) {
  recoveryMode = rec; const c = $("code");
  c.classList.toggle("rec", rec); c.parentElement.classList.toggle("rec", rec); c.maxLength = rec ? 11 : 6; c.inputMode = rec ? "text" : "numeric"; c.autocomplete = rec ? "off" : "one-time-code"; c.removeAttribute("pattern");
  $("code-label").textContent = rec ? "Recovery code" : "6-digit code";
  $("code-lead").textContent = rec ? "Type one of your recovery codes. Each works once." : "Open your authenticator app and type the 6-digit code for Agentgrid.";
  $("use-rec").textContent = rec ? "Use my authenticator app instead" : "Use a recovery code instead";
  $("code-msg").textContent = "";
}
$("use-rec").onclick = () => { setMode(!recoveryMode); $("code").value = ""; $("code").focus(); };
$("code-back").onclick = () => { challenge = ""; show("step-in"); };
submit($("f-code"), "code-msg", async () => {
  try { await post("/auth/verify", { token: challenge, code: $("code").value.trim(), remember: keep() }); }
  catch (x) { if (x.expired) { challenge = ""; show("step-in"); $("in-msg").textContent = "That took too long. Enter your password again."; return; } throw x; }
  await afterSignIn();
});
// The six boxes show what the one real input holds; the box after the last digit shows the caret.
function paintCode(inp) {
  const boxes = inp.parentElement.querySelectorAll(".otp-boxes i"), v = inp.value, focused = document.activeElement === inp;
  boxes.forEach((b, i) => { b.textContent = v[i] || ""; b.classList.toggle("full", i < v.length); b.classList.toggle("now", focused && i === Math.min(v.length, 5)); });
}
for (const id of ["code", "enrol-code"]) {
  const inp = $(id), paint = () => paintCode(inp);
  for (const ev of ["input", "focus", "blur", "keyup", "select"]) inp.addEventListener(ev, paint);
  inp.addEventListener("keydown", e => { if (e.key === "ArrowLeft" || e.key === "ArrowRight" || e.key === "Home" || e.key === "End") e.preventDefault(); }); // always type at the end
  new MutationObserver(paint).observe(inp, { attributes: true, attributeFilter: ["aria-invalid"] });
  paint();
}
$("code").addEventListener("input", () => { if (!recoveryMode) { $("code").value = $("code").value.replace(/\D/g, ""); if ($("code").value.length === 6) $("f-code").requestSubmit(); } });

// create account: details, then authenticator, then recovery codes
submit($("f-up"), "up-msg", async () => {
  const j = await post("/auth/signup", { email: $("up-email").value, password: $("up-pw").value, shopId: $("up-shop").value.trim(), apiKey: $("up-key").value.trim() });
  enrolToken = j.token; $("qr").src = j.qr || ""; $("qr").classList.toggle("hidden", !j.qr); $("secret").textContent = j.secret;
  $("up-pw").value = ""; $("up-key").value = ""; $("enrol-code").value = ""; show("step-enrol");
});
$("enrol-code").addEventListener("input", () => { $("enrol-code").value = $("enrol-code").value.replace(/\D/g, ""); if ($("enrol-code").value.length === 6) $("f-enrol").requestSubmit(); });
let codes = [];
submit($("f-enrol"), "enrol-msg", async () => {
  let j;
  try { j = await post("/auth/enrol", { token: enrolToken, code: $("enrol-code").value.trim(), remember: keep() }); }
  catch (x) { if (x.expired) { show("step-in"); tab(true); $("up-msg").textContent = "That took too long. Start again."; return; } throw x; }
  codes = j.recoveryCodes; $("recs").replaceChildren(...codes.map(c => { const li = document.createElement("li"); li.textContent = c; return li; })); show("step-rec");
});
$("rec-ok").onchange = () => { $("rec-go").disabled = !$("rec-ok").checked; };
$("rec-go").onclick = () => afterSignIn();
$("rec-copy").onclick = async () => { try { await navigator.clipboard.writeText(codes.join("\n")); $("rec-copy").textContent = "Copied"; } catch (e) { $("rec-copy").textContent = "Select and copy by hand"; } };
$("rec-dl").onclick = () => { const a = document.createElement("a"); a.href = URL.createObjectURL(new Blob(["Agentgrid recovery codes (each works once)\n\n" + codes.join("\n") + "\n"], { type: "text/plain" })); a.download = "openupi-recovery-codes.txt"; a.click(); URL.revokeObjectURL(a.href); };

// Google (ADR-040): the button shows only when the server has it on. After Google, the server sends the browser
// back here with a one-step token in the fragment; it is read once and removed from the address bar.
fetch("/auth/options", { cache: "no-store" }).then(r => r.json()).then(o => {
  if (o.google) document.querySelectorAll(".gbtn, .ordiv").forEach(e => e.classList.remove("hidden"));
  if (o.selfServe === false) { // this server makes no shops at sign-up (ADR-096): the id and key are needed
    for (const d of ["up-have", "gup-have"]) { $(d).open = true; $(d).querySelector("summary").textContent = "Your shop id and API key"; }
    $("up-lead").textContent = "Use your shop's id and an API key to show it is yours.";
  }
}).catch(() => {});
const gMessages = { email_in_use: "An account with this email signs in with a password. Sign in that way, then connect Google from the console.",
  unverified: "Google has not verified this email address.", linked: "That Google account is already connected to another account.",
  locked: "Too many tries. Wait a few minutes and try again.", expired: "That took too long. Try again.", cancelled: "Google sign-in was cancelled.",
  off: "Google sign-in is not set up on this server.", failed: "Google sign-in did not work. Try again." };
let gToken = "";
(() => {
  const h = new URLSearchParams(location.hash.slice(1)), g = h.get("g");
  if (!g) return;
  history.replaceState(null, "", location.pathname + location.search);
  if (g === "code" && h.get("t")) { challenge = h.get("t"); setMode(false); show("step-code"); $("code-lead").textContent = "Signed in with Google as " + (h.get("e") || "you") + ". Now type the 6-digit code from your authenticator app."; }
  else if (g === "signup" && h.get("t")) { gToken = h.get("t"); $("gup-email").textContent = h.get("e") || ""; show("step-gup"); }
  else if (g === "error") { $("in-msg").textContent = gMessages[h.get("m")] || gMessages.failed; }
})();
$("gup-back").onclick = () => { gToken = ""; show("step-in"); };
submit($("f-gup"), "gup-msg", async () => {
  let j;
  try { j = await post("/auth/google/signup", { token: gToken, shopId: $("gup-shop").value.trim(), apiKey: $("gup-key").value.trim() }); }
  catch (x) { if (x.expired) { show("step-in"); $("in-msg").textContent = gMessages.expired; return; } throw x; }
  enrolToken = j.token; $("qr").src = j.qr || ""; $("qr").classList.toggle("hidden", !j.qr); $("secret").textContent = j.secret;
  $("gup-key").value = ""; $("enrol-code").value = ""; show("step-enrol");
});

// Passkeys (ADR-042): another answer to the code step, if the account has one and the browser can.
const toBuf = s => Uint8Array.from(atob(s.replace(/-/g, "+").replace(/_/g, "/").padEnd(Math.ceil(s.length / 4) * 4, "=")), c => c.charCodeAt(0)).buffer;
const fromBuf = b => btoa(String.fromCharCode(...new Uint8Array(b))).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
fetch("/auth/options", { cache: "no-store" }).then(r => r.json()).then(o => {
  if (!o.passkeys || !window.PublicKeyCredential) return;
  $("use-pk").classList.remove("hidden"); $("pk-in").classList.remove("hidden");
  if (!linkMode && $("step-in").checkVisibility?.() !== false) startConditional();
}).catch(() => {});
$("use-pk").onclick = async () => {
  const btn = $("use-pk"); $("code-msg").textContent = ""; busy(btn, true);
  try {
    const o = await post("/auth/passkey/begin", { token: challenge });
    const cred = await navigator.credentials.get({ publicKey: { challenge: toBuf(o.challenge), rpId: o.rpId, timeout: o.timeout, userVerification: o.userVerification,
      allowCredentials: o.allowCredentials.map(c => ({ type: c.type, id: toBuf(c.id) })) } });
    await post("/auth/passkey/finish", { token: challenge, id: cred.id, clientDataJSON: fromBuf(cred.response.clientDataJSON),
      authenticatorData: fromBuf(cred.response.authenticatorData), signature: fromBuf(cred.response.signature), remember: keep() });
    go();
  } catch (x) {
    if (x.expired) { challenge = ""; show("step-in"); $("in-msg").textContent = "That took too long. Enter your password again."; return; }
    $("code-msg").textContent = x.name === "NotAllowedError" ? "The passkey was not used. Try again, or type a code." : x.message;
  } finally { busy(btn, false); }
};

// One-tap sign-in (ADR-085): the passkey alone, unlocked with a fingerprint, face or screen lock. The button asks
// at once; the email box also offers saved passkeys as you click it (Chrome, Safari, Edge: "conditional" sign-in).
let pkAbort = null, pkPicked = false;
async function passkeySignIn(conditional) {
  if (pkAbort) pkAbort.abort();
  pkPicked = false;
  const ctl = new AbortController(); pkAbort = ctl;
  const o = await post("/auth/passkey/signin/begin", {});
  const pk = o.publicKey;
  const cred = await navigator.credentials.get({ signal: ctl.signal, mediation: conditional ? "conditional" : "optional",
    publicKey: { challenge: toBuf(pk.challenge), rpId: pk.rpId, timeout: pk.timeout, userVerification: pk.userVerification, allowCredentials: [] } });
  if (!cred) return;
  pkPicked = true;
  await post("/auth/passkey/signin/finish", { token: o.token, id: cred.id, clientDataJSON: fromBuf(cred.response.clientDataJSON),
    authenticatorData: fromBuf(cred.response.authenticatorData), signature: fromBuf(cred.response.signature), remember: keep() });
  go();
}
const pkMessage = x => x.name === "NotAllowedError" ? "No passkey was used. If this device has none for Agentgrid yet, sign in with your password once and add one." : x.message;
$("pk-in").onclick = async () => {
  const btn = $("pk-in"); $("in-msg").textContent = ""; busy(btn, true);
  try { await passkeySignIn(false); } catch (x) { if (x.name !== "AbortError") $("in-msg").textContent = pkMessage(x); } finally { busy(btn, false); startConditional(); }
};
async function startConditional() {
  try {
    if (!window.PublicKeyCredential?.isConditionalMediationAvailable || !(await PublicKeyCredential.isConditionalMediationAvailable())) return;
    await passkeySignIn(true);
  } catch (x) {
    // Nobody asked for this offer, so a browser that cannot make it says nothing. A passkey that was picked and refused does.
    if (pkPicked && x.name !== "AbortError") $("in-msg").textContent = pkMessage(x);
  }
}

// After a sign-in with a password or code: offer a passkey once, so the next sign-in is one tap.
async function afterSignIn() {
  let skip = false; try { skip = localStorage.getItem("openupi.pk-skip") === "1"; } catch (e) { /* storage off */ }
  if (!skip && window.PublicKeyCredential) {
    try {
      const me = await (await fetch("/auth/me", { credentials: "same-origin", cache: "no-store" })).json();
      if (me.passkeysAvailable && !(me.passkeys || []).length) { csrf = me.csrf; show("step-pk"); return; }
    } catch (e) { /* go on */ }
  }
  go();
}
let csrf = "";
$("pk-skip").onclick = () => { try { localStorage.setItem("openupi.pk-skip", "1"); } catch (e) { /* storage off */ } go(); };
$("pk-make").onclick = async () => {
  const btn = $("pk-make"); $("pk-msg").textContent = ""; busy(btn, true);
  const send = async (path, body) => {
    const r = await fetch(path, { method: "POST", credentials: "same-origin", cache: "no-store", headers: { "Content-Type": "application/json", "X-CSRF": csrf }, body: JSON.stringify(body || {}) });
    const j = await r.json().catch(() => ({})); if (!r.ok) throw new Error(j.error || "Something went wrong (" + r.status + ")"); return j;
  };
  try {
    const o = await send("/auth/passkey/register/begin");
    const cred = await navigator.credentials.create({ publicKey: { ...o, challenge: toBuf(o.challenge), user: { ...o.user, id: toBuf(o.user.id) },
      excludeCredentials: o.excludeCredentials.map(c => ({ type: c.type, id: toBuf(c.id) })) } });
    await send("/auth/passkey/register/finish", { clientDataJSON: fromBuf(cred.response.clientDataJSON), attestationObject: fromBuf(cred.response.attestationObject), name: "Passkey " + new Date().toLocaleDateString() });
    go();
  } catch (x) { $("pk-msg").textContent = x.name === "NotAllowedError" ? "No passkey was made. Try again, or choose Not now." : x.message; }
  finally { busy(btn, false); }
};

// already signed in: go straight on
// Email links (ADR-045): #verify= confirms the address, #reset= sets a new password with a code.
let linkMode = false, resetToken = "", inviteToken = "";
(() => {
  const h = new URLSearchParams(location.hash.slice(1));
  const v = h.get("verify"), r = h.get("reset"), inv = h.get("invite");
  if (!v && !r && !inv) return;
  linkMode = true;
  history.replaceState(null, "", location.pathname + location.search);
  if (v) {
    post("/auth/email/verify", { token: v }).then(() => { const m = $("in-msg"); m.className = "msg info"; m.textContent = "Your email is confirmed. Thank you."; })
      .catch(x => { $("in-msg").textContent = x.message; });
  } else if (inv) {
    inviteToken = inv;
    try { $("jn-email").textContent = atob(inv.split(".")[0].replace(/-/g, "+").replace(/_/g, "/")); } catch (e) { /* the server checks it */ }
    show("step-join");
  } else { resetToken = r; show("step-reset"); }
})();
fetch("/auth/options", { cache: "no-store" }).then(r => r.json()).then(o => { if (o.mail) $("forgot").classList.remove("hidden"); }).catch(() => {});
$("forgot").onclick = () => { $("fg-email").value = $("in-email").value; $("fg-msg").textContent = ""; show("step-forgot"); };
$("fg-back").onclick = () => show("step-in");
submit($("f-forgot"), "fg-msg", async () => {
  const j = await post("/auth/password/forgot", { email: $("fg-email").value.trim() });
  const m = $("fg-msg"); m.className = "msg info"; m.textContent = j.message;
});
submit($("f-join"), "jn-msg", async () => {
  const j = await post("/auth/invite/accept", { token: inviteToken, password: $("jn-pw").value });
  inviteToken = ""; $("jn-pw").value = "";
  enrolToken = j.token; $("qr").src = j.qr || ""; $("qr").classList.toggle("hidden", !j.qr); $("secret").textContent = j.secret;
  $("enrol-code").value = ""; show("step-enrol");
});
submit($("f-reset"), "rs-msg", async () => {
  await post("/auth/password/reset", { token: resetToken, password: $("rs-pw").value, code: $("rs-code").value.trim() });
  $("rs-pw").value = ""; $("rs-code").value = ""; resetToken = "";
  show("step-in"); const m = $("in-msg"); m.className = "msg info"; m.textContent = "Your password is changed. Sign in with it.";
});

if (!linkMode) fetch("/auth/me", { credentials: "same-origin", cache: "no-store" }).then(r => r.ok && go()).catch(() => {});

