/* Checkout SDK (ADR-065). Your server creates the order (with your API key, never in
 * the browser); the page only shows checkout for that order and hears the result.
 * The result here is for the screen: confirm it on your server from the webhook or
 * GET /gw/v1/orders/{id} before you ship anything.
 *
 *   <script src="https://pay.example/sdk/pay.js"></script>
 *   <button data-openupi-button="order_..."></button>       a styled Pay button (opens the modal)
 *   <button data-openupi-order="order_...">Pay</button>     your own element opens the modal
 *   <button data-openupi-link="link_...">Pay</button>       a payment link, no server needed
 *   <div data-openupi-inline="order_..."></div>             checkout inside your page
 *
 *   OpenUPI.checkout({ orderId, onSuccess, onStatus, onClose })   the modal (any of these also take theme: "light" | "dark")
 *   OpenUPI.mount(element, { orderId, onSuccess, onStatus })       inline; returns { destroy }
 *   OpenUPI.button(element, { orderId | linkId, label, onSuccess }) a styled button
 */
(function () {
  "use strict";
  var base = (document.currentScript && new URL(document.currentScript.src).origin) || "";
  var ORDER = /^order_[0-9a-f]{6,64}$/, LINK = /^link_[0-9a-f]{6,64}$/;

  // Where the frame points. Ids are checked so a page cannot steer the frame elsewhere.
  function source(opts, inline) {
    var q = "?theme=" + theme(opts) + (inline ? "&embed=inline" : "");
    if (opts.orderId && ORDER.test(opts.orderId)) return base + "/checkout/" + opts.orderId + q;
    if (opts.linkId && LINK.test(opts.linkId) && !inline) return base + "/pay/" + opts.linkId + q;
    throw new Error("OpenUPI: pass an orderId like order_… (or, for the modal, a linkId like link_…)");
  }

  // Checkout takes the page's light or dark (opts.theme overrides), so the frame can be see-through.
  function theme(opts) {
    if (opts.theme === "light" || opts.theme === "dark") return opts.theme;
    var cs = window.getComputedStyle ? getComputedStyle(document.documentElement).colorScheme || "" : "";
    if (/dark/.test(cs) && !/light/.test(cs)) return "dark";
    if (/dark/.test(cs) && window.matchMedia && matchMedia("(prefers-color-scheme: dark)").matches) return "dark";
    return "light";
  }

  // listen hears only our own checkout, in this frame.
  function listen(frame, opts, extra) {
    function on(e) {
      if (e.source !== frame.contentWindow || (base && e.origin !== base) || !e.data || e.data.type !== "openupi") return;
      if (extra) extra(e.data);
      if (e.data.status && opts.onStatus) opts.onStatus(e.data.status, e.data.orderId);
      if (e.data.status === "PAID" && opts.onSuccess && !frame.__paid) { frame.__paid = true; opts.onSuccess(e.data.orderId); }
    }
    window.addEventListener("message", on);
    return function () { window.removeEventListener("message", on); };
  }

  function checkout(opts) {
    opts = opts || {};
    var src = source(opts, false);
    // Focus goes back to what opened checkout. Safari does not focus a clicked button, so the SDK's buttons say which.
    var opener = opts.returnFocus || document.activeElement, overflow = document.documentElement.style.overflow;
    var f = document.createElement("iframe");
    f.src = src;
    f.title = "Pay with UPI";
    f.setAttribute("allow", "camera; clipboard-write; payment");
    f.style.cssText = "position:fixed;inset:0;width:100%;height:100%;border:0;z-index:2147483647;background:rgba(12,14,25,.55)";
    var stop, closed = false;
    function close() {
      if (closed) return;
      closed = true;
      stop();
      document.removeEventListener("keydown", esc, true);
      f.remove();
      document.documentElement.style.overflow = overflow;
      if (opener && opener.focus) opener.focus();
      if (opts.onClose) opts.onClose();
    }
    function esc(e) { if (e.key === "Escape") close(); }
    stop = listen(f, opts, function (d) { if (d.close) close(); });
    document.addEventListener("keydown", esc, true);
    document.documentElement.style.overflow = "hidden";
    document.body.appendChild(f);
    f.focus();
    return { close: close };
  }

  function mount(el, opts) {
    opts = opts || {};
    if (typeof el === "string") el = document.querySelector(el);
    if (!el) throw new Error("OpenUPI: mount needs an element");
    var f = document.createElement("iframe");
    f.src = source(opts, true);
    f.title = "Pay with UPI";
    f.setAttribute("allow", "camera; clipboard-write; payment");
    f.style.cssText = "display:block;width:100%;max-width:460px;height:560px;border:0;background:transparent;color-scheme:normal";
    var stop = listen(f, opts, function (d) {
      if (typeof d.height === "number" && d.height > 80 && d.height < 4000) f.style.height = Math.ceil(d.height) + "px";
    });
    el.replaceChildren(f);
    return { destroy: function () { stop(); f.remove(); } };
  }

  var STYLE = "display:inline-flex;align-items:center;justify-content:center;gap:8px;min-height:48px;padding:0 22px;" +
    "border:0;border-radius:12px;background:linear-gradient(135deg,#067b3e,#1a8446);color:#fff;" +
    "font:600 16px/1 system-ui,-apple-system,'Segoe UI',Roboto,sans-serif;cursor:pointer;box-shadow:0 4px 14px rgba(6,123,62,.35)";

  function button(el, opts) {
    opts = opts || {};
    if (typeof el === "string") el = document.querySelector(el);
    if (!el) throw new Error("OpenUPI: button needs an element");
    source(opts, false); // refuse a bad id now, not on the click
    var b = el.tagName === "BUTTON" ? el : el.appendChild(document.createElement("button"));
    b.type = "button";
    b.style.cssText = STYLE;
    b.textContent = opts.label || (opts.amount ? "Pay ₹" + opts.amount + " with UPI" : "Pay with UPI");
    b.onclick = function (e) { e.preventDefault(); checkout(Object.assign({}, opts, { returnFocus: b })); };
    return b;
  }

  function hooks(el) {
    return {
      onSuccess: function (id) { el.dispatchEvent(new CustomEvent("openupi:paid", { bubbles: true, detail: { orderId: id } })); },
      onStatus: function (s, id) { el.dispatchEvent(new CustomEvent("openupi:status", { bubbles: true, detail: { status: s, orderId: id } })); }
    };
  }

  // The declarative forms. Results arrive as openupi:paid and openupi:status events on the element.
  function scan() {
    var i, el, n = document.querySelectorAll("[data-openupi-button]:not([data-openupi-ready])");
    for (i = 0; i < n.length; i++) {
      el = n[i]; el.setAttribute("data-openupi-ready", "");
      var v = el.getAttribute("data-openupi-button"), h = hooks(el);
      try { button(el, { orderId: ORDER.test(v) ? v : "", linkId: LINK.test(v) ? v : "", amount: el.getAttribute("data-amount"), label: el.getAttribute("data-label"), onSuccess: h.onSuccess, onStatus: h.onStatus }); } catch (x) { console.error(x.message); }
    }
    n = document.querySelectorAll("[data-openupi-inline]:not([data-openupi-ready])");
    for (i = 0; i < n.length; i++) {
      el = n[i]; el.setAttribute("data-openupi-ready", "");
      var hh = hooks(el);
      try { mount(el, { orderId: el.getAttribute("data-openupi-inline"), onSuccess: hh.onSuccess, onStatus: hh.onStatus }); } catch (x) { console.error(x.message); }
    }
  }
  document.addEventListener("click", function (e) {
    var b = e.target.closest && e.target.closest("[data-openupi-order],[data-openupi-link]");
    if (!b || b.hasAttribute("data-openupi-button")) return;
    e.preventDefault();
    var h = hooks(b);
    try { checkout({ orderId: b.getAttribute("data-openupi-order"), linkId: b.getAttribute("data-openupi-link"), returnFocus: b, onSuccess: h.onSuccess, onStatus: h.onStatus }); } catch (x) { console.error(x.message); }
  });
  if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", scan); else scan();

  window.OpenUPI = { checkout: checkout, mount: mount, button: button, scan: scan };
})();
