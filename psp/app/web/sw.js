// Agentgrid Pay's service worker (ADR-056). It keeps the payer app's shell so the app opens
// offline and installs like an app. It never stores or replays anything that moves money,
// signs in, or shows a shop's data: those requests always go to the network.
"use strict";
const CACHE = "openupi-shell-v12";
const SHELL = ["/app", "/services", "/tokens.css", "/page.js", "/app.js", "/services.js", "/device.js", "/payerlib.js", "/manifest.webmanifest", "/favicon.svg", "/icon-192.png", "/icon-512.png"];
const NEVER = [/^\/api\//, /^\/gw\//, /^\/auth\//, /^\/console/, /^\/dashboard/, /^\/login/, /^\/checkout\//, /^\/pay\//, /^\/invoice\//, /^\/openupi\./];

self.addEventListener("install", e => {
  e.waitUntil(caches.open(CACHE).then(c => c.addAll(SHELL)).then(() => self.skipWaiting()));
});

self.addEventListener("activate", e => {
  e.waitUntil(caches.keys().then(keys => Promise.all(keys.filter(k => k !== CACHE).map(k => caches.delete(k)))).then(() => self.clients.claim()));
});

self.addEventListener("fetch", e => {
  const req = e.request;
  const url = new URL(req.url);
  if (req.method !== "GET" || url.origin !== location.origin || NEVER.some(re => re.test(url.pathname))) return; // the network, untouched
  const key = url.pathname === "/app" || url.pathname === "/services" ? url.pathname : req;
  // The shell: the network first, so a new version shows at once; the cache when offline.
  e.respondWith(fetch(req).then(res => {
    if (res.ok && SHELL.includes(url.pathname)) {
      const copy = res.clone();
      caches.open(CACHE).then(c => c.put(key, copy));
    }
    return res;
  }).catch(() => caches.match(key).then(hit => hit || new Response("You are offline.", { status: 503, headers: { "Content-Type": "text/plain" } }))));
});
