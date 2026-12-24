// Agentgrid cookie notice (ADR-097). One file, copied byte for byte to psp/app/web/cookies.js so the
// website and the app show the same notice; a test keeps the two copies equal.
//
// Agentgrid sets only essential cookies today: the sign-in session and the Google sign-in check.
// Nothing measures visitors and nothing advertises. The notice still asks, so that a visitor's
// choice is on record before any optional measurement is ever added; such code must call
// window.agCookies.allows("analytics") first, and stay off unless it says yes.
//
// The choice is a cookie, ag_consent, on .agentgrid.site, so it covers the website and the app at
// once. Framed pages (a shop's embedded checkout) never show the notice.
(function () {
  "use strict";
  if (window.agCookies || window.top !== window.self) return;
  var NAME = "ag_consent", DAYS = 180, VERSION = "1";
  var host = location.hostname;
  var domain = /(^|\.)agentgrid\.site$/.test(host) ? "; Domain=.agentgrid.site" : "";
  // The website passes data-policy="/cookies"; everywhere else links to the website's page.
  var me = document.currentScript;
  var policy = (me && me.getAttribute("data-policy")) || "https://agentgrid.site/cookies";

  function read() {
    var m = document.cookie.match(/(?:^|;\s*)ag_consent=([^;]*)/);
    if (!m) return null;
    var parts = decodeURIComponent(m[1]).split(":");
    if (parts[0] !== VERSION) return null;
    return { analytics: parts[1] === "all" };
  }
  function write(analytics) {
    var v = VERSION + ":" + (analytics ? "all" : "essential");
    document.cookie = NAME + "=" + encodeURIComponent(v) + "; Max-Age=" + DAYS * 86400 + "; Path=/; SameSite=Lax" +
      (location.protocol === "https:" ? "; Secure" : "") + domain;
    try { window.dispatchEvent(new CustomEvent("ag:cookies", { detail: { analytics: analytics } })); } catch (e) { /* old browser */ }
  }

  var css = "#ag-ck{position:fixed;left:16px;bottom:16px;z-index:2147483000;width:min(400px,calc(100vw - 32px));" +
    "background:#0f1114;color:#eceef1;border:1px solid rgba(255,255,255,.14);border-radius:12px;padding:16px 16px 14px;" +
    "box-shadow:0 24px 60px -12px rgba(0,0,0,.7),0 0 0 1px rgba(94,234,157,.06);font:14px/1.5 Geist,-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,sans-serif;" +
    "animation:ag-ck-in .22s ease-out}" +
    "@keyframes ag-ck-in{from{opacity:0;transform:translateY(8px)}to{opacity:1;transform:none}}" +
    "@media (prefers-reduced-motion:reduce){#ag-ck{animation:none}}" +
    "#ag-ck h2{margin:0 0 6px;font-size:14.5px;font-weight:600;display:flex;align-items:center;gap:8px;letter-spacing:-.005em}" +
    "#ag-ck h2::before{content:'';width:8px;height:8px;border-radius:50%;background:#5eea9d;box-shadow:0 0 0 3px rgba(94,234,157,.15)}" +
    "#ag-ck p{margin:0 0 12px;color:#9aa0a9;font-size:13.5px}" +
    "#ag-ck a{color:#5eea9d;text-decoration:none}#ag-ck a:hover{text-decoration:underline}" +
    "#ag-ck .row{display:flex;flex-wrap:wrap;gap:8px}" +
    "#ag-ck button{font-family:inherit;font-size:13px;font-weight:500;min-height:40px;padding:0 14px;border-radius:8px;cursor:pointer;border:1px solid rgba(255,255,255,.14);background:none;color:#eceef1}" +
    "#ag-ck button:hover{border-color:rgba(255,255,255,.3)}" +
    "#ag-ck button.yes{background:#eceef1;color:#08090b;border-color:#eceef1}#ag-ck button.yes:hover{background:#fff}" +
    "#ag-ck button.link{border:0;padding:0 4px;color:#9aa0a9;margin-left:auto}#ag-ck button.link:hover{color:#eceef1}" +
    "#ag-ck .prefs{display:none;margin:0 0 12px;border:1px solid rgba(255,255,255,.08);border-radius:8px}" +
    "#ag-ck.open .prefs{display:block}" +
    "#ag-ck .pref{display:flex;gap:12px;align-items:flex-start;padding:10px 12px}" +
    "#ag-ck .pref+.pref{border-top:1px solid rgba(255,255,255,.08)}" +
    "#ag-ck .pref b{display:block;font-size:13px;font-weight:600}#ag-ck .pref span{display:block;color:#9aa0a9;font-size:12.5px}" +
    "#ag-ck .pref div{flex:1}" +
    "#ag-ck .sw{position:relative;flex:none;width:34px;height:20px;margin-top:2px}" +
    "#ag-ck .sw input{position:absolute;inset:0;opacity:0;margin:0;cursor:pointer}" +
    "#ag-ck .sw i{position:absolute;inset:0;border-radius:999px;background:#2a2e35;transition:background .15s}" +
    "#ag-ck .sw i::after{content:'';position:absolute;top:3px;left:3px;width:14px;height:14px;border-radius:50%;background:#eceef1;transition:transform .15s}" +
    "#ag-ck .sw input:checked+i{background:#5eea9d}#ag-ck .sw input:checked+i::after{transform:translateX(14px);background:#04170c}" +
    "#ag-ck .sw input:disabled+i{opacity:.55}#ag-ck .sw input:focus-visible+i{outline:2px solid #5eea9d;outline-offset:2px}" +
    "@media (max-width:480px){#ag-ck{left:8px;right:8px;bottom:8px;width:auto}#ag-ck .row button{flex:1}#ag-ck button.link{flex:0 0 100%;margin:0}}";

  var box = null;
  function el(tag, attrs, html) {
    var e = document.createElement(tag);
    for (var k in attrs) e.setAttribute(k, attrs[k]);
    if (html != null) e.innerHTML = html;
    return e;
  }
  function close() { if (box) { box.remove(); box = null; } }
  function show(withPrefs) {
    if (box) { if (withPrefs) box.classList.add("open"); return; }
    if (!document.getElementById("ag-ck-css")) document.head.appendChild(el("style", { id: "ag-ck-css" }, css));
    var now = read();
    box = el("section", { id: "ag-ck", role: "dialog", "aria-modal": "false", "aria-labelledby": "ag-ck-h" },
      '<h2 id="ag-ck-h">Cookies on Agentgrid</h2>' +
      '<p>We use essential cookies to keep you signed in and secure. With your OK we may also measure how the site is used, to improve it. No ads, and we never sell data. <a href="' + policy + '">Cookie policy</a></p>' +
      '<div class="prefs" id="ag-ck-prefs">' +
        '<label class="pref"><div><b>Essential</b><span>Sign-in, security and your settings. Always on.</span></div><span class="sw"><input type="checkbox" checked disabled aria-label="Essential cookies, always on"><i></i></span></label>' +
        '<label class="pref"><div><b>Analytics</b><span>Counts visits and pages, never who you are.</span></div><span class="sw"><input type="checkbox" id="ag-ck-an" aria-label="Analytics cookies"><i></i></span></label>' +
      '</div>' +
      '<div class="row"><button type="button" class="yes" data-a="all">Accept all</button><button type="button" data-a="ess">Essential only</button>' +
      '<button type="button" class="link" data-a="prefs" aria-expanded="false" aria-controls="ag-ck-prefs">Settings</button></div>');
    if (now) box.querySelector("#ag-ck-an").checked = now.analytics;
    if (withPrefs) open();
    box.addEventListener("click", function (e) {
      var b = e.target.closest("button"); if (!b) return;
      var a = b.getAttribute("data-a");
      if (a === "prefs") {
        if (box.classList.contains("open")) { write(box.querySelector("#ag-ck-an").checked); close(); } else open();
      } else { write(a === "all"); close(); }
    });
    document.body.appendChild(box);
  }
  function open() {
    box.classList.add("open");
    var b = box.querySelector('[data-a="prefs"]');
    b.textContent = "Save choices"; b.setAttribute("aria-expanded", "true");
  }

  window.agCookies = {
    // allows("analytics") is true only after the visitor said yes.
    allows: function (kind) { var c = read(); return kind === "essential" || !!(c && c[kind]); },
    open: function () { show(true); },
  };
  function start() {
    if (!read()) show(false);
    var links = document.querySelectorAll("[data-cookie-settings]");
    for (var i = 0; i < links.length; i++) links[i].addEventListener("click", function (e) { e.preventDefault(); show(true); });
  }
  if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", start); else start();
})();
