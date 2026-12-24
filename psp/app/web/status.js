"use strict";
const words = { operational: "All systems working", degraded: "Some things are slow", outage: "Something is down" };
const el = (tag, cls, text) => { const e = document.createElement(tag); if (cls) e.className = cls; if (text !== undefined) e.textContent = text; return e; };
async function check() {
  try {
    const r = await fetch("/gw/v1/public/status", { cache: "no-store" });
    if (!r.ok) throw 0;
    const s = await r.json();
    document.getElementById("overall").className = "card " + s.state;
    document.getElementById("overall-text").textContent = words[s.state] || s.state;
    const list = document.getElementById("parts");
    list.replaceChildren(...s.parts.map(p => {
      const li = el("li", p.state), body = el("div"); body.style.flex = "1";
      body.append(el("div", "name", p.name));
      if (p.message) body.append(el("p", "msg", p.message));
      li.append(el("span", "dot " + p.state), body, el("span", "state", p.state));
      return li;
    }));
    document.getElementById("at").textContent = new Date(s.checkedAt).toLocaleTimeString();
  } catch (e) {
    document.getElementById("overall").className = "card outage";
    document.getElementById("overall-text").textContent = "This page could not reach the service";
  }
}
check();
setInterval(check, 30000);
