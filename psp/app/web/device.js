// Device binding for payers (ADR-058): lock an address to this phone's passkey, and confirm
// each payment on it (fingerprint, face or device PIN) on top of the UPI PIN.
"use strict";
(function (root) {
  const toBuf = s => Uint8Array.from(atob(s.replace(/-/g, "+").replace(/_/g, "/").padEnd(Math.ceil(s.length / 4) * 4, "=")), c => c.charCodeAt(0)).buffer;
  const fromBuf = b => btoa(String.fromCharCode(...new Uint8Array(b))).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
  const post = (path, body, headers) => fetch(path, { method: "POST", headers: { "Content-Type": "application/json", ...(headers || {}) }, body: JSON.stringify(body) }).then(async r => {
    const j = await r.json().catch(() => ({}));
    if (!r.ok) throw new Error(j.error || "That did not work.");
    return j;
  });
  async function state(vpa) {
    try { return await (await fetch("/api/device?vpa=" + encodeURIComponent(vpa), { cache: "no-store" })).json(); } catch (e) { return { on: false, bound: false }; }
  }
  // proofFor returns the X-Device-Proof for one payment from vpa, or "" when vpa is not locked.
  async function proofFor(vpa) {
    const st = await state(vpa);
    if (!st.on || !st.bound) return "";
    const o = await post("/api/device/challenge", { vpa, purpose: "pay" });
    let cred;
    try {
      cred = await navigator.credentials.get({ publicKey: { challenge: toBuf(o.challenge), rpId: o.rpId, userVerification: "required", timeout: 60000,
        allowCredentials: o.allowCredentials.map(c => ({ type: c.type, id: toBuf(c.id) })) } });
    } catch (e) { throw new Error("Confirm on this phone to pay: the check was cancelled."); }
    const p = { challenge: o.challenge, id: cred.id, clientDataJSON: fromBuf(cred.response.clientDataJSON), authenticatorData: fromBuf(cred.response.authenticatorData), signature: fromBuf(cred.response.signature) };
    return btoa(JSON.stringify(p)).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
  }
  // bind locks vpa to this phone. A second phone needs the first to confirm (proof from it).
  async function bind(vpa) {
    const st = await state(vpa);
    const proof = st.bound ? await proofFor(vpa) : "";
    const o = await post("/api/device/challenge", { vpa, purpose: "bind" });
    const uid = new TextEncoder().encode(vpa).slice(0, 64);
    const cred = await navigator.credentials.create({ publicKey: { challenge: toBuf(o.challenge), rp: { id: o.rpId, name: o.rpName }, user: { id: uid, name: vpa, displayName: vpa },
      pubKeyCredParams: [{ type: "public-key", alg: -7 }], authenticatorSelection: { authenticatorAttachment: "platform", userVerification: "required", residentKey: "discouraged" },
      attestation: "none", timeout: 60000, excludeCredentials: o.allowCredentials.map(c => ({ type: c.type, id: toBuf(c.id) })) } });
    return post("/api/device/bind", { vpa, challenge: o.challenge, clientDataJSON: fromBuf(cred.response.clientDataJSON), attestationObject: fromBuf(cred.response.attestationObject) }, proof ? { "X-Device-Proof": proof } : {});
  }
  root.OpenUPIDevice = { state, proofFor, bind, available: () => !!(root.PublicKeyCredential && navigator.credentials) };
})(typeof window !== "undefined" ? window : globalThis);
